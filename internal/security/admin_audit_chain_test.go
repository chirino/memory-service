package security

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/charmbracelet/log"
	"github.com/chirino/memory-service/internal/config"
	pb "github.com/chirino/memory-service/internal/generated/pb/memory/v1"
	"github.com/chirino/memory-service/internal/operationevent"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

// adminChainResult is everything a test needs to observe about one call through the chain.
type adminChainResult struct {
	resp any
	err  error
	// operation is the canonical operation event as the operation interceptor finished it.
	operation operationevent.Snapshot
	// repanic is the value the admin audit interceptor re-raised toward the operation
	// interceptor, or nil if it let the call return normally.
	repanic any
}

// runAdminChain invokes handler through the interceptors that surround admin audit in production
// (internal/cmd/serve grpcUnaryInterceptors): request ID, operation, auth, then admin audit.
// This hand-built chain is a unit-level approximation that omits the tracing, source and identity
// rate-limit, user-ID assertion and page-size interceptors; it is not tied to the production
// chain by construction. internal/cmd/serve tests the same behaviors through the production
// chain itself, which is the regression guard for interceptor order.
//
// A probe sits directly outside the audit interceptor so a test can see exactly what the audit
// interceptor re-raises.
func runAdminChain(t *testing.T, ctx context.Context, fullMethod string, req any, handler grpc.UnaryHandler) adminChainResult {
	t.Helper()
	cfg := config.DefaultConfig()
	cfg.Mode = config.ModeProd
	cfg.APIKeys = map[string]string{"valid-key": "agent"}
	resolver, err := NewTokenResolver(&cfg)
	require.NoError(t, err)
	info := &grpc.UnaryServerInfo{FullMethod: fullMethod}

	var result adminChainResult
	ref := operationevent.NewEventRef()
	ctx = operationevent.WithEventRef(ctx, ref)
	probe := func(ctx context.Context, req any, _ *grpc.UnaryServerInfo, next grpc.UnaryHandler) (any, error) {
		defer func() {
			if recovered := recover(); recovered != nil {
				result.repanic = recovered
				panic(recovered)
			}
		}()
		return next(ctx, req)
	}
	chain := []grpc.UnaryServerInterceptor{
		GRPCRequestIDUnaryInterceptor(),
		GRPCOperationUnaryInterceptor(),
		GRPCUnaryInterceptorWithRateLimiter(resolver, nil),
		probe,
		GRPCAdminAuditUnaryInterceptor(),
	}
	var invoke func(i int, ctx context.Context, req any) (any, error)
	invoke = func(i int, ctx context.Context, req any) (any, error) {
		if i == len(chain) {
			return handler(ctx, req)
		}
		return chain[i](ctx, req, info, func(ctx context.Context, req any) (any, error) { return invoke(i+1, ctx, req) })
	}
	result.resp, result.err = invoke(0, ctx, req)
	if event := ref.Get(); event != nil {
		result.operation = event.Snapshot()
	}
	return result
}

