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
		defer func() {
			if recovered := recover(); recovered != nil {
				code := codes.Internal
				if operationevent.IsConnectionAbortPanic(recovered) {
					code = codes.Canceled // same mapping as GRPCOperationUnaryInterceptor
				}
				logGRPCAdminAudit(ctx, info.FullMethod, req, status.Error(code, "panic"))
				panic(recovered)
			}
		}()
		resp, err := handler(ctx, req)
		logGRPCAdminAudit(ctx, info.FullMethod, req, err)
		return resp, err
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
