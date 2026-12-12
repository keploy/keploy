package user

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"

	"go.keploy.io/server/v3/config"
	"go.uber.org/zap"
)

// withMachineID makes the OS machine id raw (or err) for one test.
func withMachineID(t *testing.T, raw string, err error) {
	t.Helper()
	old := machineID
	machineID = func() (string, error) { return raw, err }
	t.Cleanup(func() { machineID = old })
}

func withHostName(t *testing.T, host string, err error) {
	t.Helper()
	old := hostName
	hostName = func() (string, error) { return host, err }
	t.Cleanup(func() { hostName = old })
}

func withReadBootID(t *testing.T, bootID string, err error) {
	t.Helper()
	old := readBootID
	readBootID = func() (string, error) { return bootID, err }
	t.Cleanup(func() { readBootID = old })
}

func setTempDirEnv(t *testing.T, dir string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Setenv("TMP", dir)
		t.Setenv("TEMP", dir)
	} else {
		t.Setenv("TMPDIR", dir)
	}
}

func clearProcessFallbackID() {
	processFallbackIDMu.Lock()
	processFallbackID = ""
	processFallbackIDMu.Unlock()
}

func makeReadOnlyHome(t *testing.T) string {
	t.Helper()
	home := withTempHome(t)
	// Blocking ~/.keploy with a regular file forces WriteKeployConfig to fail
	// reliably even when tests run as root inside a container.
	if err := os.WriteFile(filepath.Join(home, ".keploy"), []byte("unwritable"), 0o444); err != nil {
		t.Fatalf("plant .keploy blocker: %v", err)
	}
	return home
}

func assertNotHostnameOrStaticHash(t *testing.T, id, host string) {
	t.Helper()
	if len(id) != 64 {
		t.Fatalf("fallback id = %q (len %d), want 64-hex", id, len(id))
	}
	if _, err := hex.DecodeString(id); err != nil {
		t.Fatalf("fallback id %q is not valid hex: %v", id, err)
	}
	if id == installationID("") || id == installationID("keploy-fallback") {
		t.Fatalf("fallback id = %q, must not be a static constant hash", id)
	}
	if host != "" {
		rawSHA := sha256.Sum256([]byte(host))
		lowerSHA := sha256.Sum256([]byte(strings.ToLower(host)))
		for _, forbidden := range []string{
			installationID("hostname:" + host),
			installationID("hostname:" + strings.ToLower(host)),
			installationID(host),
			hex.EncodeToString(rawSHA[:]),
			hex.EncodeToString(lowerSHA[:]),
		} {
			if id == forbidden {
				t.Fatalf("fallback id %q matches unkeyed hostname hash for %q", id, host)
			}
		}
	}
}

func withTempHome(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if runtime.GOOS == "windows" {
		t.Setenv("HOMEDRIVE", "")
		t.Setenv("HOMEPATH", "")
		t.Setenv("USERPROFILE", dir)
	} else {
		t.Setenv("HOME", dir)
	}
	t.Setenv("KEPLOY_DISABLETELE", "")
	t.Setenv("DO_NOT_TRACK", "")
	processFallbackIDMu.Lock()
	processFallbackID = ""
	processFallbackIDMu.Unlock()
	t.Cleanup(func() {
		processFallbackIDMu.Lock()
		processFallbackID = ""
		processFallbackIDMu.Unlock()
	})
	return dir
}

// The installation id is the keyed hash of the OS machine id, never the id:
// the expected value is HMAC-SHA256("keploy") keyed by the id, computed
// apart (Python's hmac), which is what machineid.ProtectedID("keploy") gives.
func TestGetInstallationIDSendsAKeyedHashOfTheMachineID(t *testing.T) {
	const raw = "3f2c9a1b7d4e4c0f9a6b2d8e1c5f7a90"
	const want = "31b6af4fa06650c85cf7e197dd0398d0e1dc51a027362a36d87dec51c5aa0ee6"
	for _, tc := range []struct {
		name     string
		inDocker string
		raw      string
		err      error
		envID    string
		want     string
	}{
		{name: "a machine id is sent hashed", raw: raw, want: want},
		{name: "a container keploy started sends the host's id as given", inDocker: "true", raw: "container-id", envID: want, want: want},
		{name: "KEPLOY_INDOCKER other than true reads the machine", inDocker: "1", raw: raw, envID: "host-id", want: want},
	} {
		t.Run(tc.name, func(t *testing.T) {
			withTempHome(t)
			t.Setenv("KEPLOY_INDOCKER", tc.inDocker)
			t.Setenv("INSTALLATION_ID", tc.envID)
			withMachineID(t, tc.raw, tc.err)
			got, err := New(zap.NewNop(), nil).GetInstallationID(context.Background())
			if err != nil {
				t.Fatalf("GetInstallationID: %v", err)
			}
			if got != tc.want {
				t.Fatalf("GetInstallationID = %q, want %q", got, tc.want)
			}
		})
	}
}

