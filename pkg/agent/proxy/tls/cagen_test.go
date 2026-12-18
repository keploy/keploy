package tls

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"math/big"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"go.uber.org/zap"
)

// TestGenerateRunCA_Properties pins the shape of the generated CA that other
// parts of the design depend on: it is a usable CA, ECDSA, and backdated far
// enough that a frozen-time replay of an old recording still chains.
func TestGenerateRunCA_Properties(t *testing.T) {
	ca, err := generateRunCA()
	if err != nil {
		t.Fatalf("generateRunCA: %v", err)
	}
	if !ca.cert.IsCA || !ca.cert.BasicConstraintsValid {
		t.Fatalf("generated cert is not a valid CA: IsCA=%v BCValid=%v", ca.cert.IsCA, ca.cert.BasicConstraintsValid)
	}
	if ca.cert.KeyUsage&x509.KeyUsageCertSign == 0 {
		t.Fatal("generated CA lacks KeyUsageCertSign")
	}
	if _, ok := ca.signer.(*ecdsa.PrivateKey); !ok {
		t.Fatalf("signer is not ECDSA: %T", ca.signer)
	}
	if !strings.HasPrefix(ca.cert.Subject.CommonName, caCNPrefix) {
		t.Fatalf("CN %q does not carry the keploy prefix", ca.cert.Subject.CommonName)
	}
	// NotBefore must be well in the past (design: now-20y) so frozen-time leaves
	// (NotBefore = recordTime-1y) still fall inside the CA's validity.
	if ca.cert.NotBefore.After(time.Now().AddDate(-15, 0, 0)) {
		t.Fatalf("NotBefore %v is not backdated enough for frozen-time replays", ca.cert.NotBefore)
	}
	if runtime.GOOS == "windows" {
		if ca.cert.NotAfter.After(time.Now().Add(windowsCAValidity+time.Hour)) || ca.cert.NotAfter.Before(time.Now().Add(windowsCAValidity-time.Hour)) {
			t.Fatalf("Windows NotAfter %v is not bounded to ~%v", ca.cert.NotAfter, windowsCAValidity)
		}
		if want := []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}; !slices.Equal(ca.cert.ExtKeyUsage, want) {
			t.Fatalf("Windows ExtKeyUsage = %v, want %v", ca.cert.ExtKeyUsage, want)
		}
	} else {
		if ca.cert.NotAfter.Before(time.Now().AddDate(5, 0, 0)) {
			t.Fatalf("NotAfter %v expires too soon", ca.cert.NotAfter)
		}
	}
	if ca.cert.MaxPathLen != 0 || !ca.cert.MaxPathLenZero {
		t.Fatalf("MaxPathLen=%d MaxPathLenZero=%v, want 0/true", ca.cert.MaxPathLen, ca.cert.MaxPathLenZero)
	}
	// Self-signed: it verifies against itself.
	pool := x509.NewCertPool()
	pool.AddCert(ca.cert)
	if _, err := ca.cert.Verify(x509.VerifyOptions{Roots: pool}); err != nil {
		t.Fatalf("generated CA does not verify against itself: %v", err)
	}
}

