package generic_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf16"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/generic"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
	"gopkg.in/yaml.v3"
)

type real1025YAMLPayload struct {
	Origin  string `yaml:"origin"`
	Message []struct {
		Type string `yaml:"type"`
		Data string `yaml:"data"`
	} `yaml:"message"`
}

type real1025YAMLMock struct {
	Version string `yaml:"version"`
	Kind    string `yaml:"kind"`
	Name    string `yaml:"name"`
	Spec    struct {
		Metadata         map[string]string     `yaml:"metadata"`
		GenericRequests  []real1025YAMLPayload `yaml:"genericrequests"`
		GenericResponses []real1025YAMLPayload `yaml:"genericresponses"`
		ReqTimestampMock time.Time             `yaml:"reqtimestampmock"`
		ResTimestampMock time.Time             `yaml:"restimestampmock"`
	} `yaml:"spec"`
	Noise struct {
		Value []string `yaml:"value"`
	} `yaml:"noise"`
	ConnectionID string `yaml:"connectionId"`
}

type real1025YAMLMappings struct {
	Tests []struct {
		ID          string `yaml:"id"`
		MockEntries []struct {
			Name string `yaml:"name"`
		} `yaml:"mock_entries"`
	} `yaml:"tests"`
}

type real1025Fixture struct {
	mocks       []*models.Mock
	byName      map[string]*models.Mock
	windows     []models.TestWindow
	testNames   []string
	ownerByName map[string]string
	poolNames   []string
	openMocks   map[string][]*models.Mock
}