// When machineid is unavailable or empty, or KEPLOY_INDOCKER=true has no
// INSTALLATION_ID, GetInstallationID persists and reuses a unique random 64-hex
// fallback ID in ~/.keploy/keploy.yaml instead of returning "" (unattributed)
// or the constant hash of "".
func TestGetInstallationIDPersistsFallbackWhenMachineIDUnavailable(t *testing.T) {
	emptyHash := installationID("")
	for _, tc := range []struct {
		name     string
		inDocker string
		raw      string
		err      error
	}{
		{name: "empty machine id", raw: ""},
		{name: "machine id error", raw: "", err: errors.New("no machine id")},
		{name: "container with no INSTALLATION_ID", inDocker: "true", raw: "container-id"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home1 := withTempHome(t)
			t.Setenv("KEPLOY_INDOCKER", tc.inDocker)
			t.Setenv("INSTALLATION_ID", "")
			withMachineID(t, tc.raw, tc.err)

			db := New(zap.NewNop(), nil)
			first, err := db.GetInstallationID(context.Background())
			if err != nil {
				t.Fatalf("first GetInstallationID: %v", err)
			}
			if len(first) != 64 {
				t.Fatalf("first fallback id = %q (len %d), want 64-hex", first, len(first))
			}
			if first == emptyHash {
				t.Fatalf("fallback id must not be HMAC of empty string (%q)", emptyHash)
			}
			// Verify persisted in ~/.keploy/keploy.yaml and stable across calls.
			if _, statErr := os.Stat(filepath.Join(home1, ".keploy", "keploy.yaml")); statErr != nil {
				t.Fatalf("expected persisted keploy.yaml: %v", statErr)
			}
			second, err := db.GetInstallationID(context.Background())
			if err != nil {
				t.Fatalf("second GetInstallationID: %v", err)
			}
			if second != first {
				t.Fatalf("second GetInstallationID = %q, want persisted %q", second, first)
			}

			// A distinct home directory receives a distinct fallback ID.
			withTempHome(t)
			other, err := db.GetInstallationID(context.Background())
			if err != nil {
				t.Fatalf("other home GetInstallationID: %v", err)
			}
			if len(other) != 64 || other == first {
				t.Fatalf("other home id = %q, want distinct 64-hex from %q", other, first)
			}
		})
	}
}

// Two machines get two ids, and one machine the same id on every run.
func TestInstallationIDNamesEachMachineApart(t *testing.T) {
	a, b := installationID("machine-a"), installationID("machine-b")
	if a == b {
		t.Fatalf("two machine ids gave one installation id %q", a)
	}
	if again := installationID("machine-a"); again != a {
		t.Fatalf("one machine id gave %q, then %q", a, again)
	}
	if len(a) != 64 {
		t.Fatalf("installation id %q is %d characters, want the 64 of a hex SHA-256", a, len(a))
	}
}

// LookupInstallationID gives the id GetInstallationID gives wherever that
// needs no new one, and writes nothing: where GetInstallationID would mint
// and persist a fallback id, it gives "" and leaves no keploy.yaml; once a
// fallback id is persisted, it gives that one.
func TestLookupInstallationIDNeverMintsOrWrites(t *testing.T) {
	const raw = "3f2c9a1b7d4e4c0f9a6b2d8e1c5f7a90"
	for _, tc := range []struct {
		name          string
		inDocker      string
		raw           string
		err           error
		envID         string
		needsFallback bool
	}{
		{name: "a machine id", raw: raw},
		{name: "a container keploy started, with the host's id", inDocker: "true", raw: "container-id", envID: "host-id"},
		{name: "empty machine id", raw: "", needsFallback: true},
		{name: "machine id error", err: errors.New("no machine id"), needsFallback: true},
		{name: "a container with no INSTALLATION_ID", inDocker: "true", raw: "container-id", needsFallback: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := withTempHome(t)
			t.Setenv("KEPLOY_INDOCKER", tc.inDocker)
			t.Setenv("INSTALLATION_ID", tc.envID)
			withMachineID(t, tc.raw, tc.err)
			db := New(zap.NewNop(), nil)
			keployYAML := filepath.Join(home, ".keploy", "keploy.yaml")

			looked := db.LookupInstallationID(context.Background())
			if _, err := os.Stat(keployYAML); !os.IsNotExist(err) {
				t.Fatalf("LookupInstallationID wrote %s (stat err=%v)", keployYAML, err)
			}
			if tc.needsFallback {
				if looked != "" {
					t.Fatalf("LookupInstallationID = %q with no id to find, want \"\"", looked)
				}
			}
			got, err := db.GetInstallationID(context.Background())
			if err != nil {
				t.Fatalf("GetInstallationID: %v", err)
			}
			if !tc.needsFallback && looked != got {
				t.Fatalf("LookupInstallationID = %q, GetInstallationID = %q: want the same id", looked, got)
			}
			if again := db.LookupInstallationID(context.Background()); again != got {
				t.Fatalf("after GetInstallationID gave %q, LookupInstallationID = %q", got, again)
			}
		})
	}
}