// TestGenerateRunCAForOS_WindowsConstraints proves the ephemeral Windows CA is
// constrained to TLS server authentication, cannot mint intermediate CAs
// (MaxPathLen 0), expires within 24h (never 10 years), and still keeps
// NotBefore backdated for enterprise frozen-clock replays.
func TestGenerateRunCAForOS_WindowsConstraints(t *testing.T) {
	now := time.Now()
	ca, err := generateRunCAForOS("windows")
	if err != nil {
		t.Fatalf("generateRunCAForOS(windows): %v", err)
	}
	if !ca.cert.IsCA || !ca.cert.BasicConstraintsValid {
		t.Fatalf("Windows CA is not a valid CA: IsCA=%v BCValid=%v", ca.cert.IsCA, ca.cert.BasicConstraintsValid)
	}
	if ca.cert.MaxPathLen != 0 || !ca.cert.MaxPathLenZero {
		t.Fatalf("Windows CA MaxPathLen=%d MaxPathLenZero=%v, want 0/true", ca.cert.MaxPathLen, ca.cert.MaxPathLenZero)
	}
	if want := []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}; !slices.Equal(ca.cert.ExtKeyUsage, want) || len(ca.cert.UnknownExtKeyUsage) != 0 {
		t.Fatalf("Windows CA ExtKeyUsage=%v Unknown=%v, want %v", ca.cert.ExtKeyUsage, ca.cert.UnknownExtKeyUsage, want)
	}
	// Frozen-clock safety: NotBefore remains well in the past (-20y).
	if ca.cert.NotBefore.After(now.AddDate(-15, 0, 0)) {
		t.Fatalf("Windows CA NotBefore %v is not backdated enough for frozen-clock replays", ca.cert.NotBefore)
	}
	// Short forward lifetime: capped at ~24h (never 10 years).
	if ca.cert.NotAfter.After(now.Add(windowsCAValidity+time.Minute)) || ca.cert.NotAfter.Before(now.Add(windowsCAValidity-time.Minute)) {
		t.Fatalf("Windows CA NotAfter %v is not capped at ~%v from now (%v)", ca.cert.NotAfter, windowsCAValidity, now)
	}

	roots := x509.NewCertPool()
	roots.AddCert(ca.cert)

	// Server leaf verifies both at wall-clock time and at a frozen-clock past instant.
	past := now.AddDate(-2, 0, 0)
	leaf, err := mintLeaf("api.example.com", ca.signer, ca.cert, past.AddDate(-1, 0, 0), now.Add(time.Hour))
	if err != nil {
		t.Fatalf("mintLeaf: %v", err)
	}
	if _, err := leaf.Leaf.Verify(x509.VerifyOptions{DNSName: "api.example.com", Roots: roots, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}); err != nil {
		t.Fatalf("leaf failed serverAuth verify at current time: %v", err)
	}
	if _, err := leaf.Leaf.Verify(x509.VerifyOptions{DNSName: "api.example.com", Roots: roots, CurrentTime: past, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}); err != nil {
		t.Fatalf("leaf failed serverAuth verify at frozen-clock past instant: %v", err)
	}

	// Non-serverAuth usages must be rejected by the CA's EKU constraint.
	for _, disallowed := range []x509.ExtKeyUsage{x509.ExtKeyUsageCodeSigning, x509.ExtKeyUsageClientAuth, x509.ExtKeyUsageEmailProtection} {
		leafKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		tmpl := &x509.Certificate{
			SerialNumber: big.NewInt(42),
			Subject:      pkix.Name{CommonName: "disallowed.example.com"},
			DNSNames:     []string{"disallowed.example.com"},
			NotBefore:    now.Add(-time.Hour),
			NotAfter:     now.Add(time.Hour),
			KeyUsage:     x509.KeyUsageDigitalSignature,
			ExtKeyUsage:  []x509.ExtKeyUsage{disallowed},
		}
		der, err := x509.CreateCertificate(rand.Reader, tmpl, ca.cert, &leafKey.PublicKey, ca.signer)
		if err != nil {
			t.Fatal(err)
		}
		c, err := x509.ParseCertificate(der)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := c.Verify(x509.VerifyOptions{Roots: roots, KeyUsages: []x509.ExtKeyUsage{disallowed}}); err == nil {
			t.Errorf("Windows CA accepted disallowed EKU %v; want rejection", disallowed)
		}
	}

	// Intermediate CA under this root must be rejected (MaxPathLen: 0).
	interKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	interTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(99),
		Subject:               pkix.Name{CommonName: "rogue-intermediate"},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.Add(time.Hour),
		KeyUsage:              x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	interDER, err := x509.CreateCertificate(rand.Reader, interTmpl, ca.cert, &interKey.PublicKey, ca.signer)
	if err != nil {
		t.Fatal(err)
	}
	interCert, err := x509.ParseCertificate(interDER)
	if err != nil {
		t.Fatal(err)
	}
	subLeaf, err := mintLeaf("sub.example.com", interKey, interCert, now.Add(-time.Hour), now.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	inters := x509.NewCertPool()
	inters.AddCert(interCert)
	if _, err := subLeaf.Leaf.Verify(x509.VerifyOptions{DNSName: "sub.example.com", Roots: roots, Intermediates: inters}); err == nil {
		t.Fatal("Windows CA accepted a chain through an intermediate CA despite MaxPathLen=0")
	}
}

