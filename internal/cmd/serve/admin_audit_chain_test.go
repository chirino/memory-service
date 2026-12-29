package serve

import (
	"bytes"
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/charmbracelet/log"
	"github.com/chirino/memory-service/internal/config"
	pb "github.com/chirino/memory-service/internal/generated/pb/memory/v1"
	"github.com/chirino/memory-service/internal/security"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace/noop"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"
)

// These tests drive admin audit through the production interceptor and middleware chains
// (grpcUnaryInterceptors, newConfiguredRouter), so a reordering in server.go changes their
// outcome. They are the evidence for what the admin-apis docs say about rate limiting and
// cancellation.

const adminAuditTestMethod = "/memory.v1.AdminConversationsService/GetConversation"

func captureServeAuditLog(t *testing.T) *bytes.Buffer {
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

func adminAuditRecords(output string) []string {
	var records []string
	for _, line := range strings.Split(output, "\n") {
		if strings.HasPrefix(line, "INFO Admin audit") {
			records = append(records, line)
		}
	}
	return records
}

func adminAuditTestConfig() *config.Config {
	cfg := config.DefaultConfig()
	cfg.Mode = config.ModeProd
	cfg.APIKeys = map[string]string{"valid-key": "agent"}
	return &cfg
}

// productionGRPCInvoker runs one unary call through the production chain.
func productionGRPCInvoker(t *testing.T, cfg *config.Config) func(ctx context.Context, handler grpc.UnaryHandler) (any, error) {
	t.Helper()
	resolver, err := security.NewTokenResolver(cfg)
	require.NoError(t, err)
	limiter, err := security.NewRateLimiter(cfg)
	require.NoError(t, err)
	prop := propagation.NewCompositeTextMapPropagator(propagation.TraceContext{})
	chain := grpcUnaryInterceptors(noop.NewTracerProvider(), prop, prop, resolver, limiter, security.NewUserIDAsserter(""), cfg)
	info := &grpc.UnaryServerInfo{FullMethod: adminAuditTestMethod}
	req := &pb.AdminGetConversationRequest{ConversationId: "target-conversation"}

	return func(ctx context.Context, handler grpc.UnaryHandler) (any, error) {
		ctx = peer.NewContext(ctx, &peer.Peer{Addr: &net.TCPAddr{IP: net.ParseIP("192.0.2.10"), Port: 5000}})
		var invoke func(i int, ctx context.Context, req any) (any, error)
		invoke = func(i int, ctx context.Context, req any) (any, error) {
			if i == len(chain) {
				return handler(ctx, req)
			}
			return chain[i](ctx, req, info, func(ctx context.Context, req any) (any, error) { return invoke(i+1, ctx, req) })
		}
		return invoke(0, ctx, req)
	}
}

func keyedContext(key string) context.Context {
	return metadata.NewIncomingContext(context.Background(), metadata.Pairs("x-api-key", key))
}

// A handler that, like the real admin services, rejects a call that has no identity.
func requireIdentityHandler(called *int) grpc.UnaryHandler {
	return func(ctx context.Context, _ any) (any, error) {
		*called++
		if security.IdentityFromContext(ctx) == nil {
			return nil, status.Error(codes.Unauthenticated, "authentication required")
		}
		return &pb.AdminConversation{}, nil
	}
}

func TestProductionGRPCChainAuditsPanickingAdminHandler(t *testing.T) {
	output := captureServeAuditLog(t)
	invoke := productionGRPCInvoker(t, adminAuditTestConfig())

	_, err := invoke(keyedContext("valid-key"), func(context.Context, any) (any, error) { panic(errors.New("store exploded")) })

	require.Equal(t, codes.Internal, status.Code(err))
	records := adminAuditRecords(output.String())
	require.Len(t, records, 1, output.String())
	require.Contains(t, records[0], "status=Internal")
	require.Contains(t, records[0], "clientID=agent")
	require.Contains(t, records[0], "conversationID=target-conversation")
	require.Contains(t, output.String(), "operation panic", "the outer operation interceptor must still log the original panic")
}

func TestProductionGRPCChainAuditsInvalidCredentials(t *testing.T) {
	output := captureServeAuditLog(t)
	invoke := productionGRPCInvoker(t, adminAuditTestConfig())
	called := 0

	_, err := invoke(keyedContext("not-a-key"), requireIdentityHandler(&called))

	require.Equal(t, codes.Unauthenticated, status.Code(err))
	require.Equal(t, 1, called)
	records := adminAuditRecords(output.String())
	require.Len(t, records, 1, output.String())
	require.Contains(t, records[0], "status=Unauthenticated")
	require.Contains(t, records[0], `userID=""`)
}

// Once repeated invalid credentials exhaust the source's auth-failure budget, the source limiter
// rejects the next request before the audit interceptor runs, so that request leaves no record.
func TestProductionGRPCChainSourceLimiterRejectsBeforeAudit(t *testing.T) {
	output := captureServeAuditLog(t)
	cfg := adminAuditTestConfig()
	cfg.RateLimitAuthFailure = "1/1m,burst=1"
	invoke := productionGRPCInvoker(t, cfg)
	called := 0

	_, err := invoke(keyedContext("not-a-key"), requireIdentityHandler(&called))
	require.Equal(t, codes.Unauthenticated, status.Code(err))
	require.Len(t, adminAuditRecords(output.String()), 1, "the invalid credential that reached the audit step is recorded")

	_, err = invoke(keyedContext("not-a-key"), requireIdentityHandler(&called))
	require.Equal(t, codes.ResourceExhausted, status.Code(err))
	require.Equal(t, 1, called, "the rejected request must not reach the handler")
	require.Len(t, adminAuditRecords(output.String()), 1, "the request rejected by the source limiter has no audit record")

	// The budget is per source: even a valid key from the exhausted source is rejected.
	_, err = invoke(keyedContext("valid-key"), requireIdentityHandler(&called))
	require.Equal(t, codes.ResourceExhausted, status.Code(err))
	require.Len(t, adminAuditRecords(output.String()), 1)
}

// The identity limiter runs after the audit interceptor, so an identity-limited call is audited
// with the status the client sees.
func TestProductionGRPCChainAuditsIdentityRateLimitedCall(t *testing.T) {
	output := captureServeAuditLog(t)
	cfg := adminAuditTestConfig()
	cfg.RateLimitIdentity = "1/1m,burst=1"
	invoke := productionGRPCInvoker(t, cfg)
	called := 0

	_, err := invoke(keyedContext("valid-key"), requireIdentityHandler(&called))
	require.NoError(t, err)
	_, err = invoke(keyedContext("valid-key"), requireIdentityHandler(&called))
	require.Equal(t, codes.ResourceExhausted, status.Code(err))
	require.Equal(t, 1, called, "the limited call must not reach the handler")

	records := adminAuditRecords(output.String())
	require.Len(t, records, 2, output.String())
	require.Contains(t, records[0], "status=OK")
	require.Contains(t, records[1], "status=ResourceExhausted")
	require.Contains(t, records[1], "clientID=agent")
}

// A canceled or timed-out call is recorded with the status the client receives.
func TestProductionGRPCChainAuditsCancellationAndDeadline(t *testing.T) {
	waitForContext := func(ctx context.Context, _ any) (any, error) {
		<-ctx.Done()
		return nil, status.FromContextError(ctx.Err()).Err()
	}

	t.Run("deadline exceeded", func(t *testing.T) {
		output := captureServeAuditLog(t)
		invoke := productionGRPCInvoker(t, adminAuditTestConfig())
		ctx, cancel := context.WithTimeout(keyedContext("valid-key"), 20*time.Millisecond)
		defer cancel()

		_, err := invoke(ctx, waitForContext)

		require.Equal(t, codes.DeadlineExceeded, status.Code(err))
		records := adminAuditRecords(output.String())
		require.Len(t, records, 1, output.String())
		require.Contains(t, records[0], "status=DeadlineExceeded")
	})

	t.Run("canceled", func(t *testing.T) {
		output := captureServeAuditLog(t)
		invoke := productionGRPCInvoker(t, adminAuditTestConfig())
		ctx, cancel := context.WithCancel(keyedContext("valid-key"))
		time.AfterFunc(20*time.Millisecond, cancel)
		defer cancel()

		_, err := invoke(ctx, waitForContext)

		require.Equal(t, codes.Canceled, status.Code(err))
		records := adminAuditRecords(output.String())
		require.Len(t, records, 1, output.String())
		require.Contains(t, records[0], "status=Canceled")
	})
}

// productionAdminRouter builds the production public router and adds an admin route behind the
// real auth middleware, the way per-route auth runs after AdminAuditMiddleware in production.
func productionAdminRouter(t *testing.T, cfg *config.Config, panicInHandler bool) *gin.Engine {
	t.Helper()
	resolver, err := security.NewTokenResolver(cfg)
	require.NoError(t, err)
	limiter, err := security.NewRateLimiter(cfg)
	require.NoError(t, err)
	prop := propagation.NewCompositeTextMapPropagator(propagation.TraceContext{})
	router, err := newConfiguredRouter(cfg, noop.NewTracerProvider(), prop, prop, routerOptions{rateLimiter: limiter, includePublic: true})
	require.NoError(t, err)
	router.GET("/v1/admin/conversations/:conversationId", security.AuthMiddlewareWithRateLimiter(resolver, limiter), func(c *gin.Context) {
		if panicInHandler {
			panic(errors.New("store exploded"))
		}
		c.JSON(http.StatusOK, gin.H{})
	})
	return router
}

func serveAdminREST(router *gin.Engine, key string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, "/v1/admin/conversations/target-conversation", nil)
	req.RemoteAddr = "192.0.2.10:5000"
	req.Header.Set("X-API-Key", key)
	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, req)
	return recorder
}

