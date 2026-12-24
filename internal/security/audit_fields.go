package security

import (
	"fmt"
	"strings"
	"unicode"

	"github.com/charmbracelet/log"
)

// maxAuditPrincipalRunes bounds a user or client ID written to an audit record.
const maxAuditPrincipalRunes = 256

// AuditPrincipalFields returns the log key/value pairs that identify the principal of an
// "Admin audit" record. Every "Admin audit" site must build its principal fields with this
// helper (TestAdminAuditSitesUseSharedPrincipalFields enforces it).
//
// User and client IDs come from the identity provider or an API key, not from this service, so
// they are untrusted log input. The values are sanitized here because the formatter does not
// make a newline-containing value safe: for ordinary keys the text formatter still renders it
// across several physical lines, so a principal containing a newline followed by log-looking
// text puts that text on a line of its own, where line-oriented tooling can read it as another
// "Admin audit" entry. The sanitizer escapes every control character so a principal cannot
// forge another entry; it must stay applied at every "Admin audit" logging site. The user ID is
// also not logged under the key "caller": charmbracelet/log reserves that key and its text
// formatter writes the value as "<value>" with no quoting at all. Renaming the key alone does
// not prevent injection; the sanitizer does.
func AuditPrincipalFields(userID, clientID string) []any {
	return []any{
		"userID", sanitizeAuditText(userID, maxAuditPrincipalRunes),
		"clientID", sanitizeAuditText(clientID, maxAuditPrincipalRunes),
	}
}

// SanitizeAuditValue makes a caller-controlled string safe to log in an audit record: it is
// bounded and every control or otherwise non-printable character is escaped as \uXXXX, so it
// cannot end the record or start another one.
func SanitizeAuditValue(value string) string {
	return sanitizeAuditText(value, maxAuditPrincipalRunes)
}

func sanitizeAuditText(value string, maxRunes int) string {
	value = strings.ToValidUTF8(value, "\uFFFD")
	truncated := false
	if runes := []rune(value); len(runes) > maxRunes {
		value = string(runes[:maxRunes])
		truncated = true
	}
	var b strings.Builder
	for _, r := range value {
		switch {
		case r == ' ' || unicode.IsPrint(r):
			b.WriteRune(r)
		case r > 0xFFFF:
			fmt.Fprintf(&b, `\U%08x`, r)
		default:
			fmt.Fprintf(&b, `\u%04x`, r)
		}
	}
	if truncated {
		b.WriteString("…[truncated]")
	}
	return b.String()
}

// recordAdminAuditBestEffort runs record, an "Admin audit" write that must not change how the
// surrounding call ends: on a handler-panic path the caller re-panics with the handler's original
// value right after, so the outer recovery still logs and converts it; on a stream's close path
// the stream has already delivered its events. A lost record is reported without any request
// data.
func recordAdminAuditBestEffort(record func()) {
	defer func() {
		if recover() == nil {
			return
		}
		defer func() { _ = recover() }() // reporting is best effort too
		log.Error("audit record could not be written")
	}()
	record()
}
