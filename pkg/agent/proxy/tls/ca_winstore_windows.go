//go:build windows

package tls

import (
	"bytes"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/x509"
	"errors"
	"fmt"
	"runtime"
	"strings"
	"sync"
	"time"
	"unsafe"

	"go.uber.org/zap"
	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

// hrNotSupported is ERROR_NOT_SUPPORTED as an HRESULT.
const hrNotSupported = 0x80070032

// hrCancelled is ERROR_CANCELLED as an HRESULT (the user answered No to
// Windows' dialog).
const hrCancelled = 0x800704C7

// openRootStore opens s, read-only or for a removal. The user's is its
// .Default physical store, where older keploy versions' certutil -user -addstore
// put a root: the user's view of ROOT takes in the machine's roots as well, and
// a removal through that view could reach the machine's store. The machine's is
// its system store.
func openRootStore(s winRootStore, readOnly bool) (windows.Handle, error) {
	provider, location, name := uintptr(windows.CERT_STORE_PROV_PHYSICAL), uint32(windows.CERT_SYSTEM_STORE_CURRENT_USER), `Root\.Default`
	if s == machineRootStore {
		provider, location, name = windows.CERT_STORE_PROV_SYSTEM, windows.CERT_SYSTEM_STORE_LOCAL_MACHINE, "ROOT"
	}
	flags := location | windows.CERT_STORE_OPEN_EXISTING_FLAG
	if readOnly {
		flags |= windows.CERT_STORE_READONLY_FLAG
	}
	p, err := windows.UTF16PtrFromString(name)
	if err != nil {
		return 0, err
	}
	store, err := windows.CertOpenStore(provider, 0, 0, flags, uintptr(unsafe.Pointer(p)))
	// p reaches CertOpenStore as a uintptr, which keeps nothing alive.
	runtime.KeepAlive(p)
	return store, err
}

// rootStoreCerts returns the encoding of every certificate in s. Reading
// needs no administrator in either store.
func rootStoreCerts(s winRootStore) ([][]byte, error) {
	store, err := openRootStore(s, true)
	if err != nil {
		return nil, err
	}
	defer func() { _ = windows.CertCloseStore(store, 0) }()
	var ders [][]byte
	var c *windows.CertContext
	for {
		// Each call frees the context it is passed.
		c, err = windows.CertEnumCertificatesInStore(store, c)
		if c == nil {
			if errors.Is(err, windows.Errno(windows.CRYPT_E_NOT_FOUND)) {
				return ders, nil
			}
			return nil, err
		}
		ders = append(ders, bytes.Clone(unsafe.Slice(c.EncodedCert, c.Length)))
	}
}

// rootStoreDelete removes from s the certificate whose encoding is der, and
// says whether s held it. The user's store asks the user, in a dialog,
// whether to remove a root, and waits for the answer: a No is
// errRemovalDeclined, a session with no desktop to ask in
// errRemovalNoPrompt. The machine's needs an administrator.
func rootStoreDelete(s winRootStore, der []byte) (bool, error) {
	store, err := openRootStore(s, false)
	if err != nil {
		return false, err
	}
	defer func() { _ = windows.CertCloseStore(store, 0) }()
	var c *windows.CertContext
	for {
		c, err = windows.CertEnumCertificatesInStore(store, c)
		if c == nil {
			if errors.Is(err, windows.Errno(windows.CRYPT_E_NOT_FOUND)) {
				return false, nil
			}
			return false, err
		}
		if !bytes.Equal(unsafe.Slice(c.EncodedCert, c.Length), der) {
			continue
		}
		// The removal frees the context it is passed, whatever it answers,
		// and the enumeration's own is freed here.
		dup := windows.CertDuplicateCertificateContext(c)
		_ = windows.CertFreeCertificateContext(c)
		return true, removalError(windows.CertDeleteCertificateFromStore(dup))
	}
}

// removalError names a removal Windows' prompt did not allow: the user's No
// (ERROR_CANCELLED), or a session with no desktop to show the prompt in
// (ERROR_NOT_SUPPORTED), as a Win32 code or as its HRESULT.
func removalError(err error) error {
	var errno windows.Errno
	if err == nil || !errors.As(err, &errno) {
		return err
	}
	switch {
	case errno == windows.ERROR_CANCELLED || uint32(errno) == hrCancelled:
		return fmt.Errorf("%w: %v", errRemovalDeclined, err)
	case errno == windows.ERROR_NOT_SUPPORTED || uint32(errno) == hrNotSupported:
		return fmt.Errorf("%w: %v", errRemovalNoPrompt, err)
	}
	return err
}

// tokenElevated says whether this process's token can use the Administrators
// group (an administrator past UAC, or LocalSystem): only such a run may
// change the machine's trust. It reads the group, as CheckTokenMembership
// does, not TokenElevation: a token restricted from an elevated one, with
// Administrators deny-only, still reports TokenElevation (seen on Windows 11
// 26200), yet cannot write the machine's store. A check that cannot be made
// answers false.
func tokenElevated() bool {
	admins, err := windows.CreateWellKnownSid(windows.WinBuiltinAdministratorsSid)
	if err != nil {
		return false
	}
	member, err := windows.Token(0).IsMember(admins)
	return err == nil && member
}

// Windows trust-bundle reader:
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
	// Win32 CertGetCertificateChain offline flags:
	//   CERT_CHAIN_CACHE_ONLY_URL_RETRIEVAL    = 0x00000004
	//   CERT_CHAIN_DISABLE_AUTH_ROOT_AUTO_UPDATE = 0x00000100
	//   CERT_CHAIN_DISABLE_AIA                 = 0x00002000
	certChainCacheOnlyURLRetrieval     uint32 = 0x00000004
	certChainDisableAuthRootAutoUpdate uint32 = 0x00000100
	certChainDisableAIA                uint32 = 0x00002000
	certChainOfflineFlags              uint32 = certChainCacheOnlyURLRetrieval |
		certChainDisableAuthRootAutoUpdate |
		certChainDisableAIA

	oidSHA1       = "1.3.14.3.2.26"
	oidServerAuth = "1.3.6.1.5.5.7.3.1"

	authRootAutoUpdateRegPath = `SOFTWARE\Microsoft\SystemCertificates\AuthRoot\AutoUpdate`
)