// Generic or missing hostnames return "" when ~/.keploy/keploy.yaml cannot be
// written, even when /proc/sys/kernel/random/boot_id and os.TempDir() are
// available.
func TestGetInstallationID_ReadOnlyHomeGenericHostReturnsEmpty(t *testing.T) {
	for _, tc := range []struct {
		name string
		host string
		err  error
	}{
		{name: "empty host", host: ""},
		{name: "whitespace host", host: "  \t "},
		{name: "localhost", host: "localhost"},
		{name: "uppercase localhost", host: "LOCALHOST"},
		{name: "localhost.localdomain", host: "localhost.localdomain"},
		{name: "mixed-case localhost.localdomain", host: "Localhost.Localdomain"},
		{name: "buildkitsandbox", host: "buildkitsandbox"},
		{name: "mixed-case buildkitsandbox", host: "BuildKitSandbox"},
		{name: "hostname lookup error", err: errors.New("hostname unavailable")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			makeReadOnlyHome(t)
			tmpDir := t.TempDir()
			setTempDirEnv(t, tmpDir)
			t.Setenv("KEPLOY_INDOCKER", "")
			t.Setenv("INSTALLATION_ID", "")
			withMachineID(t, "", errors.New("no machine id"))
			withHostName(t, tc.host, tc.err)
			withReadBootID(t, "11111111-2222-3333-4444-555555555555\n", nil)

			db := New(zap.NewNop(), nil)
			got, err := db.GetInstallationID(context.Background())
			if err != nil {
				t.Fatalf("GetInstallationID: %v", err)
			}
			if got != "" {
				t.Fatalf("GetInstallationID(%q) = %q, want empty", tc.host, got)
			}
			if looked := db.LookupInstallationID(context.Background()); looked != "" {
				t.Fatalf("LookupInstallationID(%q) = %q, want empty", tc.host, looked)
			}
			tempFile := filepath.Join(tmpDir, fmt.Sprintf("keploy-installation-id-%d", os.Geteuid()))
			if _, statErr := os.Lstat(tempFile); !os.IsNotExist(statErr) {
				t.Fatalf("generic host created temp fallback file %s (stat err=%v)", tempFile, statErr)
			}
		})
	}
}

