package security

import (
	"bytes"
	"context"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/charmbracelet/log"
	pb "github.com/chirino/memory-service/internal/generated/pb/memory/v1"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
)

// forgedPrincipal tries to end the audit record and start a second one that looks like it
// belongs to "administrator". The identity provider decides what a user or client ID contains,
// so the audit log must treat it as untrusted.
const forgedPrincipal = "x>\nINFO Admin audit <administrator"

// captureAuditLogWithFormat captures log output using the given formatter and restores the
// default (text) formatter afterwards.
func captureAuditLogWithFormat(t *testing.T, formatter log.Formatter) *bytes.Buffer {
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

// requireOneAuditRecord asserts the output is exactly one physical log line that starts as an
// "Admin audit" record, so no caller-controlled value could add or split a record.
func requireOneAuditRecord(t *testing.T, output string) {
	t.Helper()
	lines := strings.Split(strings.TrimRight(output, "\n"), "\n")
	require.Len(t, lines, 1, "caller-controlled value must not add or split log lines:\n%s", output)
	require.True(t, strings.Contains(lines[0], "Admin audit"), output)
}

var auditFormatters = []struct {
	name      string
	formatter log.Formatter
}{
	{"text", log.TextFormatter},
	{"json", log.JSONFormatter},
}

func TestGRPCAdminAuditNeutralisesForgedPrincipal(t *testing.T) {
	for _, format := range auditFormatters {
		t.Run(format.name, func(t *testing.T) {
			for name, id := range map[string]*Identity{
				"user ID":   {UserID: forgedPrincipal, ClientID: "ops-client", Roles: map[string]bool{}},
				"client ID": {UserID: "auditor-user", ClientID: forgedPrincipal, Roles: map[string]bool{}},
			} {
				t.Run(name, func(t *testing.T) {
					output := captureAuditLogWithFormat(t, format.formatter)
					_, err := GRPCAdminAuditUnaryInterceptor()(auditCtx(t, id), &pb.AdminListConversationsRequest{},
						&grpc.UnaryServerInfo{FullMethod: "/memory.v1.AdminConversationsService/ListConversations"},
						func(_ context.Context, _ any) (any, error) { return nil, nil })
					require.NoError(t, err)
					requireOneAuditRecord(t, output.String())
				})
			}
		})
	}
}

func TestGRPCAdminAuditNeutralisesForgedJustification(t *testing.T) {
	output := captureAuditLogWithFormat(t, log.TextFormatter)
	justification := "ticket\nINFO Admin audit <administrator"
	_, err := GRPCAdminAuditUnaryInterceptor()(auditCtx(t, &Identity{UserID: "auditor-user", ClientID: "ops-client", Roles: map[string]bool{RoleAuditor: true}}),
		&pb.AdminListConversationsRequest{Justification: &justification},
		&grpc.UnaryServerInfo{FullMethod: "/memory.v1.AdminConversationsService/ListConversations"},
		func(_ context.Context, _ any) (any, error) { return nil, nil })
	require.NoError(t, err)
	requireOneAuditRecord(t, output.String())
}

func TestRESTAdminAuditNeutralisesForgedPrincipalPathAndJustification(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, format := range auditFormatters {
		t.Run(format.name, func(t *testing.T) {
			output := captureAuditLogWithFormat(t, format.formatter)
			router := gin.New()
			router.Use(RequestIDMiddleware(), AdminAuditMiddleware(false))
			router.GET("/v1/admin/conversations/:conversationId", func(c *gin.Context) {
				setGinIdentity(c, &Identity{UserID: forgedPrincipal, ClientID: forgedPrincipal, Roles: map[string]bool{RoleAuditor: true}})
				c.Status(http.StatusNoContent)
			})
			// %0A decodes to a newline in URL.Path and in the justification query value.
			request := httptest.NewRequest(http.MethodGet,
				"/v1/admin/conversations/a%0AINFO%20Admin%20audit%20%3Cadministrator?justification=t%0AINFO%20Admin%20audit%20%3Cadministrator", nil)
			router.ServeHTTP(httptest.NewRecorder(), request)
			requireOneAuditRecord(t, output.String())
		})
	}
}

// TestAdminAuditSitesUseSharedPrincipalFields pins the invariant behind the tests above for
// "Admin audit" sites that are hard to drive from a unit test (event streams): every site must
// build its principal fields with AuditPrincipalFields, and none may log a value under the
// reserved "caller" key, which charmbracelet/log writes as "<value>" without any escaping.
func TestAdminAuditSitesUseSharedPrincipalFields(t *testing.T) {
	sites := 0
	err := filepath.WalkDir("..", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		source, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		text := string(source)
		if strings.Contains(text, `"caller",`) {
			t.Errorf("%s: do not log under the reserved caller key", path)
		}
		for offset := 0; ; {
			i := strings.Index(text[offset:], `log.Info("Admin audit"`)
			if i < 0 {
				break
			}
			i += offset
			offset = i + 1
			sites++
			window := text[max(0, i-800):min(len(text), i+500)]
			if !strings.Contains(window, "AuditPrincipalFields(") {
				t.Errorf("%s: Admin audit record must build its principal fields with security.AuditPrincipalFields", path)
			}
		}
		return nil
	})
	require.NoError(t, err)
	require.GreaterOrEqual(t, sites, 6, "expected the REST, gRPC, memory-kind and event-stream audit sites")
}

func TestSanitizeAuditValue(t *testing.T) {
	// Ordinary identifiers, including ones with unusual but printable characters, are unchanged.
	for _, same := range []string{"alice", "", `DOMAIN\user`, "user@example.com", "ü-用户", "two words"} {
		require.Equal(t, same, SanitizeAuditValue(same))
	}
	require.Equal(t, `x>\u000aINFO`, SanitizeAuditValue("x>\nINFO"))
	require.Equal(t, `a\u000d\u0009b\u0000c`, SanitizeAuditValue("a\r\tb\x00c"))
	require.Equal(t, `a\u2028b`, SanitizeAuditValue("a\u2028b"), "unicode line separators are escaped too")
	require.Equal(t, `a\u001b[31mb`, SanitizeAuditValue("a\x1b[31mb"), "terminal escape sequences are neutralised")
	require.Equal(t, "a\uFFFDb", SanitizeAuditValue("a\xffb"), "invalid UTF-8 is replaced")
	require.Equal(t, strings.Repeat("é", maxAuditPrincipalRunes)+"…[truncated]", SanitizeAuditValue(strings.Repeat("é", maxAuditPrincipalRunes+10)))
}

func TestAuditPrincipalFieldsUseOrdinaryKeys(t *testing.T) {
	require.Equal(t, []any{"userID", "alice", "clientID", "ops"}, AuditPrincipalFields("alice", "ops"))
	require.NotContains(t, AuditPrincipalFields("alice", "ops"), "caller")
}
