package tls

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"io/fs"
	"iter"
	"math/big"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
	nssbundle "golang.org/x/crypto/x509roots/fallback/bundle"
)

func makeCertWithOptions(t *testing.T, fn func(*x509.Certificate)) ([]byte, *ecdsa.PrivateKey, *x509.Certificate) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "test-root"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	if fn != nil {
		fn(tmpl)
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return der, key, cert
}

func makeSHA1SelfSignedRoot(t *testing.T, cn string) []byte {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(77),
		Subject:               pkix.Name{CommonName: cn},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
		SignatureAlgorithm:    x509.SHA1WithRSA,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return der
}

func bundleHasDER(pemBytes, wantDER []byte) bool {
	want := sha256.Sum256(wantDER)
	found := false
	forEachPEMCertificate(pemBytes, func(der []byte) {
		if sha256.Sum256(der) == want {
			found = true
		}
	})
	return found
}

func TestWinStorePropClassification(t *testing.T) {
	for _, id := range []uint32{83, 98, 105} {
		restricted, pub, reason := winStorePropIsProgramOrRestricted(id)
		if !restricted || !pub || reason == "" {
			t.Fatalf("prop %d = (%v, %v, %q), want (true, true, non-empty)", id, restricted, pub, reason)
		}
	}
	for _, id := range []uint32{84, 104, 122, 126, 127} {
		restricted, pub, reason := winStorePropIsProgramOrRestricted(id)
		if !restricted || pub || reason == "" {
			t.Fatalf("prop %d = (%v, %v, %q), want (true, false, non-empty)", id, restricted, pub, reason)
		}
	}
	for _, id := range []uint32{128, 130, 0x7FFF} {
		restricted, pub, reason := winStorePropIsProgramOrRestricted(id)
		if !restricted || pub || reason == "" {
			t.Fatalf("unknown Microsoft-reserved prop %d = (%v, %v, %q), want (true, false, non-empty)", id, restricted, pub, reason)
		}
	}
	// Normal non-restricting properties (< 128 outside set) and user-defined (>= 0x8000) are ignored.
	for _, id := range []uint32{3, 11, 20, 0x8000, 0x8001} {
		restricted, pub, _ := winStorePropIsProgramOrRestricted(id)
		if restricted || pub {
			t.Fatalf("benign prop %d = (%v, %v), want (false, false)", id, restricted, pub)
		}
	}
}