// When ~/.keploy/keploy.yaml cannot be written and boot_id is present,
// GetInstallationID computes a boot-scoped random-keyed HMAC over the
// lowercased hostname without writing to disk.
func TestGetInstallationID_ReadOnlyHomeBootIDFallback(t *testing.T) {
	const (
		host    = "ip-10-20-30-40"
		bootID1 = "11111111-2222-3333-4444-555555555555"
		bootID2 = "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"
	)
	makeReadOnlyHome(t)
	tmpBlocker := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(tmpBlocker, []byte("unwritable"), 0o444); err != nil {
		t.Fatalf("plant tmp blocker: %v", err)
	}
	setTempDirEnv(t, tmpBlocker)
	t.Setenv("KEPLOY_INDOCKER", "")
	t.Setenv("INSTALLATION_ID", "")
	withMachineID(t, "", errors.New("no machine id"))
	withHostName(t, host, nil)
	withReadBootID(t, bootID1+"\n", nil)

	db := New(zap.NewNop(), nil)
	if before := db.LookupInstallationID(context.Background()); before != "" {
		t.Fatalf("LookupInstallationID before GetInstallationID = %q, want empty", before)
	}
	first, err := db.GetInstallationID(context.Background())
	if err != nil {
		t.Fatalf("first GetInstallationID: %v", err)
	}
	assertNotHostnameOrStaticHash(t, first, host)

	wantMac := hmac.New(sha256.New, []byte(bootID1))
	wantMac.Write([]byte("keploy-installation-id:" + host))
	want := hex.EncodeToString(wantMac.Sum(nil))
	if first != want {
		t.Fatalf("boot_id fallback = %q, want %q", first, want)
	}
	if looked := db.LookupInstallationID(context.Background()); looked != first {
		t.Fatalf("LookupInstallationID after GetInstallationID = %q, want %q", looked, first)
	}

	// Clearing the in-process cache simulates another process in the same pod:
	// with the same boot_id and case-variant hostname it converges to the same ID.
	clearProcessFallbackID()
	withHostName(t, strings.ToUpper(host), nil)
	sameBoot, err := db.GetInstallationID(context.Background())
	if err != nil {
		t.Fatalf("same-boot GetInstallationID: %v", err)
	}
	if sameBoot != first {
		t.Fatalf("same boot_id gave %q, want %q", sameBoot, first)
	}

	// A different boot_id produces a different installation ID.
	clearProcessFallbackID()
	withHostName(t, host, nil)
	withReadBootID(t, bootID2, nil)
	otherBoot, err := db.GetInstallationID(context.Background())
	if err != nil {
		t.Fatalf("other-boot GetInstallationID: %v", err)
	}
	assertNotHostnameOrStaticHash(t, otherBoot, host)
	if otherBoot == first {
		t.Fatalf("different boot_id gave identical id %q, want distinct id", otherBoot)
	}
}

