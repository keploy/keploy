package tls

import (
	"bytes"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"io/fs"
	"strings"
	"sync/atomic"

	"go.uber.org/zap"
)

// winRootStore names a Windows ROOT store that legacy cleanup inspects and
// cleans: the current user's own (.Default physical store, which holds what was
// added to it, not the machine's roots its view takes in), or the machine's
// (LocalMachine\Root), which only an elevated run may change.
//
// Current Keploy versions never add a CA to either store.
type winRootStore int

const (
	userRootStore winRootStore = iota
	machineRootStore
)

func (s winRootStore) String() string {
	if s == machineRootStore {
		return `the machine's Windows ROOT store (LocalMachine\Root)`
	}
	return "the current user's Windows ROOT store"
}

// errRemovalDeclined is a removal from the user's ROOT store the user
// refused: they answered No to Windows' dialog asking whether to remove the
// root.
var errRemovalDeclined = errors.New("the user answered No to Windows' prompt to remove the certificate")

// errRemovalNoPrompt is a removal from the user's ROOT store in a session
// with no desktop for Windows' prompt to remove a root.
var errRemovalNoPrompt = errors.New("this session has no desktop for Windows' prompt to remove the certificate")

// errNoWindowsStore is a Windows store call off Windows
// (ca_winstore_other.go).
var errNoWindowsStore = errors.New("there is no Windows certificate store on this platform")

// declinedRecordName is the marker file older Keploy versions wrote under
// %LOCALAPPDATA%\Keploy\ca when the user answered No to Windows' trust prompt.
// Retained so legacy cleanup and `keploy ca clean` remove it along with ca.key
// and ca.crt.
const declinedRecordName = "trust-declined"

// Windows store and process-token seams used by legacy cleanup
// (ca_winstore_windows.go); unit tests swap them.
var (
	tokenElevatedFn   = tokenElevated
	rootStoreCertsFn  = rootStoreCerts
	rootStoreDeleteFn = rootStoreDelete
)

// untrustedStore is UntrustedStoreWhy's answer.
var untrustedStore atomic.Pointer[string]

func noteUntrustedStore(why string) { untrustedStore.Store(&why) }

// UntrustedStoreWhy is why a client that reads only the Windows trust store
// rejects keploy's certificate in this run, with the step that fixes it; ""
// when unset or off Windows.
func UntrustedStoreWhy() string {
	if p := untrustedStore.Load(); p != nil {
		return *p
	}
	return ""
}

// Windows trust-bundle admission rule:
//
// W is every certificate in this machine's Windows ROOT stores (LocalMachine
// and CurrentUser, all physical stores) that Windows' own offline chain engine
// trusts as a self-signed serverAuth root and that is not part of Microsoft's
// public root program — not in the AuthRoot CTL and carrying no root-program,
// restricting, or unknown Microsoft-reserved property on any copy — i.e. the
// roots an admin, GPO, or the user added. Public roots come only from Mozilla's
// set (NSS \ Disallowed, with Mozilla's constraints); a machine root holding a
// Mozilla root's key is left to Mozilla's copy.

const (
	winStoreLocalMachineRoot         = `LOCAL_MACHINE\ROOT`
	winStoreCurrentUserRoot          = `CURRENT_USER\ROOT`
	systemCABundleSourceWindowsStore = "windows-root-store"

	// Win32 CERT_TRUST_STATUS ErrorStatus / InfoStatus bits mirrored here so
	// the platform-neutral bundle builder and its cross-platform unit tests
	// share the exact bitmask constants with ca_winstore_windows.go.
	winCertTrustIsNotTimeValid          uint32 = 0x00000001
	winCertTrustIsNotTimeNested         uint32 = 0x00000002
	winCertTrustIsSelfSigned            uint32 = 0x00000008
	winCertTrustIsNotValidForUsage      uint32 = 0x00000010
	winCertTrustRevocationStatusUnknown uint32 = 0x00000040
	winCertTrustCTLIsNotTimeValid       uint32 = 0x00020000
	winCertTrustIsOfflineRevocation     uint32 = 0x01000000

	winCertTrustIgnorableChainStatus uint32 = winCertTrustIsNotTimeValid |
		winCertTrustIsNotTimeNested |
		winCertTrustCTLIsNotTimeValid |
		winCertTrustRevocationStatusUnknown |
		winCertTrustIsOfflineRevocation
)

// caBundle carries the assembled PEM trust bundle, its human-readable source
// label, and provenance for Mozilla NSS roots. nssKept is populated ONLY when
// the Windows (NSS \ D) U W formula ran; on Linux/macOS and explicit
// SSL_CERT_FILE it stays nil so upstream_roots.go runs its existing path
// unchanged.
type caBundle struct {
	pem     []byte
	source  string
	nssKept map[[32]byte]bool
}