var (
	modCrypt32                               = windows.NewLazySystemDLL("crypt32.dll")
	procCertEnumCertificateContextProperties = modCrypt32.NewProc("CertEnumCertificateContextProperties")
	procCertAddEncodedCTLToStore             = modCrypt32.NewProc("CertAddEncodedCTLToStore")
	procCertFreeCTLContext                   = modCrypt32.NewProc("CertFreeCTLContext")

	modKernel32      = windows.NewLazySystemDLL("kernel32.dll")
	procSetLastError = modKernel32.NewProc("SetLastError")
)

type winCryptBlob struct {
	Size uint32
	Data *byte
}

type winCTLUsage struct {
	Count            uint32
	UsageIdentifiers **byte
}

type winCryptAlgorithmIdentifier struct {
	ObjID      *byte
	Parameters winCryptBlob
}

type winCTLEntry struct {
	SubjectIdentifier winCryptBlob
	AttributeCount    uint32
	Attributes        uintptr
}

type winCTLInfo struct {
	Version          uint32
	SubjectUsage     winCTLUsage
	ListIdentifier   winCryptBlob
	SequenceNumber   winCryptBlob
	ThisUpdate       windows.Filetime
	NextUpdate       windows.Filetime
	SubjectAlgorithm winCryptAlgorithmIdentifier
	CTLEntryCount    uint32
	CTLEntries       *winCTLEntry
	ExtensionCount   uint32
	Extensions       uintptr
}

type winCTLContext struct {
	EncodingType uint32
	Encoded      *byte
	EncodedLen   uint32
	Info         *winCTLInfo
	CertStore    windows.Handle
	CryptMsg     windows.Handle
	Content      *byte
	ContentLen   uint32
}

var (
	winStoreSnapMu     sync.Mutex
	winStoreSnapOnce   sync.Once
	winStoreSnapCached winStoreSnapshot
)

func resetWinStoreCacheForTest() {
	winStoreSnapMu.Lock()
	winStoreSnapOnce = sync.Once{}
	winStoreSnapCached = winStoreSnapshot{}
	winStoreSnapMu.Unlock()
	winStoreSummaryLogged.Store(false)
}

