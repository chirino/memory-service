package security

import (
	"bytes"
	"context"
	"os"
	"strings"
	"testing"

	"github.com/charmbracelet/log"
	pb "github.com/chirino/memory-service/internal/generated/pb/memory/v1"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func captureAuditLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var output bytes.Buffer
	log.SetOutput(&output)
	log.SetReportTimestamp(false)
	t.Cleanup(func() {
		log.SetOutput(os.Stderr)
		log.SetReportTimestamp(true)
	})
	return &output
}

func auditCtx(t *testing.T, id *Identity) context.Context {
	t.Helper()
	ctx, _ := WithRequestID(context.Background(), "grpc-audit-request")
	if id == nil {
		return ctx
	}
	return context.WithValue(ctx, grpcIdentityKey{}, id)
}

func TestGRPCAdminAuditRecordsPrincipalClientTargetAndJustification(t *testing.T) {
	output := captureAuditLog(t)
	conversationID := uuid.NewString()
	justification := "ticket-77"
	ctx := auditCtx(t, &Identity{UserID: "auditor-user", ClientID: "ops-client", Roles: map[string]bool{RoleAuditor: true}})

	_, err := GRPCAdminAuditUnaryInterceptor()(ctx,
		&pb.AdminGetConversationRequest{ConversationId: conversationID, Justification: &justification},
		&grpc.UnaryServerInfo{FullMethod: "/memory.v1.AdminConversationsService/GetConversation"},
		func(context.Context, any) (any, error) { return &pb.AdminConversation{}, nil })
	require.NoError(t, err)

	text := output.String()
	for _, want := range []string{
		"Admin audit", "userID=auditor-user", "clientID=ops-client", "role=auditor",
		"operation=\"grpc /memory.v1.AdminConversationsService/GetConversation\"",
		"status=OK", "requestID=grpc-audit-request", "conversationID=" + conversationID, "justification=ticket-77",
	} {
		require.Contains(t, text, want)
	}
	require.Equal(t, 1, bytes.Count(output.Bytes(), []byte("Admin audit")))
}

func TestGRPCAdminAuditRecordsDeniedAttemptAsRoleNone(t *testing.T) {
	output := captureAuditLog(t)
	ctx := auditCtx(t, &Identity{UserID: "customer", ClientID: "app", Roles: map[string]bool{}})

	_, err := GRPCAdminAuditUnaryInterceptor()(ctx,
		&pb.AdminListConversationsRequest{},
		&grpc.UnaryServerInfo{FullMethod: "/memory.v1.AdminConversationsService/ListConversations"},
		func(context.Context, any) (any, error) {
			return nil, status.Error(codes.PermissionDenied, "admin or auditor role required")
		})
	require.Equal(t, codes.PermissionDenied, status.Code(err), "audit logging must not change the handler result")

	text := output.String()
	require.Contains(t, text, "role=none")
	require.Contains(t, text, "status=PermissionDenied")
	require.Contains(t, text, "userID=customer")
}

func TestGRPCAdminAuditRecordsAdminRoleWhenBothRolesResolved(t *testing.T) {
	output := captureAuditLog(t)
	ctx := auditCtx(t, &Identity{ClientID: "svc", Roles: map[string]bool{RoleAdmin: true, RoleAuditor: true}})
	_, err := GRPCAdminAuditUnaryInterceptor()(ctx, &pb.AdminListConversationsRequest{},
		&grpc.UnaryServerInfo{FullMethod: "/memory.v1.AdminConversationsService/ListConversations"},
		func(context.Context, any) (any, error) { return nil, nil })
	require.NoError(t, err)
	require.Contains(t, output.String(), "role=admin")
	require.Contains(t, output.String(), "clientID=svc")
}

func TestGRPCAdminAuditDoesNotLogPayloads(t *testing.T) {
	output := captureAuditLog(t)
	ctx := auditCtx(t, &Identity{UserID: "admin", Roles: map[string]bool{RoleAdmin: true}})
	secret := "SECRET-QUERY-TEXT"

	_, err := GRPCAdminAuditUnaryInterceptor()(ctx,
		&pb.AdminSearchMemoriesRequest{Query: secret, NamespacePrefix: []string{"secret-namespace"}},
		&grpc.UnaryServerInfo{FullMethod: "/memory.v1.AdminMemoriesService/SearchMemories"},
		func(context.Context, any) (any, error) { return &pb.AdminSearchMemoriesResponse{}, nil })
	require.NoError(t, err)
	require.NotContains(t, output.String(), secret)
	require.NotContains(t, output.String(), "secret-namespace")
}