// winStoreCandidate is one unique certificate collected from Windows'
// LocalMachine\ROOT or CurrentUser\ROOT stores, with root-program and
// restriction properties OR'd across every copy sharing the same exact DER
// before deduplication.
type winStoreCandidate struct {
	der                 []byte
	storeName           string // winStoreLocalMachineRoot or winStoreCurrentUserRoot
	inAuthRootCTL       bool   // SHA-1 present in Microsoft's AuthRoot CTL
	programOrRestricted bool   // OR'd across all copies: props {83,84,98,104,105,122,126,127} U [128,0x7FFF] or prop-enum error
	hasPublicMarker     bool   // true if inAuthRootCTL or carries root-program props {83,98,105}
	excludeReason       string // diagnostic reason (e.g. "authroot-ctl", "prop=126", "unknown-prop=130")
	chainCallErr        error  // non-nil -> excluded (fail closed)
	chainErrorStatus    uint32 // TrustStatus.ErrorStatus from CertGetCertificateChain
	anchor              bool   // single-element chain with CERT_TRUST_IS_SELF_SIGNED
}

// winStoreSnapshot is the platform-neutral snapshot fed into buildTrustBundle.
// enabled is true on Windows production (and cross-platform unit tests) and
// false on !windows production.
type winStoreSnapshot struct {
	enabled    bool
	disallowed map[[32]byte]bool
	candidates []winStoreCandidate
	ctlState   string // "absent" | "unparseable" | "unsupported_alg=<oid>" | "read_error=<err>" | "store_error=<err>" | "entries=N this_update=<RFC3339>"
	chainCalls int
	elapsedMs  int64
}

// winStoreSnapshotFn is the package seam for reading Windows certificate
// stores. Production reads the machine/user stores once on Windows and returns
// a disabled snapshot on !windows.
var winStoreSnapshotFn = readWindowsStoreSnapshot

// winStoreSummaryLogged gates the one-per-process Info summary log for the
// Windows trust bundle.
var winStoreSummaryLogged atomic.Bool

// winAuthRootCTLReadErrState maps a Windows registry open/read error for the
// AuthRoot CTL into a distinct ctlState label: fs.ErrNotExist (which matches
// registry.ErrNotExist / ERROR_FILE_NOT_FOUND on Windows and syscall.ENOENT on
// Unix) maps to "absent", while any other error (such as access denied) reports
// "read_error=<err>".
func winAuthRootCTLReadErrState(err error) string {
	if err == nil || errors.Is(err, fs.ErrNotExist) {
		return "absent"
	}
	return "read_error=" + err.Error()
}

// winAuthRootCTLStoreErrState maps a CertOpenStore(MEMORY) error into a
// distinct ctlState label rather than collapsing it to "absent".
func winAuthRootCTLStoreErrState(err error) string {
	if err == nil {
		return "absent"
	}
	return "store_error=" + err.Error()
}

// winStorePropIsProgramOrRestricted classifies a Windows certificate context
// property ID. Any Microsoft root-program marker ({83, 98, 105}), any
// restriction property ({84, 104, 122, 126, 127}), or any unknown
// Microsoft-reserved property in [128, 0x7FFF] excludes the certificate (fail
// closed). User/application-defined properties >= 0x8000 are ignored.
func winStorePropIsProgramOrRestricted(propID uint32) (programOrRestricted, hasPublicMarker bool, reason string) {
	switch propID {
	case 83, 98, 105:
		return true, true, fmt.Sprintf("prop=%d", propID)
	case 84, 104, 122, 126, 127:
		return true, false, fmt.Sprintf("prop=%d", propID)
	}
	if propID >= 128 && propID <= 0x7FFF {
		return true, false, fmt.Sprintf("unknown-prop=%d", propID)
	}
	return false, false, ""
}

