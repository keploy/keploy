package generic

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/models"
	"gopkg.in/yaml.v3"
)

type real1019YAMLPayload struct {
	Origin  string `yaml:"origin"`
	Message []struct {
		Type string `yaml:"type"`
		Data string `yaml:"data"`
	} `yaml:"message"`
}

type real1019YAMLMock struct {
	Version string `yaml:"version"`
	Kind    string `yaml:"kind"`
	Name    string `yaml:"name"`
	Spec    struct {
		Metadata         map[string]string     `yaml:"metadata"`
		GenericRequests  []real1019YAMLPayload `yaml:"genericrequests"`
		GenericResponses []real1019YAMLPayload `yaml:"genericresponses"`
		ReqTimestampMock time.Time             `yaml:"reqtimestampmock"`
		ResTimestampMock time.Time             `yaml:"restimestampmock"`
	} `yaml:"spec"`
	Noise struct {
		Value []string `yaml:"value"`
	} `yaml:"noise"`
	ConnectionID string `yaml:"connectionId"`
}

func loadReal1019SubsetMocksInternal(t *testing.T) []*models.Mock {
	t.Helper()
	p := filepath.Join("testdata", "real_1019", "real_subset_mocks.yaml")
	rawBytes, err := os.ReadFile(p)
	if err != nil {
		t.Fatalf("read %s: %v", p, err)
	}
	conv := func(in []real1019YAMLPayload) []models.Payload {
		out := make([]models.Payload, 0, len(in))
		for _, pl := range in {
			msgs := make([]models.OutputBinary, 0, len(pl.Message))
			for _, msg := range pl.Message {
				msgs = append(msgs, models.OutputBinary{Type: msg.Type, Data: msg.Data})
			}
			out = append(out, models.Payload{Origin: models.OriginType(pl.Origin), Message: msgs})
		}
		return out
	}
	var mocks []*models.Mock
	for _, chunk := range strings.Split(string(rawBytes), "\n---\n") {
		if strings.TrimSpace(chunk) == "" {
			continue
		}
		var rm real1019YAMLMock
		if err := yaml.Unmarshal([]byte(chunk), &rm); err != nil {
			t.Fatalf("unmarshal real_subset_mocks.yaml doc: %v", err)
		}
		if rm.Name == "" {
			continue
		}
		m := &models.Mock{
			Version:      models.Version(rm.Version),
			Kind:         models.Kind(rm.Kind),
			Name:         rm.Name,
			Noise:        rm.Noise.Value,
			ConnectionID: rm.ConnectionID,
			Spec: models.MockSpec{
				Metadata:         rm.Spec.Metadata,
				GenericRequests:  conv(rm.Spec.GenericRequests),
				GenericResponses: conv(rm.Spec.GenericResponses),
				ReqTimestampMock: rm.Spec.ReqTimestampMock,
				ResTimestampMock: rm.Spec.ResTimestampMock,
			},
		}
		switch rm.Spec.Metadata["lifetime"] {
		case "session":
			m.TestModeInfo.Lifetime = models.LifetimeSession
		case "perTest":
			m.TestModeInfo.Lifetime = models.LifetimePerTest
		}
		mocks = append(mocks, m)
	}
	if len(mocks) != 373 {
		t.Fatalf("expected 373 real mocks in real_subset_mocks.yaml, got %d", len(mocks))
	}
	return mocks
}