func readWindowsStoreSnapshot(logger *zap.Logger) winStoreSnapshot {
	winStoreSnapMu.Lock()
	defer winStoreSnapMu.Unlock()
	winStoreSnapOnce.Do(func() {
		winStoreSnapCached = readWindowsStoreSnapshotUncached(logger, false)
	})
	return winStoreSnapCached
}

func readWindowsStoreSnapshotUncached(logger *zap.Logger, forceEmptyCTL bool) winStoreSnapshot {
	if logger == nil {
		logger = zap.NewNop()
	}
	start := time.Now()

	var ctlSet map[[20]byte]bool
	ctlState := "absent"
	if !forceEmptyCTL {
		ctlSet, ctlState = readAuthRootCTL()
	}

	disallowed := make(map[[32]byte]bool)
	for _, st := range []struct {
		location uint32
		label    string
		optional bool
	}{
		{windows.CERT_SYSTEM_STORE_LOCAL_MACHINE, `LOCAL_MACHINE\Disallowed`, false},
		{windows.CERT_SYSTEM_STORE_CURRENT_USER, `CURRENT_USER\Disallowed`, true},
	} {
		readWindowsSystemStoreReadOnly(logger, st.location, "Disallowed", st.label, st.optional,
			"disallowed certificates in that store cannot be subtracted from Mozilla roots",
			func(c *windows.CertContext) {
				der := unsafe.Slice(c.EncodedCert, c.Length)
				disallowed[sha256.Sum256(der)] = true
			})
	}

	// Pass 1: enumerate LM\ROOT and CU\ROOT ONLY (no CA store reads), OR'ing
	// inAuthRootCTL, programOrRestricted, and hasPublicMarker across all copies
	// sharing an exact DER SHA-256 before deduplication.
	byDER := make(map[[32]byte]*winStoreCandidate)
	var order [][32]byte

	for _, st := range []struct {
		location uint32
		label    string
		optional bool
	}{
		{windows.CERT_SYSTEM_STORE_LOCAL_MACHINE, winStoreLocalMachineRoot, false},
		{windows.CERT_SYSTEM_STORE_CURRENT_USER, winStoreCurrentUserRoot, true},
	} {
		readWindowsSystemStoreReadOnly(logger, st.location, "ROOT", st.label, st.optional,
			"machine or user roots in that store will not be added to the CA bundle",
			func(c *windows.CertContext) {
				der := bytes.Clone(unsafe.Slice(c.EncodedCert, c.Length))
				sum := sha256.Sum256(der)
				sha1Sum := sha1.Sum(der) //nolint:gosec // AuthRoot CTL indexes roots by SHA-1 thumbprint
				inCTL := ctlSet[sha1Sum]
				propRestricted, propPublic, propReason := inspectCertContextProperties(c)

				cand, exists := byDER[sum]
				if !exists {
					cand = &winStoreCandidate{
						der:       der,
						storeName: st.label,
					}
					byDER[sum] = cand
					order = append(order, sum)
				}
				if inCTL {
					cand.inAuthRootCTL = true
					cand.hasPublicMarker = true
					if cand.excludeReason == "" {
						cand.excludeReason = "authroot-ctl"
					}
				}
				if propRestricted {
					cand.programOrRestricted = true
					if cand.excludeReason == "" {
						cand.excludeReason = propReason
					}
				}
				if propPublic {
					cand.hasPublicMarker = true
				}
			})
	}

	// Pass 2: run all cheap exclusions BEFORE invoking CertGetCertificateChain
	// so public/NSS/CTL/property-restricted roots never pay a chain-engine call.
	allNSSDERs := make(map[[32]byte]bool)
	allNSSSPKIs := make(map[string]bool)
	for root := range nssRoots() {
		allNSSDERs[sha256.Sum256(root.Certificate)] = true
		if cert, err := x509.ParseCertificate(root.Certificate); err == nil {
			allNSSSPKIs[string(cert.RawSubjectPublicKeyInfo)] = true
		}
	}
	legacy, legacyOK := legacyCAFingerprint()

	candidates := make([]winStoreCandidate, 0, len(order))
	chainCalls := 0
	for _, sum := range order {
		cand := byDER[sum]
		if !cand.inAuthRootCTL && !cand.programOrRestricted &&
			(!legacyOK || sum != legacy) && !allNSSDERs[sum] {
			if cert, err := x509.ParseCertificate(cand.der); err == nil &&
				!strings.HasPrefix(cert.Subject.CommonName, caCNPrefix) &&
				!allNSSSPKIs[string(cert.RawSubjectPublicKeyInfo)] {
				chainCalls++
				cand.chainErrorStatus, cand.anchor, cand.chainCallErr = evalWindowsServerAuthRootAnchor(cand.der)
			}
		}
		candidates = append(candidates, *cand)
	}

	return winStoreSnapshot{
		enabled:    true,
		disallowed: disallowed,
		candidates: candidates,
		ctlState:   ctlState,
		chainCalls: chainCalls,
		elapsedMs:  time.Since(start).Milliseconds(),
	}
}

