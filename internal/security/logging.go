package security

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"runtime/debug"
	"strings"

	"github.com/charmbracelet/log"
	"github.com/chirino/memory-service/internal/operationevent"
	"github.com/chirino/memory-service/internal/tracing"
	"github.com/gin-gonic/gin"
)

const contextKeyOperationPanic = "operationEventRecoveredPanic"
const contextKeyOperationTerminal = "operationEventTerminalOverride"

type operationTerminalOverride struct {
	result operationevent.Result
	reason string
	err    error
}

// OperationEventMiddleware emits one canonical terminal event for each REST operation.
// Paths listed in skipPaths are silently passed through without operational logging.
func OperationEventMiddleware(skipPaths ...string) gin.HandlerFunc {
	skip := make(map[string]bool, len(skipPaths))
	for _, p := range skipPaths {
		skip[p] = true
	}
	return func(c *gin.Context) {
		if skip[c.Request.URL.Path] {
			c.Next()
			return
		}
		event := operationevent.New(ginOperationName(c))
		event.SetRequestID(RequestIDFromGin(c))
		c.Request = c.Request.WithContext(operationevent.WithContext(c.Request.Context(), event))
		c.Next()

		enrichGinOperationEvent(c, event)
		status := c.Writer.Status()
		event.SetHTTPStatus(status)
		if code := RESTErrorCodeFromGin(c); code != "" {
			event.SetErrorCode(code)
		}
		if last := c.Errors.Last(); last != nil && status >= 400 {
			event.EnrichError(last.Err)
		}
		result := operationevent.ResultFromHTTP(status, c.Request.Context().Err())
		if value, ok := c.Get(contextKeyOperationTerminal); ok {
			if terminal, ok := value.(operationTerminalOverride); ok {
				result = terminal.result
				event.EnrichError(terminal.err)
				event.SetReason(terminal.reason)
			}
		}
		if c.GetBool(contextKeyOperationPanic) {
			event.SetErrorCode("internal_error")
			result = operationevent.ResultFailed
		}
		event.EmitTerminal(result)
	}
}

// SetOperationTerminalError records a failure that happens after an HTTP
// streaming response has committed. The operation middleware applies the
// override when the handler returns so the canonical terminal record does not
// incorrectly inherit the already-committed success status.
func SetOperationTerminalError(c *gin.Context, reason string, err error) {
	if c == nil || err == nil {
		return
	}
	result := operationevent.ResultFailed
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		result = operationevent.ResultTimedOut
		reason = "deadline"
	case errors.Is(err, context.Canceled):
		result = operationevent.ResultCanceled
		reason = "client_disconnect"
	}
	c.Set(contextKeyOperationTerminal, operationTerminalOverride{
		result: result,
		reason: reason,
		err:    err,
	})
}

// OperationRecoveryMiddleware logs non-connection panics with their operation
// correlation and marks the canonical event failed even after response headers
// have committed. Expected connection-abort panics remain stack-suppressed.
func OperationRecoveryMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		defer func() {
			recovered := recover()
			if recovered == nil {
				return
			}
			if operationevent.IsConnectionAbortPanic(recovered) {
				err := recovered.(error)
				_ = c.Error(err)
				c.Set(contextKeyOperationTerminal, operationTerminalOverride{
					result: operationevent.ResultCanceled,
					reason: "client_disconnect",
				})
				c.Abort()
				return
			}
			stack := debug.Stack()
			event := OperationEventFromGin(c)
			panicErr := operationevent.RecoveredPanicError(event, ginOperationName(c), recovered, stack)
			event.EnrichError(panicErr)
			c.Set(contextKeyOperationPanic, true)
			c.Abort()
			if writer, ok := c.Writer.(*errorEnvelopeWriter); ok {
				writer.finishRecoveredPanic(c)
			} else {
				c.Writer.WriteHeader(http.StatusInternalServerError)
			}
		}()
		c.Next()
	}
}