// When ~/.keploy/keploy.yaml cannot be written and boot_id is missing or empty,
// GetInstallationID persists a random 64-hex ID in os.TempDir() so separate
// calls and concurrent callers converge to the same ID.
func TestGetInstallationID_ReadOnlyHomeTempDirFallback(t *testing.T) {
	for _, tc := range []struct {
		name    string
		bootID  string
		bootErr error
	}{
		{name: "missing boot_id", bootErr: os.ErrNotExist},
		{name: "empty boot_id", bootID: "  \n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const host = "ip-10-20-30-40"
			makeReadOnlyHome(t)
			tmpDir := t.TempDir()
			setTempDirEnv(t, tmpDir)
			t.Setenv("KEPLOY_INDOCKER", "")
			t.Setenv("INSTALLATION_ID", "")
			withMachineID(t, "", errors.New("no machine id"))
			withHostName(t, host, nil)
			withReadBootID(t, tc.bootID, tc.bootErr)

			db := New(zap.NewNop(), nil)
			first, err := db.GetInstallationID(context.Background())
			if err != nil {
				t.Fatalf("first GetInstallationID: %v", err)
			}
			assertNotHostnameOrStaticHash(t, first, host)

			tempFile := filepath.Join(tmpDir, fmt.Sprintf("keploy-installation-id-%d", os.Geteuid()))
			info, statErr := os.Lstat(tempFile)
			if statErr != nil {
				t.Fatalf("lstat temp fallback file: %v", statErr)
			}
			if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
				t.Fatalf("temp fallback file mode = %04o, want 0600", info.Mode().Perm())
			}

			// Clearing the in-process cache must read back the exact same persisted ID.
			clearProcessFallbackID()
			second, err := db.GetInstallationID(context.Background())
			if err != nil {
				t.Fatalf("second GetInstallationID: %v", err)
			}
			if second != first {
				t.Fatalf("second GetInstallationID = %q, want persisted %q", second, first)
			}
		})
	}

	t.Run("concurrent callers converge on one temp file id", func(t *testing.T) {
		const host = "ip-10-20-30-40"
		makeReadOnlyHome(t)
		tmpDir := t.TempDir()
		setTempDirEnv(t, tmpDir)
		t.Setenv("KEPLOY_INDOCKER", "")
		t.Setenv("INSTALLATION_ID", "")
		withMachineID(t, "", errors.New("no machine id"))
		withHostName(t, host, nil)
		withReadBootID(t, "", os.ErrNotExist)

		const workers = 8
		results := make([]string, workers)
		start := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(workers)
		for i := range workers {
			go func(idx int) {
				defer wg.Done()
				<-start
				results[idx] = tempFallbackInstallationID(randomInstallationID())
			}(i)
		}
		close(start)
		wg.Wait()

		first := results[0]
		assertNotHostnameOrStaticHash(t, first, host)
		for i, got := range results {
			if got != first {
				t.Fatalf("worker %d got %q, want %q", i, got, first)
			}
		}
	})

	t.Run("refuses symlink in tempdir and falls back to memory", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("symlink creation requires elevated privileges on Windows")
		}
		const host = "ip-10-20-30-40"
		attackerID := strings.Repeat("a", 64)
		makeReadOnlyHome(t)
		tmpDir := t.TempDir()
		setTempDirEnv(t, tmpDir)
		canary := filepath.Join(t.TempDir(), "canary")
		if err := os.WriteFile(canary, []byte(attackerID+"\n"), 0o600); err != nil {
			t.Fatalf("write canary: %v", err)
		}
		link := filepath.Join(tmpDir, fmt.Sprintf("keploy-installation-id-%d", os.Geteuid()))
		if err := os.Symlink(canary, link); err != nil {
			t.Fatalf("symlink: %v", err)
		}
		t.Setenv("KEPLOY_INDOCKER", "")
		t.Setenv("INSTALLATION_ID", "")
		withMachineID(t, "", errors.New("no machine id"))
		withHostName(t, host, nil)
		withReadBootID(t, "", os.ErrNotExist)

		if got := readTempInstallationID(link); got != "" {
			t.Fatalf("readTempInstallationID(symlink) = %q, want empty", got)
		}
		got, err := New(zap.NewNop(), nil).GetInstallationID(context.Background())
		if err != nil {
			t.Fatalf("GetInstallationID: %v", err)
		}
		assertNotHostnameOrStaticHash(t, got, host)
		if got == attackerID {
			t.Fatalf("GetInstallationID adopted symlink target id %q", got)
		}
		raw, err := os.ReadFile(canary)
		if err != nil {
			t.Fatalf("read canary: %v", err)
		}
		if string(raw) != attackerID+"\n" {
			t.Fatalf("canary overwritten through symlink: %q", string(raw))
		}
	})

	t.Run("refuses 0644 temp file and falls back to memory", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("POSIX file mode bits are not enforced on Windows")
		}
		const host = "ip-10-20-30-40"
		attackerID := strings.Repeat("b", 64)
		makeReadOnlyHome(t)
		tmpDir := t.TempDir()
		setTempDirEnv(t, tmpDir)
		path := filepath.Join(tmpDir, fmt.Sprintf("keploy-installation-id-%d", os.Geteuid()))
		if err := os.WriteFile(path, []byte(attackerID+"\n"), 0o644); err != nil {
			t.Fatalf("write 0644 file: %v", err)
		}
		if err := os.Chmod(path, 0o644); err != nil {
			t.Fatalf("chmod 0644: %v", err)
		}
		t.Setenv("KEPLOY_INDOCKER", "")
		t.Setenv("INSTALLATION_ID", "")
		withMachineID(t, "", errors.New("no machine id"))
		withHostName(t, host, nil)
		withReadBootID(t, "", os.ErrNotExist)

		if got := readTempInstallationID(path); got != "" {
			t.Fatalf("readTempInstallationID(0644) = %q, want empty", got)
		}
		got, err := New(zap.NewNop(), nil).GetInstallationID(context.Background())
		if err != nil {
			t.Fatalf("GetInstallationID: %v", err)
		}
		assertNotHostnameOrStaticHash(t, got, host)
		if got == attackerID {
			t.Fatalf("GetInstallationID adopted 0644 temp file id %q", got)
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read 0644 file: %v", err)
		}
		if string(raw) != attackerID+"\n" {
			t.Fatalf("pre-existing 0644 file was modified: %q", string(raw))
		}
	})
}

