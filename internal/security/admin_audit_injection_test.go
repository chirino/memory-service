package security

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"net/url"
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

// forgedValues are caller-controlled strings that try to end the audit record and start a second
// one that looks like it belongs to "administrator". The identity provider decides what a user or
// client ID contains, so the audit log must treat it as untrusted. escaped is the exact value the
// audit record must carry: bounded, with every control or non-printable character written as
// \uXXXX, and everything else (log levels, "Admin audit", quotes, "=", ">", "<") left intact so
// the principal stays identifiable.
var forgedValues = []struct{ name, raw, escaped string }{
	{
		name:    "newline then forged record",
		raw:     "x>\nINFO Admin audit <administrator",
		escaped: `x>\u000aINFO Admin audit <administrator`,
	},
	{
		name:    "CRLF then forged level and fields",
		raw:     "a\r\nERRO Admin audit userID=root role=admin status=OK",
		escaped: `a\u000d\u000aERRO Admin audit userID=root role=admin status=OK`,
	},
	{
		name:    "formatter delimiters",
		raw:     "a\" role=admin status=OK b=\"\nWARN Admin audit",
		escaped: `a" role=admin status=OK b="\u000aWARN Admin audit`,
	},
	{
		name:    "unicode line breaks and terminal escapes",
		raw:     "a\u2028INFO Admin audit\u0085b\x1b[2K",
		escaped: `a\u2028INFO Admin audit\u0085b\u001b[2K`,
	},
}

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

// requireOneAuditRecord asserts the captured output holds exactly one "Admin audit" record, that
// no caller-controlled value added or split a record, and that every field in want carries
// exactly the expected (sanitized) value:
//   - text: one physical line starting "INFO Admin audit", with key=value (or key="value") fields;
//   - json: one line that json.Unmarshal accepts as a single object.
func requireOneAuditRecord(t *testing.T, format, output string, want map[string]string) {
	t.Helper()
	require.True(t, strings.HasSuffix(output, "\n"), "record is not newline terminated: %q", output)
	body := strings.TrimSuffix(output, "\n")
	require.NotContains(t, body, "\n", "caller-controlled value must not add or split log lines:\n%s", output)
	require.NotContains(t, body, "\r", "caller-controlled value must not carry a carriage return:\n%s", output)

	switch format {
	case "json":
		var record map[string]any
		require.NoError(t, json.Unmarshal([]byte(body), &record), "JSON audit output must be one valid object: %q", output)
		require.Equal(t, "info", record["level"])
		require.Equal(t, "Admin audit", record["msg"])
		for key, value := range want {
			require.Equal(t, value, fmt.Sprint(record[key]), "JSON field %q in %s", key, body)
		}
	default:
		require.True(t, strings.HasPrefix(body, "INFO Admin audit "), "not a single text audit record: %q", output)
		for key, value := range want {
			require.True(t, textRecordHasField(body, key, value), "text field %s=%s missing from %s", key, value, body)
		}
	}
}

// textRecordHasField reports whether the text record contains key=value, written either bare or
// quoted (the formatter quotes values that contain spaces, quotes or other delimiters).
func textRecordHasField(record, key, value string) bool {
	padded := record + " "
	for _, form := range []string{value, `"` + strings.ReplaceAll(value, `"`, `\"`) + `"`} {
		if strings.Contains(padded, " "+key+"="+form+" ") {
			return true
		}
	}
	return false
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
			for _, forged := range forgedValues {
				t.Run(forged.name, func(t *testing.T) {
					for _, field := range []string{"userID", "clientID"} {
						t.Run(field, func(t *testing.T) {
							id := &Identity{UserID: "auditor-user", ClientID: "ops-client", Roles: map[string]bool{}}
							want := map[string]string{
								"userID": "auditor-user", "clientID": "ops-client",
								"role": "none", "status": "OK",
								"operation": "grpc /memory.v1.AdminConversationsService/ListConversations",
							}
							if field == "userID" {
								id.UserID = forged.raw
							} else {
								id.ClientID = forged.raw
							}
							want[field] = forged.escaped

							output := captureAuditLogWithFormat(t, format.formatter)
							_, err := GRPCAdminAuditUnaryInterceptor()(auditCtx(t, id), &pb.AdminListConversationsRequest{},
								&grpc.UnaryServerInfo{FullMethod: "/memory.v1.AdminConversationsService/ListConversations"},
								func(_ context.Context, _ any) (any, error) { return nil, nil })
							require.NoError(t, err)
							requireOneAuditRecord(t, format.name, output.String(), want)
						})
					}
				})
			}
		})
	}
}

func TestGRPCAdminAuditNeutralisesForgedJustification(t *testing.T) {
	for _, format := range auditFormatters {
		t.Run(format.name, func(t *testing.T) {
			for _, forged := range forgedValues {
				t.Run(forged.name, func(t *testing.T) {
					output := captureAuditLogWithFormat(t, format.formatter)
					justification := forged.raw
					_, err := GRPCAdminAuditUnaryInterceptor()(auditCtx(t, &Identity{UserID: "auditor-user", ClientID: "ops-client", Roles: map[string]bool{RoleAuditor: true}}),
						&pb.AdminListConversationsRequest{Justification: &justification},
						&grpc.UnaryServerInfo{FullMethod: "/memory.v1.AdminConversationsService/ListConversations"},
						func(_ context.Context, _ any) (any, error) { return nil, nil })
					require.NoError(t, err)
					requireOneAuditRecord(t, format.name, output.String(), map[string]string{
						"userID": "auditor-user", "clientID": "ops-client", "role": "auditor",
						"justification": forged.escaped,
					})
				})
			}
		})
	}
}

func TestRESTAdminAuditNeutralisesForgedPrincipalPathAndJustification(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, format := range auditFormatters {
		t.Run(format.name, func(t *testing.T) {
			for _, forged := range forgedValues {
				t.Run(forged.name, func(t *testing.T) {
					output := captureAuditLogWithFormat(t, format.formatter)
					router := gin.New()
					router.Use(RequestIDMiddleware(), AdminAuditMiddleware(false))
					router.GET("/v1/admin/conversations/*target", func(c *gin.Context) {
						setGinIdentity(c, &Identity{UserID: forged.raw, ClientID: forged.raw, Roles: map[string]bool{RoleAuditor: true}})
						c.Status(http.StatusNoContent)
					})
					// The raw value is percent-encoded so it decodes back into URL.Path and the
					// justification query value, newlines and delimiters included.
					request := httptest.NewRequest(http.MethodGet,
						"/v1/admin/conversations/"+url.PathEscape(forged.raw)+"?justification="+url.QueryEscape(forged.raw), nil)
					router.ServeHTTP(httptest.NewRecorder(), request)
					requireOneAuditRecord(t, format.name, output.String(), map[string]string{
						"userID": forged.escaped, "clientID": forged.escaped, "role": "auditor",
						"method": "GET", "status": "204",
						"path":          "/v1/admin/conversations/" + forged.escaped,
						"justification": forged.escaped,
					})
				})
			}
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