func TestBuildTrustBundle_WindowsAnchorShapesAndExclusions(t *testing.T) {
	resetWinStoreCacheForTest()
	t.Cleanup(resetWinStoreCacheForTest)

	// 1. Self-signed CA:FALSE cert (dotnet dev-certs shape)
	devCertDER, _, _ := makeCertWithOptions(t, func(c *x509.Certificate) {
		c.Subject = pkix.Name{CommonName: "localhost"}
		c.KeyUsage = x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment
		c.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}
		c.BasicConstraintsValid = true
		c.IsCA = false
	})
	// 2. SHA-1 self-signed root (legacy corporate CA)
	sha1RootDER := makeSHA1SelfSignedRoot(t, "legacy-sha1-corp-root")
	// 3. v3 self-signed root with NO BasicConstraints extension
	noBCDER, _, _ := makeCertWithOptions(t, func(c *x509.Certificate) {
		c.Subject = pkix.Name{CommonName: "v3-no-basic-constraints-root"}
		c.BasicConstraintsValid = false
		c.IsCA = false
	})
	// 4. Non-anchor cert placed in ROOT (chainErrorStatus==0, anchor==false) -> MUST be excluded
	nonAnchorDER, _, _ := makeCertWithOptions(t, func(c *x509.Certificate) {
		c.Subject = pkix.Name{CommonName: "non-anchor-in-root"}
	})
	// 5. Cert from a non-ROOT CA store -> MUST be excluded (roots only)
	caStoreDER, _, _ := makeCertWithOptions(t, func(c *x509.Certificate) {
		c.Subject = pkix.Name{CommonName: "intermediate-in-ca-store"}
	})
	// 6. AuthRoot CTL member -> MUST be excluded
	ctlMemberDER, _, _ := makeCertWithOptions(t, func(c *x509.Certificate) {
		c.Subject = pkix.Name{CommonName: "public-ctl-root"}
	})
	// 7. Property-restricted cert (e.g. prop 126/127 NotBefore or OR'd across copies) -> MUST be excluded
	restrictedDER, _, _ := makeCertWithOptions(t, func(c *x509.Certificate) {
		c.Subject = pkix.Name{CommonName: "verisign-notbefore-restricted"}
	})
	// 8. Code-signing EKU failure (CERT_TRUST_IS_NOT_VALID_FOR_USAGE) -> MUST be excluded
	codeSignDER, _, _ := makeCertWithOptions(t, func(c *x509.Certificate) {
		c.Subject = pkix.Name{CommonName: "code-signing-only-root"}
	})
	// 9. Ignorable chain status bits (offline revocation + not-time-valid) -> MUST be admitted
	ignorableBitsDER, _, _ := makeCertWithOptions(t, func(c *x509.Certificate) {
		c.Subject = pkix.Name{CommonName: "offline-revocation-corp-root"}
	})

	snap := winStoreSnapshot{
		enabled:  true,
		ctlState: "entries=545 this_update=2026-11-07T04:01:09Z",
		candidates: []winStoreCandidate{
			{der: devCertDER, storeName: winStoreCurrentUserRoot, anchor: true},
			{der: sha1RootDER, storeName: winStoreLocalMachineRoot, anchor: true},
			{der: noBCDER, storeName: winStoreLocalMachineRoot, anchor: true},
			{der: nonAnchorDER, storeName: winStoreLocalMachineRoot, anchor: false},
			{der: caStoreDER, storeName: `CURRENT_USER\CA`, anchor: true},
			{der: ctlMemberDER, storeName: winStoreLocalMachineRoot, inAuthRootCTL: true, hasPublicMarker: true, anchor: true},
			{der: restrictedDER, storeName: winStoreLocalMachineRoot, programOrRestricted: true, excludeReason: "prop=126", anchor: true},
			{der: codeSignDER, storeName: winStoreLocalMachineRoot, chainErrorStatus: winCertTrustIsNotValidForUsage, anchor: true},
			{der: ignorableBitsDER, storeName: winStoreLocalMachineRoot, chainErrorStatus: winCertTrustIgnorableChainStatus, anchor: true},
		},
	}

	b := buildTrustBundle(zap.NewNop(), certEnv{}, nil, embeddedFallbackRoots, snap)
	if b.nssKept == nil {
		t.Fatal("expected non-nil nssKept when snap.enabled == true")
	}
	for name, der := range map[string][]byte{
		"dotnet-dev-cert-CA:FALSE": devCertDER,
		"sha1-root":                sha1RootDER,
		"v3-no-basic-constraints":  noBCDER,
		"ignorable-chain-status":   ignorableBitsDER,
	} {
		if !bundleHasDER(b.pem, der) {
			t.Fatalf("expected %s to be admitted into Windows trust bundle", name)
		}
	}
	for name, der := range map[string][]byte{
		"non-anchor-in-ROOT": nonAnchorDER,
		"CA-store-cert":      caStoreDER,
		"authroot-ctl-root":  ctlMemberDER,
		"prop-restricted":    restrictedDER,
		"code-signing-eku":   codeSignDER,
	} {
		if bundleHasDER(b.pem, der) {
			t.Fatalf("expected %s to be excluded from Windows trust bundle", name)
		}
	}
}

