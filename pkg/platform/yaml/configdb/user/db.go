// Package user provides functionality for working with keploy user configs like installation id.
package user

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/denisbrodbeck/machineid"
	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/utils"
	"go.uber.org/zap"
	"gopkg.in/yaml.v2"
	yamlLib "gopkg.in/yaml.v3"
)

type KeployConfig struct {
	UpdatePrompt   string `yaml:"updatePrompt" json:"updatePrompt"`
	InstallationID string `yaml:"installationID,omitempty" json:"installationID,omitempty"`
}

type Db struct {
	logger *zap.Logger
	cfg    *config.Config
}

func HomeDir() string {
	configFolder := "/.keploy"
	if runtime.GOOS == "windows" {
		home := os.Getenv("HOMEDRIVE") + os.Getenv("HOMEPATH")
		if home == "" {
			home = os.Getenv("USERPROFILE")
		}
		return home + configFolder
	}
	return os.Getenv("HOME") + configFolder
}

func (db *Db) ReadKeployConfig() (*KeployConfig, error) {
	path := HomeDir() + "/keploy.yaml"
	content, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	// Decode the yaml file
	var data KeployConfig
	err = yaml.Unmarshal(content, &data)
	if err != nil {
		utils.LogError(db.logger, err, "failed to unmarshal keploy.yaml")
		return nil, err
	}
	return &data, nil
}

func (db *Db) WriteKeployConfig(data *KeployConfig) error {
	// Open keploy.yaml in ~/.keploy made as EnsureHomeDir makes it (owner-only
	// 0700, not a symlink, handed back to the invoking user under sudo),
	// relative to that directory's handle on Unix.
	file, err := openKeployConfig(HomeDir(), "keploy.yaml")
	if err != nil {
		return err
	}
	defer func() {
		if err := file.Close(); err != nil && db != nil && db.logger != nil {
			db.logger.Error("failed to close file", zap.Error(err))
		}
	}()
	updatedData, err := yamlLib.Marshal(data)
	if err != nil {
		return err
	}
	// Truncate the file before writing to it.
	err = file.Truncate(0)
	if err != nil {
		return err
	}
	_, err = file.Write(updatedData)
	if err != nil {
		return err
	}
	return nil
}

func New(logger *zap.Logger, cfg *config.Config) *Db {
	return &Db{
		logger: logger,
		cfg:    cfg,
	}
}

// machineID reads the OS machine id (/etc/machine-id, IOPlatformUUID,
// MachineGuid). A variable so tests can give one.
var machineID = machineid.ID

// hostName reads the OS hostname for read-only fallback checks. A variable so
// tests can give one.
var hostName = os.Hostname

// readBootID reads the per-boot kernel random UUID on Linux. A variable so
// tests can substitute or disable it.
var readBootID = func() (string, error) {
	b, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// installationAppID keys the installation id to keploy (installationID).
const installationAppID = "keploy"

// processFallbackIDMu guards processFallbackID when neither machineid nor a
// writable ~/.keploy/keploy.yaml is available (for example, a read-only
// container filesystem).
var (
	processFallbackIDMu sync.Mutex
	processFallbackID   string
)

// DoNotTrack reports whether the cross-tool DO_NOT_TRACK environment variable
// (consoledonottrack.com) opts out of telemetry. Any value other than "", "0",
// "false", "no", or "off" (case-insensitive) disables telemetry.
func DoNotTrack() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("DO_NOT_TRACK"))) {
	case "", "0", "false", "no", "off":
		return false
	}
	return true
}

func (db *Db) telemetryDisabled() bool {
	if db != nil && db.cfg != nil && db.cfg.DisableTele {
		return true
	}
	if DoNotTrack() {
		return true
	}
	if v, err := strconv.ParseBool(strings.TrimSpace(os.Getenv("KEPLOY_DISABLETELE"))); err == nil && v {
		return true
	}
	return false
}

// GetInstallationID returns this machine's installation id: a keyed hash of
// the OS machine id, never the id itself, which systemd says must not leave
// the machine (machine-id(5)). In a container keploy started (KEPLOY_INDOCKER),
// it uses the INSTALLATION_ID the host keploy passed when present. When neither
// a host-passed ID nor an OS machine id is available (containers, CI runners
// without /etc/machine-id, or restricted environments), it loads or persists a
// randomly generated 64-hex fallback ID in ~/.keploy/keploy.yaml. When
// telemetry is disabled (cfg.DisableTele, KEPLOY_DISABLETELE, or DO_NOT_TRACK),
// it returns "" without minting or writing ~/.keploy/keploy.yaml. If the home
// directory is read-only and keploy.yaml cannot be written, generic/empty
// hostnames return ""; otherwise it derives a boot-scoped random-keyed HMAC
// from /proc/sys/kernel/random/boot_id, falls back to an atomically persisted
// random ID in os.TempDir(), and finally retains a random ID in memory.
func (db *Db) GetInstallationID(ctx context.Context) (string, error) {
	if db.telemetryDisabled() {
		return "", nil
	}
	if id := db.LookupInstallationID(ctx); id != "" {
		return id, nil
	}
	return db.fallbackInstallationID(), nil
}

// LookupInstallationID is the id GetInstallationID returns wherever that
// needs no new id: the host keploy's (KEPLOY_INDOCKER), the machine's, or a
// fallback id this home or this process already holds. It never creates or
// writes one: it returns "" where GetInstallationID would mint a fallback id.
// For a caller that labels an event of a command that may not have run (its
// --help, a flag cobra refused), where GetInstallationID would persist a
// fallback id in an image built with that command.
func (db *Db) LookupInstallationID(_ context.Context) string {
	if os.Getenv("KEPLOY_INDOCKER") == "true" {
		if id := strings.TrimSpace(os.Getenv("INSTALLATION_ID")); id != "" {
			return id
		}
		return db.heldFallbackInstallationID()
	}
	raw, err := machineID()
	if err == nil && strings.TrimSpace(raw) != "" {
		return installationID(raw)
	}
	if err != nil && db.logger != nil {
		db.logger.Debug("failed to get machine id; using persisted fallback installation id", zap.Error(err))
	}
	return db.heldFallbackInstallationID()
}