// buildWindowsTrustBundle evaluates the single unconditional Windows trust
// bundle formula (NSS \ D) U W from nssRoots() and snap, preserving exact
// provenance in nssKept so LoadUpstreamRootCAs retains Mozilla's
// distrust-after constraints on every surviving Mozilla root.
func buildWindowsTrustBundle(logger *zap.Logger, fallback []byte, snap winStoreSnapshot) caBundle {
	if logger == nil {
		logger = zap.NewNop()
	}
	allNSSDERs := make(map[[32]byte]bool)
	allNSSSPKIs := make(map[string]bool)
	nssKept := make(map[[32]byte]bool)
	seen := make(map[[32]byte]bool)

	var out bytes.Buffer
	nssRemovedByDisallowed := 0
	for root := range nssRoots() {
		sum := sha256.Sum256(root.Certificate)
		allNSSDERs[sum] = true
		if cert, err := x509.ParseCertificate(root.Certificate); err == nil {
			allNSSSPKIs[string(cert.RawSubjectPublicKeyInfo)] = true
		}
		if len(fallback) == 0 {
			continue
		}
		if snap.disallowed[sum] {
			nssRemovedByDisallowed++
			continue
		}
		if seen[sum] {
			continue
		}
		seen[sum] = true
		nssKept[sum] = true
		_ = pem.Encode(&out, &pem.Block{Type: "CERTIFICATE", Bytes: root.Certificate})
	}

	legacy, legacyOK := legacyCAFingerprint()
	storeRootsAdded := 0
	storeCertsExcluded := 0

	for _, c := range snap.candidates {
		if len(c.der) == 0 {
			storeCertsExcluded++
			continue
		}
		// Roots only: only LocalMachine\ROOT and CurrentUser\ROOT candidates
		// are ever eligible (empty or any other store label is rejected).
		if c.storeName != winStoreLocalMachineRoot && c.storeName != winStoreCurrentUserRoot {
			storeCertsExcluded++
			logger.Debug("excluding Windows store certificate from non-ROOT store",
				zap.String("store", c.storeName))
			continue
		}
		sum := sha256.Sum256(c.der)
		if legacyOK && sum == legacy {
			storeCertsExcluded++
			continue
		}
		if allNSSDERs[sum] || seen[sum] {
			continue
		}
		cert, err := x509.ParseCertificate(c.der)
		if err != nil {
			storeCertsExcluded++
			if !c.hasPublicMarker && warnOnce("winstore-drop:"+hex.EncodeToString(sum[:])) {
				logger.Warn("excluding Windows ROOT certificate that Go crypto/x509 could not parse",
					zap.String("store", c.storeName),
					zap.String("reason", "x509_parse_error"),
					zap.Error(err))
			}
			continue
		}
		if strings.HasPrefix(cert.Subject.CommonName, caCNPrefix) {
			storeCertsExcluded++
			continue
		}
		if allNSSSPKIs[string(cert.RawSubjectPublicKeyInfo)] {
			storeCertsExcluded++
			logger.Debug("excluding Windows ROOT certificate sharing a Mozilla root public key",
				zap.String("subject", cert.Subject.String()),
				zap.String("store", c.storeName))
			continue
		}
		if c.inAuthRootCTL || c.programOrRestricted {
			storeCertsExcluded++
			reason := c.excludeReason
			if reason == "" {
				if c.inAuthRootCTL {
					reason = "authroot-ctl"
				} else {
					reason = "program-or-restricted-property"
				}
			}
			if !c.hasPublicMarker && warnOnce("winstore-drop:"+hex.EncodeToString(sum[:])) {
				logger.Warn("excluding Windows ROOT certificate carrying an inexpressible restriction or unknown Microsoft property",
					zap.String("subject", cert.Subject.String()),
					zap.String("store", c.storeName),
					zap.String("reason", reason))
			} else {
				logger.Debug("excluding Windows public root-program certificate",
					zap.String("subject", cert.Subject.String()),
					zap.String("store", c.storeName),
					zap.String("reason", reason))
			}
			continue
		}
		unignorable := c.chainErrorStatus &^ winCertTrustIgnorableChainStatus
		if c.chainCallErr != nil || unignorable != 0 || !c.anchor {
			storeCertsExcluded++
			reason := "not-self-signed-anchor"
			if c.chainCallErr != nil {
				reason = fmt.Sprintf("chain-call-error=%v", c.chainCallErr)
			} else if unignorable != 0 {
				reason = fmt.Sprintf("chain-error-status=%#x", unignorable)
			}
			if !c.hasPublicMarker && (c.chainCallErr != nil || (unignorable != 0 && unignorable != winCertTrustIsNotValidForUsage)) {
				if warnOnce("winstore-drop:" + hex.EncodeToString(sum[:])) {
					logger.Warn("excluding Windows ROOT certificate rejected by offline serverAuth chain verification",
						zap.String("subject", cert.Subject.String()),
						zap.String("store", c.storeName),
						zap.String("reason", reason))
				}
			} else {
				logger.Debug("excluding Windows ROOT certificate not trusted as a self-signed serverAuth root",
					zap.String("subject", cert.Subject.String()),
					zap.String("store", c.storeName),
					zap.String("reason", reason))
			}
			continue
		}
		seen[sum] = true
		_ = pem.Encode(&out, &pem.Block{Type: "CERTIFICATE", Bytes: c.der})
		storeRootsAdded++
	}

	ctlState := snap.ctlState
	if ctlState == "" {
		ctlState = "absent"
	}
	if winStoreSummaryLogged.CompareAndSwap(false, true) {
		logger.Info("built Windows CA trust bundle from Mozilla roots and Windows ROOT stores",
			zap.Int("storeRootsAdded", storeRootsAdded),
			zap.Int("storeCertsExcluded", storeCertsExcluded),
			zap.Int("nssRemovedByDisallowed", nssRemovedByDisallowed),
			zap.Int("chainCalls", snap.chainCalls),
			zap.String("authroot_ctl", ctlState),
			zap.Int64("elapsedMs", snap.elapsedMs))
	}

	sources := []string{}
	if len(nssKept) > 0 {
		sources = append(sources, systemCABundleSourceEmbedded)
	}
	if storeRootsAdded > 0 || nssRemovedByDisallowed > 0 {
		sources = append(sources, systemCABundleSourceWindowsStore)
	}
	return caBundle{
		pem:     out.Bytes(),
		source:  strings.Join(sources, ","),
		nssKept: nssKept,
	}
}
