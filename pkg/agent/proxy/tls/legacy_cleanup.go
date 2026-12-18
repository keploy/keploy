package tls

import (
	"bytes"
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"go.keploy.io/server/v3/utils"
	"go.uber.org/zap"
)

// legacyCleanupTimeout bounds automatic startup legacy-CA cleanup so a slow or
// hung Windows store API / keytool invocation can never stall record or replay
// startup. A var so tests can shorten it.
var legacyCleanupTimeout = 5 * time.Second

// legacySweepMarkerVersion identifies the current automatic Windows legacy-CA
// cleanup schema. Bump this when a future Keploy release needs to sweep a new
// legacy artifact once per user.
const legacySweepMarkerVersion = "windows-zero-store-v1"

// windowsLegacySweepMarkerDirFn returns the directory holding the per-user
// once-per-version cleanup markers on Windows (%LOCALAPPDATA%\Keploy), or ""
// off Windows. Unit tests swap it to test marker gating on any platform.
var windowsLegacySweepMarkerDirFn = defaultWindowsLegacySweepMarkerDir

func defaultWindowsLegacySweepMarkerDir(logger *zap.Logger) string {
	if runtime.GOOS != "windows" {
		return ""
	}
	keyDir := windowsCAKeyDir(logger)
	if keyDir == "" {
		return ""
	}
	return filepath.Dir(keyDir)
}

func legacySweepMarkerDone(logger *zap.Logger, markerName string) bool {
	dir := windowsLegacySweepMarkerDirFn(logger)
	if dir == "" {
		return false
	}
	b, err := os.ReadFile(filepath.Join(dir, markerName))
	if err != nil {
		return false
	}
	return strings.TrimSpace(string(b)) == legacySweepMarkerVersion
}

func writeLegacySweepMarker(logger *zap.Logger, markerName string) {
	dir := windowsLegacySweepMarkerDirFn(logger)
	if dir == "" {
		return
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		logger.Debug("could not create directory for legacy CA sweep marker", zap.String("dir", dir), zap.Error(err))
		return
	}
	if err := os.WriteFile(filepath.Join(dir, markerName), []byte(legacySweepMarkerVersion+"\n"), 0o600); err != nil {
		logger.Debug("could not write legacy CA sweep marker", zap.String("marker", markerName), zap.Error(err))
	}
}

const (
	legacyStartupMarkerName = "legacy-ca-swept"
	legacyJavaMarkerName    = "legacy-java-ca-swept"
)

// legacyCASHA256Hex is the SHA-256 fingerprint of the retired static MITM CA
// (CN="My Custom CA", the committed asset/ca.crt whose private key was public).
// Cleanup matches on this fingerprint ONLY — never on a filename or Common Name
// — so it can never remove an unrelated "ca.crt" or a user's own CA that happens
// to share the generic name keploy used to write.
const legacyCASHA256Hex = "8264534c461d651bee1ac9de781e96751eb103a069a23a1afa37c856a23ff17e"

// legacyCAAlias is the fixed JDK keystore alias the old native install used.
// A modern run uses a per-run alias instead (see setupNativeForApp), so this
// alias belongs only to a legacy import and is removed once its stored cert's
// fingerprint confirms it is the retired CA.
const legacyCAAlias = "keployCA"

// legacyCAFingerprint returns the parsed legacy fingerprint, or ok=false if the
// constant is somehow malformed (a build-time invariant, checked defensively).
func legacyCAFingerprint() (fp [32]byte, ok bool) {
	b, err := hex.DecodeString(legacyCASHA256Hex)
	if err != nil || len(b) != 32 {
		return fp, false
	}
	copy(fp[:], b)
	return fp, true
}

// SweepLegacyCA removes the traces of the retired static MITM CA this host may
// carry from past keploy runs or from the documented "bake it into the image"
// recipe that need no JVM: the anchor files in the system store, the
// world-writable temp files the old client left behind and, on Windows, the
// non-interactive cleanup of legacy persisted key files and elevated
// LocalMachine\Root entries. It is strictly best-effort, never prompts, is
// bounded by legacyCleanupTimeout, and on Windows runs at most once per
// user/version via a marker file. Any error or timeout logs one short warning
// naming 'keploy ca clean' and never blocks or fails record/replay.
func SweepLegacyCA(ctx context.Context, logger *zap.Logger, fresh bool) {
	if err := runStartupLegacySweep(ctx, logger, fresh); err != nil {
		logger.Warn("legacy CA cleanup did not finish; continuing run",
			zap.Error(err),
			zap.String("next_step", "run 'keploy ca clean'"))
	}
}

