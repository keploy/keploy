//go:build windows

package tls

import (
	"encoding/hex"
	"os"
	"os/exec"
	"testing"
	"unsafe"

	"go.uber.org/zap/zaptest"
	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

func evalWithChainEngine(engine windows.Handle, der []byte) (uint32, bool, error) {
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
		engine,
		certCtx,
		nil,
		0,
		&para,
		certChainOfflineFlags,
		0,
		&chainCtx,
	)
	if err != nil {
		return 0, false, err
	}
	defer windows.CertFreeCertificateChain(chainCtx)
	var anchor bool
	if chainCtx.ChainCount > 0 && chainCtx.Chains != nil {
		fc := *chainCtx.Chains
		if fc != nil && fc.NumElements == 1 && fc.Elements != nil {
			e0 := *fc.Elements
			if e0 != nil && (e0.TrustStatus.InfoStatus&windows.CERT_TRUST_IS_SELF_SIGNED) != 0 {
				anchor = true
			}
		}
	}
	return chainCtx.TrustStatus.ErrorStatus, anchor, nil
}

func TestWindowsStoreB2ChildProbe(t *testing.T) {
	derHex := os.Getenv("KEPLOY_B2_PROBE_DER_HEX")
	if derHex == "" {
		t.Skip("child helper only")
	}
	der, err := hex.DecodeString(derHex)
	if err != nil {
		t.Fatalf("decode DER: %v", err)
	}
	st0, anc0, err0 := evalWithChainEngine(0, der)
	st1, anc1, err1 := evalWithChainEngine(1, der) // HCCE_LOCAL_MACHINE = 1
	resetWinStoreCacheForTest()
	bundle, src := loadSystemCABundle(zaptest.NewLogger(t))
	inBundle := bundleContainsDER(bundle, der)
	t.Logf("CHILD_PROBE engine0=(status=0x%x anchor=%v err=%v) engine1_LM=(status=0x%x anchor=%v err=%v) inBundle=%v src=%q",
		st0, anc0, err0, st1, anc1, err1, inBundle, src)
}

func TestWindowsStoreB2Diagnostic(t *testing.T) {
	requireEphemeralGitHubWindowsElevated(t)

	// 1. Check whether HKLM\SOFTWARE\Policies\Microsoft\SystemCertificates\Root exists initially.
	k, err := registry.OpenKey(registry.LOCAL_MACHINE, `SOFTWARE\Policies\Microsoft\SystemCertificates\Root`, registry.QUERY_VALUE)
	if err != nil {
		t.Logf("INITIAL_HKLM_POLICY_ROOT_EXISTS=false err=%v", err)
	} else {
		_ = k.Close()
		t.Logf("INITIAL_HKLM_POLICY_ROOT_EXISTS=true")
	}

	// 2. Check DisallowedCertEncodedCtl presence on this GitHub runner.
	dk, derr := registry.OpenKey(registry.LOCAL_MACHINE, authRootAutoUpdateRegPath, registry.QUERY_VALUE)
	if derr != nil {
		t.Logf("DISALLOWED_CTL_KEY_ERR=%v", derr)
	} else {
		raw, _, verr := dk.GetBinaryValue("DisallowedCertEncodedCtl")
		_ = dk.Close()
		if verr != nil {
			t.Logf("DISALLOWED_CTL_VAL_ERR=%v", verr)
		} else {
			set, st := parseAuthRootCTLBytes(raw)
			t.Logf("DISALLOWED_CTL_PRESENT bytes=%d entries=%d state=%q", len(raw), len(set), st)
		}
	}

	// 3. First trigger the default chain engine BEFORE creating LM_GROUP_POLICY\ROOT
	//    (mirrors TestWindowsStoreCorporateRootAdmittedAndPreservesMozilla running earlier).
	resetWinStoreCacheForTest()
	_ = readWindowsStoreSnapshotUncached(zaptest.NewLogger(t), false)

	// 4. Now install a root into LM_GROUP_POLICY\ROOT.
	rootDER, _, _ := makeTestRootAndServerCert(t, "Keploy-B2-Probe-LM-GP")
	addCertToWindowsStore(t, windows.CERT_SYSTEM_STORE_LOCAL_MACHINE_GROUP_POLICY, "ROOT", rootDER)

	// 5. Evaluate in THIS same process (reproducing B2).
	st0, anc0, err0 := evalWithChainEngine(0, rootDER)
	st1, anc1, err1 := evalWithChainEngine(1, rootDER)
	resetWinStoreCacheForTest()
	bundle, src := loadSystemCABundle(zaptest.NewLogger(t))
	t.Logf("PARENT_AFTER_WARM engine0=(status=0x%x anchor=%v err=%v) engine1_LM=(status=0x%x anchor=%v err=%v) inBundle=%v src=%q",
		st0, anc0, err0, st1, anc1, err1, bundleContainsDER(bundle, rootDER), src)

	// 6. Evaluate in a FRESH child process started AFTER the GP root was installed.
	cmd := exec.Command(os.Args[0], "-test.v", "-test.run=^TestWindowsStoreB2ChildProbe$")
	cmd.Env = append(os.Environ(), "KEPLOY_B2_PROBE_DER_HEX="+hex.EncodeToString(rootDER))
	out, cerr := cmd.CombinedOutput()
	t.Logf("CHILD_OUTPUT (err=%v):\n%s", cerr, string(out))
}