func readAuthRootCTL() (map[[20]byte]bool, string) {
	key, err := registry.OpenKey(registry.LOCAL_MACHINE, authRootAutoUpdateRegPath, registry.QUERY_VALUE)
	if err != nil {
		return nil, winAuthRootCTLReadErrState(err, errors.Is(err, registry.ErrNotExist))
	}
	defer func() { _ = key.Close() }()

	raw, _, err := key.GetBinaryValue("EncodedCtl")
	if err != nil {
		return nil, winAuthRootCTLReadErrState(err, errors.Is(err, registry.ErrNotExist))
	}
	if len(raw) == 0 {
		return nil, "absent"
	}
	return parseAuthRootCTLBytes(raw)
}

func parseAuthRootCTLBytes(raw []byte) (map[[20]byte]bool, string) {
	if len(raw) == 0 {
		return nil, "absent"
	}
	memStore, err := windows.CertOpenStore(windows.CERT_STORE_PROV_MEMORY, 0, 0, 0, 0)
	if err != nil {
		return nil, winAuthRootCTLStoreErrState(err)
	}
	defer func() { _ = windows.CertCloseStore(memStore, 0) }()

	var ctx *winCTLContext
	r, _, _ := procCertAddEncodedCTLToStore.Call(
		uintptr(memStore),
		uintptr(windows.X509_ASN_ENCODING|windows.PKCS_7_ASN_ENCODING),
		uintptr(unsafe.Pointer(&raw[0])),
		uintptr(len(raw)),
		uintptr(windows.CERT_STORE_ADD_ALWAYS),
		uintptr(unsafe.Pointer(&ctx)),
	)
	runtime.KeepAlive(raw)
	if r == 0 || ctx == nil {
		return nil, "unparseable"
	}
	defer func() { _, _, _ = procCertFreeCTLContext.Call(uintptr(unsafe.Pointer(ctx))) }()

	if ctx.Info == nil || ctx.Info.SubjectAlgorithm.ObjID == nil {
		return nil, "unparseable"
	}
	algOID := windows.BytePtrToString(ctx.Info.SubjectAlgorithm.ObjID)
	if algOID != oidSHA1 {
		return nil, "unsupported_alg=" + algOID
	}
	count := int(ctx.Info.CTLEntryCount)
	set := make(map[[20]byte]bool, count)
	if count > 0 && ctx.Info.CTLEntries != nil {
		entries := unsafe.Slice(ctx.Info.CTLEntries, count)
		for i := range entries {
			id := entries[i].SubjectIdentifier
			if id.Size == sha1.Size && id.Data != nil {
				var sum [sha1.Size]byte
				copy(sum[:], unsafe.Slice(id.Data, sha1.Size))
				set[sum] = true
			}
		}
	}
	thisUpdate := time.Unix(0, ctx.Info.ThisUpdate.Nanoseconds()).UTC().Format(time.RFC3339)
	return set, fmt.Sprintf("entries=%d this_update=%s", len(set), thisUpdate)
}