// runStartupLegacySweep runs the automatic boot-time legacy CA sweep bounded
// by legacyCleanupTimeout and gated by the once-per-user-version marker on
// Windows. It returns a concise error describing what could not be cleaned (or
// a timeout/panic) so callers can emit one short warning and continue the run;
// callers MUST treat any returned error as non-fatal.
func runStartupLegacySweep(ctx context.Context, logger *zap.Logger, fresh bool) error {
	if legacySweepMarkerDone(logger, legacyStartupMarkerName) {
		return nil
	}
	if ctx.Err() != nil {
		return fmt.Errorf("legacy CA cleanup cancelled: %w", ctx.Err())
	}
	seams := legacySweepSeams{
		keyDir:    windowsLegacyKeyDirFn,
		readRoot:  rootStoreCertsFn,
		delRoot:   rootStoreDeleteFn,
		elevated:  tokenElevatedFn,
		storeDirs: append([]string(nil), caStorePath...),
	}
	// On non-Windows hosts (when not under a Windows marker/cleanup test), keep
	// the existing unbounded sweep behavior while still recovering from panics.
	if runtime.GOOS != "windows" && windowsLegacySweepMarkerDirFn(logger) == "" {
		var sweepErr error
		func() {
			defer func() {
				if r := recover(); r != nil {
					sweepErr = fmt.Errorf("legacy CA cleanup panicked: %v", r)
				}
			}()
			sweepErr = sweepLegacyCAWithSeams(ctx, logger, fresh, false, false, seams)
		}()
		return sweepErr
	}

	timeout := legacyCleanupTimeout
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	sweepCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	done := make(chan error, 1)
	go func() {
		var sweepErr error
		defer func() {
			if r := recover(); r != nil {
				sweepErr = fmt.Errorf("legacy CA cleanup panicked: %v", r)
			}
			done <- sweepErr
		}()
		sweepErr = sweepLegacyCAWithSeams(sweepCtx, logger, fresh, false, false, seams)
	}()

	var err error
	select {
	case err = <-done:
		if err == nil && sweepCtx.Err() != nil {
			if ctx.Err() != nil {
				err = fmt.Errorf("legacy CA cleanup cancelled: %w", ctx.Err())
			} else {
				err = fmt.Errorf("legacy CA cleanup timed out after %s", timeout)
			}
		}
	case <-sweepCtx.Done():
		if ctx.Err() != nil {
			err = fmt.Errorf("legacy CA cleanup cancelled: %w", ctx.Err())
		} else {
			err = fmt.Errorf("legacy CA cleanup timed out after %s", timeout)
		}
	}
	if ctx.Err() == nil {
		writeLegacySweepMarker(logger, legacyStartupMarkerName)
	}
	return err
}

type legacySweepSeams struct {
	keyDir    func(*zap.Logger) string
	readRoot  func(winRootStore) ([][]byte, error)
	delRoot   func(winRootStore, []byte) (bool, error)
	elevated  func() bool
	storeDirs []string
}

func currentLegacySweepSeams() legacySweepSeams {
	return legacySweepSeams{
		keyDir:    windowsLegacyKeyDirFn,
		readRoot:  rootStoreCertsFn,
		delRoot:   rootStoreDeleteFn,
		elevated:  tokenElevatedFn,
		storeDirs: append([]string(nil), caStorePath...),
	}
}

// SweepLegacyJavaAlias removes the retired static CA's fixed alias ("keployCA")
// and, on Windows, any previously persisted Keploy MITM CA ("keploy-mitm-*")
// aliases from the JDK keystore keploy finds (JAVA_HOME, then the keytool on
// PATH), after confirming the stored certificate matches. On Windows it is
// bounded by legacyCleanupTimeout, recovers from panics, and runs at most once
// per user/version; any failure logs one short warning naming 'keploy ca clean'
// and never fails the run.
func SweepLegacyJavaAlias(ctx context.Context, logger *zap.Logger) {
	if legacySweepMarkerDone(logger, legacyJavaMarkerName) {
		return
	}
	if err := runBoundedLegacyJavaSweep(ctx, logger); err != nil {
		logger.Warn("legacy JDK CA cleanup did not finish; continuing run",
			zap.Error(err),
			zap.String("next_step", "run 'keploy ca clean'"))
	}
	if ctx.Err() == nil {
		writeLegacySweepMarker(logger, legacyJavaMarkerName)
	}
}

func runBoundedLegacyJavaSweep(ctx context.Context, logger *zap.Logger) error {
	if ctx.Err() != nil {
		return fmt.Errorf("legacy JDK CA cleanup cancelled: %w", ctx.Err())
	}
	keyDir := windowsLegacyKeyDirFn(logger)
	// Keep non-Windows hosts unbounded unless a Windows marker dir seam is active.
	if runtime.GOOS != "windows" && windowsLegacySweepMarkerDirFn(logger) == "" {
		var sweepErr error
		func() {
			defer func() {
				if r := recover(); r != nil {
					sweepErr = fmt.Errorf("legacy JDK CA cleanup panicked: %v", r)
				}
			}()
			sweepLegacyJavaAliasWithKeyDir(ctx, logger, keyDir)
		}()
		return sweepErr
	}
	timeout := legacyCleanupTimeout
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	sweepCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	done := make(chan error, 1)
	go func() {
		var sweepErr error
		defer func() {
			if r := recover(); r != nil {
				sweepErr = fmt.Errorf("legacy JDK CA cleanup panicked: %v", r)
			}
			done <- sweepErr
		}()
		sweepLegacyJavaAliasWithKeyDir(sweepCtx, logger, keyDir)
	}()

	select {
	case err := <-done:
		if err == nil && sweepCtx.Err() != nil {
			if ctx.Err() != nil {
				return fmt.Errorf("legacy JDK CA cleanup cancelled: %w", ctx.Err())
			}
			return fmt.Errorf("legacy JDK CA cleanup timed out after %s", timeout)
		}
		return err
	case <-sweepCtx.Done():
		if ctx.Err() != nil {
			return fmt.Errorf("legacy JDK CA cleanup cancelled: %w", ctx.Err())
		}
		return fmt.Errorf("legacy JDK CA cleanup timed out after %s", timeout)
	}
}