func loadReal1025Fixture(t *testing.T) *real1025Fixture {
	t.Helper()
	dir := filepath.Join("testdata", "tds_sample")
	bMocks, err := os.ReadFile(filepath.Join(dir, "real_subset_mocks.yaml"))
	if err != nil {
		t.Fatalf("read real_subset_mocks.yaml: %v", err)
	}
	bWin, err := os.ReadFile(filepath.Join(dir, "windows.json"))
	if err != nil {
		t.Fatalf("read windows.json: %v", err)
	}
	bMap, err := os.ReadFile(filepath.Join(dir, "mappings.yaml"))
	if err != nil {
		t.Fatalf("read mappings.yaml: %v", err)
	}
	var rawWins [][]string
	if err := json.Unmarshal(bWin, &rawWins); err != nil {
		t.Fatalf("unmarshal windows.json: %v", err)
	}
	windows := make([]models.TestWindow, 0, len(rawWins))
	testNames := make([]string, 0, len(rawWins))
	for _, rw := range rawWins {
		st, _ := time.Parse(time.RFC3339Nano, rw[1])
		en, _ := time.Parse(time.RFC3339Nano, rw[2])
		windows = append(windows, models.TestWindow{TestCase: rw[0], Start: st, End: en})
		testNames = append(testNames, rw[0])
	}
	var rawMap real1025YAMLMappings
	if err := yaml.Unmarshal(bMap, &rawMap); err != nil {
		t.Fatalf("unmarshal mappings.yaml: %v", err)
	}
	ownerByName := make(map[string]string, 128)
	for _, tc := range rawMap.Tests {
		for _, me := range tc.MockEntries {
			ownerByName[me.Name] = tc.ID
		}
	}

	conv := func(in []real1025YAMLPayload) []models.Payload {
		out := make([]models.Payload, 0, len(in))
		for _, p := range in {
			msgs := make([]models.OutputBinary, 0, len(p.Message))
			for _, m := range p.Message {
				msgs = append(msgs, models.OutputBinary{Type: m.Type, Data: m.Data})
			}
			out = append(out, models.Payload{Origin: models.OriginType(p.Origin), Message: msgs})
		}
		return out
	}

	fx := &real1025Fixture{
		byName:      make(map[string]*models.Mock, 400),
		windows:     windows,
		testNames:   testNames,
		ownerByName: ownerByName,
		openMocks:   make(map[string][]*models.Mock, len(testNames)),
	}
	for _, part := range strings.Split(string(bMocks), "\n---\n") {
		if strings.TrimSpace(part) == "" {
			continue
		}
		var rm real1025YAMLMock
		if err := yaml.Unmarshal([]byte(part), &rm); err != nil {
			t.Fatalf("unmarshal mock: %v", err)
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
		fx.mocks = append(fx.mocks, m)
		fx.byName[m.Name] = m
		if tcID, owned := ownerByName[m.Name]; owned {
			fx.openMocks[tcID] = append(fx.openMocks[tcID], m)
		} else {
			fx.poolNames = append(fx.poolNames, m.Name)
		}
	}
	return fx
}

func cloneReal1025Mock(m *models.Mock) *models.Mock {
	if m == nil {
		return nil
	}
	cp := *m
	if m.Spec.Metadata != nil {
		cp.Spec.Metadata = make(map[string]string, len(m.Spec.Metadata))
		for k, v := range m.Spec.Metadata {
			cp.Spec.Metadata[k] = v
		}
	}
	if len(m.Noise) > 0 {
		cp.Noise = append([]string(nil), m.Noise...)
	}
	cp.Spec.GenericRequests = append([]models.Payload(nil), m.Spec.GenericRequests...)
	cp.Spec.GenericResponses = append([]models.Payload(nil), m.Spec.GenericResponses...)
	return &cp
}

func decodeReal1025ReqBytes(t *testing.T, m *models.Mock) []byte {
	t.Helper()
	msg := m.Spec.GenericRequests[0].Message[0]
	if msg.Type == "binary" {
		raw, err := base64.StdEncoding.DecodeString(msg.Data)
		if err != nil {
			t.Fatalf("decode req %s: %v", m.Name, err)
		}
		return raw
	}
	return []byte(msg.Data)
}

func decodeReal1025RespASCII(resp []models.Payload) string {
	var raw []byte
	for _, p := range resp {
		for _, msg := range p.Message {
			if msg.Type == "binary" {
				b, _ := base64.StdEncoding.DecodeString(msg.Data)
				raw = append(raw, b...)
			} else {
				raw = append(raw, []byte(msg.Data)...)
			}
		}
	}
	return extractUTF16LEASCII1025(raw)
}

func encodeUTF16LE1025(s string) []byte {
	u := utf16.Encode([]rune(s))
	b := make([]byte, len(u)*2)
	for i, v := range u {
		binary.LittleEndian.PutUint16(b[i*2:], v)
	}
	return b
}

func replaceUTF16LE1025(t *testing.T, pkt []byte, oldStr, newStr string) []byte {
	t.Helper()
	oldB, newB := encodeUTF16LE1025(oldStr), encodeUTF16LE1025(newStr)
	if len(oldB) != len(newB) {
		t.Fatalf("replaceUTF16LE1025 length mismatch: %q vs %q", oldStr, newStr)
	}
	idx := bytes.Index(pkt, oldB)
	if idx < 0 {
		t.Fatalf("replaceUTF16LE1025 substring %q not found in TDS packet", oldStr)
	}
	out := append([]byte(nil), pkt...)
	copy(out[idx:idx+len(newB)], newB)
	return out
}

func extractUTF16LEASCII1025(pkt []byte) string {
	var sb strings.Builder
	for i := 0; i+1 < len(pkt); i++ {
		if pkt[i] >= 0x20 && pkt[i] <= 0x7e && pkt[i+1] == 0x00 {
			sb.WriteByte(pkt[i])
			i++
		}
	}
	return sb.String()
}

var (
	real1025ReqIDRe = regexp.MustCompile(`"request_id":"([0-9a-f-]{36})"`)
	real1025EmailRe = regexp.MustCompile(`"email":"([^"]+)"`)
	real1025CustRe  = regexp.MustCompile(`"value":"([0-9a-f-]{36})"`)
	real1025OwnRe   = regexp.MustCompile(`own-[0-9]+`)
)

type real1025CustomerCase struct {
	mockName string
	custID   string
	recReqID string
	recEmail string
	wantOwn  string
	recRaw   []byte
}

func extractReal1025CustomerCases(t *testing.T, fx *real1025Fixture, wantN int) []real1025CustomerCase {
	t.Helper()
	seenCust := make(map[string]bool, wantN+2)
	var out []real1025CustomerCase

	tryAdd := func(m *models.Mock) {
		if m == nil || len(m.Spec.GenericRequests) != 1 || len(m.Spec.GenericResponses) == 0 {
			return
		}
		raw := decodeReal1025ReqBytes(t, m)
		if len(raw) < 8 || raw[0] != 0x03 {
			return
		}
		txt := extractUTF16LEASCII1025(raw)
		mReq := real1025ReqIDRe.FindStringSubmatch(txt)
		mEmail := real1025EmailRe.FindStringSubmatch(txt)
		mCust := real1025CustRe.FindStringSubmatch(txt)
		if len(mReq) < 2 || len(mEmail) < 2 || len(mCust) < 2 {
			return
		}
		ansTxt := decodeReal1025RespASCII(m.Spec.GenericResponses)
		own := real1025OwnRe.FindString(ansTxt)
		if own == "" || seenCust[mCust[1]] {
			return
		}
		seenCust[mCust[1]] = true
		out = append(out, real1025CustomerCase{
			mockName: m.Name,
			custID:   mCust[1],
			recReqID: mReq[1],
			recEmail: mEmail[1],
			wantOwn:  own,
			recRaw:   raw,
		})
	}

	// Always put entry-11 (mock-3556, answer own-3000001) first.
	tryAdd(fx.byName["mock-3556"])
	for _, name := range fx.poolNames {
		if len(out) >= wantN {
			break
		}
		tryAdd(fx.byName[name])
	}
	if len(out) < wantN {
		t.Fatalf("expected at least %d distinct real customer cases, found %d", wantN, len(out))
	}
	return out
}

// buildLiveReal1025Call rewrites ONLY request_id (fresh UUID) and email
// (different equal-length live email) on a real recorded TDS RPC packet,
// optionally also rewriting customer_id for a never-recorded customer check.
func buildLiveReal1025Call(t *testing.T, c real1025CustomerCase, seq int, overrideCustID string) []byte {
	t.Helper()
	freshReqID := fmt.Sprintf("11111111-2222-4333-8444-%012x", seq+1)
	liveEmail := strings.Repeat("a", len(c.recEmail)-len("@live-mail.com")) + "@live-mail.com"
	pkt := replaceUTF16LE1025(t, c.recRaw, c.recReqID, freshReqID)
	pkt = replaceUTF16LE1025(t, pkt, c.recEmail, liveEmail)
	if overrideCustID != "" {
		pkt = replaceUTF16LE1025(t, pkt, c.custID, overrideCustID)
	}
	return pkt
}

// countingReal1025DB holds a real disk-backed *proxy.MockManager and counts
// RangeAllRecordedSet scans so 200-caller concurrency proofs verify single-
// build scaling.
type countingReal1025DB struct {
	*proxy.MockManager
	rangeAllCalls *atomic.Int64
}

func newReal1025MockManager(t *testing.T, fx *real1025Fixture, state string) (*countingReal1025DB, time.Time) {
	t.Helper()
	logger := zap.NewNop()
	mm := proxy.NewMockManager(nil, nil, logger)
	t.Cleanup(mm.Close)
	mm.SetExactMatching(true)
	liveNow := fx.windows[len(fx.windows)-1].End.Add(2 * time.Hour)
	mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
	mm.SeedRecordedWindows(fx.windows)

	clones := make([]*models.Mock, len(fx.mocks))
	byName := make(map[string]*models.Mock, len(fx.mocks))
	owners := make(map[string]string, len(fx.mocks))
	var ramPool []*models.Mock
	var ramNames []string
	var t2Own []*models.Mock
	for i, m := range fx.mocks {
		cp := cloneReal1025Mock(m)
		ownTC := fx.ownerByName[cp.Name]
		if ownTC != "" {
			cp.TestModeInfo.IsFiltered = true
		}
		clones[i] = cp
		byName[cp.Name] = cp
		owners[cp.Name] = ownTC
		if ownTC == "get-t-by-id-2" {
			t2Own = append(t2Own, cp)
		}
		// Keep ONLY pause_3 mocks in RAM so pause_1 mock-3556 is genuinely
		// disk-evicted, matching the real lane 1:1.
		if ownTC == "" && len(fx.windows) >= 4 &&
			cp.Spec.ReqTimestampMock.After(fx.windows[2].End) &&
			cp.Spec.ReqTimestampMock.Before(fx.windows[3].Start) {
			ramPool = append(ramPool, cp)
			ramNames = append(ramNames, cp.Name)
		}
	}

	var rangeAllCalls atomic.Int64
	mm.SetColdCacheOwners(owners, fx.testNames, nil, false)
	mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
		rangeAllCalls.Add(1)
		for _, m := range clones {
			cp := m.DeepCopy()
			if !visit(cp.Name, func() (*models.Mock, error) { return cp, nil }) {
				break
			}
		}
		return nil
	})
	mm.SetRecordedByName(func(name string) (*models.Mock, error) {
		if m, ok := byName[name]; ok {
			return m.DeepCopy(), nil
		}
		return nil, nil
	})
	mm.SetMocksWithWindow(t2Own, ramPool, models.BaseTime, liveNow.Add(time.Hour))
	mm.ServeExactBackground(models.RecordedWithS12Routing, ramNames, nil)
	if state == "open" {
		mm.ServeExactTest("get-t-by-id-2", t2Own)
	} else {
		mm.ServeExactTest("get-t-by-id-3", nil)
		mm.ServeExactPool("after-get-t-by-id-3", ramNames)
	}
	return &countingReal1025DB{MockManager: mm, rangeAllCalls: &rangeAllCalls}, liveNow
}

