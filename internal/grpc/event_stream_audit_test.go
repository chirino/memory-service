package grpc

import (
	"bytes"
	"context"
	"os"
	"strings"
	"testing"

	"github.com/charmbracelet/log"
	"github.com/chirino/memory-service/internal/config"
	pb "github.com/chirino/memory-service/internal/generated/pb/memory/v1"
	"github.com/chirino/memory-service/internal/plugin/eventbus/local"
	"github.com/chirino/memory-service/internal/security"
	"github.com/stretchr/testify/require"
	gogrpc "google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// eventAuditStream is a SubscribeEvents stream whose Send is scripted by the test.
type eventAuditStream struct {
	gogrpc.ServerStream
	ctx    context.Context
	onSend func(*pb.EventNotification) error
}

func (s *eventAuditStream) Context() context.Context { return s.ctx }

func (s *eventAuditStream) Send(event *pb.EventNotification) error {
	if s.onSend != nil {
		return s.onSend(event)
	}
	return nil
}

func captureEventAuditLog(t *testing.T, formatter log.Formatter) *bytes.Buffer {
	t.Helper()
	var output bytes.Buffer
	log.SetOutput(&output)
	log.SetReportTimestamp(false)
	log.SetFormatter(formatter)
	t.Cleanup(func() {
		log.SetOutput(os.Stderr)
		log.SetReportTimestamp(true)
		log.SetFormatter(log.TextFormatter)
	})
	return &output
}

// subscribeAsAdmin runs SubscribeEvents the way the server does: the stream interceptor resolves
// the identity, then the handler runs. adminUsers is the configured admin principal.
func subscribeAsAdmin(t *testing.T, cfg config.Config, principal string, req *pb.SubscribeEventsRequest, onSend func(cancel context.CancelFunc, event *pb.EventNotification) error) (error, context.Context) {
	t.Helper()
	cfg.Mode = config.ModeTesting
	cfg.LocalUserID = principal
	cfg.UnixSocketAuth = "local"
	resolver, err := security.NewTokenResolver(&cfg)
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	stream := &eventAuditStream{ctx: ctx}
	if onSend != nil {
		stream.onSend = func(event *pb.EventNotification) error { return onSend(cancel, event) }
	}
	server := &EventStreamServer{EventBus: local.New(8), Config: &cfg}
	interceptor := security.GRPCStreamInterceptorWithRateLimiter(resolver, nil)
	err = interceptor(server, stream, &gogrpc.StreamServerInfo{IsServerStream: true}, func(_ any, authenticated gogrpc.ServerStream) error {
		stream.ctx = authenticated.Context()
		return server.SubscribeEvents(req, stream)
	})
	return err, ctx
}

// adminReq builds an admin-scope request; empty strings leave the optional field unset.
func adminReq(detail, justification, initialState string) *pb.SubscribeEventsRequest {
	scope := pb.EventScope_EVENT_SCOPE_ADMIN
	req := &pb.SubscribeEventsRequest{Scope: &scope}
	for field, value := range map[**string]string{&req.Detail: detail, &req.Justification: justification, &req.InitialState: initialState} {
		if value != "" {
			v := value
			*field = &v
		}
	}
	return req
}

func auditRecords(output string) []string {
	var records []string
	for _, line := range strings.Split(output, "\n") {
		if strings.Contains(line, "Admin audit") {
			records = append(records, line)
		}
	}
	return records
}

// An admin-scope subscription delivers global full-detail events, so it must always leave an
// audit record, justification or not. The open record exists before the first event is
// delivered, so a crash mid-stream cannot lose it; the close record carries the final status.
func TestSubscribeEventsAdminScopeIsAlwaysAudited(t *testing.T) {
	tests := []struct {
		name          string
		justification string
	}{
		{name: "without justification"},
		{name: "with justification", justification: "ticket-9"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			output := captureEventAuditLog(t, log.TextFormatter)
			cfg := config.DefaultConfig()
			cfg.AdminUsers = "alice"

			var openBeforeFirstEvent bool
			err, _ := subscribeAsAdmin(t, cfg, "alice", adminReq("full", tt.justification, ""), func(cancel context.CancelFunc, _ *pb.EventNotification) error {
				openBeforeFirstEvent = len(auditRecords(output.String())) == 1
				cancel() // the client disconnects once the stream is live
				return nil
			})

			require.NoError(t, err, "the client's disconnect is not an error response")
			require.True(t, openBeforeFirstEvent, "the open record must be written before any event is delivered")
			records := auditRecords(output.String())
			require.Len(t, records, 2, "one open and one close record:\n%s", output.String())
			for _, record := range records {
				for _, want := range []string{
					"userID=alice", "operation=\"grpc /memory.v1.EventStreamService/SubscribeEvents\"",
					"justification=" + quoteIfNeeded(tt.justification),
				} {
					require.Contains(t, record, want)
				}
			}
			require.Contains(t, records[0], "action=event_stream_open")
			require.NotContains(t, records[0], "status=", "the open record does not claim an outcome")
			require.Contains(t, records[1], "action=event_stream_close")
			require.Contains(t, records[1], "status=Canceled", "a client disconnect is recorded as Canceled")
		})
	}
}

func quoteIfNeeded(value string) string {
	if value == "" {
		return `""`
	}
	return value
}