func TestGRPCAdminAuditLogsStringConversationIDsAndRejectsUnsafeOnes(t *testing.T) {
	ctx := auditCtx(t, &Identity{UserID: "admin", Roles: map[string]bool{RoleAdmin: true}})
	info := &grpc.UnaryServerInfo{FullMethod: "/memory.v1.AdminConversationsService/GetConversation"}
	handler := func(context.Context, any) (any, error) { return nil, nil }

	for _, tt := range []struct {
		name        string
		id          string
		wantLogged  string
		wantMissing []string
	}{
		{name: "client-supplied string ID", id: "my-conv-1", wantLogged: "conversationID=my-conv-1"},
		{name: "unicode and slash", id: "run/branch-café", wantLogged: "conversationID=run/branch-café"},
		{name: "spaces are quoted so fields cannot be forged", id: "a b=c", wantLogged: `conversationID="a b=c"`},
		{name: "newline forgery is dropped", id: "x\nforged=line", wantMissing: []string{"forged", "conversationID="}},
		{name: "overlong ID is dropped", id: strings.Repeat("a", maxAuditResourceIDLength+1), wantMissing: []string{"conversationID="}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			output := captureAuditLog(t)
			_, err := GRPCAdminAuditUnaryInterceptor()(ctx, &pb.AdminGetConversationRequest{ConversationId: tt.id}, info, handler)
			require.NoError(t, err)
			require.Equal(t, 1, bytes.Count(output.Bytes(), []byte("\n")), "exactly one log line")
			if tt.wantLogged != "" {
				require.Contains(t, output.String(), tt.wantLogged)
			}
			for _, missing := range tt.wantMissing {
				require.NotContains(t, output.String(), missing)
			}
		})
	}
}

func TestGRPCAdminAuditSkipsNonInspectionAndSelfAuditedServices(t *testing.T) {
	for _, method := range []string{
		"/memory.v1.ConversationsService/GetConversation",
		"/memory.v1.AdminMemoryKindService/CreateMemoryKindVersion", // audits itself
		"/memory.v1.AdminCheckpointService/GetCheckpoint",
		"/memory.v1.SystemService/GetHealth",
	} {
		t.Run(method, func(t *testing.T) {
			output := captureAuditLog(t)
			ctx := auditCtx(t, &Identity{UserID: "admin", Roles: map[string]bool{RoleAdmin: true}})
			_, err := GRPCAdminAuditUnaryInterceptor()(ctx, &pb.AdminListConversationsRequest{}, &grpc.UnaryServerInfo{FullMethod: method},
				func(context.Context, any) (any, error) { return nil, nil })
			require.NoError(t, err)
			require.Empty(t, output.String())
		})
	}
}

// adminServicesNotAuditedByInterceptor are the Admin* services the unary interceptor deliberately
// skips. A service must be in exactly one of this map and auditedAdminGRPCServices, so adding an
// Admin* service to the proto fails TestGRPCAdminAuditCoversAllInspectionMethods until its audit
// behavior is decided.
var adminServicesNotAuditedByInterceptor = map[string]string{
	"AdminMemoryKindService": "writes its own Admin audit record in requireAdmin (attempt record, before the OIDC scope check)",
	"AdminCheckpointService": "processor machinery called on every batch, not operator inspection",
}

// Every method of every audited Admin* service is covered, derived from the compiled proto
// descriptors rather than a hand-maintained method list.
func TestGRPCAdminAuditCoversAllInspectionMethods(t *testing.T) {
	services := pb.File_memory_v1_memory_service_proto.Services()
	seen := map[string]bool{}
	audited := 0
	for i := 0; i < services.Len(); i++ {
		service := services.Get(i)
		name := string(service.Name())
		if !strings.HasPrefix(name, "Admin") {
			continue
		}
		seen[name] = true
		prefix := "/" + string(service.FullName()) + "/"
		isAudited := false
		for _, auditedPrefix := range auditedAdminGRPCServices {
			isAudited = isAudited || auditedPrefix == prefix
		}
		reason, excluded := adminServicesNotAuditedByInterceptor[name]
		require.NotEqual(t, isAudited, excluded, "%s must be either audited by the interceptor or listed with a reason in adminServicesNotAuditedByInterceptor", name)

		for j := 0; j < service.Methods().Len(); j++ {
			method := service.Methods().Get(j)
			fullMethod := prefix + string(method.Name())
			if excluded {
				require.False(t, isAuditedAdminGRPCMethod(fullMethod), "%s is excluded (%s) but the interceptor audits it too", fullMethod, reason)
				continue
			}
			audited++
			require.True(t, isAuditedAdminGRPCMethod(fullMethod), fullMethod)
			// The interceptor is unary-only; a streaming method would silently bypass it.
			require.False(t, method.IsStreamingClient() || method.IsStreamingServer(), "%s is streaming and cannot be audited by the unary interceptor", fullMethod)
		}
	}
	require.Positive(t, audited)
	for name := range adminServicesNotAuditedByInterceptor {
		require.True(t, seen[name], "stale exclusion %s: no such service in the proto", name)
	}
	for _, prefix := range auditedAdminGRPCServices {
		require.True(t, seen[strings.TrimSuffix(strings.TrimPrefix(prefix, "/memory.v1."), "/")], "audited prefix %s matches no service", prefix)
	}
	require.False(t, isAuditedAdminGRPCMethod("/memory.v1.ConversationsService/GetConversation"), "non-admin services are not audited")
}

