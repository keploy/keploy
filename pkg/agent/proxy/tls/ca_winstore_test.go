package tls

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"math/big"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pavlo-v-chernykh/keystore-go/v4"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

// swapWindowsLegacyKeyDir redirects legacy Windows CA key-dir discovery to dir
// for the duration of the test (even on non-Windows hosts).
func swapWindowsLegacyKeyDir(t *testing.T, dir string) {
	t.Helper()
	orig := windowsLegacyKeyDirFn
	windowsLegacyKeyDirFn = func(*zap.Logger) string { return dir }
	t.Cleanup(func() {
		windowsLegacyKeyDirFn = orig
		stashPersistedWindowsCA(persistedWindowsCA{})
	})
}

// legacyPersistedWindowsCA mints a v3.12.2-style persisted Windows CA:
// CN="Keploy MITM CA <id>", self-signed, IsCA=true, 10-year lifetime, NO EKU.
func legacyPersistedWindowsCA(t *testing.T) *caState {
	t.Helper()
	ca, err := generateRunCAForOS("linux")
	if err != nil {
		t.Fatalf("generateRunCAForOS(linux): %v", err)
	}
	if len(ca.cert.ExtKeyUsage) != 0 {
		t.Fatalf("expected v3.12.2 test CA to have no EKU, got %v", ca.cert.ExtKeyUsage)
	}
	return ca
}

// TestSetupNativeWindows_NeverWritesStoresKeyDirOrJDK proves native Windows CA
// setup never invokes certutil, never invokes keytool, never writes ca.key or
// ca.crt to %LOCALAPPDATA%\Keploy\ca, and never mutates any Windows store.
func TestSetupNativeWindows_NeverWritesStoresKeyDirOrJDK(t *testing.T) {
	localAppData := t.TempDir()
	t.Setenv("LOCALAPPDATA", localAppData)

	// Plant tripwire certutil and keytool scripts on PATH / JAVA_HOME so any
	// attempt to execute either tool immediately records a call.
	tripwireLog := filepath.Join(t.TempDir(), "tripwire.log")
	if runtime.GOOS != "windows" {
		binDir := t.TempDir()
		writeScript(t, filepath.Join(binDir, "certutil"), "echo \"certutil $*\" >> "+tripwireLog+"\nexit 1\n")
		jdkDir := t.TempDir()
		writeScript(t, filepath.Join(jdkDir, "bin", "keytool"), "echo \"keytool $*\" >> "+tripwireLog+"\nexit 1\n")
		cc := filepath.Join(jdkDir, "lib", "security", "cacerts")
		if err := os.MkdirAll(filepath.Dir(cc), 0o755); err != nil {
			t.Fatal(err)
		}
		writeJKS(t, cc, "changeit", nil)
		t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
		t.Setenv("JAVA_HOME", jdkDir)
	}

	// Verify the Windows store seam sees zero reads/deletes during setupNativeWindows.
	stores := &rootStores{}
	swapRootStores(t, stores, true)

	ResetCAReadyForTest()
	t.Cleanup(ResetCAReadyForTest)
	t.Cleanup(func() { recordNativeInstall(nil); noteUntrustedStore("") })
	noteUntrustedStore("stale hint from before")

	store := selectCAStoreForOS(zap.NewNop(), false, "windows")
	if _, ok := store.(*ephemeralStore); !ok {
		t.Fatalf("selectCAStoreForOS(windows) = %T, want *ephemeralStore", store)
	}
	ca, err := generateRunCAForOS("windows")
	if err != nil {
		t.Fatal(err)
	}
	setActiveCA(ca)

	if err := setupNativeWindows(context.Background(), zap.NewNop()); err != nil {
		t.Fatalf("setupNativeWindows = %v, want nil", err)
	}
	select {
	case <-CAReady():
	default:
		t.Fatal("CAReady() was not closed by setupNativeWindows")
	}
	if why := UntrustedStoreWhy(); why == "" {
		t.Fatal("UntrustedStoreWhy() = empty, want store-only client guidance")
	}
	if _, err := os.Stat(filepath.Join(localAppData, "Keploy", "ca")); !os.IsNotExist(err) {
		t.Fatalf("setupNativeWindows created persisted CA dir (%v); ca.key must never be written to disk", err)
	}
	if len(stores.deletes) != 0 {
		t.Fatalf("unexpected store mutations during setupNativeWindows: %v", stores.deletes)
	}
	if b, err := os.ReadFile(tripwireLog); err == nil && len(b) > 0 {
		t.Fatalf("setupNativeWindows invoked external trust-store tool:\n%s", b)
	}
}