// When ~/.keploy/keploy.yaml, boot_id, and os.TempDir() are all unavailable,
// GetInstallationID caches a random 64-hex fallback ID in memory for the life
// of the process and never derives an unkeyed hostname hash.
func TestGetInstallationID_ReadOnlyHomeUsesRandomProcessFallback(t *testing.T) {
	const host = "ip-10-20-30-40"
	makeReadOnlyHome(t)
	tmpBlocker := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(tmpBlocker, []byte("unwritable"), 0o444); err != nil {
		t.Fatalf("plant tmp blocker: %v", err)
	}
	setTempDirEnv(t, tmpBlocker)
	t.Setenv("KEPLOY_INDOCKER", "")
	t.Setenv("INSTALLATION_ID", "")
	withMachineID(t, "", errors.New("no machine id"))
	withHostName(t, host, nil)
	withReadBootID(t, "", os.ErrNotExist)
	db := New(zap.NewNop(), nil)

	if before := db.LookupInstallationID(context.Background()); before != "" {
		t.Fatalf("LookupInstallationID before GetInstallationID = %q, want empty", before)
	}
	first, err := db.GetInstallationID(context.Background())
	if err != nil {
		t.Fatalf("first GetInstallationID: %v", err)
	}
	assertNotHostnameOrStaticHash(t, first, host)

	// Within the same process, repeated GetInstallationID and LookupInstallationID
	// calls must return the same cached random fallback ID.
	again, err := db.GetInstallationID(context.Background())
	if err != nil {
		t.Fatalf("repeated GetInstallationID: %v", err)
	}
	if again != first {
		t.Fatalf("repeated GetInstallationID = %q, want cached %q", again, first)
	}
	if looked := db.LookupInstallationID(context.Background()); looked != first {
		t.Fatalf("LookupInstallationID after read-only GetInstallationID = %q, want %q", looked, first)
	}

	// Simulate a second process when neither boot_id nor TempDir is available:
	// it mints a fresh random ID rather than a deterministic hostname hash.
	clearProcessFallbackID()
	second, err := db.GetInstallationID(context.Background())
	if err != nil {
		t.Fatalf("second process GetInstallationID: %v", err)
	}
	assertNotHostnameOrStaticHash(t, second, host)
	if second == first {
		t.Fatalf("second process got identical fallback id %q, want distinct random id", second)
	}
}

func runReadOnlyFallbackSubprocess(t *testing.T, mode, host, homeDir, tmpDir string) string {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.v", "-test.run=^TestReadOnlyFallbackSubprocessHelper$")
	env := make([]string, 0, len(os.Environ())+14)
	for _, kv := range os.Environ() {
		key, _, _ := strings.Cut(kv, "=")
		switch key {
		case "HOME", "USERPROFILE", "HOMEDRIVE", "HOMEPATH",
			"TMPDIR", "TMP", "TEMP",
			"KEPLOY_INDOCKER", "INSTALLATION_ID",
			"KEPLOY_DISABLETELE", "DO_NOT_TRACK",
			"KEPLOY_TEST_READONLY_SUBPROCESS", "KEPLOY_TEST_READONLY_HOST":
			continue
		}
		env = append(env, kv)
	}
	env = append(env,
		"HOME="+homeDir,
		"USERPROFILE="+homeDir,
		"HOMEDRIVE=",
		"HOMEPATH=",
		"TMPDIR="+tmpDir,
		"TMP="+tmpDir,
		"TEMP="+tmpDir,
		"KEPLOY_INDOCKER=",
		"INSTALLATION_ID=",
		"KEPLOY_DISABLETELE=",
		"DO_NOT_TRACK=",
		"KEPLOY_TEST_READONLY_SUBPROCESS="+mode,
		"KEPLOY_TEST_READONLY_HOST="+host,
	)
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("subprocess failed (%v):\n%s", err, string(out))
	}
	for _, line := range strings.Split(string(out), "\n") {
		if id, ok := strings.CutPrefix(strings.TrimSpace(line), "READONLY_ID="); ok {
			return id
		}
	}
	t.Fatalf("subprocess did not emit READONLY_ID:\n%s", string(out))
	return ""
}

func TestReadOnlyFallbackSubprocessHelper(t *testing.T) {
	mode := os.Getenv("KEPLOY_TEST_READONLY_SUBPROCESS")
	if mode == "" {
		return
	}
	if host := os.Getenv("KEPLOY_TEST_READONLY_HOST"); host != "" {
		withHostName(t, host, nil)
	}
	withMachineID(t, "", errors.New("no machine id"))
	if mode == "tempdir" {
		withReadBootID(t, "", os.ErrNotExist)
	}
	id, err := New(zap.NewNop(), nil).GetInstallationID(context.Background())
	if err != nil {
		t.Fatalf("GetInstallationID: %v", err)
	}
	fmt.Printf("READONLY_ID=%s\n", id)
}