func sweepLegacyJavaAliasUnchecked(ctx context.Context, logger *zap.Logger) {
	sweepLegacyJavaAliasWithKeyDir(ctx, logger, windowsLegacyKeyDirFn(logger))
}

func sweepLegacyJavaAliasWithKeyDir(ctx context.Context, logger *zap.Logger, keyDir string) {
	if ctx.Err() != nil {
		return
	}
	fp, ok := legacyCAFingerprint()
	if !ok {
		return
	}
	removeLegacyJavaAlias(ctx, logger, fp)
	if ctx.Err() != nil {
		return
	}

	persisted := loadOrStashedPersistedWindowsCA(keyDir)
	if runtime.GOOS == "windows" || keyDir != "" || persisted.hasFP {
		removeLegacyWindowsJavaAliases(ctx, logger, persisted)
	}
}

// SweepLegacyCAAggressive is the explicit `keploy ca clean` path. It always
// runs (ignoring the once-per-user automatic marker), removes the retired
// static CA, previously persisted Windows Keploy CAs from ROOT stores (including
// interactive CurrentUser\Root removal) and %LOCALAPPDATA%\Keploy\ca, legacy
// temp files, leaked per-uid Java truststores, and legacy Keploy aliases from
// JDK cacerts.
func SweepLegacyCAAggressive(ctx context.Context, logger *zap.Logger, fresh bool) {
	_ = sweepLegacyCA(ctx, logger, fresh, true, true)
	sweepLegacyJavaAliasUnchecked(ctx, logger)
	writeLegacySweepMarker(logger, legacyStartupMarkerName)
	writeLegacySweepMarker(logger, legacyJavaMarkerName)
}

func sweepLegacyCA(ctx context.Context, logger *zap.Logger, fresh, includeTruststores, interactive bool) error {
	return sweepLegacyCAWithSeams(ctx, logger, fresh, includeTruststores, interactive, currentLegacySweepSeams())
}