// TestIsLegacyPersistedWindowsKeployCA_SafetyGuards verifies the fallback
// matcher catches legacy unconstrained Keploy MITM CAs and never matches user
// CAs, forged non-self-signed certs, non-CA leaves, or new EKU-constrained
// ephemeral Windows CAs.
func TestIsLegacyPersistedWindowsKeployCA_SafetyGuards(t *testing.T) {
	legacyPersisted := legacyPersistedWindowsCA(t)
	newConstrained, err := generateRunCAForOS("windows")
	if err != nil {
		t.Fatal(err)
	}
	userCA := selfSignedDER(t, "Corp Root CA")
	samePrefixNonCA := func() []byte {
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		tmpl := &x509.Certificate{
			SerialNumber:          big.NewInt(1),
			Subject:               pkix.Name{CommonName: caCNPrefix + "notaca"},
			NotBefore:             time.Now().Add(-time.Hour),
			NotAfter:              time.Now().Add(time.Hour),
			BasicConstraintsValid: true,
			IsCA:                  false,
		}
		der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
		if err != nil {
			t.Fatal(err)
		}
		return der
	}()
	// Same CN prefix + IsCA + no EKU, but signed by a DIFFERENT issuer (not self-signed).
	forgedByOther := func() []byte {
		issuerKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		issuerTmpl := &x509.Certificate{
			SerialNumber:          big.NewInt(2),
			Subject:               pkix.Name{CommonName: "Other Issuer"},
			NotBefore:             time.Now().Add(-time.Hour),
			NotAfter:              time.Now().Add(time.Hour),
			KeyUsage:              x509.KeyUsageCertSign,
			BasicConstraintsValid: true,
			IsCA:                  true,
		}
		issuerDER, err := x509.CreateCertificate(rand.Reader, issuerTmpl, issuerTmpl, &issuerKey.PublicKey, issuerKey)
		if err != nil {
			t.Fatal(err)
		}
		issuerCert, err := x509.ParseCertificate(issuerDER)
		if err != nil {
			t.Fatal(err)
		}
		childKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		childTmpl := &x509.Certificate{
			SerialNumber:          big.NewInt(3),
			Subject:               pkix.Name{CommonName: caCNPrefix + "forged"},
			NotBefore:             time.Now().Add(-time.Hour),
			NotAfter:              time.Now().Add(time.Hour),
			KeyUsage:              x509.KeyUsageCertSign,
			BasicConstraintsValid: true,
			IsCA:                  true,
		}
		der, err := x509.CreateCertificate(rand.Reader, childTmpl, issuerCert, &childKey.PublicKey, issuerKey)
		if err != nil {
			t.Fatal(err)
		}
		return der
	}()

	for _, tc := range []struct {
		name string
		der  []byte
		want bool
	}{
		{"legacy persisted unconstrained Keploy MITM CA", legacyPersisted.der, true},
		{"new EKU-constrained ephemeral Windows CA", newConstrained.der, false},
		{"unrelated user CA", userCA, false},
		{"Keploy CN prefix but IsCA=false", samePrefixNonCA, false},
		{"Keploy CN prefix but not self-signed", forgedByOther, false},
		{"retired My Custom CA (handled separately by fingerprint)", legacyCADER(t), false},
		{"malformed DER", []byte("not-der"), false},
	} {
		if got := isLegacyPersistedWindowsKeployCA(tc.der); got != tc.want {
			t.Errorf("%s: isLegacyPersistedWindowsKeployCA = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// TestLegacyClean_RemovesAllV3122Leftovers_Elevated seeds every v3.12.2
// Windows leftover — %LOCALAPPDATA%\Keploy\ca\{ca.key, ca.crt, trust-declined},
// CurrentUser\Root & LocalMachine\Root entries (both persisted Keploy MITM CA
// and retired My Custom CA, plus an orphaned persisted CA with no ca.crt), and
// JDK cacerts entries — and asserts `keploy ca clean` (SweepLegacyCAAggressive)
// removes all of them while leaving unrelated user CAs untouched, and is
// idempotent on a second run.
func TestLegacyClean_RemovesAllV3122Leftovers_Elevated(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the fake keytool helper uses a POSIX shell wrapper")
	}
	oldPaths := caStorePath
	caStorePath = []string{t.TempDir() + "/"}
	t.Cleanup(func() { caStorePath = oldPaths })
	useTempDir(t)

	persisted := legacyPersistedWindowsCA(t)
	orphaned := legacyPersistedWindowsCA(t) // no ca.crt on disk — exercises fallback matching
	constrained, err := generateRunCAForOS("windows")
	if err != nil {
		t.Fatal(err)
	}
	legacyStatic := legacyCADER(t)
	corpRoot := selfSignedDER(t, "Corp Root CA")

	// Seed %LOCALAPPDATA%\Keploy\ca\{ca.key, ca.crt, trust-declined}.
	keyDir := filepath.Join(t.TempDir(), "Keploy", "ca")
	if err := os.MkdirAll(keyDir, 0o700); err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string][]byte{
		caKeyFileName:      persisted.keyPEM,
		caCertFileName:     persisted.certPEM,
		declinedRecordName: []byte("the user answered No\n"),
	} {
		if err := os.WriteFile(filepath.Join(keyDir, name), content, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	swapWindowsLegacyKeyDir(t, keyDir)

	// Seed CurrentUser\Root and LocalMachine\Root.
	stores := &rootStores{held: map[winRootStore][][]byte{
		userRootStore:    {corpRoot, persisted.der, orphaned.der, legacyStatic, constrained.der},
		machineRootStore: {corpRoot, persisted.der, legacyStatic},
	}}
	swapRootStores(t, stores, true)

	// Seed JDK cacerts (JKS) with persisted keploy-mitm-<id>, retired keployCA, and corp-root.
	jdkDir := filepath.Join(t.TempDir(), "jdk")
	_, calls := fakeDeletingKeytool(t, jdkDir)
	cacerts := filepath.Join(jdkDir, "lib", "security", "cacerts")
	if err := os.MkdirAll(filepath.Dir(cacerts), 0o755); err != nil {
		t.Fatal(err)
	}
	persistedAlias := runAlias(persisted)
	writeJKS(t, cacerts, "changeit", map[string][]byte{
		persistedAlias: persisted.der,
		legacyCAAlias:  legacyStatic,
		"corp-root":    corpRoot,
	})
	t.Setenv("JAVA_HOME", jdkDir)
	t.Setenv("PATH", filepath.Join(t.TempDir(), "no-bin"))

	core, logs := observer.New(zapcore.InfoLevel)
	SweepLegacyCAAggressive(context.Background(), zap.New(core), false)

	// 1. %LOCALAPPDATA%\Keploy\ca and all 3 files must be completely gone.
	if _, err := os.Stat(keyDir); !os.IsNotExist(err) {
		t.Fatalf("persisted key dir %s still exists after clean (%v)", keyDir, err)
	}

	// 2. CurrentUser\Root keeps only corpRoot and EKU-constrained cert.
	wantUser := [][]byte{corpRoot, constrained.der}
	if !reflect.DeepEqual(stores.held[userRootStore], wantUser) {
		t.Fatalf("CurrentUser\\Root after clean holds %d certs, want 2 (corpRoot + constrained)", len(stores.held[userRootStore]))
	}

	// 3. LocalMachine\Root keeps only corpRoot.
	wantMachine := [][]byte{corpRoot}
	if !reflect.DeepEqual(stores.held[machineRootStore], wantMachine) {
		t.Fatalf("LocalMachine\\Root after clean holds %d certs, want 1 (corpRoot)", len(stores.held[machineRootStore]))
	}

	// 4. JDK cacerts keeps only corp-root.
	gotAliases := keystoreAliases(t, cacerts, "changeit", map[string]string{
		string(persisted.der): "persisted",
		string(legacyStatic):  "legacy",
		string(corpRoot):      "corp",
	})
	if !reflect.DeepEqual(gotAliases, []string{"corp-root=corp"}) {
		t.Fatalf("JDK cacerts aliases after clean = %v, want [corp-root=corp]", gotAliases)
	}

	// 5. Key compromise advisory must be logged when ca.key was removed.
	var sawAdvisory bool
	for _, e := range logs.All() {
		if strings.Contains(e.Message, "compromised") {
			sawAdvisory = true
		}
	}
	if !sawAdvisory {
		t.Fatalf("expected INFO log advising user to treat removed key as compromised; logs=%v", logs.All())
	}

	// 6. Second run must be a complete idempotent no-op.
	stores.deletes = nil
	callsBefore := len(readCalls(t, calls))
	SweepLegacyCAAggressive(context.Background(), zap.NewNop(), false)
	if len(stores.deletes) != 0 {
		t.Fatalf("second clean attempted store deletes: %v", stores.deletes)
	}
	if len(readCalls(t, calls)) != callsBefore {
		t.Fatalf("second clean ran extra keytool commands: %v", readCalls(t, calls)[callsBefore:])
	}
}

// TestLegacyClean_NonElevatedWarnsWithExactAdminGuidance proves that when a
// standard (non-elevated) user runs `keploy ca clean` and a persisted Keploy CA
// exists in LocalMachine\Root, it still cleans CurrentUser\Root and deletes
// %LOCALAPPDATA%\Keploy\ca\ca.key, leaves LocalMachine\Root untouched, and logs
// a loud WARN with the exact elevated `keploy ca clean` + `certutil -delstore`
// commands.
func TestLegacyClean_NonElevatedWarnsWithExactAdminGuidance(t *testing.T) {
	oldPaths := caStorePath
	caStorePath = []string{t.TempDir() + "/"}
	t.Cleanup(func() { caStorePath = oldPaths })
	useTempDir(t)
	t.Setenv("JAVA_HOME", t.TempDir())
	t.Setenv("PATH", t.TempDir())

	persisted := legacyPersistedWindowsCA(t)
	thumb := sha1.Sum(persisted.der)
	thumbHex := hex.EncodeToString(thumb[:])

	keyDir := filepath.Join(t.TempDir(), "Keploy", "ca")
	if err := os.MkdirAll(keyDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(keyDir, caKeyFileName), persisted.keyPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(keyDir, caCertFileName), persisted.certPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	swapWindowsLegacyKeyDir(t, keyDir)

	stores := &rootStores{held: map[winRootStore][][]byte{
		userRootStore:    {persisted.der},
		machineRootStore: {persisted.der},
	}}
	swapRootStores(t, stores, false)

	core, logs := observer.New(zapcore.WarnLevel)
	SweepLegacyCAAggressive(context.Background(), zap.New(core), false)

	// User store and persisted key dir were cleaned.
	if len(stores.held[userRootStore]) != 0 {
		t.Fatalf("CurrentUser\\Root still holds %d certs", len(stores.held[userRootStore]))
	}
	if _, err := os.Stat(filepath.Join(keyDir, caKeyFileName)); !os.IsNotExist(err) {
		t.Fatalf("ca.key still exists after non-elevated clean (%v)", err)
	}

	// LocalMachine\Root was NOT deleted and produced a loud WARN with exact guidance.
	if len(stores.held[machineRootStore]) != 1 {
		t.Fatal("non-elevated clean unexpectedly modified LocalMachine\\Root")
	}
	if !reflect.DeepEqual(stores.deletes, []storeDelete{{userRootStore, persisted.der}}) {
		t.Fatalf("store deletes = %v, want only userRootStore", stores.deletes)
	}
	if logs.Len() != 1 {
		t.Fatalf("warnings = %v, want 1 warning for LocalMachine\\Root", logs.All())
	}
	w := logs.All()[0]
	step, _ := w.ContextMap()["next_step"].(string)
	if !strings.Contains(w.Message, `LocalMachine\Root`) || !strings.Contains(w.Message, "not elevated") {
		t.Fatalf("warning message = %q, want LocalMachine\\Root and not elevated", w.Message)
	}
	if !strings.Contains(step, "keploy ca clean") || !strings.Contains(step, "certutil -delstore ROOT "+thumbHex) || !strings.Contains(step, "administrator") {
		t.Fatalf("next_step = %q, want administrator guidance with 'keploy ca clean' and exact thumbprint %s", step, thumbHex)
	}
}

// TestLegacyClean_HeadlessUserRootRemovalStillDeletesKeyAndWarns verifies that
// in a headless session (no desktop for Windows' removal dialog), `keploy ca
// clean` still destroys %LOCALAPPDATA%\Keploy\ca\ca.key immediately and warns
// with the exact desktop command to remove the public cert.
func TestLegacyClean_HeadlessUserRootRemovalStillDeletesKeyAndWarns(t *testing.T) {
	oldPaths := caStorePath
	caStorePath = []string{t.TempDir() + "/"}
	t.Cleanup(func() { caStorePath = oldPaths })
	useTempDir(t)
	t.Setenv("JAVA_HOME", t.TempDir())
	t.Setenv("PATH", t.TempDir())

	persisted := legacyPersistedWindowsCA(t)
	thumb := sha1.Sum(persisted.der)
	thumbHex := hex.EncodeToString(thumb[:])

	keyDir := filepath.Join(t.TempDir(), "Keploy", "ca")
	if err := os.MkdirAll(keyDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(keyDir, caKeyFileName), persisted.keyPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(keyDir, caCertFileName), persisted.certPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	swapWindowsLegacyKeyDir(t, keyDir)

	stores := &rootStores{
		held:      map[winRootStore][][]byte{userRootStore: {persisted.der}},
		deleteErr: map[winRootStore]error{userRootStore: errRemovalNoPrompt},
	}
	swapRootStores(t, stores, false)

	core, logs := observer.New(zapcore.WarnLevel)
	SweepLegacyCAAggressive(context.Background(), zap.New(core), false)

	// Even though user-store removal could not show a dialog, ca.key MUST be gone.
	if _, err := os.Stat(filepath.Join(keyDir, caKeyFileName)); !os.IsNotExist(err) {
		t.Fatalf("ca.key survived headless clean (%v)", err)
	}
	if logs.Len() != 1 || !strings.Contains(logs.All()[0].Message, "no desktop") {
		t.Fatalf("warnings = %v, want 1 no-desktop warning", logs.All())
	}
	step, _ := logs.All()[0].ContextMap()["next_step"].(string)
	if !strings.Contains(step, "certutil -user -delstore ROOT "+thumbHex) || !strings.Contains(step, "keploy ca clean") {
		t.Fatalf("next_step = %q, want desktop removal command with thumbprint %s", step, thumbHex)
	}
}

// TestLegacyClean_PKCS12AndAdminRequiredJDKWarn proves PKCS12 cacerts (JDK 18+)
// are cleaned via keytool -list/-exportcert/-delete, and a failed keytool
// -delete (e.g. Program Files JDK needing admin) logs a loud WARN with guidance.
func TestLegacyClean_PKCS12AndAdminRequiredJDKWarn(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the fake keytool is a POSIX shell script")
	}
	persisted := legacyPersistedWindowsCA(t)
	persistedAlias := runAlias(persisted)

	t.Run("PKCS12 keystore deletes persisted keploy-mitm alias", func(t *testing.T) {
		dir := t.TempDir()
		calls := filepath.Join(dir, "calls")
		jdk := filepath.Join(dir, "jdk")
		pemPath := filepath.Join(dir, "persisted.pem")
		if err := os.WriteFile(pemPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: persisted.der}), 0o644); err != nil {
			t.Fatal(err)
		}
		writeScript(t, filepath.Join(jdk, "bin", "keytool"),
			"echo \"keytool $*\" >> "+calls+"\n"+
				"case \"$1\" in\n"+
				"  -list) printf '%s, Jan 1, 2026, trustedCertEntry,\\n' '"+persistedAlias+"';;\n"+
				"  -exportcert) case \"$4\" in '"+persistedAlias+"') /bin/cat "+pemPath+";; *) exit 1;; esac;;\n"+
				"  -delete) exit 0;;\n"+
				"esac\n")
		cc := filepath.Join(jdk, "lib", "security", "cacerts")
		if err := os.MkdirAll(filepath.Dir(cc), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(cc, []byte("PKCS12"), 0o644); err != nil {
			t.Fatal(err)
		}
		t.Setenv("JAVA_HOME", jdk)
		swapWindowsLegacyKeyDir(t, filepath.Join(dir, "Keploy", "ca"))

		SweepLegacyJavaAlias(context.Background(), zap.NewNop())
		got := readCalls(t, calls)
		var sawDelete bool
		for _, line := range got {
			if strings.HasPrefix(line, "keytool -delete -alias "+persistedAlias+" ") {
				sawDelete = true
			}
		}
		if !sawDelete {
			t.Fatalf("expected keytool -delete for %s on PKCS12 keystore; calls=%q", persistedAlias, got)
		}
	})

	t.Run("failed keytool delete warns loudly with admin guidance", func(t *testing.T) {
		dir := t.TempDir()
		jdk := filepath.Join(dir, "jdk")
		_, _ = fakeDeletingKeytool(t, jdk)
		t.Setenv(envFakeKeytoolFails, "1")
		cc := filepath.Join(jdk, "lib", "security", "cacerts")
		if err := os.MkdirAll(filepath.Dir(cc), 0o755); err != nil {
			t.Fatal(err)
		}
		writeJKS(t, cc, "changeit", map[string][]byte{persistedAlias: persisted.der})
		t.Setenv("JAVA_HOME", jdk)
		swapWindowsLegacyKeyDir(t, filepath.Join(dir, "Keploy", "ca"))

		core, logs := observer.New(zapcore.WarnLevel)
		SweepLegacyJavaAlias(context.Background(), zap.New(core))
		if logs.Len() != 1 {
			t.Fatalf("warnings = %v, want 1 warning when keytool -delete fails", logs.All())
		}
		step, _ := logs.All()[0].ContextMap()["next_step"].(string)
		if !strings.Contains(step, "keploy ca clean") || !strings.Contains(step, "-delete -alias "+persistedAlias) {
			t.Fatalf("next_step = %q, want admin guidance naming keploy ca clean and keytool -delete", step)
		}
	})
}

// TestLegacyClean_UnrelatedFilePreservesKeyDir verifies that removing legacy
// persisted Windows CA files never deletes unrelated user files in the folder.
func TestLegacyClean_UnrelatedFilePreservesKeyDir(t *testing.T) {
	keyDir := filepath.Join(t.TempDir(), "Keploy", "ca")
	if err := os.MkdirAll(keyDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(keyDir, caKeyFileName), []byte("key"), 0o600); err != nil {
		t.Fatal(err)
	}
	unrelated := filepath.Join(keyDir, "my-notes.txt")
	if err := os.WriteFile(unrelated, []byte("keep me"), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := removeLegacyWindowsKeyDir(zap.NewNop(), keyDir, false); err != nil {
		t.Fatalf("removeLegacyWindowsKeyDir: %v", err)
	}

	if _, err := os.Stat(filepath.Join(keyDir, caKeyFileName)); !os.IsNotExist(err) {
		t.Fatalf("ca.key was not removed (%v)", err)
	}
	if b, err := os.ReadFile(unrelated); err != nil || string(b) != "keep me" {
		t.Fatalf("unrelated file was affected: %q, %v", b, err)
	}
}

// TestSweepLegacyCA_AutomaticallyCleansPersistedWindowsLeftovers verifies the
// boot-time split sequence (SweepLegacyCA followed asynchronously by
// SweepLegacyJavaAlias) stashes the persisted ca.crt fingerprint before
// deleting ca.crt so SweepLegacyJavaAlias still matches and removes the exact
// fingerprint from JDK cacerts.
func TestSweepLegacyCA_AutomaticallyCleansPersistedWindowsLeftovers(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the fake keytool helper uses a POSIX shell wrapper")
	}
	oldPaths := caStorePath
	caStorePath = []string{t.TempDir() + "/"}
	t.Cleanup(func() { caStorePath = oldPaths })
	useTempDir(t)

	// Use an EKU-bearing cert in ca.crt so ONLY the stashed fingerprint (not the
	// no-EKU fallback) can match it during SweepLegacyJavaAlias after ca.crt is
	// deleted by SweepLegacyCA!
	persisted, err := generateRunCAForOS("windows")
	if err != nil {
		t.Fatal(err)
	}
	keyDir := filepath.Join(t.TempDir(), "Keploy", "ca")
	if err := os.MkdirAll(keyDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(keyDir, caKeyFileName), persisted.keyPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(keyDir, caCertFileName), persisted.certPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	swapWindowsLegacyKeyDir(t, keyDir)

	origMarker := windowsLegacySweepMarkerDirFn
	windowsLegacySweepMarkerDirFn = func(*zap.Logger) string { return "" }
	t.Cleanup(func() { windowsLegacySweepMarkerDirFn = origMarker })

	stores := &rootStores{held: map[winRootStore][][]byte{
		userRootStore:    {persisted.der},
		machineRootStore: {persisted.der},
	}}
	swapRootStores(t, stores, true)

	jdkDir := filepath.Join(t.TempDir(), "jdk")
	_, _ = fakeDeletingKeytool(t, jdkDir)
	cacerts := filepath.Join(jdkDir, "lib", "security", "cacerts")
	if err := os.MkdirAll(filepath.Dir(cacerts), 0o755); err != nil {
		t.Fatal(err)
	}
	writeJKS(t, cacerts, "changeit", map[string][]byte{runAlias(persisted): persisted.der})
	t.Setenv("JAVA_HOME", jdkDir)

	SweepLegacyCA(context.Background(), zap.NewNop(), false)
	if _, err := os.Stat(keyDir); !os.IsNotExist(err) {
		t.Fatalf("SweepLegacyCA did not remove %s (%v)", keyDir, err)
	}
	// Startup sweep must NEVER prompt on CurrentUser\Root, while silently
	// cleaning LocalMachine\Root when elevated.
	if len(stores.held[userRootStore]) != 1 {
		t.Fatalf("SweepLegacyCA prompted/mutated CurrentUser\\Root during startup; held=%d", len(stores.held[userRootStore]))
	}
	if len(stores.held[machineRootStore]) != 0 {
		t.Fatalf("SweepLegacyCA did not silently remove persisted cert from elevated LocalMachine\\Root")
	}

	// Now SweepLegacyJavaAlias runs after ca.crt is already deleted on disk.
	SweepLegacyJavaAlias(context.Background(), zap.NewNop())
	got := keystoreAliases(t, cacerts, "changeit", map[string]string{string(persisted.der): "persisted"})
	if len(got) != 0 {
		t.Fatalf("SweepLegacyJavaAlias did not remove stashed persisted cert alias from cacerts: %v", got)
	}
}

// TestSetupCAForApp_LegacyCleanupFailureNeverAbortsRun proves legacy CA cleanup
// during startup is strictly best-effort and fail-open: errors (access denied,
// missing store API, delete error), timeouts, and panics log ONE short warning
// naming 'keploy ca clean' and never fail SetupCAForApp, never prompt on
// CurrentUser\Root, and run at most once per user/version via a marker file.
func TestSetupCAForApp_LegacyCleanupFailureNeverAbortsRun(t *testing.T) {
	setupSeams := func(t *testing.T, markerDir string) {
		t.Helper()
		oldPaths := caStorePath
		caStorePath = []string{t.TempDir() + "/"}
		t.Cleanup(func() { caStorePath = oldPaths })
		useTempDir(t)
		t.Setenv("JAVA_HOME", t.TempDir())
		t.Setenv("PATH", t.TempDir())
		t.Setenv("TMPDIR", t.TempDir())
		t.Setenv("TMP", t.TempDir())
		t.Setenv("TEMP", t.TempDir())

		origMarker := windowsLegacySweepMarkerDirFn
		windowsLegacySweepMarkerDirFn = func(*zap.Logger) string { return markerDir }
		t.Cleanup(func() { windowsLegacySweepMarkerDirFn = origMarker })

		swapWindowsLegacyKeyDir(t, filepath.Join(t.TempDir(), "Keploy", "ca"))

		origNative := setupNativeForAppFn
		setupNativeForAppFn = func(ctx context.Context, logger *zap.Logger, ca *caState, _ caStore, _ int, _ string) error {
			return setupNativeWindows(ctx, logger)
		}
		t.Cleanup(func() { setupNativeForAppFn = origNative })

		ResetCAReadyForTest()
		t.Cleanup(ResetCAReadyForTest)
	}

	t.Run("store_read_error_access_denied_continues_with_one_warning", func(t *testing.T) {
		setupSeams(t, t.TempDir())
		stores := &rootStores{
			readErr: map[winRootStore]error{
				userRootStore:    errors.New("access denied opening CurrentUser\\Root"),
				machineRootStore: errors.New("access denied opening LocalMachine\\Root"),
			},
		}
		swapRootStores(t, stores, false)

		core, logs := observer.New(zapcore.WarnLevel)
		if err := SetupCAForApp(context.Background(), zap.New(core), false, 0, ""); err != nil {
			t.Fatalf("SetupCAForApp aborted on legacy cleanup error: %v", err)
		}
		cleanupLogs := logs.FilterMessageSnippet("legacy CA cleanup")
		if cleanupLogs.Len() != 1 {
			t.Fatalf("cleanup warnings = %v, want exactly 1 concise warning", cleanupLogs.All())
		}
		step, _ := cleanupLogs.All()[0].ContextMap()["next_step"].(string)
		if !strings.Contains(step, "keploy ca clean") {
			t.Fatalf("next_step = %q, want 'keploy ca clean'", step)
		}
	})

	t.Run("store_delete_error_continues_with_one_warning", func(t *testing.T) {
		setupSeams(t, t.TempDir())
		persisted := legacyPersistedWindowsCA(t)
		stores := &rootStores{
			held:      map[winRootStore][][]byte{machineRootStore: {persisted.der}},
			deleteErr: map[winRootStore]error{machineRootStore: errors.New("access denied deleting root")},
		}
		swapRootStores(t, stores, true)

		core, logs := observer.New(zapcore.WarnLevel)
		if err := SetupCAForApp(context.Background(), zap.New(core), false, 0, ""); err != nil {
			t.Fatalf("SetupCAForApp aborted on legacy delete error: %v", err)
		}
		cleanupLogs := logs.FilterMessageSnippet("legacy CA cleanup")
		if cleanupLogs.Len() != 1 {
			t.Fatalf("cleanup warnings = %v, want exactly 1 warning", cleanupLogs.All())
		}
		step, _ := cleanupLogs.All()[0].ContextMap()["next_step"].(string)
		if !strings.Contains(step, "keploy ca clean") {
			t.Fatalf("next_step = %q, want 'keploy ca clean'", step)
		}
	})

	t.Run("non_elevated_machine_and_user_roots_never_prompt_and_continue", func(t *testing.T) {
		setupSeams(t, t.TempDir())
		persisted := legacyPersistedWindowsCA(t)
		stores := &rootStores{
			held: map[winRootStore][][]byte{
				userRootStore:    {persisted.der},
				machineRootStore: {persisted.der},
			},
		}
		swapRootStores(t, stores, false)

		core, logs := observer.New(zapcore.WarnLevel)
		if err := SetupCAForApp(context.Background(), zap.New(core), false, 0, ""); err != nil {
			t.Fatalf("SetupCAForApp aborted when legacy certs remained: %v", err)
		}
		if len(stores.deletes) != 0 {
			t.Fatalf("startup sweep unexpectedly attempted store deletes: %v", stores.deletes)
		}
		cleanupLogs := logs.FilterMessageSnippet("legacy CA cleanup")
		if cleanupLogs.Len() != 1 {
			t.Fatalf("cleanup warnings = %v, want exactly 1 warning", cleanupLogs.All())
		}
		step, _ := cleanupLogs.All()[0].ContextMap()["next_step"].(string)
		if !strings.Contains(step, "keploy ca clean") {
			t.Fatalf("next_step = %q, want 'keploy ca clean'", step)
		}
	})

	t.Run("hung_cleanup_times_out_promptly_and_continues", func(t *testing.T) {
		setupSeams(t, t.TempDir())
		origTimeout := legacyCleanupTimeout
		legacyCleanupTimeout = 50 * time.Millisecond
		t.Cleanup(func() { legacyCleanupTimeout = origTimeout })

		unblock := make(chan struct{})
		exited := make(chan struct{})
		t.Cleanup(func() {
			close(unblock)
			<-exited
		})
		origRead := rootStoreCertsFn
		rootStoreCertsFn = func(winRootStore) ([][]byte, error) {
			defer close(exited)
			<-unblock
			return nil, nil
		}
		t.Cleanup(func() { rootStoreCertsFn = origRead })

		core, logs := observer.New(zapcore.WarnLevel)
		start := time.Now()
		err := SetupCAForApp(context.Background(), zap.New(core), false, 0, "")
		elapsed := time.Since(start)
		if err != nil {
			t.Fatalf("SetupCAForApp aborted on legacy cleanup timeout: %v", err)
		}
		if elapsed > 2*time.Second {
			t.Fatalf("SetupCAForApp stalled %s on hung cleanup, want prompt timeout (~50ms)", elapsed)
		}
		cleanupLogs := logs.FilterMessageSnippet("legacy CA cleanup")
		if cleanupLogs.Len() != 1 {
			t.Fatalf("cleanup warnings = %v, want exactly 1 timeout warning", cleanupLogs.All())
		}
		step, _ := cleanupLogs.All()[0].ContextMap()["next_step"].(string)
		if !strings.Contains(step, "keploy ca clean") {
			t.Fatalf("next_step = %q, want 'keploy ca clean'", step)
		}
	})

	t.Run("cleanup_panic_recovered_and_continues", func(t *testing.T) {
		setupSeams(t, t.TempDir())
		origRead := rootStoreCertsFn
		rootStoreCertsFn = func(winRootStore) ([][]byte, error) {
			panic("simulated crypt32 load failure")
		}
		t.Cleanup(func() { rootStoreCertsFn = origRead })

		core, logs := observer.New(zapcore.WarnLevel)
		if err := SetupCAForApp(context.Background(), zap.New(core), false, 0, ""); err != nil {
			t.Fatalf("SetupCAForApp aborted on legacy cleanup panic: %v", err)
		}
		cleanupLogs := logs.FilterMessageSnippet("legacy CA cleanup")
		if cleanupLogs.Len() != 1 {
			t.Fatalf("cleanup warnings = %v, want 1 recovered-panic warning", cleanupLogs.All())
		}
	})

	t.Run("once_per_user_version_marker_skips_second_run_but_explicit_clean_still_runs", func(t *testing.T) {
		markerDir := t.TempDir()
		setupSeams(t, markerDir)

		var readCalls atomic.Int32
		origRead := rootStoreCertsFn
		origDel := rootStoreDeleteFn
		rootStoreCertsFn = func(winRootStore) ([][]byte, error) {
			readCalls.Add(1)
			return nil, nil
		}
		rootStoreDeleteFn = func(winRootStore, []byte) (bool, error) { return false, nil }
		t.Cleanup(func() {
			rootStoreCertsFn = origRead
			rootStoreDeleteFn = origDel
		})

		// First startup run sweeps once and writes the marker.
		core, logs := observer.New(zapcore.WarnLevel)
		if err := SetupCAForApp(context.Background(), zap.New(core), false, 0, ""); err != nil {
			t.Fatalf("first SetupCAForApp: %v", err)
		}
		cleanupLogs := logs.FilterMessageSnippet("legacy CA cleanup")
		if cleanupLogs.Len() != 0 {
			t.Fatalf("unexpected cleanup warnings on clean machine: %v", cleanupLogs.All())
		}
		firstCalls := readCalls.Load()
		if firstCalls == 0 {
			t.Fatal("expected first run to inspect stores once")
		}

		// Second startup run skips cleanup completely (zero store calls).
		ResetCAReadyForTest()
		if err := SetupCAForApp(context.Background(), zap.New(core), false, 0, ""); err != nil {
			t.Fatalf("second SetupCAForApp: %v", err)
		}
		if got := readCalls.Load(); got != firstCalls {
			t.Fatalf("second startup run made %d extra store reads despite marker, want 0", got-firstCalls)
		}

		// Explicit `keploy ca clean` ignores the marker and runs anyway.
		SweepLegacyCAAggressive(context.Background(), zap.NewNop(), false)
		if got := readCalls.Load(); got <= firstCalls {
			t.Fatalf("explicit SweepLegacyCAAggressive skipped stores despite marker; reads=%d", got)
		}
	})

	t.Run("cancelled_context_does_not_write_marker", func(t *testing.T) {
		markerDir := t.TempDir()
		setupSeams(t, markerDir)

		origRead := rootStoreCertsFn
		rootStoreCertsFn = func(winRootStore) ([][]byte, error) { return nil, nil }
		t.Cleanup(func() { rootStoreCertsFn = origRead })

		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		core, _ := observer.New(zapcore.WarnLevel)
		if err := SetupCAForApp(ctx, zap.New(core), false, 0, ""); err != nil {
			t.Fatalf("SetupCAForApp on cancelled ctx: %v", err)
		}
		if _, err := os.Stat(filepath.Join(markerDir, legacyStartupMarkerName)); !os.IsNotExist(err) {
			t.Fatalf("cancelled startup sweep unexpectedly wrote marker (%v)", err)
		}
	})
}

func extractJavaTrustStoreFlag(opts string) string {
	for _, f := range strings.Fields(opts) {
		if strings.HasPrefix(f, "-Djavax.net.ssl.trustStore=") {
			return strings.TrimPrefix(f, "-Djavax.net.ssl.trustStore=")
		}
	}
	return ""
}

// TestSecondSetupCaCertEnvJavaTrustsTheSecondCA verifies that a second
// SetupCaCertEnv call in the same process (e.g. a multi-set native test run
// where the first run's context and temp dir have been cleaned up) updates
// Keploy's own -Djavax.net.ssl.trustStore flag in JAVA_TOOL_OPTIONS to the new
// run's JKS while leaving any user-configured trustStore flag untouched.
func TestSecondSetupCaCertEnvJavaTrustsTheSecondCA(t *testing.T) {
	t.Run("replaces_keploy_flag_on_second_setup", func(t *testing.T) {
		isolateCertEnv(t)
		tmp := useTempDir(t)
		withSystemSearch(t, nil, nil)
		t.Setenv(EnvJavaToolOptions, "-Xmx256m")

		ctx1, cancel1 := context.WithCancel(context.Background())
		if err := SetupCaCertEnv(ctx1, zap.NewNop(), testCACertPEM()); err != nil {
			t.Fatal(err)
		}
		dirs := runDirsIn(t, tmp)
		if len(dirs) != 1 {
			t.Fatalf("want 1 run dir, got %q", dirs)
		}
		firstJKS := extractJavaTrustStoreFlag(os.Getenv(EnvJavaToolOptions))
		if firstJKS == "" {
			t.Fatalf("first SetupCaCertEnv set no trustStore in %q", os.Getenv(EnvJavaToolOptions))
		}
		run1 := liveRunOf(t, dirs[0])
		cancel1()
		waitRunGone(t, run1)

		ca2, err := generateRunCA()
		if err != nil {
			t.Fatal(err)
		}
		ctx2, cancel2 := context.WithCancel(context.Background())
		defer cancel2()
		if err := SetupCaCertEnv(ctx2, zap.NewNop(), ca2.certPEM); err != nil {
			t.Fatal(err)
		}
		opts := os.Getenv(EnvJavaToolOptions)
		if !strings.Contains(opts, "-Xmx256m") {
			t.Fatalf("user flag -Xmx256m lost from JAVA_TOOL_OPTIONS=%q", opts)
		}
		jks := extractJavaTrustStoreFlag(opts)
		if jks == "" || jks == firstJKS {
			t.Fatalf("second SetupCaCertEnv did not update trustStore: first=%q second=%q opts=%q", firstJKS, jks, opts)
		}
		f, err := os.Open(jks)
		if err != nil {
			t.Fatalf("second run trustStore %q does not exist: %v", jks, err)
		}
		ks := keystore.New()
		loadErr := ks.Load(f, []byte("changeit"))
		_ = f.Close()
		if loadErr != nil {
			t.Fatal(loadErr)
		}
		found := false
		for _, a := range ks.Aliases() {
			if e, err := ks.GetTrustedCertificateEntry(a); err == nil && bytes.Equal(e.Certificate.Content, ca2.cert.Raw) {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("second run trustStore %q does not contain the second CA", jks)
		}
		dirs2 := runDirsIn(t, tmp)
		if len(dirs2) != 1 {
			t.Fatalf("want 1 run dir for second setup, got %q", dirs2)
		}
		run2 := liveRunOf(t, dirs2[0])
		cancel2()
		waitRunGone(t, run2)
	})

	t.Run("preserves_user_configured_truststore", func(t *testing.T) {
		isolateCertEnv(t)
		tmp := useTempDir(t)
		withSystemSearch(t, nil, nil)
		const userFlag = "-Djavax.net.ssl.trustStore=/user/custom-cacerts.jks"
		t.Setenv(EnvJavaToolOptions, userFlag)

		ctx, cancel := context.WithCancel(context.Background())
		if err := SetupCaCertEnv(ctx, zap.NewNop(), testCACertPEM()); err != nil {
			cancel()
			t.Fatal(err)
		}
		if got := os.Getenv(EnvJavaToolOptions); got != userFlag {
			cancel()
			t.Fatalf("JAVA_TOOL_OPTIONS = %q, want untouched user flag %q", got, userFlag)
		}
		dirs := runDirsIn(t, tmp)
		if len(dirs) != 1 {
			cancel()
			t.Fatalf("want 1 run dir, got %q", dirs)
		}
		run := liveRunOf(t, dirs[0])
		cancel()
		waitRunGone(t, run)
	})
}

// TestSetupNativeWindowsWarnsStoreOnlyClientsAndSetsUntrustedStoreWhy verifies
// that native Windows CA setup explicitly warns operators about store-only
// clients (including Windows' built-in Schannel curl.exe) and populates
// UntrustedStoreWhy for capture-loss attribution.
func TestSetupNativeWindowsWarnsStoreOnlyClientsAndSetsUntrustedStoreWhy(t *testing.T) {
	restore := SetUntrustedStoreWhyForTest("")
	defer restore()
	ResetCAReadyForTest()
	t.Cleanup(ResetCAReadyForTest)

	core, logs := observer.New(zapcore.WarnLevel)
	if err := setupNativeWindows(context.Background(), zap.New(core)); err != nil {
		t.Fatalf("setupNativeWindows: %v", err)
	}
	why := UntrustedStoreWhy()
	if why == "" || !strings.Contains(why, ".NET") || !strings.Contains(why, "WinHTTP") || !strings.Contains(why, "curl.exe (Schannel)") {
		t.Fatalf("UntrustedStoreWhy() = %q, want non-empty reason naming .NET, WinHTTP, and curl.exe (Schannel)", why)
	}
	if logs.Len() != 1 {
		t.Fatalf("warnings = %d (%v), want 1 clear warning", logs.Len(), logs.All())
	}
	msg := logs.All()[0].Message
	for _, want := range []string{".NET", "PowerShell", "WinHTTP", "curl.exe (Schannel)", "Go", "JAVA_TOOL_OPTIONS", "until an in-process sandbox trust hook lands"} {
		if !strings.Contains(msg, want) {
			t.Fatalf("warning %q missing %q", msg, want)
		}
	}
	for _, bad := range []string{"OpenSSL/curl", "CURL_CA_BUNDLE"} {
		if strings.Contains(msg, bad) {
			t.Fatalf("warning %q falsely mentions %q", msg, bad)
		}
	}
}

// TestIsLegacyPersistedWindowsKeployCA_RejectsForgedNonSelfSignedCert verifies
// that a certificate spoofing a Keploy CN with Subject==Issuer but signed by a
// different key fails the self-signature check and is never treated as a legacy
// Keploy CA.
func TestIsLegacyPersistedWindowsKeployCA_RejectsForgedNonSelfSignedCert(t *testing.T) {
	subjectKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signerKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	name := pkix.Name{CommonName: "Keploy MITM CA deadbeef"}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(99),
		Subject:               name,
		Issuer:                name,
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
	}
	forgedDER, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &subjectKey.PublicKey, signerKey)
	if err != nil {
		t.Fatal(err)
	}
	if isLegacyPersistedWindowsKeployCA(forgedDER) {
		t.Fatal("forged non-self-signed certificate matched isLegacyPersistedWindowsKeployCA; self-signature check must reject it")
	}
}

// TestRemoveLegacyWindowsJavaAliases_SkipsNonKeployCertUnderKeployAlias verifies
// that an alias named keploy-mitm-* whose stored certificate is NOT a legacy
// Keploy CA is never deleted from JDK cacerts.
func TestRemoveLegacyWindowsJavaAliases_SkipsNonKeployCertUnderKeployAlias(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake keytool wrapper uses POSIX shell")
	}
	fakeJDK := t.TempDir()
	binDir := filepath.Join(fakeJDK, "bin")
	secDir := filepath.Join(fakeJDK, "lib", "security")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(secDir, 0o755); err != nil {
		t.Fatal(err)
	}
	userCertDER := selfSignedDER(t, "Corp Root CA")
	userCertPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: userCertDER})
	certFile := filepath.Join(fakeJDK, "user.pem")
	if err := os.WriteFile(certFile, userCertPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	// Write a non-JKS file as cacerts so jdkKeystoreAllEntries falls back to keytool.
	if err := os.WriteFile(filepath.Join(secDir, "cacerts"), []byte("pkcs12-placeholder"), 0o600); err != nil {
		t.Fatal(err)
	}
	deleteLog := filepath.Join(fakeJDK, "deletes.log")
	ktScript := "#!/bin/sh\n" +
		"for a in \"$@\"; do\n" +
		"  case \"$a\" in\n" +
		"    -list) echo 'keploy-mitm-deadbeef, Jan 1, 2026, trustedCertEntry,'; exit 0 ;;\n" +
		"    -exportcert) /bin/cat '" + certFile + "'; exit 0 ;;\n" +
		"    -delete) echo \"$*\" >> '" + deleteLog + "'; exit 0 ;;\n" +
		"  esac\n" +
		"done\n"
	if err := os.WriteFile(filepath.Join(binDir, "keytool"), []byte(ktScript), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("JAVA_HOME", fakeJDK)
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	useTempDir(t)

	removeLegacyWindowsJavaAliases(context.Background(), zap.NewNop(), persistedWindowsCA{})
	if b, err := os.ReadFile(deleteLog); err == nil && len(bytes.TrimSpace(b)) > 0 {
		t.Fatalf("non-Keploy cert under keploy-mitm-* alias was deleted: %q", string(b))
	}
}

// TestSweepLegacyJavaAlias_BoundedFailOpenAndMarker verifies that
// SweepLegacyJavaAlias enforces legacyCleanupTimeout on a hung keytool,
// records a single warning naming 'keploy ca clean', writes the once-per-user
// marker so a second run skips keytool completely, and does not write the
// marker when the caller context is already cancelled.
func TestSweepLegacyJavaAlias_BoundedFailOpenAndMarker(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake keytool wrapper uses POSIX shell")
	}
	setupFakeHungJDK := func(t *testing.T, markerDir string, sleepSec string) (callsFile string) {
		t.Helper()
		fakeJDK := t.TempDir()
		binDir := filepath.Join(fakeJDK, "bin")
		secDir := filepath.Join(fakeJDK, "lib", "security")
		if err := os.MkdirAll(binDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(secDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(secDir, "cacerts"), []byte("pkcs12-placeholder"), 0o600); err != nil {
			t.Fatal(err)
		}
		callsFile = filepath.Join(fakeJDK, "calls.log")
		ktScript := "#!/bin/sh\necho call >> '" + callsFile + "'\nexec /bin/sleep " + sleepSec + "\n"
		if err := os.WriteFile(filepath.Join(binDir, "keytool"), []byte(ktScript), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("JAVA_HOME", fakeJDK)
		t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
		useTempDir(t)
		origMarker := windowsLegacySweepMarkerDirFn
		windowsLegacySweepMarkerDirFn = func(*zap.Logger) string { return markerDir }
		t.Cleanup(func() { windowsLegacySweepMarkerDirFn = origMarker })
		swapWindowsLegacyKeyDir(t, filepath.Join(t.TempDir(), "Keploy", "ca"))
		return callsFile
	}

	t.Run("hung_keytool_is_bounded_warns_and_sets_marker", func(t *testing.T) {
		markerDir := t.TempDir()
		callsFile := setupFakeHungJDK(t, markerDir, "30")
		origTimeout := legacyCleanupTimeout
		legacyCleanupTimeout = 150 * time.Millisecond
		t.Cleanup(func() { legacyCleanupTimeout = origTimeout })

		core, logs := observer.New(zapcore.WarnLevel)
		start := time.Now()
		SweepLegacyJavaAlias(context.Background(), zap.New(core))
		if elapsed := time.Since(start); elapsed > 3*time.Second {
			t.Fatalf("SweepLegacyJavaAlias hung for %v despite %v timeout", elapsed, legacyCleanupTimeout)
		}
		if logs.Len() != 1 {
			t.Fatalf("warnings = %v, want 1 warning", logs.All())
		}
		step, _ := logs.All()[0].ContextMap()["next_step"].(string)
		if !strings.Contains(step, "keploy ca clean") {
			t.Fatalf("next_step = %q, want 'keploy ca clean'", step)
		}
		firstCalls, err := os.ReadFile(callsFile)
		if err != nil || len(bytes.TrimSpace(firstCalls)) == 0 {
			t.Fatalf("expected keytool to be invoked on first run (%v)", err)
		}

		// Second run must skip keytool completely via the marker.
		core2, logs2 := observer.New(zapcore.WarnLevel)
		SweepLegacyJavaAlias(context.Background(), zap.New(core2))
		afterCalls, _ := os.ReadFile(callsFile)
		if string(afterCalls) != string(firstCalls) || logs2.Len() != 0 {
			t.Fatalf("second SweepLegacyJavaAlias ran despite marker: calls=%q->%q warnings=%d", firstCalls, afterCalls, logs2.Len())
		}
	})

	t.Run("cancelled_context_does_not_write_java_marker", func(t *testing.T) {
		markerDir := t.TempDir()
		_ = setupFakeHungJDK(t, markerDir, "1")
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		SweepLegacyJavaAlias(ctx, zap.NewNop())
		if _, err := os.Stat(filepath.Join(markerDir, legacyJavaMarkerName)); !os.IsNotExist(err) {
			t.Fatalf("cancelled SweepLegacyJavaAlias unexpectedly wrote marker (%v)", err)
		}
	})
}

// TestStartSweepAndCaCleanKeepVendorRootNamedByCaCrt verifies that a non-Keploy
// or forged certificate planted in the user-writable %LOCALAPPDATA%\Keploy\ca\ca.crt
// is rejected by readPersistedWindowsCA and NEVER deleted from CurrentUser\Root
// or LocalMachine\Root by either an elevated startup sweep or `keploy ca clean`.
func TestStartSweepAndCaCleanKeepVendorRootNamedByCaCrt(t *testing.T) {
	type v1TBS struct {
		Raw                asn1.RawContent
		Version            int `asn1:"optional,explicit,default:0,tag:0"`
		SerialNumber       *big.Int
		SignatureAlgorithm pkix.AlgorithmIdentifier
		Issuer             asn1.RawValue
		Validity           asn1.RawValue
		Subject            asn1.RawValue
		PublicKey          asn1.RawValue
		UniqueID           asn1.BitString   `asn1:"optional,tag:1"`
		SubjectUniqueID    asn1.BitString   `asn1:"optional,tag:2"`
		Extensions         []pkix.Extension `asn1:"omitempty,optional,explicit,tag:3"`
	}
	type v1CertASN1 struct {
		TBS    asn1.RawValue
		SigAlg pkix.AlgorithmIdentifier
		Sig    asn1.BitString
	}

	buildV1SelfSigned := func(t *testing.T, cn string) []byte {
		t.Helper()
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		tmpl := &x509.Certificate{
			SerialNumber: big.NewInt(131),
			Subject:      pkix.Name{CommonName: cn},
			NotBefore:    time.Now().Add(-time.Hour),
			NotAfter:     time.Now().AddDate(10, 0, 0),
		}
		der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
		if err != nil {
			t.Fatal(err)
		}
		c, err := x509.ParseCertificate(der)
		if err != nil {
			t.Fatal(err)
		}
		var tbs v1TBS
		if _, err := asn1.Unmarshal(c.RawTBSCertificate, &tbs); err != nil {
			t.Fatal(err)
		}
		tbs.Raw = nil
		tbs.Version = 0
		tbs.Extensions = nil
		tbsDER, err := asn1.Marshal(tbs)
		if err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256(tbsDER)
		sig, err := ecdsa.SignASN1(rand.Reader, key, sum[:])
		if err != nil {
			t.Fatal(err)
		}
		out, err := asn1.Marshal(v1CertASN1{
			TBS:    asn1.RawValue{FullBytes: tbsDER},
			SigAlg: tbs.SignatureAlgorithm,
			Sig:    asn1.BitString{Bytes: sig, BitLength: len(sig) * 8},
		})
		if err != nil {
			t.Fatal(err)
		}
		p, err := x509.ParseCertificate(out)
		if err != nil {
			t.Fatalf("parse v1 cert: %v", err)
		}
		if p.Version != 1 || p.BasicConstraintsValid || p.IsCA {
			t.Fatalf("v1 cert shape: version=%d bcv=%v isCA=%v", p.Version, p.BasicConstraintsValid, p.IsCA)
		}
		if err := p.CheckSignatureFrom(p); err != nil {
			t.Fatalf("v1 cert self-signature: %v", err)
		}
		return out
	}

	buildOwnKeyOtherIssuer := func(t *testing.T, cn, issuerCN string) []byte {
		t.Helper()
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		tmpl := &x509.Certificate{
			SerialNumber:          big.NewInt(132),
			Subject:               pkix.Name{CommonName: cn},
			NotBefore:             time.Now().Add(-time.Hour),
			NotAfter:              time.Now().AddDate(10, 0, 0),
			IsCA:                  true,
			BasicConstraintsValid: true,
			KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		}
		parent := &x509.Certificate{
			Subject:               pkix.Name{CommonName: issuerCN},
			PublicKey:             &key.PublicKey,
			IsCA:                  true,
			BasicConstraintsValid: true,
			KeyUsage:              x509.KeyUsageCertSign,
		}
		der, err := x509.CreateCertificate(rand.Reader, tmpl, parent, &key.PublicKey, key)
		if err != nil {
			t.Fatal(err)
		}
		p, err := x509.ParseCertificate(der)
		if err != nil {
			t.Fatal(err)
		}
		if err := p.CheckSignatureFrom(p); err != nil {
			t.Fatalf("own-key other-issuer self-signature: %v", err)
		}
		return der
	}

	sandboxSweep := func(t *testing.T, certDER []byte) *rootStores {
		t.Helper()
		oldPaths := caStorePath
		caStorePath = []string{t.TempDir() + "/"}
		t.Cleanup(func() { caStorePath = oldPaths })
		useTempDir(t)

		dir := t.TempDir()
		certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: certDER})
		if err := os.WriteFile(filepath.Join(dir, caCertFileName), certPEM, 0o600); err != nil {
			t.Fatal(err)
		}
		markerDir := t.TempDir()
		origMarker := windowsLegacySweepMarkerDirFn
		windowsLegacySweepMarkerDirFn = func(*zap.Logger) string { return markerDir }
		t.Cleanup(func() { windowsLegacySweepMarkerDirFn = origMarker })
		swapWindowsLegacyKeyDir(t, dir)

		stores := &rootStores{held: map[winRootStore][][]byte{
			userRootStore:    {certDER},
			machineRootStore: {certDER},
		}}
		swapRootStores(t, stores, true)
		return stores
	}

	vendorDER := selfSignedDER(t, "Contoso Corp Root CA")
	v1DER := buildV1SelfSigned(t, caCNPrefix+"v1cert")
	ownKeyOtherIssuerDER := buildOwnKeyOtherIssuer(t, caCNPrefix+"subj", caCNPrefix+"other")

	// Also build a forged cert with a Keploy CN signed by a different key.
	subjectKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signerKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	forgedName := pkix.Name{CommonName: "Keploy MITM CA deadbeef"}
	forgedTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(101),
		Subject:               forgedName,
		Issuer:                forgedName,
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
	}
	forgedDER, err := x509.CreateCertificate(rand.Reader, forgedTmpl, forgedTmpl, &subjectKey.PublicKey, signerKey)
	if err != nil {
		t.Fatal(err)
	}

	rejected := []struct {
		name string
		der  []byte
	}{
		{"vendor_root", vendorDER},
		{"forged_ca", forgedDER},
		{"v1_self_signed_no_basic_constraints", v1DER},
		{"own_key_other_issuer", ownKeyOtherIssuerDER},
	}

	t.Run("readPersistedWindowsCA_rejects_vendor_and_forged_certs", func(t *testing.T) {
		for _, tc := range rejected {
			t.Run(tc.name, func(t *testing.T) {
				dir := t.TempDir()
				certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: tc.der})
				if err := os.WriteFile(filepath.Join(dir, caCertFileName), certPEM, 0o600); err != nil {
					t.Fatal(err)
				}
				got := readPersistedWindowsCA(dir)
				if got.hasFP || got.alias != "" {
					t.Fatalf("%s: readPersistedWindowsCA accepted non-Keploy cert: %+v", tc.name, got)
				}
			})
		}
	})

	t.Run("elevated_startup_sweep_keeps_vendor_root_named_by_ca_crt", func(t *testing.T) {
		for _, tc := range rejected {
			t.Run(tc.name, func(t *testing.T) {
				stores := sandboxSweep(t, tc.der)
				SweepLegacyCA(context.Background(), zap.NewNop(), false)
				if got := stores.held[machineRootStore]; len(got) != 1 || !bytes.Equal(got[0], tc.der) {
					t.Fatalf("elevated startup sweep deleted %s named by ca.crt: machine=%d", tc.name, len(got))
				}
				if got := stores.held[userRootStore]; len(got) != 1 || !bytes.Equal(got[0], tc.der) {
					t.Fatalf("startup sweep modified user root store for %s: user=%d", tc.name, len(got))
				}
			})
		}
	})

	t.Run("ca_clean_keeps_vendor_root_named_by_ca_crt", func(t *testing.T) {
		for _, tc := range rejected {
			t.Run(tc.name, func(t *testing.T) {
				stores := sandboxSweep(t, tc.der)
				SweepLegacyCAAggressive(context.Background(), zap.NewNop(), false)
				if got := stores.held[userRootStore]; len(got) != 1 || !bytes.Equal(got[0], tc.der) {
					t.Fatalf("keploy ca clean deleted %s from CurrentUser\\Root: user=%d", tc.name, len(got))
				}
				if got := stores.held[machineRootStore]; len(got) != 1 || !bytes.Equal(got[0], tc.der) {
					t.Fatalf("keploy ca clean deleted %s from LocalMachine\\Root: machine=%d", tc.name, len(got))
				}
			})
		}
	})
}