func TestProductionRESTRouterAuditsPanickingAdminHandler(t *testing.T) {
	output := captureServeAuditLog(t)
	router := productionAdminRouter(t, adminAuditTestConfig(), true)

	recorder := serveAdminREST(router, "valid-key")

	require.Equal(t, http.StatusInternalServerError, recorder.Code)
	records := adminAuditRecords(output.String())
	require.Len(t, records, 1, output.String())
	require.Contains(t, records[0], "status=500")
	require.Contains(t, records[0], "clientID=agent")
}

// REST behaves like gRPC: an invalid credential that reaches the audit middleware is recorded
// and consumes the source's auth-failure budget; once that is exhausted the source limiter
// rejects the request before audit, and an identity-limited call is audited with 429.
func TestProductionRESTRouterRateLimiterAuditBehavior(t *testing.T) {
	t.Run("source limiter rejects before audit", func(t *testing.T) {
		output := captureServeAuditLog(t)
		cfg := adminAuditTestConfig()
		cfg.RateLimitAuthFailure = "1/1m,burst=1"
		router := productionAdminRouter(t, cfg, false)

		require.Equal(t, http.StatusUnauthorized, serveAdminREST(router, "not-a-key").Code)
		require.Len(t, adminAuditRecords(output.String()), 1, "the invalid credential that reached the audit step is recorded")

		require.Equal(t, http.StatusTooManyRequests, serveAdminREST(router, "not-a-key").Code)
		require.Len(t, adminAuditRecords(output.String()), 1, "the request rejected by the source limiter has no audit record")
	})

	t.Run("identity limiter is audited", func(t *testing.T) {
		output := captureServeAuditLog(t)
		cfg := adminAuditTestConfig()
		cfg.RateLimitIdentity = "1/1m,burst=1"
		router := productionAdminRouter(t, cfg, false)

		require.Equal(t, http.StatusOK, serveAdminREST(router, "valid-key").Code)
		require.Equal(t, http.StatusTooManyRequests, serveAdminREST(router, "valid-key").Code)

		records := adminAuditRecords(output.String())
		require.Len(t, records, 2, output.String())
		require.Contains(t, records[0], "status=200")
		require.Contains(t, records[1], "status=429")
	})
}
