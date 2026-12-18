package http

import (
	"regexp"
	"strings"
	"testing"

	keployLog "go.keploy.io/server/v3/utils/log"
	"go.uber.org/zap/zapcore"
)

// headerLineCutter cuts a "Name: value" header's value where the name is a
// sensitive one and the header starts a line of text that holds several, the
// way enterprise's log redactor's header pass does (it runs only on text with a
// line end, and its pattern is anchored at each line's start).
type headerLineCutter struct{}

var headerLineRe = regexp.MustCompile(`(?mi)^(authorization|x-api-key)[ \t]*:[ \t]*(.+?)[ \t\r]*$`)

func (headerLineCutter) RedactEntry(*zapcore.Entry) {}
func (headerLineCutter) RedactField(*zapcore.Field) {}
func (headerLineCutter) RedactEncoded(text string) string {
	if !strings.Contains(text, "\n") {
		return text
	}
	return headerLineRe.ReplaceAllString(text, "$1: ***")
}

// The agent's last lines, in the error that says why it exited before it was
// ready, are redacted as lines of their own, before they are joined into one:
// a header the redactor cuts at a line's start is cut there too.
func TestTheAgentsLastLinesAreRedactedAsLines(t *testing.T) {
	keployLog.SetRedactor(headerLineCutter{})
	t.Cleanup(func() { keployLog.SetRedactor(nil) })
	const key, auth = "9f8e7d6c5b4a39281706f5e4d3c2b1a0", "Basic dXNlcjpodW50ZXIy"
	said := "starting\r\nX-Api-Key: " + key + "\r\nAuthorization: " + auth + "\r\nfatal: the agent could not start\r\n"
	got := lastAgentOutputLines(said, 6, 1024)
	if strings.Contains(got, key) || strings.Contains(got, auth) {
		t.Fatalf("lastAgentOutputLines = %q: a header the redactor cuts at a line's start went through uncut", got)
	}
	if !strings.Contains(got, "fatal: the agent could not start") {
		t.Fatalf("lastAgentOutputLines = %q: the agent's own last line is missing", got)
	}
}