// TestSweepLegacyCAMidSweepCancelDoesNotWriteStartupMarker verifies that
// cancelling the parent context while a legacy store read is in flight aborts
// the sweep promptly and does NOT write the once-per-user startup marker.
func TestSweepLegacyCAMidSweepCancelDoesNotWriteStartupMarker(t *testing.T) {
	markerDir := t.TempDir()
	origMarker := windowsLegacySweepMarkerDirFn
	windowsLegacySweepMarkerDirFn = func(*zap.Logger) string { return markerDir }
	t.Cleanup(func() { windowsLegacySweepMarkerDirFn = origMarker })
	swapWindowsLegacyKeyDir(t, filepath.Join(t.TempDir(), "Keploy", "ca"))

	origTimeout := legacyCleanupTimeout
	legacyCleanupTimeout = 5 * time.Second
	t.Cleanup(func() { legacyCleanupTimeout = origTimeout })

	inRead := make(chan struct{})
	releaseRead := make(chan struct{})
	readExited := make(chan struct{})

	origRead := rootStoreCertsFn
	rootStoreCertsFn = func(winRootStore) ([][]byte, error) {
		defer close(readExited)
		select {
		case <-inRead:
		default:
			close(inRead)
		}
		<-releaseRead
		return nil, errNoWindowsStore
	}
	t.Cleanup(func() {
		rootStoreCertsFn = origRead
	})

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		SweepLegacyCA(ctx, zap.NewNop(), false)
	}()

	<-inRead
	cancel()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		close(releaseRead)
		t.Fatal("SweepLegacyCA did not return promptly after parent ctx cancel")
	}
	close(releaseRead)
	<-readExited
	if _, err := os.Stat(filepath.Join(markerDir, legacyStartupMarkerName)); !os.IsNotExist(err) {
		t.Fatalf("mid-sweep cancelled SweepLegacyCA unexpectedly wrote startup marker (%v)", err)
	}
}