func TestBuildTrustBundle_WindowsAbsentCTLStillAdmitsGPOAndExcludesProgramProps(t *testing.T) {
	resetWinStoreCacheForTest()
	t.Cleanup(resetWinStoreCacheForTest)

	gpoRootDER, _, _ := makeCertWithOptions(t, func(c *x509.Certificate) {
		c.Subject = pkix.Name{CommonName: "gpo-corp-root"}
	})
	programPropDER, _, _ := makeCertWithOptions(t, func(c *x509.Certificate) {
		c.Subject = pkix.Name{CommonName: "ms-program-prop-105-root"}
	})
	core, logs := observer.New(zapcore.InfoLevel)
	snap := winStoreSnapshot{
		enabled:  true,
		ctlState: "absent",
		candidates: []winStoreCandidate{
			{der: gpoRootDER, storeName: winStoreLocalMachineRoot, anchor: true},
			{der: programPropDER, storeName: winStoreLocalMachineRoot, programOrRestricted: true, hasPublicMarker: true, excludeReason: "prop=105", anchor: true},
		},
	}

	b := buildTrustBundle(zap.New(core), certEnv{}, nil, embeddedFallbackRoots, snap)
	if !bundleHasDER(b.pem, gpoRootDER) {
		t.Fatal("absent AuthRoot CTL must treat CTL as empty and still admit GPO/admin roots")
	}
	if bundleHasDER(b.pem, programPropDER) {
		t.Fatal("program-property root (prop 98/105) must still be excluded when CTL is absent")
	}
	foundInfo := false
	for _, ent := range logs.All() {
		if ent.Level == zapcore.InfoLevel && ent.ContextMap()["authroot_ctl"] == "absent" {
			foundInfo = true
		}
	}
	if !foundInfo {
		t.Fatalf("expected one Info log reporting authroot_ctl=absent, got %v", logs.All())
	}
}

func TestBuildTrustBundle_WindowsProvenancePreservesNSSConstraintsAfterDisallowed(t *testing.T) {
	resetWinStoreCacheForTest()
	t.Cleanup(resetWinStoreCacheForTest)

	constrainedDER, constrainedKey, constrainedCert := makeCertWithOptions(t, func(c *x509.Certificate) {
		c.Subject = pkix.Name{CommonName: "nss-constrained-root"}
	})
	disallowedDER, _, _ := makeCertWithOptions(t, func(c *x509.Certificate) {
		c.Subject = pkix.Name{CommonName: "nss-disallowed-sibling"}
	})
	corpDER, _, _ := makeCertWithOptions(t, func(c *x509.Certificate) {
		c.Subject = pkix.Name{CommonName: "corp-windows-root"}
	})

	constraintErr := errors.New("distrusted after cutoff")
	origNSS := nssRoots
	nssRoots = func() iter.Seq[nssbundle.Root] {
		return func(yield func(nssbundle.Root) bool) {
			if !yield(nssbundle.Root{
				Certificate: constrainedDER,
				Constraint: func(chain []*x509.Certificate) error {
					if len(chain) > 0 && chain[0].Subject.CommonName == "blocked.example" {
						return constraintErr
					}
					return nil
				},
			}) {
				return
			}
			yield(nssbundle.Root{Certificate: disallowedDER})
		}
	}
	t.Cleanup(func() { nssRoots = origNSS })

	fallbackPEM := append(
		pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: constrainedDER}),
		pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: disallowedDER})...,
	)
	snap := winStoreSnapshot{
		enabled:    true,
		disallowed: map[[32]byte]bool{sha256.Sum256(disallowedDER): true},
		candidates: []winStoreCandidate{
			{der: corpDER, storeName: winStoreLocalMachineRoot, anchor: true},
		},
	}

	b := buildTrustBundle(zap.NewNop(), certEnv{}, nil, fallbackPEM, snap)
	if bundleHasDER(b.pem, disallowedDER) {
		t.Fatal("disallowed Mozilla root was not subtracted from bundle")
	}
	if !bundleHasDER(b.pem, constrainedDER) || !bundleHasDER(b.pem, corpDER) {
		t.Fatal("expected surviving constrained Mozilla root and Windows corp root in bundle")
	}

	origLoader := loadSystemCABundleFn
	loadSystemCABundleFn = func(*zap.Logger) caBundle { return b }
	t.Cleanup(func() { loadSystemCABundleFn = origLoader })

	pool, _ := trustBundlePool(zap.NewNop(), upstreamRootSourceKeployBundle)

	// Leaf signed by constrained root that violates constraint MUST be rejected.
	blockedLeafKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	blockedTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(10),
		Subject:      pkix.Name{CommonName: "blocked.example"},
		DNSNames:     []string{"blocked.example"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	blockedDER, err := x509.CreateCertificate(rand.Reader, blockedTmpl, constrainedCert, &blockedLeafKey.PublicKey, constrainedKey)
	if err != nil {
		t.Fatal(err)
	}
	blockedCert, err := x509.ParseCertificate(blockedDER)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := blockedCert.Verify(x509.VerifyOptions{DNSName: "blocked.example", Roots: pool}); err == nil {
		t.Fatal("constrained Mozilla root lost its distrust-after constraint after sibling Disallowed subtraction")
	}

	// Compliant leaf signed by constrained root MUST succeed.
	okTmpl := *blockedTmpl
	okTmpl.SerialNumber = big.NewInt(11)
	okTmpl.Subject = pkix.Name{CommonName: "allowed.example"}
	okTmpl.DNSNames = []string{"allowed.example"}
	okDER, err := x509.CreateCertificate(rand.Reader, &okTmpl, constrainedCert, &blockedLeafKey.PublicKey, constrainedKey)
	if err != nil {
		t.Fatal(err)
	}
	okCert, err := x509.ParseCertificate(okDER)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := okCert.Verify(x509.VerifyOptions{DNSName: "allowed.example", Roots: pool}); err != nil {
		t.Fatalf("compliant leaf under constrained Mozilla root failed verification: %v", err)
	}
}