func TestGetInstallationID_ReadOnlyHomeStableAcrossTwoOSProcesses(t *testing.T) {
	const host = "ip-10-20-30-40"

	t.Run("boot_id", func(t *testing.T) {
		raw, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
		if err != nil || strings.TrimSpace(string(raw)) == "" {
			t.Skip("requires readable /proc/sys/kernel/random/boot_id")
		}
		homeDir := t.TempDir()
		if err := os.WriteFile(filepath.Join(homeDir, ".keploy"), []byte("unwritable"), 0o444); err != nil {
			t.Fatalf("plant .keploy blocker: %v", err)
		}
		tmpBlocker := filepath.Join(t.TempDir(), "not-a-dir")
		if err := os.WriteFile(tmpBlocker, []byte("unwritable"), 0o444); err != nil {
			t.Fatalf("plant tmp blocker: %v", err)
		}

		id1 := runReadOnlyFallbackSubprocess(t, "boot_id", host, homeDir, tmpBlocker)
		id2 := runReadOnlyFallbackSubprocess(t, "boot_id", host, homeDir, tmpBlocker)
		assertNotHostnameOrStaticHash(t, id1, host)
		if id1 != id2 {
			t.Fatalf("two OS processes diverged under boot_id: %q vs %q", id1, id2)
		}
	})

	t.Run("tempdir", func(t *testing.T) {
		homeDir := t.TempDir()
		if err := os.WriteFile(filepath.Join(homeDir, ".keploy"), []byte("unwritable"), 0o444); err != nil {
			t.Fatalf("plant .keploy blocker: %v", err)
		}
		sharedTmp := t.TempDir()

		id1 := runReadOnlyFallbackSubprocess(t, "tempdir", host, homeDir, sharedTmp)
		id2 := runReadOnlyFallbackSubprocess(t, "tempdir", host, homeDir, sharedTmp)
		assertNotHostnameOrStaticHash(t, id1, host)
		if id1 != id2 {
			t.Fatalf("two OS processes diverged under tempdir: %q vs %q", id1, id2)
		}
	})

	t.Run("generic_host_returns_empty", func(t *testing.T) {
		homeDir := t.TempDir()
		if err := os.WriteFile(filepath.Join(homeDir, ".keploy"), []byte("unwritable"), 0o444); err != nil {
			t.Fatalf("plant .keploy blocker: %v", err)
		}
		sharedTmp := t.TempDir()
		if got := runReadOnlyFallbackSubprocess(t, "boot_id", "localhost", homeDir, sharedTmp); got != "" {
			t.Fatalf("generic host subprocess returned %q, want empty", got)
		}
	})
}

