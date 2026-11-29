// Package user provides functionality for working with keploy user configs like installation id.
package user

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"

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
	// Ensure ~/.keploy exists with owner-only (0700) permissions and is not a
	// symlink before opening keploy.yaml.
	dir := HomeDir()
	if err := EnsureHomeDir(dir); err != nil {
		return err
	}
	path := filepath.Join(dir, "keploy.yaml")
	file, err := openConfigFile(path)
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

// hostName reads the OS hostname for read-only home fallback derivation. A
// variable so tests can give one.
var hostName = os.Hostname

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
// directory is read-only and keploy.yaml cannot be written, it derives a stable
// per-pod/container keyed hash from the hostname (or returns "" if no distinct
// hostname is available) rather than minting a fresh random ID on every process.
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
// container), it derives a stable 64-hex ID from the hostname instead of
// minting a new random ID per process, returning "" when no distinct hostname
// is available.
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
		db.logger.Debug("failed to persist fallback installation id; falling back to hostname-derived id", zap.Error(err))
	}
	derived := readOnlyFallbackInstallationID()
	if derived == "" {
		return ""
	}
	processFallbackIDMu.Lock()
	defer processFallbackIDMu.Unlock()
	if processFallbackID == "" {
		processFallbackID = derived
	}
	return processFallbackID
}

// readOnlyFallbackInstallationID derives a deterministic 64-hex installation ID
// from the pod/container hostname when keploy.yaml cannot be written so
// repeated CLI invocations in the same read-only pod share one installation ID
// instead of counting each invocation as a new install. Generic hostnames
// ("", "localhost", "localhost.localdomain", "buildkitsandbox") return "".
func readOnlyFallbackInstallationID() string {
	host, err := hostName()
	if err != nil {
		return ""
	}
	host = strings.TrimSpace(host)
	if host == "" ||
		strings.EqualFold(host, "localhost") ||
		strings.EqualFold(host, "localhost.localdomain") ||
		strings.EqualFold(host, "buildkitsandbox") {
		return ""
	}
	return installationID("hostname:" + host)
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