func apiKeyContext(key string) context.Context {
	return metadata.NewIncomingContext(context.Background(), metadata.Pairs("x-api-key", key))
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

// failingAuditSink keeps every log line except an "Admin audit" entry, whose write panics. It
// simulates an audit sink that fails while the rest of the logging pipeline keeps working.
//
// charmbracelet/log does not reset its buffer when Write panics, so everything already handed to
// a failed write is prepended to the next one; the sink drops those leftover bytes.
type failingAuditSink struct {
	kept  *bytes.Buffer
	stale *int
}

func (s failingAuditSink) Write(p []byte) (int, error) {
	whole := len(p)
	p = p[min(*s.stale, len(p)):]
	if bytes.HasPrefix(p, []byte("INFO Admin audit")) {
		*s.stale = whole
		panic("audit sink failure")
	}
	*s.stale = 0
	return s.kept.Write(p)
}

func useFailingAuditSink(t *testing.T) *bytes.Buffer {
	t.Helper()
	var kept bytes.Buffer
	log.SetOutput(failingAuditSink{kept: &kept, stale: new(int)})
	log.SetReportTimestamp(false)
	t.Cleanup(func() {
		log.SetOutput(os.Stderr)
		log.SetReportTimestamp(true)
	})
	return &kept
}

// A panic in an admin handler is recovered by the outer operation interceptor. The audit
// interceptor must still record the attempt, with the status the client sees, and re-raise the
// original panic value so that recovery handles it.
func TestGRPCAdminAuditRecordsPanickingHandler(t *testing.T) {
	tests := []struct {
		name          string
		recovered     error
		wantCode      codes.Code
		wantResult    operationevent.Result
		wantErrorType string
		wantPanicLog  bool
	}{
		{name: "internal panic", recovered: errors.New("store exploded"), wantCode: codes.Internal,
			wantResult: operationevent.ResultFailed, wantErrorType: "panic", wantPanicLog: true},
		{name: "client abort", recovered: http.ErrAbortHandler, wantCode: codes.Canceled,
			wantResult: operationevent.ResultCanceled},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			output := captureAuditLog(t)

			res := runAdminChain(t, apiKeyContext("valid-key"), "/memory.v1.AdminConversationsService/GetConversation",
				&pb.AdminGetConversationRequest{ConversationId: "panic-target"},
				func(ctx context.Context, _ any) (any, error) {
					MarkGRPCOperationResourcesValidated(ctx)
					panic(tt.recovered)
				})

			// The original panic value reaches the outer recovery, which converts it.
			require.True(t, res.repanic == tt.recovered, "audit interceptor must re-raise the original panic, got %#v", res.repanic)
			require.Nil(t, res.resp)
			require.Equal(t, tt.wantCode, status.Code(res.err), "the outer operation interceptor must convert the panic")

			// Exactly one audit record, and its status is the client-visible status.
			lines := auditLines(output.String())
			require.Len(t, lines, 1, "expected exactly one Admin audit record:\n%s", output.String())
			require.NotEmpty(t, res.operation.RequestID)
			for key, want := range map[string]string{
				"userID": `""`, "clientID": "agent", "role": "none",
				"status":         status.Code(res.err).String(),
				"requestID":      res.operation.RequestID,
				"conversationID": "panic-target",
				"operation":      `"grpc /memory.v1.AdminConversationsService/GetConversation"`,
			} {
				require.Contains(t, lines[0]+" ", " "+key+"="+want+" ", "audit record field %s", key)
			}

			// The canonical operation event carries the same outcome, principal and target.
			op := res.operation
			require.Equal(t, tt.wantResult, op.Result)
			require.Equal(t, tt.wantCode.String(), op.Status)
			require.Equal(t, "agent", op.ClientID)
			require.Equal(t, "panic-target", op.ConversationID)
			require.Equal(t, tt.wantErrorType, op.ErrorType)
			require.Equal(t, "complete", op.Phase)

			if tt.wantPanicLog {
				require.Contains(t, output.String(), "operation panic", "the outer recovery must still log the panic")
				require.Contains(t, output.String(), "TestGRPCAdminAuditRecordsPanickingHandler", "the original panic stack must survive the re-panic")
			} else {
				require.NotContains(t, output.String(), "operation panic", "a client abort is not logged as a failure")
			}
		})
	}
}