func TestBuildTrustBundle_WindowsSPKIShadowAndExactDERDisallowed(t *testing.T) {
	resetWinStoreCacheForTest()
	t.Cleanup(resetWinStoreCacheForTest)

	// Two Mozilla roots sharing the same key (cross-signed / re-encoded DN),
	// plus a Windows ROOT copy with a third DER sharing that same SPKI.
	sharedKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	mkWithKey := func(serial int64, cn string) []byte {
		tmpl := &x509.Certificate{
			SerialNumber:          big.NewInt(serial),
			Subject:               pkix.Name{CommonName: cn},
			NotBefore:             time.Now().Add(-time.Hour),
			NotAfter:              time.Now().Add(24 * time.Hour),
			KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
			BasicConstraintsValid: true,
			IsCA:                  true,
		}
		der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &sharedKey.PublicKey, sharedKey)
		if err != nil {
			t.Fatal(err)
		}
		return der
	}
	nssRootA := mkWithKey(1, "NSS-Root-A")
	nssRootB := mkWithKey(2, "NSS-Root-B-Same-Key")
	winShadowDER := mkWithKey(3, "Win-Reencoded-Copy-Same-Key")

	origNSS := nssRoots
	nssRoots = func() iter.Seq[nssbundle.Root] {
		return func(yield func(nssbundle.Root) bool) {
			if !yield(nssbundle.Root{Certificate: nssRootA}) {
				return
			}
			yield(nssbundle.Root{Certificate: nssRootB})
		}
	}
	t.Cleanup(func() { nssRoots = origNSS })

	fallbackPEM := append(
		pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: nssRootA}),
		pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: nssRootB})...,
	)
	snap := winStoreSnapshot{
		enabled:    true,
		disallowed: map[[32]byte]bool{sha256.Sum256(nssRootA): true},
		candidates: []winStoreCandidate{
			{der: winShadowDER, storeName: winStoreLocalMachineRoot, anchor: true},
		},
	}

	b := buildTrustBundle(zap.NewNop(), certEnv{}, nil, fallbackPEM, snap)
	if bundleHasDER(b.pem, nssRootA) {
		t.Fatal("exact-DER disallowed Mozilla root A must be excluded")
	}
	if !bundleHasDER(b.pem, nssRootB) {
		t.Fatal("distinct Mozilla root B sharing key with disallowed A must remain admitted")
	}
	if bundleHasDER(b.pem, winShadowDER) {
		t.Fatal("Windows ROOT copy sharing a Mozilla root SPKI must be excluded from W")
	}
}

