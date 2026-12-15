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

// shouldRecordCaller asserts the audit record names the scenario-isolated user.
// The text log handler renders the "caller" key as "<value>"; logfmt renders caller=value.
func (a *adminAuditSteps) shouldRecordCaller(user string) error {
	isolated := a.s.IsolatedUser(user)
	requestID, lines, err := a.auditLinesForLastResponse()
	if err != nil {
		return err
	}
	for _, line := range lines {
		if strings.Contains(line, "<"+isolated+">") || strings.Contains(line, "caller="+isolated) {
			return nil
		}
	}
	return fmt.Errorf("admin audit record for request %q does not record caller %q; records: %v", requestID, isolated, lines)
}