// TestGenerateRunCA_Unique proves each run gets a distinct CA (fresh key, serial
// and id) — the whole point of per-run generation.
func TestGenerateRunCA_Unique(t *testing.T) {
	a, err := generateRunCA()
	if err != nil {
		t.Fatal(err)
	}
	b, err := generateRunCA()
	if err != nil {
		t.Fatal(err)
	}
	if a.runID == b.runID {
		t.Fatal("two runs produced the same run id")
	}
	if a.fp == b.fp {
		t.Fatal("two runs produced the same certificate")
	}
	if a.cert.SerialNumber.Cmp(b.cert.SerialNumber) == 0 {
		t.Fatal("two runs produced the same serial number")
	}
}

// TestCAStateFromPEM_RoundTrips confirms the persist/reload path (fileStore) is
// lossless and keeps the run id derived from the CN.
func TestCAStateFromPEM_RoundTrips(t *testing.T) {
	orig, err := generateRunCA()
	if err != nil {
		t.Fatal(err)
	}
	reloaded, err := caStateFromPEM(orig.certPEM, orig.keyPEM)
	if err != nil {
		t.Fatalf("caStateFromPEM: %v", err)
	}
	if reloaded.runID != orig.runID {
		t.Fatalf("run id not preserved across reload: %q != %q", reloaded.runID, orig.runID)
	}
	if reloaded.fp != orig.fp {
		t.Fatal("certificate changed across reload")
	}
}

// TestGetActiveCA_LazyInit covers the safety net: a HandleTLSConnection caller
// that never ran SetupCAForApp still gets a usable CA instead of a nil deref.
func TestGetActiveCA_LazyInit(t *testing.T) {
	// Save and clear the package CA so this test is independent of ordering.
	saved := activeCA.Load()
	activeCA.Store(nil)
	t.Cleanup(func() { activeCA.Store(saved) })

	ca := getActiveCA(zap.NewNop())
	if ca == nil {
		t.Fatal("getActiveCA returned nil with no active CA set")
	}
	if ca.signer == nil || ca.cert == nil {
		t.Fatal("lazily-generated CA is incomplete")
	}
	// A second call returns the same CA (it was stored, not regenerated).
	if again := getActiveCA(zap.NewNop()); again.fp != ca.fp {
		t.Fatal("getActiveCA regenerated instead of reusing the stored CA")
	}
}

// TestCertCacheKey_BucketsAndCA pins the cache-key fix: distinct backdates never
// collide, a zero backdate buckets to one "live" key, and a different CA yields a
// different key.
func TestCertCacheKey_BucketsAndCA(t *testing.T) {
	ca1, _ := generateRunCA()
	ca2, _ := generateRunCA()

	live1 := certCacheKey("example.com", time.Time{}, ca1.cert)
	live2 := certCacheKey("example.com", time.Time{}, ca1.cert)
	if live1 != live2 {
		t.Fatal("two live connections to the same host must share a cache key")
	}

	frozen := certCacheKey("example.com", time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC), ca1.cert)
	if frozen == live1 {
		t.Fatal("a frozen-time backdate must not share the live cache key")
	}

	otherCA := certCacheKey("example.com", time.Time{}, ca2.cert)
	if otherCA == live1 {
		t.Fatal("a different signing CA must produce a different cache key")
	}

	otherHost := certCacheKey("other.com", time.Time{}, ca1.cert)
	if otherHost == live1 {
		t.Fatal("a different host must produce a different cache key")
	}
}
