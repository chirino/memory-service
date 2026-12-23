package bdd

import (
	"fmt"
	"io"
	"os"
	"strings"
	"sync"

	"github.com/charmbracelet/log"
	"github.com/chirino/memory-service/internal/testutil/cucumber"
	"github.com/cucumber/godog"
)

// adminAuditCapture keeps recent "Admin audit" log lines emitted by the
// in-process server so scenarios can assert on them. Only audit lines are
// retained, which keeps the buffer small and avoids holding unrelated payloads.
type adminAuditCapture struct {
	mu    sync.Mutex
	lines []string
}

const adminAuditCaptureLimit = 4096

var (
	adminAudit        = &adminAuditCapture{}
	installAdminAudit sync.Once
)

func (c *adminAuditCapture) Write(p []byte) (int, error) {
	for _, line := range strings.Split(string(p), "\n") {
		if !strings.Contains(line, "Admin audit") {
			continue
		}
		c.mu.Lock()
		c.lines = append(c.lines, line)
		if len(c.lines) > adminAuditCaptureLimit {
			c.lines = c.lines[len(c.lines)-adminAuditCaptureLimit:]
		}
		c.mu.Unlock()
	}
	return len(p), nil
}

func (c *adminAuditCapture) snapshot() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.lines...)
}

func (c *adminAuditCapture) forRequest(requestID string) []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	var matched []string
	for _, line := range c.lines {
		if strings.Contains(line, "requestId="+requestID) || strings.Contains(line, "requestID="+requestID) {
			matched = append(matched, line)
		}
	}
	return matched
}

func init() {
	cucumber.StepModules = append(cucumber.StepModules, func(ctx *godog.ScenarioContext, s *cucumber.TestScenario) {
		installAdminAudit.Do(func() {
			log.SetOutput(io.MultiWriter(os.Stderr, adminAudit))
		})
		a := &adminAuditSteps{s: s}
		ctx.Step(`^the admin audit log for the last response should contain "((?:\\.|[^"])*)"$`, a.shouldContain)
		ctx.Step(`^an admin audit record should contain all of:$`, a.recordShouldContainAll)
		ctx.Step(`^no admin audit record should contain all of:$`, a.noRecordShouldContainAll)
		ctx.Step(`^the admin audit log for the last response should record caller "([^"]*)"$`, a.shouldRecordCaller)
		ctx.Step(`^the admin audit log for the last response should not contain "((?:\\.|[^"])*)"$`, a.shouldNotContain)
	})
}

type adminAuditSteps struct {
	s *cucumber.TestScenario
}

// auditLinesForLastResponse returns the audit records correlated to the last
// REST response through its X-Request-ID header.
func (a *adminAuditSteps) auditLinesForLastResponse() (string, []string, error) {
	session := a.s.Session()
	if session.Resp == nil {
		return "", nil, fmt.Errorf("no response available to correlate an admin audit record")
	}
	requestID := session.Resp.Header.Get("X-Request-ID")
	if requestID == "" {
		return "", nil, fmt.Errorf("last response has no X-Request-ID header")
	}
	lines := adminAudit.forRequest(requestID)
	if len(lines) == 0 {
		return requestID, nil, fmt.Errorf("no admin audit record found for request ID %q", requestID)
	}
	return requestID, lines, nil
}

func (a *adminAuditSteps) shouldContain(expected string) error {
	expanded, err := a.s.Expand(expected)
	if err != nil {
		return err
	}
	requestID, lines, err := a.auditLinesForLastResponse()
	if err != nil {
		return err
	}
	for _, line := range lines {
		if strings.Contains(line, expanded) {
			return nil
		}
	}
	return fmt.Errorf("admin audit record for request %q does not contain %q; records: %v", requestID, expanded, lines)
}

func (a *adminAuditSteps) shouldNotContain(unexpected string) error {
	expanded, err := a.s.Expand(unexpected)
	if err != nil {
		return err
	}
	requestID, lines, err := a.auditLinesForLastResponse()
	if err != nil {
		return err
	}
	for _, line := range lines {
		if strings.Contains(line, expanded) {
			return fmt.Errorf("admin audit record for request %q unexpectedly contains %q: %s", requestID, expanded, line)
		}
	}
	return nil
}

// shouldRecordCaller asserts the audit record names the scenario-isolated user. The principal is
// logged as an ordinary userID field (not the reserved "caller" key, which the text handler
// writes unescaped as "<value>"). The match is delimited by the following space so "bob" cannot
// match a longer user ID.
func (a *adminAuditSteps) shouldRecordCaller(user string) error {
	isolated := a.s.IsolatedUser(user)
	requestID, lines, err := a.auditLinesForLastResponse()
	if err != nil {
		return err
	}
	for _, line := range lines {
		if strings.Contains(line, "userID="+isolated+" ") {
			return nil
		}
	}
	return fmt.Errorf("admin audit record for request %q does not record user %q; records: %v", requestID, isolated, lines)
}

// anchorIsolatedCaller turns a "userID=<user>" fragment into the scenario-isolated, fully
// delimited token ("userID=<user>-<scenarioUID> "), so "userID=bob" cannot match another
// scenario's "bob-..." or a different user such as "bobby-...".
func (a *adminAuditSteps) anchorIsolatedCaller(fragment string) string {
	const prefix = "userID="
	if user := strings.TrimPrefix(fragment, prefix); user != fragment && user != "" && !strings.ContainsAny(user, " \t\"=") {
		return prefix + a.s.IsolatedUser(user) + " "
	}
	return fragment
}

// matchingAuditRecords returns captured audit lines that contain every fragment of the
// DocString (one fragment per line, variables expanded). Used for gRPC, where the
// response trailer carrying the request ID is not exposed to the scenario; scenario-unique
// target IDs make the match specific.
func (a *adminAuditSteps) matchingAuditRecords(doc *godog.DocString) ([]string, []string, error) {
	var fragments []string
	for _, raw := range strings.Split(doc.Content, "\n") {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		expanded, err := a.s.Expand(raw)
		if err != nil {
			return nil, nil, err
		}
		expanded = a.anchorIsolatedCaller(expanded)
		fragments = append(fragments, expanded)
	}
	if len(fragments) == 0 {
		return nil, nil, fmt.Errorf("no audit record fragments provided")
	}
	var matched []string
	for _, line := range adminAudit.snapshot() {
		all := true
		for _, fragment := range fragments {
			if !strings.Contains(line, fragment) {
				all = false
				break
			}
		}
		if all {
			matched = append(matched, line)
		}
	}
	return fragments, matched, nil
}

func (a *adminAuditSteps) recordShouldContainAll(doc *godog.DocString) error {
	fragments, matched, err := a.matchingAuditRecords(doc)
	if err != nil {
		return err
	}
	if len(matched) == 0 {
		return fmt.Errorf("no admin audit record contains all of %q", fragments)
	}
	return nil
}

func (a *adminAuditSteps) noRecordShouldContainAll(doc *godog.DocString) error {
	fragments, matched, err := a.matchingAuditRecords(doc)
	if err != nil {
		return err
	}
	if len(matched) > 0 {
		return fmt.Errorf("unexpected admin audit record containing all of %q: %v", fragments, matched)
	}
	return nil
}
