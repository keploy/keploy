package docker

import (
	"strings"
	"testing"

	keployLog "go.keploy.io/server/v3/utils/log"
	"go.uber.org/zap/zapcore"
)

type tailStreamRedactor struct {
	cutsConsole   bool
	cutsPersisted bool
}

func (*tailStreamRedactor) RedactEntry(*zapcore.Entry) {}
func (*tailStreamRedactor) RedactField(*zapcore.Field) {}
func (*tailStreamRedactor) RedactEncoded(text string) string {
	return text
}
func (r *tailStreamRedactor) CutsChildOutput() bool {
	return r.cutsConsole
}
func (r *tailStreamRedactor) CutsPersistedChildOutput() bool {
	return r.cutsPersisted
}
func (*tailStreamRedactor) RedactChildOutput(s string) string {
	return strings.ReplaceAll(s, "INLINE_SECRET", "[CUT]")
}
func (*tailStreamRedactor) HoldChildOutput(string) int {
	return 0
}

func (*tailStreamRedactor) NewChildOutputStream() (func(string, bool) string, func(string) int) {
	inPEM := false
	redact := func(line string, _ bool) string {
		if inPEM {
			if strings.Contains(line, "-----END PRIVATE KEY-----") {
				inPEM = false
			}
			return "[CUT-PEM]"
		}
		if strings.Contains(line, "-----BEGIN PRIVATE KEY-----") {
			inPEM = true
			return "[CUT-PEM]"
		}
		return strings.ReplaceAll(line, "INLINE_SECRET", "[CUT]")
	}
	return redact, func(string) int { return 0 }
}

func TestAppTail_PerContainerStreamAndPersistedRedactionOnTTY(t *testing.T) {
	ForgetAppOutput()
	t.Cleanup(func() {
		keployLog.SetRedactor(nil)
		ForgetAppOutput()
	})

	keployLog.SetRedactor(&tailStreamRedactor{cutsConsole: false, cutsPersisted: true})

	RecordAppOutput("proj", "app-1", "app", "-----BEGIN PRIVATE KEY-----")
	RecordAppOutput("proj", "app-1", "app", "MIIEvQIBADANBgkqhkiG9w0BAQEFAASCBKcw")
	// Sibling container must stay unaffected by app-1's PEM block state.
	RecordAppOutput("proj", "db-1", "db", "db ready for connections")
	RecordAppOutput("proj", "app-1", "app", "-----END PRIVATE KEY-----")
	RecordAppOutput("proj", "app-1", "app", "url INLINE_SECRET ok")

	appText := string(AppOutputTail("proj", "app-1"))
	if appText == "" {
		t.Fatal("missing app-1 tail")
	}
	if strings.Contains(appText, "MIIEvQIBADANBgkqhkiG9w0BAQEFAASCBKcw") || strings.Contains(appText, "INLINE_SECRET") {
		t.Fatalf("app-1 tail leaked secret while CutsChildOutput=false:\n%s", appText)
	}
	if !strings.Contains(appText, "url [CUT] ok") {
		t.Fatalf("app-1 tail did not resume after END:\n%s", appText)
	}

	dbText := string(AppOutputTail("proj", "db-1"))
	if dbText == "" {
		t.Fatal("missing db-1 tail")
	}
	if !strings.Contains(dbText, "db ready for connections") {
		t.Fatalf("db-1 tail was affected by app-1's PEM state:\n%s", dbText)
	}
}
