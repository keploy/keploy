package tls

import (
	"bytes"
	"crypto/sha256"
	"crypto/x509"
	"encoding/asn1"
	"encoding/pem"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/pavlo-v-chernykh/keystore-go/v4"
	"go.uber.org/zap"
)

const (
	// EnvAppTLSDir names the directory inside the agent container where the
	// host CLI stages CA bundles extracted from the application container's
	// own trust stores (its JVM cacerts, custom trustStore, SSL_CERT_FILE,
	// REQUESTS_CA_BUNDLE, certifi, OS roots, or NODE_EXTRA_CA_CERTS).
	EnvAppTLSDir = "KEPLOY_APP_TLS_DIR"

	// AppCAPEMFile holds deduplicated PEM roots extracted from the app
	// container's PEM trust stores (SSL_CERT_FILE, REQUESTS_CA_BUNDLE,
	// CARGO_HTTP_CAINFO, SSL_CERT_DIR, OS bundle, and Python certifi).
	AppCAPEMFile = "app-ca.crt"

	// AppJavaCAPEMFile holds deduplicated PEM roots extracted from the app
	// container's Java trust store (explicit -Djavax.net.ssl.trustStore or
	// JDK cacerts in JKS or passwordless PKCS12 format).
	AppJavaCAPEMFile = "app-java-ca.crt"

	// AppNodeCAPEMFile holds PEM certificates from the app container's own
	// NODE_EXTRA_CA_CERTS file, when set.
	AppNodeCAPEMFile = "app-node-ca.crt"

	// NodeExtraCAFile is written into the shared TLS export volume containing
	// the app's NODE_EXTRA_CA_CERTS (if any) merged with Keploy's MITM CA.
	NodeExtraCAFile = "node-extra-ca.crt"
)

// DeduplicatePEMBundles parses every X.509 CERTIFICATE PEM block across
// bundles (accepting valid legacy roots via looksLikeCertificate when
// x509.ParseCertificate rejects negative serial numbers), removes duplicates by
// DER SHA-256 while preserving first-seen order, and returns a single
// newline-terminated PEM bundle.
func DeduplicatePEMBundles(bundles ...[]byte) []byte {
	seen := make(map[[32]byte]struct{})
	var out bytes.Buffer
	for _, data := range bundles {
		forEachPEMCertificate(data, func(der []byte) {
			if _, err := x509.ParseCertificate(der); err != nil && !looksLikeCertificate(der) {
				return
			}
			sum := sha256.Sum256(der)
			if _, dup := seen[sum]; dup {
				return
			}
			seen[sum] = struct{}{}
			_ = pem.Encode(&out, &pem.Block{Type: "CERTIFICATE", Bytes: der})
		})
	}
	return out.Bytes()
}

// filterExternalTrustBundles deduplicates certificates from external (app or
// host) trust bundles using appendTrustedCerts, stripping retired/stale Keploy
// CAs while preserving valid legacy roots (including negative serial numbers).
func filterExternalTrustBundles(bundles ...[]byte) []byte {
	seen := make(map[[32]byte]bool)
	var out bytes.Buffer
	for _, data := range bundles {
		if len(data) == 0 {
			continue
		}
		appendTrustedCerts(&out, data, seen)
	}
	return out.Bytes()
}

// ExtractCertsFromKeystore extracts every trusted X.509 certificate from a
// Java truststore payload (JKS, passwordless PKCS12 as shipped by JDK 18+
// cacerts, or PEM) and returns a deduplicated PEM bundle. Password-encrypted
// PKCS12 stores (EncryptedData SafeContents) are not decrypted; only JKS,
// passwordless PKCS12, and PEM are extracted.
func ExtractCertsFromKeystore(data []byte, password string) ([]byte, bool) {
	if len(data) == 0 {
		return nil, false
	}

	// 1. Try JKS via keystore-go with the caller's password, then Java's
	//    standard "changeit" default, then empty password.
	candidates := []string{password, "changeit", ""}
	tried := make(map[string]struct{}, len(candidates))
	for _, pass := range candidates {
		if _, done := tried[pass]; done {
			continue
		}
		tried[pass] = struct{}{}
		ks := keystore.New()
		if err := ks.Load(bytes.NewReader(data), []byte(pass)); err == nil {
			var pemBuf bytes.Buffer
			for _, alias := range ks.Aliases() {
				entry, err := ks.GetTrustedCertificateEntry(alias)
				if err != nil || len(entry.Certificate.Content) == 0 {
					continue
				}
				_ = pem.Encode(&pemBuf, &pem.Block{Type: "CERTIFICATE", Bytes: entry.Certificate.Content})
			}
			if dedup := DeduplicatePEMBundles(pemBuf.Bytes()); len(dedup) > 0 {
				return dedup, true
			}
		}
	}

	// 2. Try passwordless PKCS12 (JDK 18+ cacerts store trusted certificates
	//    in plaintext Data SafeContents CertBags without PBE encryption).
	if ders := extractCertsFromPKCS12(data); len(ders) > 0 {
		var pemBuf bytes.Buffer
		for _, der := range ders {
			_ = pem.Encode(&pemBuf, &pem.Block{Type: "CERTIFICATE", Bytes: der})
		}
		if dedup := DeduplicatePEMBundles(pemBuf.Bytes()); len(dedup) > 0 {
			return dedup, true
		}
	}

	// 3. Fall back to PEM if the trustStore path holds a PEM bundle.
	if dedup := DeduplicatePEMBundles(data); len(dedup) > 0 {
		return dedup, true
	}
	return nil, false
}

