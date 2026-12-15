// Package user provides functionality for working with keploy user configs like installation id.
package user

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"runtime"
	"strconv"
	"strings"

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

// installationAppID keys the installation id to keploy (installationID).
const installationAppID = "keploy"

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
// the OS machine id (/etc/machine-id on Linux, IOPlatformUUID on macOS,
// MachineGuid on Windows), never the raw id itself (machine-id(5)). In a
// container keploy started (KEPLOY_INDOCKER=true), it returns the host-passed
// INSTALLATION_ID when present (the same host id forwarded down). When
// telemetry is disabled (cfg.DisableTele, KEPLOY_DISABLETELE, or DO_NOT_TRACK)
// or no OS machine id is available, it returns "" without minting or writing
// any fallback id.
func (db *Db) GetInstallationID(ctx context.Context) (string, error) {
	return db.LookupInstallationID(ctx), nil
}

// LookupInstallationID returns the same installation id as GetInstallationID:
// the host-passed INSTALLATION_ID inside a keploy-started container, or the
// keyed hash of the OS machine id. It never mints or writes a fallback id;
// when telemetry is disabled or no OS machine id is available it returns "".
func (db *Db) LookupInstallationID(_ context.Context) string {
	if db.telemetryDisabled() {
		return ""
	}
	if os.Getenv("KEPLOY_INDOCKER") == "true" {
		return strings.TrimSpace(os.Getenv("INSTALLATION_ID"))
	}
	raw, err := machineID()
	if err == nil && strings.TrimSpace(raw) != "" {
		return installationID(raw)
	}
	if err != nil && db != nil && db.logger != nil {
		db.logger.Debug("failed to get machine id; sending no installation id", zap.Error(err))
	}
	return ""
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