func TestTDS_Real373_HandshakeClassifierEvenWhenMasked(t *testing.T) {
	mocks := loadReal1019SubsetMocksInternal(t)
	byName := make(map[string]*models.Mock, len(mocks))
	for _, m := range mocks {
		byName[m.Name] = m
	}

	// Real PreLogin (mock-0, mock-1) and masked Login7 (mock-2, mock-8) MUST
	// be recognized as TDS handshakes even when mock-2 / mock-8 carry
	// keployPII + Noise, so they never leak into ShapeBucketIndex as Undecided
	// or into sharedMarkedReadPool.unparsed.
	for _, hsName := range []string{"mock-0", "mock-1", "mock-2", "mock-8"} {
		m := byName[hsName]
		if m == nil {
			t.Fatalf("missing real handshake mock %s", hsName)
		}
		if !isTDSHandshakeMock(m) {
			t.Fatalf("expected isTDSHandshakeMock(%s) == true", hsName)
		}
		if !isTDSHandshakeMockStrict(m) {
			t.Fatalf("expected isTDSHandshakeMockStrict(%s) == true", hsName)
		}
	}

	// Real masked OPENJSON RPC query (mock-3556 / entry-11) MUST NOT be
	// classified as a handshake.
	m3556 := byName["mock-3556"]
	if m3556 == nil {
		t.Fatalf("missing real RPC mock-3556")
	}
	if isTDSHandshakeMock(m3556) || isTDSHandshakeMockStrict(m3556) {
		t.Fatalf("mock-3556 (0x03 RPC) must not be classified as TDS handshake")
	}

	// Non-TDS binary payload starting with 0x10 must NOT trigger strict check.
	nonTDS := []byte{0x10, 0x01, 0x00, 0x2c, 0x00, 0x00, 0x00, 0x00,
		0x99, 0x99, 0x99, 0x99, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0,
		0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0}
	if isTDSHandshakeRawStrict(nonTDS) {
		t.Fatalf("non-TDS 0x10 frame with mismatched Login7 length must return false")
	}
}

func TestTDS_Real373_BuildPassMemoAndSinglePassAppMade(t *testing.T) {
	mocks := loadReal1019SubsetMocksInternal(t)
	memo := newGenericShapeSecretMemo()
	acc := newGenericShapeAppMadeAcc(memo)

	var (
		hsSkipped   int
		writesUndec int
		rpcParsed   int
		targetSh    string
		found3556   bool
		emailUnsaf  bool
		custClear   bool
		reqIDClear  bool
		dateSlotOK  bool
	)
	for _, m := range mocks {
		if isTDSHandshakeMock(m) {
			hsSkipped++
			continue
		}
		raw, _ := mockRecordedRawBounded(m)
		sh, ext, ok := extractGenericShapeBucketMockWithShapeAndMemo(m, memo)
		if isTDSOutsideWritePacket(raw) {
			if !ext.Undecided {
				t.Fatalf("write mock %s with masked JSON blob expected fail-closed Undecided=true", m.Name)
			}
			writesUndec++
			continue
		}
		if !ok || ext.Undecided || sh == "" {
			t.Fatalf("read mock %s failed memoized TDS extraction: ok=%v undecided=%v sh=%q", m.Name, ok, ext.Undecided, sh)
		}
		if targetSh == "" {
			targetSh = sh
		} else if sh != targetSh {
			t.Fatalf("read mock %s shape mismatch: got %q want %q", m.Name, sh, targetSh)
		}
		rpcParsed++
		acc.Observe(m, raw, ext.Slots)

		if m.Name == "mock-3556" {
			found3556 = true
			for _, sl := range ext.Slots {
				switch sl.FieldName {
				case "p0.email":
					emailUnsaf = sl.Class == integrations.ShapeBucketSlotUnsafe
				case "p0.filters[0].value":
					custClear = sl.Class == integrations.ShapeBucketSlotUUID && sl.Value != ""
				case "p0.request_id":
					reqIDClear = sl.Class == integrations.ShapeBucketSlotUUID && sl.Value != ""
				case "p1":
					dateSlotOK = sl.Class == integrations.ShapeBucketSlotDate && sl.Value == "2026-12-29"
				}
			}
		}
	}

	if hsSkipped != 4 || writesUndec != 9 || rpcParsed != 360 {
		t.Fatalf("expected 4 handshakes, 9 masked-JSON writes (Undecided), and 360 OPENJSON reads, got hs=%d writes=%d reads=%d",
			hsSkipped, writesUndec, rpcParsed)
	}
	if !found3556 || !emailUnsaf || !custClear || !reqIDClear || !dateSlotOK {
		t.Fatalf("mock-3556 slot extraction mismatch: found=%v emailUnsafe=%v custClear=%v reqIDClear=%v dateSlotOK=%v",
			found3556, emailUnsaf, custClear, reqIDClear, dateSlotOK)
	}

	// Build-pass memo MUST parse "email: generic.p1.email" once across all 369
	// non-handshake mocks and hit the RPM cache on all 101 duplicate copies of
	// the 102 byte-identical polls.
	if memo.piiFieldsParses != 1 {
		t.Fatalf("expected exactly 1 keployPIIFields parse across 369 mocks, got %d", memo.piiFieldsParses)
	}
	if memo.rpmCacheHits < 101 {
		t.Fatalf("expected >=101 RPM cache hits on identical polls + shared memo, got hits=%d misses=%d",
			memo.rpmCacheHits, memo.rpmCacheMisses)
	}

	// Single-pass appMade MUST deduplicate the 102 byte-identical polls to 1
	// observation (360 - 101 = 259 distinct OPENJSON requests) and classify
	// request_id as app-made while keeping customer_id (filters[0].value) clear.
	if acc.seenRecs != 259 {
		t.Fatalf("expected 259 distinct OPENJSON requests after 10:23 #1 poll dedup (360 - 101), got %d", acc.seenRecs)
	}
	am := acc.Finalize()
	if am == nil || !am.shouldWildcardInExactIndex() {
		t.Fatalf("expected appMade to wildcard request_id in exact index, got %+v", am)
	}
	if !am.fields[normGenericAppMadeFieldName("p0.request_id")] {
		t.Fatalf("expected p0.request_id to be classified app-made, got fields=%v", am.fields)
	}
	if am.fields[normGenericAppMadeFieldName("p0.filters[0].value")] {
		t.Fatalf("customer_id (p0.filters[0].value) must NOT be classified app-made, got fields=%v", am.fields)
	}
}