// A failure to write the audit record on the panic path must not replace the handler's panic:
// the outer recovery must still see, log, and convert the original value.
func TestGRPCAdminAuditFailureDoesNotReplaceHandlerPanic(t *testing.T) {
	kept := useFailingAuditSink(t)
	original := errors.New("store exploded")

	res := runAdminChain(t, apiKeyContext("valid-key"), "/memory.v1.AdminConversationsService/GetConversation",
		&pb.AdminGetConversationRequest{ConversationId: "panic-target"},
		func(ctx context.Context, _ any) (any, error) {
			MarkGRPCOperationResourcesValidated(ctx)
			panic(original)
		})

	require.True(t, res.repanic == original, "audit logging failure replaced the handler panic with %#v", res.repanic)
	require.Equal(t, codes.Internal, status.Code(res.err))
	require.Equal(t, operationevent.ResultFailed, res.operation.Result)
	require.Equal(t, "panic", res.operation.ErrorType)
	require.Contains(t, kept.String(), "operation panic")
	require.Contains(t, kept.String(), "panicType=*errors.errorString", "the recovered panic must be the handler's, not the audit sink's")
	require.Contains(t, kept.String(), "TestGRPCAdminAuditFailureDoesNotReplaceHandlerPanic")
	require.Empty(t, auditLines(kept.String()))
	require.Contains(t, kept.String(), "audit record could not be written", "the lost record must be reported")
}

// When the handler succeeded but its audit record cannot be written, the call fails closed: the
// client gets Internal rather than data that no audit record covers.
func TestGRPCAdminAuditFailureAfterSuccessFailsClosed(t *testing.T) {
	kept := useFailingAuditSink(t)

	res := runAdminChain(t, apiKeyContext("valid-key"), "/memory.v1.AdminConversationsService/GetConversation",
		&pb.AdminGetConversationRequest{ConversationId: "inspected"},
		func(ctx context.Context, _ any) (any, error) {
			MarkGRPCOperationResourcesValidated(ctx)
			return &pb.AdminConversation{}, nil
		})

	require.Nil(t, res.resp)
	require.Equal(t, codes.Internal, status.Code(res.err))
	require.Equal(t, operationevent.ResultFailed, res.operation.Result)
	require.Equal(t, "Internal", res.operation.Status)
	require.Contains(t, kept.String(), "operation panic")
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

			res := runAdminChain(t, ctx, "/memory.v1.AdminConversationsService/GetConversation",
				&pb.AdminGetConversationRequest{ConversationId: "unauth-target"},
				func(ctx context.Context, _ any) (any, error) {
					require.Nil(t, IdentityFromContext(ctx), "the call must not carry an identity")
					return nil, status.Error(codes.Unauthenticated, "authentication required")
				})

			require.Equal(t, codes.Unauthenticated, status.Code(res.err))
			lines := auditLines(output.String())
			require.Len(t, lines, 1, "expected exactly one Admin audit record:\n%s", output.String())
			for _, want := range []string{`userID=""`, `clientID=""`, "role=none", "status=Unauthenticated", "conversationID=unauth-target"} {
				require.Contains(t, lines[0], want)
			}
		})
	}
}

// restPanicRouter builds the REST middleware order from internal/cmd/serve newConfiguredRouter
// (request ID, operation event, recovery, error envelope, admin audit) plus a probe directly
// outside the audit middleware that reports what the audit middleware re-raises.
// internal/cmd/serve tests the same behaviors through the production router itself.
func restPanicRouter(repanic *any, event **operationevent.Event, handler gin.HandlerFunc) *gin.Engine {
	gin.SetMode(gin.TestMode)
	router := gin.New()
	probe := func(c *gin.Context) {
		defer func() {
			if recovered := recover(); recovered != nil {
				*repanic = recovered
				panic(recovered)
			}
		}()
		c.Next()
	}
	router.Use(RequestIDMiddleware(), OperationEventMiddleware(), OperationRecoveryMiddleware(), ErrorEnvelopeMiddleware(), probe, AdminAuditMiddleware(false))
	router.GET("/v1/admin/conversations/:conversationId", func(c *gin.Context) {
		*event = OperationEventFromGin(c)
		setGinIdentity(c, &Identity{UserID: "auditor-user", ClientID: "ops-client", Roles: map[string]bool{RoleAuditor: true}})
		handler(c)
	})
	return router
}