// TestTDS_Real373_Replay_1025_ClauseAtoD_And200Callers exercises the real
// 373-mock subset of sqlserver-full-1230:
//   - Clause (a): 1-caller 100% RIGHT rows on real OPENJSON masked queries
//     (entry-11 mock-3556 -> own-3000001 + 10 more recorded customers) with
//     fresh request_id and different live email, in BOTH pause and open states.
//   - Clause (c): Never-recorded customer ID refused (0 foreign rows) in BOTH
//     pause and open states.
//   - Clause (d): Byte-equal repeat of a recorded call is answered in BOTH
//     states.
//   - 200-caller concurrency: 200 goroutines hitting real recorded + never-
//     recorded customers concurrently get 100% right / 0 wrong rows with
//     bounded RangeAllRecordedSet builds (no per-caller rebuild storm).
func TestTDS_Real373_Replay_1025_ClauseAtoD_And200Callers(t *testing.T) {
	ctx := context.Background()
	logger := zap.NewNop()
	fx := loadReal1025Fixture(t)
	cases := extractReal1025CustomerCases(t, fx, 11)

	for _, state := range []string{"pause", "open"} {
		t.Run(state+"_1c_clause_a_c_d", func(t *testing.T) {
			db, _ := newReal1025MockManager(t, fx, state)

			// Clause (a): every recorded customer with a fresh request_id and
			// different live email MUST get its own exact recorded row.
			for i, c := range cases {
				livePkt := buildLiveReal1025Call(t, c, i, "")
				ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{livePkt}, db)
				if err != nil {
					t.Fatalf("[%s] case %d (%s): unexpected err: %v", state, i, c.mockName, err)
				}
				got := decodeReal1025RespASCII(resp)
				if !ok || !strings.Contains(got, c.wantOwn) {
					t.Fatalf("[%s] Clause (a) case %d (%s cust=%s): got ok=%v resp=%q want %q",
						state, i, c.mockName, c.custID, ok, got, c.wantOwn)
				}
			}

			// Clause (d) / 10:08: byte-equal repeat of entry-11 (mock-3556)
			// MUST still be answered with its exact recorded row.
			okEq, respEq, errEq := generic.FuzzyMatchForTest(ctx, logger, [][]byte{cases[0].recRaw}, db)
			gotEq := decodeReal1025RespASCII(respEq)
			if errEq != nil || !okEq || !strings.Contains(gotEq, cases[0].wantOwn) {
				t.Fatalf("[%s] Clause (d) byte-equal repeat failed: ok=%v resp=%q want %q err=%v",
					state, okEq, gotEq, cases[0].wantOwn, errEq)
			}

			// Clause (c): never-recorded customer ID MUST be refused (0 foreign rows).
			neverPkt := buildLiveReal1025Call(t, cases[0], 999, "ffffffff-eeee-4ddd-8ccc-bbbbbbbbbbbb")
			okNever, respNever, errNever := generic.FuzzyMatchForTest(ctx, logger, [][]byte{neverPkt}, db)
			if errNever != nil {
				t.Fatalf("[%s] Clause (c) never-recorded unexpected err: %v", state, errNever)
			}
			if okNever {
				t.Fatalf("[%s] Clause (c) WRONG DATA: never-recorded customer served %q",
					state, decodeReal1025RespASCII(respNever))
			}
		})

		t.Run(state+"_200c_concurrent_single_build", func(t *testing.T) {
			db, _ := newReal1025MockManager(t, fx, state)
			const callers = 200
			start := make(chan struct{})
			var (
				wg       sync.WaitGroup
				recOK    atomic.Int64
				recWrong atomic.Int64
				nevRef   atomic.Int64
				nevWrong atomic.Int64
			)
			for g := 0; g < callers; g++ {
				wg.Add(1)
				go func(id int) {
					defer wg.Done()
					<-start
					if id%5 == 0 {
						// 40 never-recorded callers
						neverCust := fmt.Sprintf("ffffffff-eeee-4ddd-8ccc-%012x", id+1)
						pkt := buildLiveReal1025Call(t, cases[0], 1000+id, neverCust)
						ok, _, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{pkt}, db)
						if err == nil && !ok {
							nevRef.Add(1)
						} else {
							nevWrong.Add(1)
						}
						return
					}
					c := cases[id%len(cases)]
					pkt := buildLiveReal1025Call(t, c, 2000+id, "")
					ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{pkt}, db)
					if err == nil && ok && strings.Contains(decodeReal1025RespASCII(resp), c.wantOwn) {
						recOK.Add(1)
					} else {
						recWrong.Add(1)
					}
				}(g)
			}
			close(start)
			wg.Wait()

			if recOK.Load() != 160 || recWrong.Load() != 0 {
				t.Fatalf("[%s/200c] recorded callers: ok=%d wrong=%d want 160/0",
					state, recOK.Load(), recWrong.Load())
			}
			if nevRef.Load() != 40 || nevWrong.Load() != 0 {
				t.Fatalf("[%s/200c] never-recorded callers: refused=%d wrong=%d want 40/0",
					state, nevRef.Load(), nevWrong.Load())
			}
			// Must NOT do per-caller RangeAllRecordedSet rebuilds: bounded
			// single-build caches across 200 callers (ShapeBucket, Marked,
			// AppMade, OpenOwnGuard, and Commit 6D MayServe wholeShapes).
			if scans := db.rangeAllCalls.Load(); scans > 5 {
				t.Fatalf("[%s/200c] RangeAllRecordedSet storm: got %d scans across 200 callers (want <= 5)",
					state, scans)
			}
		})
	}
}
