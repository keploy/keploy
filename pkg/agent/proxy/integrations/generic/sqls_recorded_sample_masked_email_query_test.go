package generic_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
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

type real1019YAMLMappings struct {
	Tests []struct {
		ID          string `yaml:"id"`
		MockEntries []struct {
			Name string `yaml:"name"`
		} `yaml:"mock_entries"`
	} `yaml:"tests"`
}

func loadReal1019Fixture(t *testing.T) ([]*models.Mock, []models.TestWindow, map[string]string) {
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
	for _, rw := range rawWins {
		if len(rw) != 3 {
			t.Fatalf("unexpected windows.json row: %v", rw)
		}
		st, err1 := time.Parse(time.RFC3339Nano, rw[1])
		en, err2 := time.Parse(time.RFC3339Nano, rw[2])
		if err1 != nil || err2 != nil {
			t.Fatalf("parse windows.json timestamps %v: %v / %v", rw, err1, err2)
		}
		windows = append(windows, models.TestWindow{TestCase: rw[0], Start: st, End: en})
	}
	var mp real1019YAMLMappings
	if err := yaml.Unmarshal(bMap, &mp); err != nil {
		t.Fatalf("unmarshal mappings.yaml: %v", err)
	}
	owners := make(map[string]string)
	for _, tc := range mp.Tests {
		for _, me := range tc.MockEntries {
			owners[me.Name] = tc.ID
		}
	}
	convP := func(in []real1019YAMLPayload) []models.Payload {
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
	dec := yaml.NewDecoder(bytes.NewReader(bMocks))
	var mocks []*models.Mock
	for {
		var rm real1019YAMLMock
		derr := dec.Decode(&rm)
		if derr == io.EOF {
			break
		}
		if derr != nil {
			t.Fatalf("decode mock yaml: %v", derr)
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
				GenericRequests:  convP(rm.Spec.GenericRequests),
				GenericResponses: convP(rm.Spec.GenericResponses),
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
		if _, ok := owners[m.Name]; !ok {
			owners[m.Name] = ""
		}
	}
	return mocks, windows, owners
}

func real1019DecodeUTF16ASCIIAt(raw []byte, start int) string {
	var sb strings.Builder
	for i := start; i+1 < len(raw); i += 2 {
		v := binary.LittleEndian.Uint16(raw[i : i+2])
		if v >= 32 && v < 127 {
			sb.WriteByte(byte(v))
		}
	}
	return sb.String()
}

func real1019DecodeUTF16ASCII(raw []byte) string {
	s0 := real1019DecodeUTF16ASCIIAt(raw, 0)
	if strings.Contains(s0, "OPENJSON") || strings.Contains(s0, "own-") {
		return s0
	}
	s1 := real1019DecodeUTF16ASCIIAt(raw, 1)
	if strings.Contains(s1, "OPENJSON") || strings.Contains(s1, "own-") {
		return s1
	}
	return s0
}

func real1019ReplaceUTF16SameLen(raw []byte, oldStr, newStr string) ([]byte, bool) {
	if len(oldStr) != len(newStr) {
		return nil, false
	}
	enc := func(s string) []byte {
		u := utf16.Encode([]rune(s))
		b := make([]byte, len(u)*2)
		for i, v := range u {
			binary.LittleEndian.PutUint16(b[i*2:], v)
		}
		return b
	}
	oldB := enc(oldStr)
	newB := enc(newStr)
	idx := bytes.Index(raw, oldB)
	if idx < 0 {
		return nil, false
	}
	out := append([]byte(nil), raw...)
	copy(out[idx:idx+len(newB)], newB)
	return out, true
}

func real1019DecodeRespOwnTag(resp []models.Payload) string {
	if len(resp) == 0 || len(resp[0].Message) == 0 {
		return ""
	}
	raw, err := base64.StdEncoding.DecodeString(resp[0].Message[0].Data)
	if err != nil {
		return resp[0].Message[0].Data
	}
	txt := real1019DecodeUTF16ASCII(raw)
	if i := strings.Index(txt, "own-"); i >= 0 {
		end := i + 4
		for end < len(txt) && txt[end] >= '0' && txt[end] <= '9' {
			end++
		}
		return txt[i:end]
	}
	return txt
}

type real1019LiveQuery struct {
	mockName string
	custID   string
	wantOwn  string
	recRaw   []byte
	liveRaw  []byte
}

func real1019ExtractOpenJSONQueries(t *testing.T, mocks []*models.Mock, owners map[string]string) []real1019LiveQuery {
	t.Helper()
	seenCust := make(map[string]bool)
	var out []real1019LiveQuery
	for _, m := range mocks {
		if m == nil || owners[m.Name] != "" || len(m.Spec.GenericRequests) != 1 || len(m.Spec.GenericRequests[0].Message) == 0 || len(m.Noise) == 0 {
			continue
		}
		raw, err := base64.StdEncoding.DecodeString(m.Spec.GenericRequests[0].Message[0].Data)
		if err != nil || len(raw) < 200 || raw[0] != 0x03 {
			continue
		}
		txt := real1019DecodeUTF16ASCII(raw)
		if !strings.Contains(txt, "OPENJSON") || !strings.Contains(txt, `"request_id":"`) || !strings.Contains(txt, `"email":"`) {
			continue
		}
		wantOwn := real1019DecodeRespOwnTag(m.Spec.GenericResponses)
		if !strings.HasPrefix(wantOwn, "own-") {
			continue
		}
		reqPos := strings.Index(txt, `"request_id":"`)
		emPos := strings.Index(txt, `"email":"`)
		valPos := strings.Index(txt, `"customer_id","value":"`)
		if reqPos < 0 || emPos < 0 || valPos < 0 {
			continue
		}
		reqStart := reqPos + len(`"request_id":"`)
		reqEnd := strings.IndexByte(txt[reqStart:], '"')
		emStart := emPos + len(`"email":"`)
		emEnd := strings.IndexByte(txt[emStart:], '"')
		valStart := valPos + len(`"customer_id","value":"`)
		valEnd := strings.IndexByte(txt[valStart:], '"')
		if reqEnd != 36 || emEnd < 10 || valEnd != 36 {
			continue
		}
		oldReqID := txt[reqStart : reqStart+reqEnd]
		oldEmail := txt[emStart : emStart+emEnd]
		custID := txt[valStart : valStart+valEnd]
		if seenCust[custID] {
			continue
		}
		seenCust[custID] = true
		idx := len(out) + 1
		newReqID := fmt.Sprintf("aaaaaaaa-bbbb-4ccc-8ddd-%012d", idx)
		prefix := fmt.Sprintf("live%04d", idx)
		pad := len(oldEmail) - len(prefix) - len("@shop-live.test")
		if pad < 0 {
			pad = 0
		}
		newEmail := prefix + strings.Repeat("z", pad) + "@shop-live.test"
		if len(newEmail) > len(oldEmail) {
			newEmail = newEmail[:len(oldEmail)]
		}
		mut1, ok1 := real1019ReplaceUTF16SameLen(raw, oldReqID, newReqID)
		if !ok1 {
			continue
		}
		mut2, ok2 := real1019ReplaceUTF16SameLen(mut1, oldEmail, newEmail)
		if !ok2 {
			continue
		}
		out = append(out, real1019LiveQuery{
			mockName: m.Name,
			custID:   custID,
			wantOwn:  wantOwn,
			recRaw:   raw,
			liveRaw:  mut2,
		})
	}
	return out
}

// TestGeneric_SQLServerReal369_CustQLMail_GapAndOpen_200c verifies the real
// cut-down SQL Server recording: OPENJSON(@p1, '$.filters') carrying a clear
// customer_id UUID beside a masked email (keployPIIFields: email: generic.p1.email), a
// fresh per-call request_id UUID, 102 identical background polls, and 2 Login7
// handshakes across 9 pauses (Pause 3 in RAM, pauses 1, 2, 4..9 on disk).
func TestGeneric_SQLServerReal369_CustQLMail_GapAndOpen_200c(t *testing.T) {
	ctx := context.Background()
	generic.SetPayloadHook(nil)
	t.Cleanup(func() { generic.SetPayloadHook(nil) })

	allMocks, windows, owners := loadReal1019Fixture(t)
	if len(allMocks) < 300 {
		t.Fatalf("expected >=300 real subset mocks, got %d", len(allMocks))
	}
	queries := real1019ExtractOpenJSONQueries(t, allMocks, owners)
	if len(queries) < 50 {
		t.Fatalf("expected >=50 distinct OPENJSON customer queries in real subset, got %d", len(queries))
	}
	// Confirm mock-3556 (entry-11.yaml, own-3000001) is covered.
	has3556 := false
	for _, q := range queries {
		if q.mockName == "mock-3556" && q.wantOwn == "own-3000001" {
			has3556 = true
			break
		}
	}
	if !has3556 {
		t.Fatalf("real subset fixture missing mock-3556 (own-3000001)")
	}

	byName := make(map[string]*models.Mock, len(allMocks))
	p3Start, p3End := windows[2].End, windows[3].Start
	var ramPause3 []*models.Mock
	var openT4Own []*models.Mock
	for _, m := range allMocks {
		byName[m.Name] = m
		ts := m.Spec.ReqTimestampMock
		if !ts.Before(p3Start) && ts.Before(p3End) && owners[m.Name] == "" {
			ramPause3 = append(ramPause3, m)
		}
		if owners[m.Name] == windows[3].TestCase {
			openT4Own = append(openT4Own, m)
		}
	}
	if len(ramPause3) < 20 {
		t.Fatalf("expected >=20 Pause-3 RAM mocks, got %d", len(ramPause3))
	}

	makeManager := func(rangeAllCounter *atomic.Int64) *proxy.MockManager {
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		liveNow := windows[len(windows)-1].End.Add(5 * time.Minute)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		mm.SeedRecordedWindows(windows)
		testNames := make([]string, len(windows))
		for i, w := range windows {
			testNames[i] = w.TestCase
		}
		mm.SetColdCacheOwners(owners, testNames, nil, false)
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			if rangeAllCounter != nil {
				rangeAllCounter.Add(1)
			}
			for _, m := range allMocks {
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
		mm.SetMocksWithWindow(nil, ramPause3, models.BaseTime, liveNow.Add(time.Hour))
		ramNames := make([]string, len(ramPause3))
		for i, m := range ramPause3 {
			ramNames[i] = m.Name
		}
		mm.ServeExactBackground(models.RecordedWithS12Routing, ramNames, nil)
		mm.ServeExactTest(windows[2].TestCase, nil)
		mm.ServeExactPool("gap-3", ramNames)
		return mm
	}

	t.Run("one_caller_gap_and_open_all_own_rows_right_and_unrecorded_refused", func(t *testing.T) {
		var rangeAllCalls atomic.Int64
		mm := makeManager(&rangeAllCalls)

		verifyAll := func(state string) {
			right, wrong, refused := 0, 0, 0
			firstErr := ""
			for _, q := range queries {
				ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{q.liveRaw}, mm)
				if err != nil {
					t.Fatalf("%s %s err=%v", state, q.mockName, err)
				}
				if !ok || len(resp) == 0 {
					refused++
					if firstErr == "" {
						firstErr = fmt.Sprintf("%s (%s) refused", q.mockName, q.wantOwn)
					}
					continue
				}
				got := real1019DecodeRespOwnTag(resp)
				if got == q.wantOwn {
					right++
				} else {
					wrong++
					if firstErr == "" {
						firstErr = fmt.Sprintf("%s: want %s got %s", q.mockName, q.wantOwn, got)
					}
				}
			}
			if right != len(queries) || wrong != 0 || refused != 0 {
				t.Fatalf("%s real-369 clear-ID+masked-email+fresh-request_id: right=%d/%d wrong=%d refused=%d; first=%s",
					state, right, len(queries), wrong, refused, firstErr)
			}
			// Unrecorded customer_id MUST refuse (never steal another person's row).
			unrecRaw, okMut := real1019ReplaceUTF16SameLen(queries[0].liveRaw, queries[0].custID, "deadbeef-dead-4bee-8fed-999999999999")
			if !okMut {
				t.Fatalf("failed to mutate customer_id for unrecorded check")
			}
			if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{unrecRaw}, mm); err != nil || ok {
				t.Fatalf("%s unrecorded customer_id must refuse, got ok=%v resp=%q err=%v", state, ok, real1019DecodeRespOwnTag(resp), err)
			}
		}

		verifyAll("gap")
		if got := rangeAllCalls.Load(); got > 5 {
			t.Fatalf("gap single-index RangeAll calls=%d (want <=5 cold build, no cascade)", got)
		}

		// Condition (d) / 10:08: byte-equal call answered even when recording already served.
		for rep := 0; rep < 2; rep++ {
			ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{queries[0].recRaw}, mm)
			if err != nil || !ok || real1019DecodeRespOwnTag(resp) != queries[0].wantOwn {
				t.Fatalf("gap byte-equal repeat %d: want ok=true %s, got ok=%v %q err=%v",
					rep, queries[0].wantOwn, ok, real1019DecodeRespOwnTag(resp), err)
			}
		}

		// Switch to open test (get-t-by-id-4) using real test window (not BaseTime new-set sentinel) and verify all own rows right too.
		mm.SetMocksWithWindow(openT4Own, ramPause3, windows[3].Start, windows[3].End)
		mm.ServeExactTest(windows[3].TestCase, openT4Own)
		verifyAll("open")
	})

	t.Run("200_concurrent_callers_gap_and_open_singleflight_all_right", func(t *testing.T) {
		var rangeAllCalls atomic.Int64
		mm := makeManager(&rangeAllCalls)

		run200 := func(state string) {
			rangeAllCalls.Store(0)
			const nCallers = 200
			var right, wrong, refused atomic.Int64
			var firstErrMu sync.Mutex
			firstErr := ""
			start := time.Now()
			var wg sync.WaitGroup
			for c := 0; c < nCallers; c++ {
				q := queries[c%len(queries)]
				// Give every concurrent caller a distinct fresh request_id.
				origReq := fmt.Sprintf("aaaaaaaa-bbbb-4ccc-8ddd-%012d", (c%len(queries))+1)
				uniqReq := fmt.Sprintf("bbbbbbbb-cccc-4ddd-8eee-%012d", c+1)
				callRaw, okM := real1019ReplaceUTF16SameLen(q.liveRaw, origReq, uniqReq)
				if !okM {
					callRaw = q.liveRaw
				}
				wg.Add(1)
				go func(raw []byte, want, name string) {
					defer wg.Done()
					ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{raw}, mm)
					if err != nil || !ok || len(resp) == 0 {
						refused.Add(1)
						firstErrMu.Lock()
						if firstErr == "" {
							firstErr = fmt.Sprintf("%s (%s) refused err=%v", name, want, err)
						}
						firstErrMu.Unlock()
						return
					}
					got := real1019DecodeRespOwnTag(resp)
					if got == want {
						right.Add(1)
					} else {
						wrong.Add(1)
						firstErrMu.Lock()
						if firstErr == "" {
							firstErr = fmt.Sprintf("%s: want %s got %s", name, want, got)
						}
						firstErrMu.Unlock()
					}
				}(callRaw, q.wantOwn, q.mockName)
			}
			wg.Wait()
			elapsed := time.Since(start)
			t.Logf("%s 200c on real-369: right=%d wrong=%d refused=%d elapsed=%v rangeAllCalls=%d",
				state, right.Load(), wrong.Load(), refused.Load(), elapsed, rangeAllCalls.Load())
			if right.Load() != nCallers || wrong.Load() != 0 || refused.Load() != 0 {
				t.Fatalf("%s 200c want 200/0/0, got right=%d wrong=%d refused=%d; first=%s",
					state, right.Load(), wrong.Load(), refused.Load(), firstErr)
			}
			maxScans := int64(4)
			if state == "open" {
				maxScans = 1
			}
			if rangeAllCalls.Load() > maxScans {
				t.Fatalf("%s 200c RangeAll calls=%d (want <=%d singleflight)", state, rangeAllCalls.Load(), maxScans)
			}
		}

		run200("gap")
		mm.SetMocksWithWindow(openT4Own, ramPause3, windows[3].Start, windows[3].End)
		mm.ServeExactTest(windows[3].TestCase, openT4Own)
		run200("open")
	})
}