func sweepLegacyCAWithSeams(ctx context.Context, logger *zap.Logger, fresh, includeTruststores, interactive bool, seams legacySweepSeams) error {
	fp, ok := legacyCAFingerprint()
	if !ok {
		logger.Debug("legacy CA fingerprint constant is malformed; skipping cleanup")
		return nil
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}

	removed := removeLegacyAnchorsInDirs(logger, fp, seams.storeDirs)
	if removed > 0 {
		logger.Info("removed retired static MITM CA anchors from the system trust store",
			zap.Int("count", removed))
		if err := refreshCaStore(ctx, logger, fresh); err != nil {
			logger.Debug("could not refresh the system CA store after removing legacy anchors", zap.Error(err))
		}
	}

	removeLegacyTempFiles(logger, fp, includeTruststores)
	if ctx.Err() != nil {
		return ctx.Err()
	}

	// Read %LOCALAPPDATA%\Keploy\ca\ca.crt BEFORE deleting the directory so we
	// can match its exact SHA-256 fingerprint in CurrentUser\Root,
	// LocalMachine\Root, and JDK cacerts (and stash it for the asynchronous
	// SweepLegacyJavaAlias run that starts once the proxy listens).
	keyDir := seams.keyDir(logger)
	persisted := readPersistedWindowsCA(keyDir)
	stashPersistedWindowsCA(persisted)
	var errs []string
	if err := sweepLegacyWindowsRootsWithSeams(ctx, logger, fp, persisted, interactive, seams); err != nil {
		errs = append(errs, err.Error())
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err := removeLegacyWindowsKeyDir(logger, keyDir, interactive); err != nil {
		errs = append(errs, err.Error())
	}
	if len(errs) > 0 {
		return errors.New(strings.Join(errs, "; "))
	}
	return nil
}

// windowsLegacyKeyDirFn resolves the directory where older Keploy versions
// persisted the Windows CA key and certificate (%LOCALAPPDATA%\Keploy\ca).
// Returns "" off Windows; unit tests override it to exercise Windows cleanup
// on any platform.
var windowsLegacyKeyDirFn = defaultWindowsLegacyKeyDir

func defaultWindowsLegacyKeyDir(logger *zap.Logger) string {
	if runtime.GOOS != "windows" {
		return ""
	}
	return windowsCAKeyDir(logger)
}

// persistedWindowsCA carries the fingerprint and derived JDK alias read from a
// legacy persisted %LOCALAPPDATA%\Keploy\ca\ca.crt before that file is removed.
type persistedWindowsCA struct {
	fp    [32]byte
	hasFP bool
	alias string
}

var (
	stashedPersistedCAMu sync.Mutex
	stashedPersistedCA   persistedWindowsCA
)

func stashPersistedWindowsCA(p persistedWindowsCA) {
	stashedPersistedCAMu.Lock()
	stashedPersistedCA = p
	stashedPersistedCAMu.Unlock()
}

func loadOrStashedPersistedWindowsCA(keyDir string) persistedWindowsCA {
	stashedPersistedCAMu.Lock()
	stashed := stashedPersistedCA
	stashedPersistedCA = persistedWindowsCA{}
	stashedPersistedCAMu.Unlock()
	if p := readPersistedWindowsCA(keyDir); p.hasFP {
		return p
	}
	return stashed
}

// isSelfSignedKeployCA reports whether cert is a self-signed Keploy MITM CA:
// CN starting with "Keploy MITM CA ", IsCA + BasicConstraintsValid, issuer
// equal to subject, and a valid self-signature. Any EKU set is permitted here
// so ca.crt-matched Keploy CAs are still recognized while non-Keploy or forged
// certificates are always rejected.
func isSelfSignedKeployCA(cert *x509.Certificate) bool {
	if cert == nil || !cert.IsCA || !cert.BasicConstraintsValid {
		return false
	}
	if !strings.HasPrefix(cert.Subject.CommonName, caCNPrefix) {
		return false
	}
	if !bytes.Equal(cert.RawIssuer, cert.RawSubject) {
		return false
	}
	return cert.CheckSignatureFrom(cert) == nil
}

// readPersistedWindowsCA parses %LOCALAPPDATA%\Keploy\ca\ca.crt if present and
// returns its SHA-256 fingerprint and derived keploy-mitm-<id> JDK alias ONLY
// when the certificate is a valid self-signed Keploy MITM CA. Rejecting any
// non-Keploy or forged certificate prevents a user-writable ca.crt file from
// making an elevated sweep or `keploy ca clean` remove a non-Keploy root.
func readPersistedWindowsCA(keyDir string) persistedWindowsCA {
	if keyDir == "" {
		return persistedWindowsCA{}
	}
	data, err := os.ReadFile(filepath.Join(keyDir, caCertFileName))
	if err != nil {
		return persistedWindowsCA{}
	}
	block, _ := pem.Decode(data)
	if block == nil || block.Type != "CERTIFICATE" {
		return persistedWindowsCA{}
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil || !isSelfSignedKeployCA(cert) {
		return persistedWindowsCA{}
	}
	p := persistedWindowsCA{
		fp:    sha256.Sum256(block.Bytes),
		hasFP: true,
	}
	if id := runIDFromCN(cert.Subject.CommonName); id != "" {
		p.alias = "keploy-mitm-" + id
	}
	return p
}

// isLegacyPersistedWindowsKeployCA reports whether der is an unconstrained,
// self-signed Keploy MITM CA generated by an older Keploy version:
// CN starting with "Keploy MITM CA ", IsCA + BasicConstraintsValid, self-signed
// (issuer == subject and self-signature verifies), and no EKU extension.
// Current ephemeral Windows CAs carry ExtKeyUsageServerAuth and are never
// installed in any OS or JDK store.
func isLegacyPersistedWindowsKeployCA(der []byte) bool {
	cert, err := x509.ParseCertificate(der)
	if err != nil || !isSelfSignedKeployCA(cert) {
		return false
	}
	return len(cert.ExtKeyUsage) == 0 && len(cert.UnknownExtKeyUsage) == 0
}

// matchesPersistedWindowsCA matches a previously persisted Windows Keploy CA
// either by the exact SHA-256 fingerprint of %LOCALAPPDATA%\Keploy\ca\ca.crt
// or, when ca.crt is already gone (or the cert came from an earlier/elevated
// run), by the legacy unconstrained Keploy CA heuristic
// (isLegacyPersistedWindowsKeployCA).
func matchesPersistedWindowsCA(der []byte, p persistedWindowsCA) bool {
	if p.hasFP && sha256.Sum256(der) == p.fp {
		return true
	}
	return isLegacyPersistedWindowsKeployCA(der)
}

// removeLegacyWindowsKeyDir deletes the previously persisted Windows CA files
// (ca.key, ca.crt, trust-declined) under keyDir and removes keyDir if empty.
// Unrelated files in keyDir are never touched.
func removeLegacyWindowsKeyDir(logger *zap.Logger, keyDir string, interactive bool) error {
	if keyDir == "" {
		return nil
	}
	var removedKey, removedCert, removedDeclined bool
	var removeErrs []string
	for _, item := range []struct {
		name string
		flag *bool
	}{
		{caKeyFileName, &removedKey},
		{caCertFileName, &removedCert},
		{declinedRecordName, &removedDeclined},
	} {
		p := filepath.Join(keyDir, item.name)
		err := os.Remove(p)
		if err == nil {
			*item.flag = true
		} else if !errors.Is(err, os.ErrNotExist) {
			if interactive {
				logger.Warn("could not remove legacy persisted Windows CA file",
					zap.String("path", p), zap.Error(err), zap.String("next_step", "run 'keploy ca clean'"))
			}
			removeErrs = append(removeErrs, fmt.Sprintf("remove %s: %v", item.name, err))
		}
	}
	if removedKey || removedCert {
		logger.Info("removed previously persisted Windows Keploy MITM CA files; if you ever accepted Windows' prompt to trust this CA, treat the removed private key as compromised and run 'keploy ca clean' (from an administrator's prompt if Keploy ever ran elevated)",
			zap.String("dir", keyDir),
			zap.Bool("removed_key", removedKey),
			zap.Bool("removed_cert", removedCert))
	} else if removedDeclined {
		logger.Debug("removed legacy Windows CA trust-declined marker", zap.String("dir", keyDir))
	}
	// Remove the directory only when empty; never remove unrelated files.
	if err := os.Remove(keyDir); err == nil {
		logger.Debug("removed empty legacy Windows CA directory", zap.String("dir", keyDir))
	}
	if len(removeErrs) > 0 {
		return errors.New(strings.Join(removeErrs, "; "))
	}
	return nil
}

// legacyCASubject is the retired CA's whole subject, as crypto/x509 spells it.
const legacyCASubject = "CN=My Custom CA"

// isLegacyWindowsRoot says whether der, a certificate of a Windows ROOT
// store, is the retired CA: its SHA-256 is fp and its subject is exactly
// legacyCASubject. Both, so that no other certificate is ever removed, a
// user's own "My Custom CA" among them.
func isLegacyWindowsRoot(der []byte, fp [32]byte) bool {
	if sha256.Sum256(der) != fp {
		return false
	}
	cert, err := x509.ParseCertificate(der)
	return err == nil && cert.Subject.String() == legacyCASubject
}

// sweepLegacyWindowsRoots removes the retired CA from the Windows ROOT stores
// an older keploy put it in with certutil: the current user's, and the
// machine's (LocalMachine\Root, where an elevated run put it) when this run
// is elevated. A run that is not elevated removes nothing from the machine's
// store: it says the CA is there, and how an administrator removes it.
// Removing a root from the user's store asks the user, in a dialog, as adding
// one does; a No, or a session with no desktop to ask in, leaves it there,
// said with the step that removes it. Each removal is said at INFO. Off
// Windows there is no such store, and it does nothing.
func sweepLegacyWindowsRoots(logger *zap.Logger, fp [32]byte) {
	_ = sweepLegacyWindowsRootsWithSeams(context.Background(), logger, fp, persistedWindowsCA{}, true, currentLegacySweepSeams())
}

// sweepLegacyWindowsRootsWithSeams inspects Windows ROOT stores for retired/legacy
// Keploy CAs. When interactive=false (automatic startup during record/replay),
// it NEVER invokes user-store removal (which triggers a blocking Windows UI
// confirmation dialog); it silently deletes LocalMachine\Root entries only
// when elevated, and collapses any remaining entries or store errors into a
// concise error so the caller logs ONE short warning naming 'keploy ca clean'
// and continues the run. When interactive=true (`keploy ca clean`), it removes
// matching roots from both stores and logs detailed per-certificate guidance.
func sweepLegacyWindowsRootsWithSeams(ctx context.Context, logger *zap.Logger, fp [32]byte, persisted persistedWindowsCA, interactive bool, seams legacySweepSeams) error {
	var errs []string
	for _, s := range []winRootStore{userRootStore, machineRootStore} {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		ders, err := seams.readRoot(s)
		if errors.Is(err, errNoWindowsStore) {
			return nil
		}
		if err != nil {
			if interactive {
				logger.Warn("could not read "+s.String()+" to look for legacy Keploy CAs",
					zap.Error(err), zap.String("next_step", "run 'keploy ca clean'"))
			}
			errs = append(errs, fmt.Sprintf("read %s: %v", s.String(), err))
			continue
		}
		var matches [][]byte
		for _, der := range ders {
			if isLegacyWindowsRoot(der, fp) || matchesPersistedWindowsCA(der, persisted) {
				matches = append(matches, der)
			}
		}
		if len(matches) == 0 {
			continue
		}
		if !interactive {
			// Automatic startup path: NEVER prompt and NEVER block.
			if s == userRootStore {
				errs = append(errs, fmt.Sprintf("%d legacy Keploy CA(s) remain in %s (interactive removal skipped during startup)", len(matches), s.String()))
				continue
			}
			if s == machineRootStore && !seams.elevated() {
				errs = append(errs, fmt.Sprintf("%d legacy Keploy CA(s) remain in %s (administrator privileges required)", len(matches), s.String()))
				continue
			}
			var delFailed int
			var firstDelErr error
			for _, der := range matches {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				removed, delErr := seams.delRoot(s, der)
				if delErr != nil {
					delFailed++
					if firstDelErr == nil {
						firstDelErr = delErr
					}
					continue
				}
				if removed {
					logger.Info("removed legacy Keploy CA from "+s.String(), zap.String("store", s.String()))
				}
			}
			if delFailed > 0 {
				errs = append(errs, fmt.Sprintf("could not remove %d legacy Keploy CA(s) from %s: %v", delFailed, s.String(), firstDelErr))
			}
			continue
		}
		for _, der := range matches {
			if isLegacyWindowsRoot(der, fp) {
				removeLegacyWindowsRoot(logger, s, der)
			} else {
				removePersistedWindowsRoot(logger, s, der)
			}
		}
	}
	if len(errs) > 0 {
		return errors.New(strings.Join(errs, "; "))
	}
	return nil
}

// removePersistedWindowsRoot removes a previously persisted Windows Keploy CA
// from the Windows ROOT store s, or warns with the exact manual/admin command
// when it cannot (e.g. non-elevated run against LocalMachine\Root, headless
// session, or user answered No to Windows' confirmation dialog).
func removePersistedWindowsRoot(logger *zap.Logger, s winRootStore, der []byte) {
	cn := "Keploy MITM CA"
	if cert, err := x509.ParseCertificate(der); err == nil && cert.Subject.CommonName != "" {
		cn = cert.Subject.CommonName
	}
	thumb := sha1.Sum(der)
	thumbHex := hex.EncodeToString(thumb[:])
	sha256Sum := sha256.Sum256(der)
	sha256Hex := hex.EncodeToString(sha256Sum[:])
	step := legacyWindowsRootStep(s, der)
	what := "previously persisted Keploy MITM CA (" + cn + ")"

	if s == machineRootStore && !tokenElevatedFn() {
		logger.Warn(s.String()+" still trusts "+what+"; this run is not elevated, so it cannot remove it",
			zap.String("subject", cn), zap.String("sha1", thumbHex), zap.String("sha256", sha256Hex), zap.String("next_step", step))
		return
	}
	end := func() {}
	if s == userRootStore {
		logger.Info("keploy is removing "+what+" from "+s.String()+": answer Yes if Windows asks whether to remove it",
			zap.String("subject", cn), zap.String("sha1", thumbHex), zap.String("sha256", sha256Hex))
		end = utils.BeginBootPrompt("Windows' prompt to remove previously persisted Keploy MITM CA")
	}
	removed, err := rootStoreDeleteFn(s, der)
	end()
	switch {
	case err == nil && removed:
		logger.Info("removed "+what+" from "+s.String(),
			zap.String("subject", cn), zap.String("sha1", thumbHex), zap.String("sha256", sha256Hex))
	case err == nil:
		logger.Debug(what + " left " + s.String() + " before this run removed it")
	case errors.Is(err, errRemovalDeclined):
		logger.Warn("you answered No to Windows' prompt to remove "+what+", so "+s.String()+" still trusts it",
			zap.String("subject", cn), zap.String("sha1", thumbHex), zap.String("next_step", step))
	case errors.Is(err, errRemovalNoPrompt):
		logger.Warn(s.String()+" still trusts "+what+"; this session has no desktop for Windows' prompt to remove it",
			zap.String("subject", cn), zap.String("sha1", thumbHex), zap.String("next_step", step))
	default:
		logger.Warn("could not remove "+what+" from "+s.String(),
			zap.String("subject", cn), zap.String("sha1", thumbHex), zap.Error(err), zap.String("next_step", step))
	}
}

// removeLegacyWindowsRoot removes the retired CA der from the Windows ROOT
// store s, or says why it cannot and what removes it.
func removeLegacyWindowsRoot(logger *zap.Logger, s winRootStore, der []byte) {
	const what = "keploy's retired CA (CN=My Custom CA), whose private key was published, so anyone can make a certificate it vouches for"
	step := legacyWindowsRootStep(s, der)
	if s == machineRootStore && !tokenElevatedFn() {
		logger.Warn(s.String()+" trusts "+what+"; this run is not elevated, so it cannot remove it", zap.String("next_step", step))
		return
	}
	end := func() {}
	if s == userRootStore {
		// Windows asks the user, in a dialog, whether to remove a root from
		// their store, and waits for the answer: said first, so the dialog
		// does not come unexplained.
		logger.Info("keploy is removing its retired CA (CN=My Custom CA), whose private key was published, from "+s.String()+": answer Yes if Windows asks whether to remove it",
			zap.String("sha256", legacyCASHA256Hex))
		end = utils.BeginBootPrompt("Windows' prompt to remove keploy's retired CA")
	}
	removed, err := rootStoreDeleteFn(s, der)
	end()
	switch {
	case err == nil && removed:
		logger.Info("removed keploy's retired CA (CN=My Custom CA), whose private key was published, from "+s.String(),
			zap.String("subject", legacyCASubject), zap.String("sha256", legacyCASHA256Hex))
	case err == nil:
		logger.Debug("keploy's retired CA left " + s.String() + " before this run removed it")
	case errors.Is(err, errRemovalDeclined):
		logger.Warn("you answered No to Windows' prompt to remove "+what+", so "+s.String()+" still trusts it", zap.String("next_step", step))
	case errors.Is(err, errRemovalNoPrompt):
		logger.Warn(s.String()+" trusts "+what+"; this session has no desktop for Windows' prompt to remove it", zap.String("next_step", step))
	default:
		logger.Warn("could not remove "+what+" from "+s.String(), zap.Error(err), zap.String("next_step", step))
	}
}

// legacyWindowsRootStep is the step that removes der from the Windows ROOT
// store s by hand: keploy ca clean or certutil naming it by its SHA-1
// thumbprint, which only it has.
func legacyWindowsRootStep(s winRootStore, der []byte) string {
	thumb := sha1.Sum(der)
	if s == machineRootStore {
		return "from an administrator's prompt, run 'keploy ca clean' or 'certutil -delstore ROOT " + hex.EncodeToString(thumb[:]) + "'"
	}
	return "from a session signed in to the desktop, run 'keploy ca clean' or 'certutil -user -delstore ROOT " + hex.EncodeToString(thumb[:]) + "' and answer Yes to Windows' prompt"
}

// removeLegacyAnchorsInDirs deletes, from each system CA directory, any file
// that is exactly one certificate whose fingerprint is the retired CA's.
// Requiring a single-certificate file means a shared bundle
// (ca-certificates.crt, ca-bundle.crt) is never touched — only the standalone
// anchor keploy wrote.
func removeLegacyAnchorsInDirs(logger *zap.Logger, fp [32]byte, dirs []string) int {
	removed := 0
	for _, dir := range dirs {
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, e := range entries {
			if e.IsDir() {
				continue
			}
			p := filepath.Join(dir, e.Name())
			if !fileIsExactlyCert(p, fp) {
				continue
			}
			if err := os.Remove(p); err != nil {
				logger.Debug("could not remove a legacy CA anchor", zap.String("path", p), zap.Error(err))
				continue
			}
			logger.Debug("removed legacy CA anchor", zap.String("path", p))
			removed++
		}
	}
	return removed
}

// fileIsExactlyCert reports whether path decodes to exactly one CERTIFICATE PEM
// block whose SHA-256 matches fp. "Exactly one" is the guard against deleting a
// multi-cert system bundle.
func fileIsExactlyCert(path string, fp [32]byte) bool {
	data, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	var certDER []byte
	rest := data
	count := 0
	for {
		var block *pem.Block
		block, rest = pem.Decode(rest)
		if block == nil {
			break
		}
		if block.Type != "CERTIFICATE" {
			return false
		}
		count++
		if count > 1 {
			return false
		}
		certDER = block.Bytes
	}
	if count != 1 || certDER == nil {
		return false
	}
	return sha256.Sum256(certDER) == fp
}

// removeLegacyJavaAlias deletes the fixed "keployCA" alias from a JDK keystore,
// but only after reading that entry back and confirming its certificate is
// fp's — so a user's own entry under the same alias is never clobbered. The
// entry is read in Go when the keystore is a JKS (jdkKeystoreAliasCert), and
// with keytool -exportcert only when it is not: with no such alias, or one
// of another certificate, no JVM runs.
func removeLegacyJavaAlias(ctx context.Context, logger *zap.Logger, fp [32]byte) {
	keytool, cacerts, ok := resolveKeytoolAndCacerts()
	if !ok {
		return
	}
	jdkKeystoreMu.Lock()
	defer jdkKeystoreMu.Unlock()
	der, read := jdkKeystoreAliasCert(cacerts, "changeit", legacyCAAlias)
	if !read {
		der = exportJavaAliasCert(ctx, keytool, cacerts, legacyCAAlias)
	}
	if der == nil {
		return // no such alias
	}
	if sha256.Sum256(der) != fp {
		logger.Debug("a 'keployCA' JDK alias exists but is not the retired CA; leaving it", zap.String("cacerts", cacerts))
		return
	}
	var out []byte
	err := withStoreLock(ctx, logger, func() (err error) {
		out, err = exec.CommandContext(ctx, keytool, "-delete", "-alias", legacyCAAlias, "-keystore", cacerts, "-storepass", "changeit", "-noprompt").CombinedOutput()
		return err
	})
	if err != nil {
		logger.Warn("could not delete the retired Keploy CA alias from the JDK truststore (administrator privileges may be required)",
			zap.String("alias", legacyCAAlias),
			zap.String("cacerts", cacerts),
			zap.ByteString("output", out),
			zap.Error(err),
			zap.String("next_step", javaAliasAdminStep(keytool, cacerts, legacyCAAlias)))
		return
	}
	logger.Info("removed the retired MITM CA from the JDK truststore", zap.String("cacerts", cacerts))
}

// removeLegacyWindowsJavaAliases deletes any previously persisted Windows
// Keploy MITM CA aliases ("keploy-mitm-*") from the JDK cacerts keystore.
// Each candidate's certificate is verified against persisted's fingerprint or
// isLegacyPersistedWindowsKeployCA before deletion so user aliases are never
// touched.
func removeLegacyWindowsJavaAliases(ctx context.Context, logger *zap.Logger, persisted persistedWindowsCA) {
	keytool, cacerts, ok := resolveKeytoolAndCacerts()
	if !ok {
		return
	}
	jdkKeystoreMu.Lock()
	defer jdkKeystoreMu.Unlock()

	var toDelete []string
	if entries, read := jdkKeystoreAllEntries(cacerts, "changeit"); read {
		for alias, der := range entries {
			if !strings.HasPrefix(strings.ToLower(alias), "keploy-mitm-") {
				continue
			}
			if liveRunEntry(alias) {
				continue
			}
			if matchesPersistedWindowsCA(der, persisted) {
				toDelete = append(toDelete, alias)
			}
		}
	} else {
		// PKCS12 (JDK 18+) or keystore unreadable in Go: list via keytool and
		// confirm each candidate certificate before deleting.
		seen := map[string]bool{}
		var candidates []string
		if out, err := exec.CommandContext(ctx, keytool, "-list", "-keystore", cacerts, "-storepass", "changeit").Output(); err == nil {
			_, others := javaLeftovers(out, "")
			for _, a := range others {
				low := strings.ToLower(a)
				if !seen[low] {
					seen[low] = true
					candidates = append(candidates, a)
				}
			}
		}
		if persisted.alias != "" && !seen[strings.ToLower(persisted.alias)] {
			candidates = append(candidates, persisted.alias)
		}
		for _, alias := range candidates {
			if liveRunEntry(alias) {
				continue
			}
			der := exportJavaAliasCert(ctx, keytool, cacerts, alias)
			if der != nil && matchesPersistedWindowsCA(der, persisted) {
				toDelete = append(toDelete, alias)
			}
		}
	}

	sort.Strings(toDelete)
	for _, alias := range toDelete {
		var out []byte
		err := withStoreLock(ctx, logger, func() (err error) {
			out, err = exec.CommandContext(ctx, keytool, "-delete", "-alias", alias, "-keystore", cacerts, "-storepass", "changeit", "-noprompt").CombinedOutput()
			return err
		})
		if err != nil {
			logger.Warn("could not delete previously persisted Keploy MITM CA alias from the JDK truststore (administrator privileges may be required)",
				zap.String("alias", alias),
				zap.String("cacerts", cacerts),
				zap.ByteString("output", out),
				zap.Error(err),
				zap.String("next_step", javaAliasAdminStep(keytool, cacerts, alias)))
			continue
		}
		logger.Info("removed previously persisted Keploy MITM CA from the JDK truststore",
			zap.String("alias", alias), zap.String("cacerts", cacerts))
	}
}

func javaAliasAdminStep(keytool, cacerts, alias string) string {
	cmd := fmt.Sprintf(`"%s" -delete -alias %s -keystore "%s" -storepass changeit -noprompt`, keytool, alias, cacerts)
	if runtime.GOOS == "windows" {
		return "from an administrator's prompt, run 'keploy ca clean' or " + cmd
	}
	return "run 'sudo keploy ca clean' or " + cmd
}

// exportJavaAliasCert returns the DER of alias's certificate from cacerts, or
// nil when the alias is absent or keytool fails.
func exportJavaAliasCert(ctx context.Context, keytool, cacerts, alias string) []byte {
	cmd := exec.CommandContext(ctx, keytool, "-exportcert", "-rfc", "-alias", alias, "-keystore", cacerts, "-storepass", "changeit")
	out, err := cmd.Output()
	if err != nil {
		return nil
	}
	block, _ := pem.Decode(out)
	if block == nil || block.Type != "CERTIFICATE" {
		return nil
	}
	if _, err := x509.ParseCertificate(block.Bytes); err != nil {
		return nil
	}
	return block.Bytes
}

// resolveKeytoolAndCacerts finds a keytool and the cacerts it manages, from
// JAVA_HOME first then PATH. A keytool on PATH is often a link into its JDK
// (/usr/bin/keytool through the alternatives), so its JDK is the one above
// the file the link names. ok=false when no JDK is reachable.
func resolveKeytoolAndCacerts() (keytool, cacerts string, ok bool) {
	exe := "keytool"
	if runtime.GOOS == "windows" {
		exe = "keytool.exe"
	}
	if jh := os.Getenv("JAVA_HOME"); jh != "" {
		kt := filepath.Join(jh, "bin", exe)
		if cc, found := jdkCacerts(jh); found && fileExists(kt) {
			return kt, cc, true
		}
	}
	kt, err := exec.LookPath(exe)
	if err != nil {
		return "", "", false
	}
	if resolved, err := filepath.EvalSymlinks(kt); err == nil {
		kt = resolved
	}
	// Derive JAVA_HOME from <home>/bin/keytool, then its cacerts (jdkCacerts:
	// JDK 8 keeps it under jre/).
	cc, found := jdkCacerts(filepath.Dir(filepath.Dir(kt)))
	if !found {
		return "", "", false
	}
	return kt, cc, true
}

// removeLegacyTempFiles deletes the world-writable temp files the old client
// wrote and never cleaned: the per-process CA copies ($TMPDIR/ca.crt*) that
// contain the retired cert, and the deterministic per-uid Java truststore.
func removeLegacyTempFiles(logger *zap.Logger, fp [32]byte, includeTruststores bool) {
	tmp := os.TempDir()
	entries, err := os.ReadDir(tmp)
	if err != nil {
		return
	}
	for _, e := range entries {
		name := e.Name()
		p := filepath.Join(tmp, name)
		switch {
		case strings.HasPrefix(name, "ca.crt"):
			// Fingerprint-gated: only the old client's temp copy of the retired
			// CA, never an unrelated file that happens to start with "ca.crt".
			if fileIsExactlyCert(p, fp) {
				if err := os.Remove(p); err == nil {
					logger.Debug("removed a leaked legacy CA temp file", zap.String("path", p))
				}
			}
		case includeTruststores && strings.HasPrefix(name, "keploy-java-truststore-"):
			// Not fingerprint-gated (it is a JKS, not a PEM), so only done on the
			// explicit `keploy ca clean` — never on the automatic boot sweep,
			// where it could race a concurrent run's live per-uid truststore.
			if err := os.Remove(p); err == nil {
				logger.Debug("removed a leaked keploy Java truststore", zap.String("path", p))
			}
		}
	}
}

// refreshCaStore rebuilds the system trust bundle after anchors were removed.
// On Debian/Ubuntu update-ca-certificates --fresh also prunes stale hash-links
// to a deleted anchor (a plain run leaves dangling /etc/ssl/certs symlinks that
// Go ignores but that are confusing); other distros' tools regenerate wholesale.
//
// It holds the store lock, as updateCaStore does.
func refreshCaStore(ctx context.Context, logger *zap.Logger, fresh bool) error {
	if runtime.GOOS == "windows" {
		return nil
	}
	return withStoreLock(ctx, logger, func() error {
		if commandExists("update-ca-certificates") {
			args := []string{}
			if fresh {
				args = append(args, "--fresh")
			}
			return exec.CommandContext(ctx, "update-ca-certificates", args...).Run()
		}
		// update-ca-trust / the rest take no --fresh; a bare extract regenerates.
		return runCaStoreUpdate(ctx)
	})
}

func fileExists(path string) bool {
	fi, err := os.Stat(path)
	return err == nil && !fi.IsDir()
}
