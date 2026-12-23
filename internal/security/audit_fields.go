package security

import (
	"fmt"
	"strings"
	"unicode"
)

// maxAuditPrincipalRunes bounds a user or client ID written to an audit record.
const maxAuditPrincipalRunes = 256

// AuditPrincipalFields returns the log key/value pairs that identify the principal of an
// "Admin audit" record. Every "Admin audit" site must build its principal fields with this
// helper (TestAdminAuditSitesUseSharedPrincipalFields enforces it).
//
// User and client IDs come from the identity provider or an API key, not from this service, so
// they are untrusted log input. The user ID is deliberately NOT logged under the key "caller":
// charmbracelet/log reserves that key, and its text formatter writes the value as "<value>" with
// no quoting or escaping, so a newline in the ID would start a forged record. Ordinary keys are
// quoted by the formatter, and the values are escaped here as well.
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