// heldFallbackInstallationID is the fallback id ~/.keploy/keploy.yaml holds,
// else the one this process holds where it could not persist its own; "" when
// there is neither.
func (db *Db) heldFallbackInstallationID() string {
	if cfg, err := db.ReadKeployConfig(); err == nil && cfg != nil {
		if id := strings.TrimSpace(cfg.InstallationID); id != "" {
			return id
		}
	}
	processFallbackIDMu.Lock()
	defer processFallbackIDMu.Unlock()
	return processFallbackID
}

// fallbackInstallationID returns a persisted random 64-hex installation ID from
// ~/.keploy/keploy.yaml, creating and saving one on first call. If writing
// keploy.yaml fails (for example in a readOnlyRootFilesystem pod or --read-only
// container), generic/empty hostnames return ""; otherwise it uses a
// boot-scoped random-keyed HMAC, then an atomically persisted random ID under
// os.TempDir(), and finally a process-scoped random ID cached in memory.
func (db *Db) fallbackInstallationID() string {
	if id := db.heldFallbackInstallationID(); id != "" {
		return id
	}
	id := randomInstallationID()
	cfg, err := db.ReadKeployConfig()
	if err != nil || cfg == nil {
		cfg = &KeployConfig{}
	}
	cfg.InstallationID = id
	if err := db.WriteKeployConfig(cfg); err == nil {
		return id
	} else if db.logger != nil {
		db.logger.Debug("failed to persist fallback installation id; using read-only fallback", zap.Error(err))
	}
	fallback := readOnlyFallbackInstallationID(id)
	if fallback == "" {
		return ""
	}
	processFallbackIDMu.Lock()
	defer processFallbackIDMu.Unlock()
	if processFallbackID == "" {
		processFallbackID = fallback
	}
	return processFallbackID
}

// readOnlyFallbackInstallationID produces a non-guessable, cross-process
// stable 64-hex installation ID when ~/.keploy/keploy.yaml cannot be written.
// Generic or missing hostnames ("", "localhost", "localhost.localdomain",
// "buildkitsandbox") return "". Otherwise it tries:
//  1. HMAC-SHA256 keyed by /proc/sys/kernel/random/boot_id over the
//     lowercased hostname (random per boot, stable across processes without
//     disk writes);
//  2. an atomically persisted random 64-hex ID file under os.TempDir();
//  3. the caller-supplied random candidate cached in memory for this process.
func readOnlyFallbackInstallationID(candidate string) string {
	host, err := hostName()
	if err != nil {
		return ""
	}
	host = strings.TrimSpace(host)
	if isGenericHostname(host) {
		return ""
	}
	if bootID, err := readBootID(); err == nil {
		if trimmedBootID := strings.TrimSpace(bootID); trimmedBootID != "" {
			return bootScopedInstallationID(trimmedBootID, host)
		}
	}
	if persisted := tempFallbackInstallationID(candidate); persisted != "" {
		return persisted
	}
	return candidate
}

func isGenericHostname(host string) bool {
	return host == "" ||
		strings.EqualFold(host, "localhost") ||
		strings.EqualFold(host, "localhost.localdomain") ||
		strings.EqualFold(host, "buildkitsandbox")
}

func bootScopedInstallationID(bootID, host string) string {
	mac := hmac.New(sha256.New, []byte(bootID))
	mac.Write([]byte("keploy-installation-id:" + strings.ToLower(host)))
	return hex.EncodeToString(mac.Sum(nil))
}

func isValidInstallationID(s string) bool {
	if len(s) != 64 {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil
}

// maxTempInstallationIDBytes bounds reads of the fallback temp file so an
// oversized or substituted file cannot trigger unbounded allocation.
const maxTempInstallationIDBytes = 128

func readTempInstallationID(path string) string {
	b, err := readTempInstallationIDFile(path)
	if err != nil {
		return ""
	}
	id := strings.TrimSpace(string(b))
	if !isValidInstallationID(id) {
		return ""
	}
	return id
}

func tempFallbackInstallationID(candidate string) string {
	path := tempInstallationIDPath()
	if path == "" {
		return ""
	}
	if existing := readTempInstallationID(path); existing != "" {
		return existing
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err == nil {
		_, writeErr := f.WriteString(candidate + "\n")
		closeErr := f.Close()
		if writeErr != nil || closeErr != nil {
			_ = os.Remove(path)
			return ""
		}
		return candidate
	}
	if errors.Is(err, os.ErrExist) {
		for range 5 {
			if existing := readTempInstallationID(path); existing != "" {
				return existing
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
	return ""
}

// randomInstallationID returns a fresh 64-char hex string from crypto/rand.
func randomInstallationID() string {
	var buf [32]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return installationID("keploy-fallback")
	}
	return hex.EncodeToString(buf[:])
}

// installationID is the id keploy sends for the machine whose OS id is raw:
// the hex HMAC-SHA256 of installationAppID keyed by raw, which is
// machineid.ProtectedID("keploy"). It names the machine alike on every run
// and cannot be turned back into raw; whoever holds a raw id an older keploy
// sent can compute it, so the two can be joined.
func installationID(raw string) string {
	mac := hmac.New(sha256.New, []byte(raw))
	mac.Write([]byte(installationAppID))
	return hex.EncodeToString(mac.Sum(nil))
}