func TestBuildTrustBundle_NonWindowsKeepsNSSKeptNilAndExplicitSSLCertFileWins(t *testing.T) {
	// !snap.enabled leaves nssKept == nil (Linux/macOS literal path unchanged).
	bNonWin := buildTrustBundle(zap.NewNop(), certEnv{}, nil, embeddedFallbackRoots, winStoreSnapshot{enabled: false})
	if bNonWin.nssKept != nil {
		t.Fatal("expected nil nssKept when snap.enabled == false")
	}

	// Explicit SSL_CERT_FILE wins even when snap.enabled == true, and leaves nssKept == nil.
	envRootDER, _, _ := makeCertWithOptions(t, func(c *x509.Certificate) {
		c.Subject = pkix.Name{CommonName: "explicit-env-root"}
	})
	winRootDER, _, _ := makeCertWithOptions(t, func(c *x509.Certificate) {
		c.Subject = pkix.Name{CommonName: "win-root-ignored-when-env-set"}
	})
	envFile := filepath.Join(t.TempDir(), "custom.pem")
	if err := os.WriteFile(envFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: envRootDER}), 0o644); err != nil {
		t.Fatal(err)
	}
	snap := winStoreSnapshot{
		enabled: true,
		candidates: []winStoreCandidate{
			{der: winRootDER, storeName: winStoreLocalMachineRoot, anchor: true},
		},
	}
	bEnv := buildTrustBundle(zap.NewNop(), certEnv{file: envFile}, nil, embeddedFallbackRoots, snap)
	if bEnv.nssKept != nil {
		t.Fatal("expected nil nssKept when explicit SSL_CERT_FILE supplies bundle")
	}
	if !bundleHasDER(bEnv.pem, envRootDER) || bundleHasDER(bEnv.pem, winRootDER) {
		t.Fatal("explicit SSL_CERT_FILE must win over Windows store snapshot")
	}
}

func TestBuildTrustBundle_WarnsOnceOnDroppedAdminRootNotPublicOrEKU(t *testing.T) {
	resetWinStoreCacheForTest()
	t.Cleanup(resetWinStoreCacheForTest)

	adminUnknownPropDER, _, _ := makeCertWithOptions(t, func(c *x509.Certificate) {
		c.Subject = pkix.Name{CommonName: "admin-unknown-prop-root"}
	})
	adminChainErrDER, _, _ := makeCertWithOptions(t, func(c *x509.Certificate) {
		c.Subject = pkix.Name{CommonName: "admin-chain-err-root"}
	})
	publicRootDER, _, _ := makeCertWithOptions(t, func(c *x509.Certificate) {
		c.Subject = pkix.Name{CommonName: "public-root-no-warn"}
	})
	ekuOnlyDER, _, _ := makeCertWithOptions(t, func(c *x509.Certificate) {
		c.Subject = pkix.Name{CommonName: "code-sign-eku-no-warn"}
	})

	core, logs := observer.New(zapcore.WarnLevel)
	snap := winStoreSnapshot{
		enabled: true,
		candidates: []winStoreCandidate{
			{der: []byte("not-valid-asn1"), storeName: winStoreLocalMachineRoot, hasPublicMarker: false},
			{der: adminUnknownPropDER, storeName: winStoreLocalMachineRoot, programOrRestricted: true, hasPublicMarker: false, excludeReason: "unknown-prop=130"},
			{der: adminChainErrDER, storeName: winStoreLocalMachineRoot, hasPublicMarker: false, chainCallErr: errors.New("chain engine error")},
			{der: publicRootDER, storeName: winStoreLocalMachineRoot, inAuthRootCTL: true, hasPublicMarker: true},
			{der: ekuOnlyDER, storeName: winStoreLocalMachineRoot, hasPublicMarker: false, chainErrorStatus: winCertTrustIsNotValidForUsage, anchor: true},
		},
	}

	buildTrustBundle(zap.New(core), certEnv{}, nil, embeddedFallbackRoots, snap)

	warns := logs.FilterLevelExact(zapcore.WarnLevel).All()
	if len(warns) != 3 {
		t.Fatalf("got %d Warn logs, want 3 (parse error + unknown prop + chain error; zero for public/EKU): %v", len(warns), warns)
	}
}

