package security

import (
	"context"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/charmbracelet/log"
	"github.com/chirino/memory-service/internal/operationevent"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
)

// auditedAdminGRPCServices are the admin inspection services covered by
// GRPCAdminAuditUnaryInterceptor, mirroring the REST AdminAuditMiddleware.
//
//   - AdminMemoryKindService is excluded: it already writes its own "Admin audit"
//     record in requireAdmin, and a second record would duplicate it.
//   - AdminCheckpointService is excluded: it is processor machinery called on every
//     batch, not operator inspection, and would only add log volume.
//   - EventStreamService audits admin subscriptions itself (streaming RPC).
var auditedAdminGRPCServices = []string{
	"/memory.v1.AdminConversationsService/",
	"/memory.v1.AdminEntriesService/",
	"/memory.v1.AdminMemoriesService/",
}

func isAuditedAdminGRPCMethod(fullMethod string) bool {
	for _, prefix := range auditedAdminGRPCServices {
		if strings.HasPrefix(fullMethod, prefix) {
			return true
		}
	}
	return false
}

// GRPCAdminAuditUnaryInterceptor writes one metadata-only "Admin audit" record for
// each admin inspection RPC, after the handler returns, so denied attempts are
// recorded too (role "none"), as are handler panics (status Internal). It must run after
// authentication so the identity is available. It never reads request or response payloads beyond resource IDs and
// the optional justification.
//
// This is an operational log, not an immutable or tamper-evident audit trail.
func GRPCAdminAuditUnaryInterceptor() grpc.UnaryServerInterceptor {
	return func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		if !isAuditedAdminGRPCMethod(info.FullMethod) {
			return handler(ctx, req)
		}
		// The outer operation interceptor recovers handler panics, so this interceptor never sees
		// them as a returned error. Record the attempt before re-panicking so the outer recovery
		// still produces the operation event and the Internal response.
		handlerReturned := false
		defer func() {
			if handlerReturned {
				return // a failure writing the record below is not a handler panic
			}
			if recovered := recover(); recovered != nil {
				code := codes.Internal
				if operationevent.IsConnectionAbortPanic(recovered) {
					code = codes.Canceled // same mapping as GRPCOperationUnaryInterceptor
				}
				recordAdminAuditBestEffort(func() {
					logGRPCAdminAudit(ctx, info.FullMethod, req, status.Error(code, "panic"))
				})
				panic(recovered)
			}
		}()
		resp, err := handler(ctx, req)
		handlerReturned = true
		logGRPCAdminAudit(ctx, info.FullMethod, req, err)
		return resp, err
	}
}

// BeginGRPCAdminStreamAudit audits an admin inspection stream, which the unary interceptor cannot
// cover. Call it once the stream is accepted and just before it starts delivering events: it
// writes the "event_stream_open" record immediately, so a crash while streaming cannot lose it,
// and returns the function that writes the "event_stream_close" record with the final status. Do
// not call it for a rejected subscription, which inspected nothing.
//
// Use the returned function as `defer end(&err)` with err the handler's named error result. It
// records Internal for a handler panic (Canceled for a client abort) and re-raises the original
// panic. A stream that returns nil after its context ended is recorded as Canceled or
// DeadlineExceeded. Unlike unary calls, a failure to write the close record is reported and
// swallowed, because events were already delivered. There is no periodic record while the stream
// is open.
//
// Like every "Admin audit" record this is an operational log, not an immutable or
// tamper-evident trail.
func BeginGRPCAdminStreamAudit(ctx context.Context, fullMethod, justification string) func(err *error) {
	userID, clientID := "", ""
	if id := IdentityFromContext(ctx); id != nil {
		userID, clientID = id.UserID, id.ClientID
	}
	fields := func(action string, extra ...any) []any {
		args := AuditPrincipalFields(userID, clientID)
		args = append(args,
			"action", action,
			"operation", "grpc "+fullMethod,
			"requestID", RequestIDFromContext(ctx),
		)
		args = append(args, extra...)
		return append(args, "justification", BoundAuditJustification(justification))
	}
	log.Info("Admin audit", fields("event_stream_open")...)
	return func(errp *error) {
		var err error
		if errp != nil {
			err = *errp
		}
		recovered := recover()
		code := status.Code(err)
		switch {
		case recovered != nil && operationevent.IsConnectionAbortPanic(recovered):
			code = codes.Canceled
		case recovered != nil:
			code = codes.Internal
		case err == nil && ctx.Err() != nil:
			code = status.FromContextError(ctx.Err()).Code()
		}
		recordAdminAuditBestEffort(func() {
			log.Info("Admin audit", fields("event_stream_close", "status", code.String())...)
		})
		if recovered != nil {
			panic(recovered)
		}
	}
}

func logGRPCAdminAudit(ctx context.Context, fullMethod string, req any, err error) {
	role := "none"
	userID, clientID := "", ""
	if id := IdentityFromContext(ctx); id != nil {
		userID, clientID = id.UserID, id.ClientID
		switch {
		case id.Roles[RoleAdmin]:
			role = RoleAdmin
		case id.Roles[RoleAuditor]:
			role = RoleAuditor
		}
	}

	args := AuditPrincipalFields(userID, clientID)
	args = append(args,
		"role", role,
		"operation", "grpc "+fullMethod,
		"status", status.Code(err).String(),
		"requestID", RequestIDFromContext(ctx),
	)
	resources := operationResourcesFromMessage(fullMethod, req)
	for _, target := range []struct{ key, value string }{
		{"conversationID", resources.conversationID},
		{"entryID", resources.entryID},
		{"memoryID", resources.memoryID},
	} {
		// Conversation IDs may be client-supplied strings, so UUID format is not required.
		if isLoggableResourceID(target.value) {
			args = append(args, target.key, target.value)
		}
	}
	args = append(args, "justification", grpcJustification(req))
	log.Info("Admin audit", args...)
}

// maxAuditResourceIDLength bounds the length of a logged target ID.
const maxAuditResourceIDLength = 128

// isLoggableResourceID reports whether a caller-supplied target ID is safe to write to the log:
// non-empty, bounded, and free of control characters such as newlines. Values containing spaces
// or quotes are quoted by the logger, so they cannot forge additional fields or records.
func isLoggableResourceID(id string) bool {
	if id == "" || len(id) > maxAuditResourceIDLength || !utf8.ValidString(id) {
		return false
	}
	for _, r := range id {
		if !unicode.IsPrint(r) {
			return false
		}
	}
	return true
}

func grpcJustification(req any) string {
	message, ok := req.(proto.Message)
	if !ok || message == nil {
		return ""
	}
	reflection := message.ProtoReflect()
	field := reflection.Descriptor().Fields().ByName("justification")
	if field == nil || field.Kind() != protoreflect.StringKind || field.IsList() || !reflection.Has(field) {
		return ""
	}
	return BoundAuditJustification(reflection.Get(field).String())
}