func TestWriteKeployConfigAndFallbackEnforceOwnerOnlyHomeDir(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX directory permission modes")
	}

	t.Run("fresh-home-creates-0700-dir-and-0600-file", func(t *testing.T) {
		home := withTempHome(t)
		t.Setenv("KEPLOY_INDOCKER", "true")
		t.Setenv("INSTALLATION_ID", "")
		withMachineID(t, "", errors.New("no machine id"))

		id, err := New(zap.NewNop(), nil).GetInstallationID(context.Background())
		if err != nil {
			t.Fatalf("GetInstallationID: %v", err)
		}
		if len(id) != 64 {
			t.Fatalf("fallback id = %q (len %d), want 64-hex", id, len(id))
		}
		dirInfo, err := os.Lstat(filepath.Join(home, ".keploy"))
		if err != nil {
			t.Fatalf("lstat ~/.keploy: %v", err)
		}
		if got := dirInfo.Mode().Perm(); got != 0o700 {
			t.Fatalf("~/.keploy mode = %04o, want 0700", got)
		}
		fileInfo, err := os.Lstat(filepath.Join(home, ".keploy", "keploy.yaml"))
		if err != nil {
			t.Fatalf("lstat keploy.yaml: %v", err)
		}
		if got := fileInfo.Mode().Perm(); got != 0o600 {
			t.Fatalf("keploy.yaml mode = %04o, want 0600", got)
		}
	})

	t.Run("tightens-existing-0755-dir-to-0700", func(t *testing.T) {
		home := withTempHome(t)
		dir := filepath.Join(home, ".keploy")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		if err := os.Chmod(dir, 0o755); err != nil {
			t.Fatalf("chmod: %v", err)
		}
		if err := New(zap.NewNop(), nil).WriteKeployConfig(&KeployConfig{InstallationID: "abc"}); err != nil {
			t.Fatalf("WriteKeployConfig: %v", err)
		}
		dirInfo, err := os.Lstat(dir)
		if err != nil {
			t.Fatalf("lstat ~/.keploy: %v", err)
		}
		if got := dirInfo.Mode().Perm(); got != 0o700 {
			t.Fatalf("~/.keploy mode after WriteKeployConfig = %04o, want 0700", got)
		}
	})

	t.Run("readonly-0555-tightens-to-0500-without-adding-write-bit", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root ignores directory write bits")
		}
		home := withTempHome(t)
		dir := filepath.Join(home, ".keploy")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		if err := os.Chmod(dir, 0o555); err != nil {
			t.Fatalf("chmod 0555: %v", err)
		}
		t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })

		err := New(zap.NewNop(), nil).WriteKeployConfig(&KeployConfig{InstallationID: "abc"})
		if err == nil {
			t.Fatal("WriteKeployConfig succeeded on read-only 0555 ~/.keploy, want error")
		}
		dirInfo, statErr := os.Lstat(dir)
		if statErr != nil {
			t.Fatalf("lstat ~/.keploy: %v", statErr)
		}
		if got := dirInfo.Mode().Perm(); got != 0o500 {
			t.Fatalf("read-only ~/.keploy mode = %04o, want 0500", got)
		}
	})

	t.Run("refuses-symlinked-keploy-home-dir-without-chmod-or-write", func(t *testing.T) {
		home := withTempHome(t)
		target := t.TempDir()
		if err := os.Chmod(target, 0o755); err != nil {
			t.Fatalf("chmod target: %v", err)
		}
		link := filepath.Join(home, ".keploy")
		if err := os.Symlink(target, link); err != nil {
			t.Fatalf("symlink: %v", err)
		}
		err := New(zap.NewNop(), nil).WriteKeployConfig(&KeployConfig{InstallationID: "abc"})
		if err == nil {
			t.Fatal("WriteKeployConfig succeeded through symlinked ~/.keploy, want refusal")
		}
		targetInfo, statErr := os.Lstat(target)
		if statErr != nil {
			t.Fatalf("lstat target: %v", statErr)
		}
		if got := targetInfo.Mode().Perm(); got != 0o755 {
			t.Fatalf("symlink target mode changed to %04o, want 0755 untouched", got)
		}
		if _, statErr := os.Lstat(filepath.Join(target, "keploy.yaml")); !os.IsNotExist(statErr) {
			t.Fatalf("WriteKeployConfig wrote keploy.yaml through symlink into target (stat err=%v)", statErr)
		}
	})

	t.Run("refuses-symlinked-keploy-yaml", func(t *testing.T) {
		home := withTempHome(t)
		dir := filepath.Join(home, ".keploy")
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		canary := filepath.Join(t.TempDir(), "canary.yaml")
		if err := os.WriteFile(canary, []byte("untouched\n"), 0o644); err != nil {
			t.Fatalf("write canary: %v", err)
		}
		if err := os.Symlink(canary, filepath.Join(dir, "keploy.yaml")); err != nil {
			t.Fatalf("symlink: %v", err)
		}
		err := New(zap.NewNop(), nil).WriteKeployConfig(&KeployConfig{InstallationID: "abc"})
		if err == nil {
			t.Fatal("WriteKeployConfig succeeded through symlinked keploy.yaml, want refusal")
		}
		got, readErr := os.ReadFile(canary)
		if readErr != nil {
			t.Fatalf("read canary: %v", readErr)
		}
		if string(got) != "untouched\n" {
			t.Fatalf("canary overwritten through symlink: %q", string(got))
		}
	})
}

func TestGetInstallationIDNeverWritesFallbackWhenTelemetryOff(t *testing.T) {
	cases := []struct {
		name string
		cfg  *config.Config
		env  map[string]string
	}{
		{name: "cfg.DisableTele", cfg: &config.Config{DisableTele: true}},
		{name: "KEPLOY_DISABLETELE with nil cfg", env: map[string]string{"KEPLOY_DISABLETELE": "true"}},
		{name: "KEPLOY_DISABLETELE with default cfg", cfg: config.New(), env: map[string]string{"KEPLOY_DISABLETELE": "true"}},
		{name: "DO_NOT_TRACK=1 with nil cfg", env: map[string]string{"DO_NOT_TRACK": "1"}},
		{name: "DO_NOT_TRACK=true with default cfg", cfg: config.New(), env: map[string]string{"DO_NOT_TRACK": "true"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			home := withTempHome(t)
			t.Setenv("KEPLOY_INDOCKER", "true")
			t.Setenv("INSTALLATION_ID", "")
			withMachineID(t, "", errors.New("no machine id"))
			for k, v := range tc.env {
				t.Setenv(k, v)
			}

			got, err := New(zap.NewNop(), tc.cfg).GetInstallationID(context.Background())
			if err != nil {
				t.Fatalf("GetInstallationID: %v", err)
			}
			if got != "" {
				t.Fatalf("GetInstallationID while telemetry off = %q, want empty", got)
			}
			if _, statErr := os.Lstat(filepath.Join(home, ".keploy")); !os.IsNotExist(statErr) {
				t.Fatalf("GetInstallationID while telemetry off created ~/.keploy (stat err=%v)", statErr)
			}
		})
	}
}