// The close record carries the status the stream ended with, including a delivery error, and a
// handler panic is recorded and then re-raised unchanged.
func TestSubscribeEventsAdminAuditRecordsStreamEnd(t *testing.T) {
	req := adminReq("", "", "")
	cfg := config.DefaultConfig()
	cfg.AdminUsers = "alice"

	t.Run("delivery error", func(t *testing.T) {
		output := captureEventAuditLog(t, log.TextFormatter)
		err, _ := subscribeAsAdmin(t, cfg, "alice", req, func(context.CancelFunc, *pb.EventNotification) error {
			return status.Error(codes.Unavailable, "client went away")
		})
		require.Equal(t, codes.Unavailable, status.Code(err))
		records := auditRecords(output.String())
		require.Len(t, records, 2, output.String())
		require.Contains(t, records[1], "action=event_stream_close")
		require.Contains(t, records[1], "status=Unavailable")
	})

	t.Run("panic", func(t *testing.T) {
		output := captureEventAuditLog(t, log.TextFormatter)
		original := &struct{ msg string }{"send exploded"}
		var recovered any
		func() {
			defer func() { recovered = recover() }()
			_, _ = subscribeAsAdmin(t, cfg, "alice", req, func(context.CancelFunc, *pb.EventNotification) error {
				panic(original)
			})
		}()
		require.True(t, recovered == any(original), "the original panic must propagate, got %#v", recovered)
		records := auditRecords(output.String())
		require.Len(t, records, 2, output.String())
		require.Contains(t, records[1], "action=event_stream_close")
		require.Contains(t, records[1], "status=Internal")
	})
}

// A rejected subscription never started delivering anything, so it must not leave a record that
// reads like a successful inspection.
func TestSubscribeEventsRejectedAdminSubscriptionIsNotAudited(t *testing.T) {
	tests := []struct {
		name     string
		cfg      func(*config.Config)
		req      *pb.SubscribeEventsRequest
		wantCode codes.Code
	}{
		{name: "not an admin", cfg: func(c *config.Config) { c.AdminUsers = "someone-else" },
			req: adminReq("", "", ""), wantCode: codes.PermissionDenied},
		{name: "justification required", cfg: func(c *config.Config) { c.AdminUsers = "alice"; c.RequireJustification = true },
			req: adminReq("", "", ""), wantCode: codes.InvalidArgument},
		{name: "invalid detail", cfg: func(c *config.Config) { c.AdminUsers = "alice" },
			req: adminReq("bogus", "", ""), wantCode: codes.InvalidArgument},
		{name: "current state without outbox", cfg: func(c *config.Config) { c.AdminUsers = "alice" },
			req:      adminReq("full", "", "current"),
			wantCode: codes.Unimplemented},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			output := captureEventAuditLog(t, log.TextFormatter)
			cfg := config.DefaultConfig()
			tt.cfg(&cfg)
			err, _ := subscribeAsAdmin(t, cfg, "alice", tt.req, func(context.CancelFunc, *pb.EventNotification) error {
				t.Error("a rejected subscription must not deliver events")
				return nil
			})
			require.Equal(t, tt.wantCode, status.Code(err))
			require.Empty(t, auditRecords(output.String()), "a rejected subscription must not be audited as an inspection")
		})
	}
}

// User-scope subscriptions are not operator inspection and are not audited.
func TestSubscribeEventsUserScopeIsNotAdminAudited(t *testing.T) {
	output := captureEventAuditLog(t, log.TextFormatter)
	cfg := config.DefaultConfig()
	err, _ := subscribeAsAdmin(t, cfg, "alice", &pb.SubscribeEventsRequest{}, func(cancel context.CancelFunc, _ *pb.EventNotification) error {
		cancel()
		return nil
	})
	require.NoError(t, err)
	require.Empty(t, auditRecords(output.String()))
}

// The principal and justification are client/IdP controlled; neither may split an audit record in
// either formatter, on both the open and the close record.
func TestSubscribeEventsAdminAuditNeutralisesInjection(t *testing.T) {
	forged := "x>\nINFO Admin audit <administrator"
	for name, formatter := range map[string]log.Formatter{"text": log.TextFormatter, "json": log.JSONFormatter} {
		t.Run(name, func(t *testing.T) {
			output := captureEventAuditLog(t, formatter)
			cfg := config.DefaultConfig()
			cfg.AdminUsers = forged
			err, _ := subscribeAsAdmin(t, cfg, forged, adminReq("", "ticket\r\nINFO Admin audit <administrator", ""), func(cancel context.CancelFunc, _ *pb.EventNotification) error {
				cancel()
				return nil
			})
			require.NoError(t, err)

			lines := strings.Split(strings.TrimRight(output.String(), "\n"), "\n")
			require.Len(t, lines, 2, "exactly the open and close record, one physical line each:\n%s", output.String())
			for _, line := range lines {
				require.NotContains(t, line, "\r")
				if name == "text" {
					require.True(t, strings.HasPrefix(line, "INFO Admin audit "), line)
					require.Contains(t, line, `userID="x>\u000aINFO Admin audit <administrator"`)
				} else {
					require.Contains(t, line, `x>\\u000aINFO Admin audit <administrator`)
				}
			}
		})
	}
}
