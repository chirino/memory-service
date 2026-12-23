package security

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/chirino/memory-service/internal/config"
	pb "github.com/chirino/memory-service/internal/generated/pb/memory/v1"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

// runAdminChain invokes handler through the same interceptor order as the server
// (internal/cmd/serve/server.go): request ID, operation, auth, admin audit.
func runAdminChain(t *testing.T, ctx context.Context, fullMethod string, req any, handler grpc.UnaryHandler) (any, error) {
	t.Helper()
	cfg := config.DefaultConfig()
	cfg.Mode = config.ModeProd
	cfg.APIKeys = map[string]string{"valid-key": "agent"}
	resolver, err := NewTokenResolver(&cfg)
	require.NoError(t, err)
	info := &grpc.UnaryServerInfo{FullMethod: fullMethod}
	chain := []grpc.UnaryServerInterceptor{
		GRPCRequestIDUnaryInterceptor(),
		GRPCOperationUnaryInterceptor(),
		GRPCUnaryInterceptorWithRateLimiter(resolver, nil),
		GRPCAdminAuditUnaryInterceptor(),
	}
	var invoke func(i int, ctx context.Context, req any) (any, error)
	invoke = func(i int, ctx context.Context, req any) (any, error) {
		if i == len(chain) {
			return handler(ctx, req)
		}
		return chain[i](ctx, req, info, func(ctx context.Context, req any) (any, error) { return invoke(i+1, ctx, req) })
	}
	return invoke(0, ctx, req)
}

func auditLines(output string) []string {
	var lines []string
	for _, line := range strings.Split(output, "\n") {
		if strings.HasPrefix(line, "INFO Admin audit") {
			lines = append(lines, line)
		}
	}
	return lines
}

// A panic in an admin handler is recovered by the outer operation interceptor. The audit
// interceptor must still record the attempt and let the panic propagate to that recovery.
func TestGRPCAdminAuditRecordsPanickingHandler(t *testing.T) {
	tests := []struct {
		name       string
		recovered  any
		wantCode   codes.Code
		wantStatus string
	}{
		{name: "internal panic", recovered: "store exploded", wantCode: codes.Internal, wantStatus: "status=Internal"},
		{name: "client abort", recovered: http.ErrAbortHandler, wantCode: codes.Canceled, wantStatus: "status=Canceled"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			output := captureAuditLog(t)
			ctx := metadata.NewIncomingContext(context.Background(), metadata.Pairs("x-api-key", "valid-key"))

			_, err := runAdminChain(t, ctx, "/memory.v1.AdminConversationsService/GetConversation",
				&pb.AdminGetConversationRequest{ConversationId: "panic-target"},
				func(context.Context, any) (any, error) { panic(tt.recovered) })

			require.Equal(t, tt.wantCode, status.Code(err), "the outer operation interceptor must still convert the panic")
			lines := auditLines(output.String())
			require.Len(t, lines, 1, "expected exactly one Admin audit record:\n%s", output.String())
			for _, want := range []string{"clientID=agent", tt.wantStatus, "conversationID=panic-target", "GetConversation"} {
				require.Contains(t, lines[0], want)
			}
			if tt.wantCode == codes.Internal {
				require.Contains(t, output.String(), "operation panic", "the outer recovery must still log the panic")
				require.Contains(t, output.String(), "TestGRPCAdminAuditRecordsPanickingHandler", "the original panic stack must survive the re-panic")
			}
		})
	}
}

// A request whose credentials do not resolve still reaches the audit interceptor: the auth
// interceptor leaves the context without an identity and calls the next handler.
func TestGRPCAdminAuditRecordsUnauthenticatedCall(t *testing.T) {
	for name, md := range map[string]metadata.MD{
		"unknown API key":       metadata.Pairs("x-api-key", "not-a-configured-key"),
		"non-Bearer auth":       metadata.Pairs("authorization", "Basic abc", "x-api-key", "valid-key"),
		"no credentials at all": metadata.MD{},
	} {
		t.Run(name, func(t *testing.T) {
			output := captureAuditLog(t)
			ctx := metadata.NewIncomingContext(context.Background(), md)

			_, err := runAdminChain(t, ctx, "/memory.v1.AdminConversationsService/GetConversation",
				&pb.AdminGetConversationRequest{ConversationId: "unauth-target"},
				func(ctx context.Context, _ any) (any, error) {
					require.Nil(t, IdentityFromContext(ctx), "the call must not carry an identity")
					return nil, status.Error(codes.Unauthenticated, "authentication required")
				})

			require.Equal(t, codes.Unauthenticated, status.Code(err))
			lines := auditLines(output.String())
			require.Len(t, lines, 1, "expected exactly one Admin audit record:\n%s", output.String())
			for _, want := range []string{`userID=""`, `clientID=""`, "role=none", "status=Unauthenticated", "conversationID=unauth-target"} {
				require.Contains(t, lines[0], want)
			}
		})
	}
}

// REST has the same shape as gRPC: OperationRecoveryMiddleware runs before AdminAuditMiddleware,
// so a handler panic must still leave an Admin audit record before recovery handles it.
func TestRESTAdminAuditRecordsPanickingHandler(t *testing.T) {
	gin.SetMode(gin.TestMode)
	tests := []struct {
		name       string
		recovered  any
		wantStatus string
	}{
		{name: "internal panic", recovered: "store exploded", wantStatus: "status=500"},
		{name: "client abort", recovered: http.ErrAbortHandler, wantStatus: "status="},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			output := captureAuditLog(t)
			router := gin.New()
			router.Use(RequestIDMiddleware(), OperationEventMiddleware(), OperationRecoveryMiddleware(), ErrorEnvelopeMiddleware(), AdminAuditMiddleware(false))
			router.GET("/v1/admin/conversations/:conversationId", func(c *gin.Context) {
				setGinIdentity(c, &Identity{UserID: "auditor-user", ClientID: "ops-client", Roles: map[string]bool{RoleAuditor: true}})
				panic(tt.recovered)
			})
			recorder := httptest.NewRecorder()
			router.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/v1/admin/conversations/panic-target", nil))

			lines := auditLines(output.String())
			require.Len(t, lines, 1, "expected exactly one Admin audit record:\n%s", output.String())
			for _, want := range []string{"userID=auditor-user", "clientID=ops-client", "role=auditor", tt.wantStatus, "path=/v1/admin/conversations/panic-target"} {
				require.Contains(t, lines[0], want)
			}
			if tt.recovered == "store exploded" {
				require.Equal(t, http.StatusInternalServerError, recorder.Code, "recovery must still produce the 500 response")
				require.Contains(t, output.String(), "operation panic", "the outer recovery must still log the panic")
			}
		})
	}
}