func TestGRPCAdminAuditRecordsEntryAndMemoryTargets(t *testing.T) {
	entryID := uuid.New()
	memoryID := uuid.New()
	tests := []struct {
		name   string
		method string
		req    any
		want   string
		absent []string
	}{
		{
			name:   "GetEntry logs entryID",
			method: "/memory.v1.AdminEntriesService/GetEntry",
			req:    &pb.AdminGetEntryRequest{EntryId: entryID[:]},
			want:   "entryID=" + entryID.String(),
			absent: []string{"memoryID=", "conversationID="},
		},
		{
			name:   "GetMemory logs memoryID",
			method: "/memory.v1.AdminMemoriesService/GetMemory",
			req:    &pb.AdminGetMemoryRequest{Id: memoryID[:]},
			want:   "memoryID=" + memoryID.String(),
			absent: []string{"entryID=", "conversationID="},
		},
		{
			name:   "DeleteMemory logs memoryID",
			method: "/memory.v1.AdminMemoriesService/DeleteMemory",
			req:    &pb.AdminDeleteMemoryRequest{Id: memoryID[:]},
			want:   "memoryID=" + memoryID.String(),
		},
		{
			// Namespace/key addressed RPCs have no record ID; the key and value must not be logged.
			name:   "UpdateMemory has no ID target and does not log the key",
			method: "/memory.v1.AdminMemoriesService/UpdateMemory",
			req:    &pb.AdminUpdateMemoryRequest{Namespace: []string{"ns-secret"}, Key: "key-secret"},
			absent: []string{"memoryID=", "ns-secret", "key-secret"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			output := captureAuditLog(t)
			ctx := auditCtx(t, &Identity{UserID: "admin", Roles: map[string]bool{RoleAdmin: true}})
			_, err := GRPCAdminAuditUnaryInterceptor()(ctx, tt.req, &grpc.UnaryServerInfo{FullMethod: tt.method},
				func(context.Context, any) (any, error) { return nil, nil })
			require.NoError(t, err)
			if tt.want != "" {
				require.Contains(t, output.String(), tt.want)
			}
			for _, absent := range tt.absent {
				require.NotContains(t, output.String(), absent)
			}
		})
	}
}

func TestBoundAuditJustificationTruncatesOnlyOversizedValues(t *testing.T) {
	require.Equal(t, "ticket-1", BoundAuditJustification("  ticket-1 "))
	exact := strings.Repeat("é", maxAuditJustificationRunes)
	require.Equal(t, exact, BoundAuditJustification(exact))
	long := strings.Repeat("é", maxAuditJustificationRunes+500)
	bounded := BoundAuditJustification(long)
	require.True(t, strings.HasSuffix(bounded, "…[truncated]"))
	require.Equal(t, strings.Repeat("é", maxAuditJustificationRunes)+"…[truncated]", bounded)

	output := captureAuditLog(t)
	oversized := strings.Repeat("x", maxAuditJustificationRunes*4)
	ctx := auditCtx(t, &Identity{UserID: "admin", Roles: map[string]bool{RoleAdmin: true}})
	_, err := GRPCAdminAuditUnaryInterceptor()(ctx, &pb.AdminListConversationsRequest{Justification: &oversized},
		&grpc.UnaryServerInfo{FullMethod: "/memory.v1.AdminConversationsService/ListConversations"},
		func(context.Context, any) (any, error) { return nil, nil })
	require.NoError(t, err)
	require.Less(t, output.Len(), maxAuditJustificationRunes+600)
	require.Contains(t, output.String(), "[truncated]")
}