var (
	oidPKCS7Data         = asn1.ObjectIdentifier{1, 2, 840, 113549, 1, 7, 1}
	oidPKCS12CertBag     = asn1.ObjectIdentifier{1, 2, 840, 113549, 1, 12, 10, 1, 3}
	oidPKCS12X509CertBag = asn1.ObjectIdentifier{1, 2, 840, 113549, 1, 9, 22, 1}
)

type pkcs12PFX struct {
	Version  int
	AuthSafe pkcs7ContentInfo
	MacData  asn1.RawValue `asn1:"optional"`
}

type pkcs7ContentInfo struct {
	ContentType asn1.ObjectIdentifier
	Content     asn1.RawValue `asn1:"explicit,optional,tag:0"`
}

type pkcs12SafeBag struct {
	BagID    asn1.ObjectIdentifier
	BagValue asn1.RawValue `asn1:"explicit,tag:0"`
	BagAttrs asn1.RawValue `asn1:"optional,set"`
}

type pkcs12CertBag struct {
	CertID    asn1.ObjectIdentifier
	CertValue asn1.RawValue `asn1:"explicit,tag:0"`
}

// extractCertsFromPKCS12 reads X.509 certificate DER bytes from unencrypted
// Data ContentInfo SafeContents inside a PKCS12 PFX structure (the format used
// by JDK 18+ passwordless cacerts; PBE-encrypted SafeContents are skipped).
func extractCertsFromPKCS12(data []byte) [][]byte {
	var pfx pkcs12PFX
	if _, err := asn1.Unmarshal(data, &pfx); err != nil {
		return nil
	}
	if pfx.Version != 3 || !pfx.AuthSafe.ContentType.Equal(oidPKCS7Data) {
		return nil
	}
	var authSafeBytes []byte
	if _, err := asn1.Unmarshal(pfx.AuthSafe.Content.Bytes, &authSafeBytes); err != nil {
		return nil
	}
	var contentInfos []pkcs7ContentInfo
	if _, err := asn1.Unmarshal(authSafeBytes, &contentInfos); err != nil {
		return nil
	}
	var certs [][]byte
	for _, ci := range contentInfos {
		if !ci.ContentType.Equal(oidPKCS7Data) {
			continue
		}
		var safeBytes []byte
		if _, err := asn1.Unmarshal(ci.Content.Bytes, &safeBytes); err != nil {
			continue
		}
		var bags []pkcs12SafeBag
		if _, err := asn1.Unmarshal(safeBytes, &bags); err != nil {
			continue
		}
		for _, bag := range bags {
			if !bag.BagID.Equal(oidPKCS12CertBag) {
				continue
			}
			var cb pkcs12CertBag
			if _, err := asn1.Unmarshal(bag.BagValue.Bytes, &cb); err != nil {
				continue
			}
			if !cb.CertID.Equal(oidPKCS12X509CertBag) {
				continue
			}
			var der []byte
			if _, err := asn1.Unmarshal(cb.CertValue.Bytes, &der); err != nil || len(der) == 0 {
				continue
			}
			certs = append(certs, der)
		}
	}
	return certs
}

// loadAppTrustBundle reads an optional PEM bundle staged by the host CLI under
// EnvAppTLSDir using a bounded regular-file read and strips retired/stale
// Keploy CAs. Returns nil when absent, unreadable, or containing no valid
// external certificates.
func loadAppTrustBundle(logger *zap.Logger, dir, filename string) []byte {
	if dir == "" {
		return nil
	}
	p := filepath.Join(dir, filename)
	raw, err := readRegularFile(p)
	if err != nil {
		return nil
	}
	filtered := filterExternalTrustBundles(raw)
	if len(filtered) == 0 {
		logger.Debug("staged app CA bundle had no valid external certificates; ignoring",
			zap.String("path", p))
		return nil
	}
	return filtered
}

// defaultJDKCacertsPaths returns standard Unix system JDK cacerts locations.
// Leading-slash Unix paths are excluded on Windows where they would resolve
// against the current drive root (e.g. C:\etc\ssl\certs\java\cacerts).
func defaultJDKCacertsPaths(goos string) []string {
	if goos == "windows" {
		return nil
	}
	return []string{
		"/etc/ssl/certs/java/cacerts",
		"/etc/ssl/certs/adoptium/cacerts",
	}
}

// loadLocalJDKCacertsPEMFn is the test seam matching winStoreSnapshotFn so
// system-search unit tests can disable host JDK cacerts discovery.
var loadLocalJDKCacertsPEMFn = loadLocalJDKCacertsPEM

// loadLocalJDKCacertsPEM reads the local JDK's cacerts truststore (JKS or
// passwordless PKCS12) when present so native-mode JAVA_TOOL_OPTIONS truststore
// generation preserves private CAs imported into the host JDK's cacerts while
// stripping stale or retired Keploy CAs.
func loadLocalJDKCacertsPEM() []byte {
	var paths []string
	if jh := strings.TrimSpace(os.Getenv("JAVA_HOME")); jh != "" {
		paths = append(paths,
			filepath.Join(jh, "lib", "security", "cacerts"),
			filepath.Join(jh, "jre", "lib", "security", "cacerts"),
		)
	}
	paths = append(paths, defaultJDKCacertsPaths(runtime.GOOS)...)
	for _, p := range paths {
		raw, err := readRegularFile(p)
		if err != nil {
			continue
		}
		if pemBytes, ok := ExtractCertsFromKeystore(raw, "changeit"); ok {
			if filtered := filterExternalTrustBundles(pemBytes); len(filtered) > 0 {
				return filtered
			}
		}
	}
	return nil
}