func readWindowsSystemStoreReadOnly(logger *zap.Logger, location uint32, storeName, label string, optional bool, consequence string, visit func(*windows.CertContext)) {
	namePtr, err := windows.UTF16PtrFromString(storeName)
	if err != nil {
		return
	}
	flags := location | windows.CERT_STORE_READONLY_FLAG | windows.CERT_STORE_OPEN_EXISTING_FLAG
	store, err := windows.CertOpenStore(windows.CERT_STORE_PROV_SYSTEM, 0, 0, flags, uintptr(unsafe.Pointer(namePtr)))
	runtime.KeepAlive(namePtr)
	if err != nil {
		if optional && (errors.Is(err, windows.ERROR_FILE_NOT_FOUND) || errors.Is(err, windows.ERROR_PATH_NOT_FOUND)) {
			return
		}
		if warnOnce("winstore-open:" + label) {
			logger.Warn("could not open Windows certificate store read-only",
				zap.String("store", label),
				zap.String("consequence", consequence),
				zap.Error(err))
		}
		return
	}
	defer func() { _ = windows.CertCloseStore(store, 0) }()

	var c *windows.CertContext
	for {
		c, err = windows.CertEnumCertificatesInStore(store, c)
		if c == nil {
			if err != nil && !errors.Is(err, windows.Errno(windows.CRYPT_E_NOT_FOUND)) && warnOnce("winstore-enum:"+label) {
				logger.Warn("stopped enumerating Windows certificate store after an error",
					zap.String("store", label),
					zap.String("consequence", consequence),
					zap.Error(err))
			}
			return
		}
		visit(c)
	}
}

func inspectCertContextProperties(c *windows.CertContext) (programOrRestricted, hasPublicMarker bool, reason string) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	var propID uint32
	for {
		_, _, _ = procSetLastError.Call(0)
		r, _, e := procCertEnumCertificateContextProperties.Call(uintptr(unsafe.Pointer(c)), uintptr(propID))
		if r == 0 {
			if errno, ok := e.(windows.Errno); ok && errno != 0 && errno != windows.Errno(windows.CRYPT_E_NOT_FOUND) {
				if reason == "" {
					reason = fmt.Sprintf("prop-enum-err=%v", errno)
				}
				return true, hasPublicMarker, reason
			}
			return programOrRestricted, hasPublicMarker, reason
		}
		propID = uint32(r)
		restricted, pub, why := winStorePropIsProgramOrRestricted(propID)
		if restricted {
			programOrRestricted = true
			if reason == "" {
				reason = why
			}
		}
		if pub {
			hasPublicMarker = true
		}
	}
}

func evalWindowsServerAuthRootAnchor(der []byte) (errorStatus uint32, anchor bool, err error) {
	if len(der) == 0 {
		return 0, false, errors.New("empty certificate DER")
	}
	certCtx, err := windows.CertCreateCertificateContext(
		windows.X509_ASN_ENCODING|windows.PKCS_7_ASN_ENCODING,
		&der[0],
		uint32(len(der)),
	)
	if err != nil {
		return 0, false, err
	}
	defer func() { _ = windows.CertFreeCertificateContext(certCtx) }()

	oidBytes := append([]byte(oidServerAuth), 0)
	oidPtr := &oidBytes[0]
	var para windows.CertChainPara
	para.Size = uint32(unsafe.Sizeof(para))
	para.RequestedUsage = windows.CertUsageMatch{
		Type: windows.USAGE_MATCH_TYPE_AND,
		Usage: windows.CertEnhKeyUsage{
			Length:           1,
			UsageIdentifiers: &oidPtr,
		},
	}

	var chainCtx *windows.CertChainContext
	err = windows.CertGetCertificateChain(
		0,
		certCtx,
		nil,
		0,
		&para,
		certChainOfflineFlags,
		0,
		&chainCtx,
	)
	runtime.KeepAlive(oidBytes)
	runtime.KeepAlive(oidPtr)
	if err != nil {
		return 0, false, err
	}
	if chainCtx == nil {
		return 0, false, errors.New("CertGetCertificateChain returned nil chain context")
	}
	defer windows.CertFreeCertificateChain(chainCtx)

	errorStatus = chainCtx.TrustStatus.ErrorStatus
	if chainCtx.ChainCount > 0 && chainCtx.Chains != nil {
		firstChain := *chainCtx.Chains
		if firstChain != nil && firstChain.NumElements == 1 && firstChain.Elements != nil {
			elem0 := *firstChain.Elements
			if elem0 != nil && (elem0.TrustStatus.InfoStatus&windows.CERT_TRUST_IS_SELF_SIGNED) != 0 {
				anchor = true
			}
		}
	}
	return errorStatus, anchor, nil
}