func TestWindowsStoreExcludesKeployCNLegacyCAAndEmptyStoreWithAnchorTrue(t *testing.T) {
	keployCNDER, _, _ := makeCertWithOptions(t, func(c *x509.Certificate) {
		c.Subject = pkix.Name{CommonName: caCNPrefix + "809219267e08afef"}
	})
	legacyBlock, _ := pem.Decode([]byte(legacyCACertPEM))
	if legacyBlock == nil || len(legacyBlock.Bytes) == 0 {
		t.Fatal("failed to decode legacyCACertPEM fixture")
	}
	legacyDER := legacyBlock.Bytes
	emptyStoreDER, _, _ := makeCertWithOptions(t, func(c *x509.Certificate) {
		c.Subject = pkix.Name{CommonName: "Empty-Store-Label-Root"}
	})
	validCorpDER, _, _ := makeCertWithOptions(t, func(c *x509.Certificate) {
		c.Subject = pkix.Name{CommonName: "Valid-Corp-Anchor-Root"}
	})

	snap := winStoreSnapshot{
		enabled: true,
		candidates: []winStoreCandidate{
			{der: keployCNDER, storeName: winStoreLocalMachineRoot, anchor: true},
			{der: legacyDER, storeName: winStoreLocalMachineRoot, anchor: true},
			{der: emptyStoreDER, storeName: "", anchor: true},
			{der: validCorpDER, storeName: winStoreLocalMachineRoot, anchor: true},
		},
	}

	b := buildTrustBundle(zap.NewNop(), certEnv{}, nil, embeddedFallbackRoots, snap)
	if bundleHasDER(b.pem, keployCNDER) {
		t.Fatal("Keploy MITM CA (CN prefix) with anchor:true must be excluded from W")
	}
	if bundleHasDER(b.pem, legacyDER) {
		t.Fatal("retired legacy Keploy CA with anchor:true must be excluded from W")
	}
	if bundleHasDER(b.pem, emptyStoreDER) {
		t.Fatal("candidate with empty storeName must be rejected by strict ROOT store check")
	}
	if !bundleHasDER(b.pem, validCorpDER) {
		t.Fatal("valid corporate anchor root in LocalMachine\\ROOT must be admitted")
	}
}

func TestWinAuthRootCTLErrorStateMapping(t *testing.T) {
	if got := winAuthRootCTLReadErrState(fs.ErrNotExist); got != "absent" {
		t.Fatalf("fs.ErrNotExist state = %q, want absent", got)
	}
	if got := winAuthRootCTLReadErrState(syscall.ENOENT); got != "absent" {
		t.Fatalf("syscall.ENOENT state = %q, want absent", got)
	}
	if got := winAuthRootCTLReadErrState(fmt.Errorf("open: %w", fs.ErrNotExist)); got != "absent" {
		t.Fatalf("wrapped fs.ErrNotExist state = %q, want absent", got)
	}
	if got := winAuthRootCTLReadErrState(errors.New("access is denied")); got != "read_error=access is denied" {
		t.Fatalf("access denied state = %q, want read_error=access is denied", got)
	}
	if got := winAuthRootCTLStoreErrState(errors.New("out of memory")); got != "store_error=out of memory" {
		t.Fatalf("store error state = %q, want store_error=out of memory", got)
	}
}
