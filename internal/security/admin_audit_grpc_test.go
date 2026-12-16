package security

import (
	"bytes"
	"context"
	"os"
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
		"Admin audit", "<auditor-user>", "clientID=ops-client", "role=auditor",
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
	require.Contains(t, text, "<customer>")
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

func TestGRPCAdminAuditDoesNotLogPayloadsOrUnvalidatedTargets(t *testing.T) {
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

	output.Reset()
	_, err = GRPCAdminAuditUnaryInterceptor()(ctx,
		&pb.AdminGetConversationRequest{ConversationId: "not-a-uuid\nforged=line"},
		&grpc.UnaryServerInfo{FullMethod: "/memory.v1.AdminConversationsService/GetConversation"},
		func(context.Context, any) (any, error) { return nil, nil })
	require.NoError(t, err)
	require.NotContains(t, output.String(), "forged")
	require.NotContains(t, output.String(), "conversationID=")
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

func TestGRPCAdminAuditCoversAllInspectionMethods(t *testing.T) {
	for _, method := range []string{
		"/memory.v1.AdminConversationsService/ListConversations",
		"/memory.v1.AdminEntriesService/ListEntries",
		"/memory.v1.AdminEntriesService/GetEntry",
		"/memory.v1.AdminMemoriesService/GetMemory",
	} {
		require.True(t, isAuditedAdminGRPCMethod(method), method)
	}
}