func ginOperationName(c *gin.Context) string {
	route := c.FullPath()
	if route == "" {
		route = "<unmatched>"
	} else {
		route = canonicalGinRoute(route)
	}
	return fmt.Sprintf("http %s %s", c.Request.Method, route)
}

func canonicalGinRoute(route string) string {
	parts := strings.Split(route, "/")
	for i, part := range parts {
		if strings.HasPrefix(part, ":") && len(part) > 1 {
			parts[i] = "{" + part[1:] + "}"
		} else if strings.HasPrefix(part, "*") && len(part) > 1 {
			parts[i] = "{" + part[1:] + "}"
		}
	}
	return strings.Join(parts, "/")
}

// OperationEventFromGin returns the canonical event associated with a request.
func OperationEventFromGin(c *gin.Context) *operationevent.Event {
	if c == nil || c.Request == nil {
		return nil
	}
	return operationevent.FromContext(c.Request.Context())
}

func enrichGinOperationEvent(c *gin.Context, event *operationevent.Event) {
	if event == nil {
		return
	}
	event.SetUserID(c.GetString(ContextKeyUserID))
	event.SetClientID(c.GetString(ContextKeyClientID))
	event.SetTraceContext(tracing.TraceContextFromContext(c.Request.Context()))
}

// AdminAuditMiddleware logs admin API calls with caller identity and target resource.
// When requireJustification is true, admin requests must include a justification
// via query param (?justification=...) or X-Justification header.
func AdminAuditMiddleware(requireJustification bool) gin.HandlerFunc {
	return func(c *gin.Context) {
		isAdminPath := strings.HasPrefix(c.Request.URL.Path, "/v1/admin") || strings.HasPrefix(c.Request.URL.Path, "/admin/v1")
		if !isAdminPath {
			c.Next()
			return
		}

		justification := c.Query("justification")
		if justification == "" {
			justification = c.GetHeader("X-Justification")
		}
		if requireJustification && justification == "" {
			// The request is rejected before authentication runs, so no principal is known yet.
			// Still record the attempt (path, request ID, source IP, status) so it is traceable.
			c.AbortWithStatusJSON(400, gin.H{"error": "justification is required"})
			logRESTAdminAudit(c, justification, c.Writer.Status())
			return
		}

		// OperationRecoveryMiddleware runs before this middleware, so a handler panic would skip
		// the record below. Record the attempt before re-panicking so recovery still handles it.
		handlerReturned := false
		defer func() {
			if handlerReturned {
				return // a failure writing the record below is not a handler panic
			}
			if recovered := recover(); recovered != nil {
				code := http.StatusInternalServerError
				if operationevent.IsConnectionAbortPanic(recovered) {
					code = c.Writer.Status() // recovery treats this as a client disconnect, not a failure
				}
				recordAdminAuditBestEffort(func() { logRESTAdminAudit(c, justification, code) })
				panic(recovered)
			}
		}()
		c.Next()
		handlerReturned = true
		logRESTAdminAudit(c, justification, c.Writer.Status())
	}
}

// maxAuditJustificationRunes bounds the justification written to an audit record so a very large
// caller-supplied value cannot inflate log volume. Only the logged copy is truncated.
const maxAuditJustificationRunes = 1024

// BoundAuditJustification trims, truncates, and escapes a caller-supplied justification for
// logging, so it cannot inflate log volume or end the record and start another one.
func BoundAuditJustification(justification string) string {
	return sanitizeAuditText(strings.TrimSpace(justification), maxAuditJustificationRunes)
}

func logRESTAdminAudit(c *gin.Context, justification string, statusCode int) {
	role := EffectiveAdminRole(c)
	if role == "" {
		role = "none"
	}
	args := AuditPrincipalFields(c.GetString(ContextKeyUserID), c.GetString(ContextKeyClientID))
	args = append(args,
		"role", role,
		"method", c.Request.Method,
		"path", SanitizeAuditValue(c.Request.URL.Path),
		"status", statusCode,
		"requestId", RequestIDFromGin(c),
		"clientIP", c.ClientIP(),
		"justification", BoundAuditJustification(justification),
	)
	log.Info("Admin audit", args...)
}