// REST has the same shape as gRPC: OperationRecoveryMiddleware runs before AdminAuditMiddleware,
// so a handler panic must still leave an Admin audit record, with the status the client gets,
// before recovery handles the original panic.
//
// A client-abort panic is swallowed by recovery (the response is never written), so the client
// sees the writer's default 200 and the audit record carries the same 200; the canonical
// operation event is what marks the request canceled.
func TestRESTAdminAuditRecordsPanickingHandler(t *testing.T) {
	tests := []struct {
		name          string
		recovered     error
		wantStatus    int
		wantResult    operationevent.Result
		wantErrorCode string
		wantReason    string
		wantPanicLog  bool
	}{
		{name: "internal panic", recovered: errors.New("store exploded"), wantStatus: http.StatusInternalServerError,
			wantResult: operationevent.ResultFailed, wantErrorCode: "internal_error", wantReason: "panic", wantPanicLog: true},
		{name: "client abort", recovered: http.ErrAbortHandler, wantStatus: http.StatusOK,
			wantResult: operationevent.ResultCanceled, wantReason: "client_disconnect"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			output := captureAuditLog(t)
			var repanic any
			var event *operationevent.Event
			router := restPanicRouter(&repanic, &event, func(*gin.Context) { panic(tt.recovered) })
			recorder := httptest.NewRecorder()
			router.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/v1/admin/conversations/panic-target", nil))

			require.True(t, repanic == tt.recovered, "audit middleware must re-raise the original panic, got %#v", repanic)
			require.Equal(t, tt.wantStatus, recorder.Code, "client-visible status")

			lines := auditLines(output.String())
			require.Len(t, lines, 1, "expected exactly one Admin audit record:\n%s", output.String())
			op := event.Snapshot()
			require.NotEmpty(t, op.RequestID)
			for key, want := range map[string]string{
				"userID": "auditor-user", "clientID": "ops-client", "role": "auditor",
				"method": "GET", "path": "/v1/admin/conversations/panic-target",
				"status":    strconv.Itoa(tt.wantStatus),
				"requestId": op.RequestID,
			} {
				require.Contains(t, lines[0]+" ", " "+key+"="+want+" ", "audit record field %s", key)
			}

			require.Equal(t, "http GET /v1/admin/conversations/{conversationId}", event.Message())
			require.Equal(t, tt.wantResult, op.Result)
			require.Equal(t, tt.wantStatus, op.Status)
			require.Equal(t, tt.wantErrorCode, op.ErrorCode)
			require.Equal(t, tt.wantReason, op.Reason)
			require.Equal(t, "auditor-user", op.UserID)
			require.Equal(t, "ops-client", op.ClientID)
			if tt.wantPanicLog {
				require.Contains(t, output.String(), "operation panic", "the outer recovery must still log the panic")
			} else {
				require.NotContains(t, output.String(), "operation panic", "a client abort is not logged as a failure")
			}
		})
	}
}

// A failure to write the audit record on the REST panic path must not replace the handler's
// panic either.
func TestRESTAdminAuditFailureDoesNotReplaceHandlerPanic(t *testing.T) {
	kept := useFailingAuditSink(t)
	original := errors.New("store exploded")
	var repanic any
	var event *operationevent.Event
	router := restPanicRouter(&repanic, &event, func(*gin.Context) { panic(original) })
	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/v1/admin/conversations/panic-target", nil))

	require.True(t, repanic == original, "audit logging failure replaced the handler panic with %#v", repanic)
	require.Equal(t, http.StatusInternalServerError, recorder.Code)
	require.Equal(t, operationevent.ResultFailed, event.Snapshot().Result)
	require.Contains(t, kept.String(), "operation panic")
	require.Contains(t, kept.String(), "panicType=*errors.errorString", "the recovered panic must be the handler's, not the audit sink's")
	require.Empty(t, auditLines(kept.String()))
	require.Contains(t, kept.String(), "audit record could not be written", "the lost record must be reported")
}