func TestTDS_SecretMemo_CompoundAnchoredLiteralNotMissed(t *testing.T) {
	memo := newGenericShapeSecretMemo()
	m := &models.Mock{
		Kind:  models.GENERIC,
		Name:  "compound-email-mock",
		Noise: []string{`^fake-user@shop-mail\.com$`},
		Spec: models.MockSpec{
			Metadata: map[string]string{
				"keployPII":       "v1:deadbeef",
				"keployPIIFields": "email: generic.note",
			},
		},
	}
	strictMask, okStrict := memo.strictValueKinds(m.Spec.Metadata["keployPIIFields"])
	if !okStrict || strictMask == 0 {
		t.Fatalf("expected strict email mask, got %v %v", strictMask, okStrict)
	}

	// Exact anchored match -> immediately masked.
	if masked, decided := memo.anchoredFastCheck(m, strictMask, false, "fake-user@shop-mail.com"); !decided || !masked {
		t.Fatalf("exact anchored literal must return masked=true decided=true, got masked=%v decided=%v", masked, decided)
	}
	// Compound string containing the masked literal MUST NOT be fast-skipped as clear.
	if masked, decided := memo.anchoredFastCheck(m, strictMask, false, "contact: fake-user@shop-mail.com"); decided && !masked {
		t.Fatalf("compound string containing anchored literal must NOT be fast-decided as clear")
	}
	// Clear customer UUID with strict email-only mask -> fast-decided as clear.
	if masked, decided := memo.anchoredFastCheck(m, strictMask, false, "ced3789a-a51f-4fb8-a3c9-5fe1e901eac3"); !decided || masked {
		t.Fatalf("clear UUID beside strict email-only mask must return masked=false decided=true, got masked=%v decided=%v", masked, decided)
	}
}

func TestTDS_WholeShapeBucketCache_NilAndFallbackSafe(t *testing.T) {
	if idx, ok := getOrBuildGenericWholeShapeBucketIndexByRecGen(context.Background(), nil, nil, integrations.ShapeBucketConfig{}); ok || idx != nil {
		t.Fatalf("nil db must return (nil, false), got (%v, %v)", idx, ok)
	}
}
