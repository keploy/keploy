package http

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	nethttp "net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mocknoise/learnkit"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// learnkitHTTPDB wraps learnWordTestDB with the exact MockMemDb facets
// exercised by learnkit.Run: LearnEnded, LearnDirtyTracker (TestDirty),
// incomplete recorded-set scans (ListComplete=false), and incomplete inbound
// origin (OriginIncomplete=true).
type learnkitHTTPDB struct {
	*learnWordTestDB
	lkMu             sync.Mutex
	learnEnded       bool
	testDirty        bool
	listComplete     bool
	originIncomplete bool
	mappedOther      map[string]bool
	reusableNames    map[string]bool
	knownBgShapes    map[string]bool
	loadErrByName    map[string]bool
	restageCbs       map[any]func()
	stagingEpoch     uint64
	scans            *atomic.Int64
	cancelGate       chan struct{}
}

func (d *learnkitHTTPDB) ExactMatchingArmed() bool {
	return d.exact
}

func (d *learnkitHTTPDB) MockCursorIndex(key string, n int) int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.mayServeDoorDB.MockCursorIndex(key, n)
}

func (d *learnkitHTTPDB) AdvanceMockCursor(key string, servedIdx, n int) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.mayServeDoorDB.AdvanceMockCursor(key, servedIdx, n)
}

func (d *learnkitHTTPDB) StagingEpoch() uint64 {
	d.lkMu.Lock()
	ep := d.stagingEpoch
	d.lkMu.Unlock()
	if ep == 0 {
		return 1
	}
	return ep
}

func (d *learnkitHTTPDB) WhenRestaged(slot any, release func()) {
	d.lkMu.Lock()
	if d.restageCbs == nil {
		d.restageCbs = make(map[any]func())
	}
	d.restageCbs[slot] = release
	d.lkMu.Unlock()
}

func (d *learnkitHTTPDB) fireRestage() {
	d.lkMu.Lock()
	cbs := make([]func(), 0, len(d.restageCbs))
	for _, fn := range d.restageCbs {
		if fn != nil {
			cbs = append(cbs, fn)
		}
	}
	d.lkMu.Unlock()
	for _, fn := range cbs {
		fn()
	}
}

func (d *learnkitHTTPDB) GetUnFilteredMocks() ([]*models.Mock, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if len(d.sessionPool) == 0 {
		return nil, nil
	}
	out := make([]*models.Mock, 0, len(d.sessionPool))
	for _, m := range d.sessionPool {
		if !d.used[m.Name] || d.reusableNames[m.Name] {
			out = append(out, m)
		}
	}
	return out, nil
}

func (d *learnkitHTTPDB) GetFilteredMocks() ([]*models.Mock, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if len(d.mocks) == 0 {
		return nil, nil
	}
	out := make([]*models.Mock, 0, len(d.mocks))
	for _, m := range d.mocks {
		if m != nil && (!d.used[m.Name] || d.reusableNames[m.Name]) {
			out = append(out, m)
		}
	}
	return out, nil
}

func (d *learnkitHTTPDB) GetSessionMocks() ([]*models.Mock, error) {
	return d.GetUnFilteredMocks()
}

func (d *learnkitHTTPDB) GetSessionScopedMocks() ([]*models.Mock, error) {
	return d.GetUnFilteredMocks()
}

func (d *learnkitHTTPDB) GetPerTestMocksInWindow() ([]*models.Mock, error) {
	return d.GetFilteredMocks()
}

func (d *learnkitHTTPDB) OwnedRecordings() []*models.Mock {
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.openTest {
		return nil
	}
	return append([]*models.Mock(nil), d.mocks...)
}

func (d *learnkitHTTPDB) OpenTestRecordings() []*models.Mock {
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.openTest {
		return nil
	}
	return append([]*models.Mock(nil), d.mocks...)
}

func (d *learnkitHTTPDB) GetAllTestMocks() ([]*models.Mock, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make([]*models.Mock, 0, len(d.allRecorded))
	for _, m := range d.allRecorded {
		if m != nil {
			out = append(out, m)
		}
	}
	return out, nil
}

func (d *learnkitHTTPDB) persistReusableCopyLocked(updated models.Mock) {
	if !d.reusableNames[updated.Name] {
		return
	}
	cp := updated.DeepCopy()
	nextMocks := append([]*models.Mock(nil), d.mocks...)
	for i, m := range nextMocks {
		if m != nil && m.Name == updated.Name {
			nextMocks[i] = cp
		}
	}
	d.mocks = nextMocks
	nextSess := append([]*models.Mock(nil), d.sessionPool...)
	for i, m := range nextSess {
		if m != nil && m.Name == updated.Name {
			nextSess[i] = cp
		}
	}
	d.sessionPool = nextSess
	nextAll := append([]*models.Mock(nil), d.allRecorded...)
	for i, m := range nextAll {
		if m != nil && m.Name == updated.Name {
			nextAll[i] = cp
		}
	}
	d.allRecorded = nextAll
}

func (d *learnkitHTTPDB) DeleteFilteredMock(m models.Mock) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.reusableNames[m.Name] && d.used[m.Name] {
		return false
	}
	if !d.reusableNames[m.Name] {
		if !d.mayServeDoorDB.DeleteFilteredMock(m) {
			return false
		}
	} else {
		d.persistReusableCopyLocked(m)
	}
	d.used[m.Name] = true
	d.recordPersisted(m)
	return true
}

func (d *learnkitHTTPDB) MarkMockAsUsed(m models.Mock) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.reusableNames[m.Name] && d.used[m.Name] {
		return false
	}
	if !d.reusableNames[m.Name] {
		if !d.mayServeDoorDB.MarkMockAsUsed(m) {
			return false
		}
	} else {
		d.persistReusableCopyLocked(m)
	}
	d.used[m.Name] = true
	d.recordPersisted(m)
	return true
}

func (d *learnkitHTTPDB) UpdateUnFilteredMock(oldMock, newMock *models.Mock) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	if oldMock != nil {
		if !d.reusableNames[oldMock.Name] && d.used[oldMock.Name] {
			return false
		}
		if d.reusableNames[oldMock.Name] {
			d.used[oldMock.Name] = true
			if newMock != nil {
				d.persistReusableCopyLocked(*newMock)
				d.recordPersisted(*newMock)
			}
			return true
		}
	}
	if !d.mayServeDoorDB.UpdateUnFilteredMock(oldMock, newMock) {
		return false
	}
	if oldMock != nil {
		d.used[oldMock.Name] = true
	}
	if newMock != nil {
		d.recordPersisted(*newMock)
	}
	return true
}

func (d *learnkitHTTPDB) DeleteUnFilteredMock(m models.Mock) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.reusableNames[m.Name] && d.used[m.Name] {
		return false
	}
	if d.reusableNames[m.Name] {
		d.used[m.Name] = true
		d.persistReusableCopyLocked(m)
		d.recordPersisted(m)
		return true
	}
	if !d.mayServeDoorDB.DeleteUnFilteredMock(m) {
		return false
	}
	d.used[m.Name] = true
	d.recordPersisted(m)
	return true
}

func (d *learnkitHTTPDB) MappedToOtherTest(name string) bool {
	d.lkMu.Lock()
	v := d.mappedOther[name]
	d.lkMu.Unlock()
	return v
}

func (d *learnkitHTTPDB) LearnEnded() bool {
	d.lkMu.Lock()
	v := d.learnEnded
	d.lkMu.Unlock()
	return v
}

func (d *learnkitHTTPDB) IsLearnWindowDirty() bool {
	d.lkMu.Lock()
	v := d.testDirty
	d.lkMu.Unlock()
	return v
}

func (d *learnkitHTTPDB) NoteLearnWindowDirty() {
	d.lkMu.Lock()
	d.testDirty = true
	d.lkMu.Unlock()
}

func (d *learnkitHTTPDB) NoteRefusedCallShape(bgShapeKey string, isBackgroundHint bool) {
	d.lkMu.Lock()
	defer d.lkMu.Unlock()
	if isBackgroundHint || d.knownBgShapes[bgShapeKey] {
		return
	}
	d.testDirty = true
}

func (d *learnkitHTTPDB) NoteBackgroundShape(bgShapeKey string) {
	d.lkMu.Lock()
	if d.knownBgShapes == nil {
		d.knownBgShapes = make(map[string]bool)
	}
	d.knownBgShapes[bgShapeKey] = true
	d.lkMu.Unlock()
}

func (d *learnkitHTTPDB) IsKnownBackgroundShape(bgShapeKey string) bool {
	d.lkMu.Lock()
	v := d.knownBgShapes[bgShapeKey]
	d.lkMu.Unlock()
	return v
}

func (d *learnkitHTTPDB) InboundOrigin() (*dynamicval.KnownSet, bool) {
	d.lkMu.Lock()
	inb, inc := d.inbound, d.originIncomplete
	d.lkMu.Unlock()
	return inb, inc
}

func (d *learnkitHTTPDB) rangeSnapshot(kind models.Kind, countScan bool, visit func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
	d.lkMu.Lock()
	complete := d.listComplete
	errNames := make(map[string]bool, len(d.loadErrByName))
	for k, v := range d.loadErrByName {
		errNames[k] = v
	}
	scans := d.scans
	ch := d.cancelGate
	d.lkMu.Unlock()

	if countScan && scans != nil {
		scans.Add(1)
	}
	if countScan && ch != nil {
		select {
		case <-ch:
		case <-time.After(15 * time.Millisecond):
		}
	}
	if !complete {
		return false, nil
	}
	d.mu.Lock()
	list := append([]*models.Mock(nil), d.allRecorded...)
	d.mu.Unlock()
	for _, m := range list {
		if m == nil || (kind != "" && m.Kind != kind) {
			continue
		}
		mm := m
		if !visit(mm.Name, func() (*models.Mock, error) {
			if errNames[mm.Name] {
				return nil, errors.New("simulated transient load error")
			}
			return mm, nil
		}) {
			return true, nil
		}
	}
	return true, nil
}

func (d *learnkitHTTPDB) RangeRecordedSet(kind models.Kind, visit func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
	return d.rangeSnapshot(kind, false, visit)
}

func (d *learnkitHTTPDB) RangeAllRecordedSet(visit func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
	return d.rangeSnapshot("", true, visit)
}

var (
	_ integrations.LearnDirtyTracker     = (*learnkitHTTPDB)(nil)
	_ integrations.InboundOriginProvider = (*learnkitHTTPDB)(nil)
	_ integrations.Restaged              = (*learnkitHTTPDB)(nil)
)

func gzipBytesForLearnKit(t *testing.T, raw []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if _, err := zw.Write(raw); err != nil {
		t.Fatalf("gzip write: %v", err)
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("gzip close: %v", err)
	}
	return buf.Bytes()
}

func encodeLearnKitPayload(t *testing.T, body map[string]any, raw []byte, compressed bool) []byte {
	t.Helper()
	var payload []byte
	if len(raw) > 0 {
		payload = bytes.Clone(raw)
	} else {
		var err error
		payload, err = json.Marshal(body)
		if err != nil {
			t.Fatalf("json.Marshal: %v", err)
		}
	}
	if compressed {
		return gzipBytesForLearnKit(t, payload)
	}
	return payload
}

// TestHTTP1_LearnKit runs the shared black-box learnkit compliance suite
// directly through HTTP/1.1's real h.matchServing entry point.
func TestHTTP1_LearnKit(t *testing.T) {
	baseTime := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	// Timeline:
	//   Test 1:   baseTime + 10s..20s  (window index 0)
	//   Pause 1:  baseTime + 21s..29s  (present pause, Reached=2 -> curPause=1)
	//   Test 2:   baseTime + 30s..40s  (window index 1)
	//   Pause 2:  baseTime + 41s..49s  (other pause, NOT startup)
	//   Test 3:   baseTime + 50s..60s  (window index 2)
	windows := []models.TestWindow{
		{TestCase: "test-1", Start: baseTime.Add(10 * time.Second), End: baseTime.Add(20 * time.Second)},
		{TestCase: "test-2", Start: baseTime.Add(30 * time.Second), End: baseTime.Add(40 * time.Second)},
		{TestCase: "test-3", Start: baseTime.Add(50 * time.Second), End: baseTime.Add(60 * time.Second)},
	}
	tsTest1 := baseTime.Add(15 * time.Second)
	tsPause1 := baseTime.Add(25 * time.Second)
	tsTest2 := baseTime.Add(35 * time.Second)
	tsPause2 := baseTime.Add(45 * time.Second)

	type sharedHTTPSession struct {
		mu     sync.Mutex
		db     *learnkitHTTPDB
		setGen int
		h      *HTTP
	}
	var (
		sessMu    sync.Mutex
		sessions  = make(map[string]*sharedHTTPSession)
		waveScans = make(map[string]*atomic.Int64)
	)
	getWaveCounter := func(waveID string) *atomic.Int64 {
		if waveID == "" {
			return nil
		}
		sessMu.Lock()
		defer sessMu.Unlock()
		c := waveScans[waveID]
		if c == nil {
			c = &atomic.Int64{}
			waveScans[waveID] = c
		}
		return c
	}

	buildFreshDB := func(sc learnkit.Scenario, targetURL string, specByName map[string]learnkit.MockSpec, scans *atomic.Int64) *learnkitHTTPDB {
		var activeMocks []*models.Mock
		var otherPauseMocks []*models.Mock
		var earlierMocks []*models.Mock
		usedNames := make(map[string]bool)
		mappedOther := make(map[string]bool)
		reusableNames := make(map[string]bool)
		loadErrByName := make(map[string]bool)

		for i, src := range sc.Mocks {
			if src == nil {
				continue
			}
			m := src.DeepCopy()
			m.TestModeInfo.ID = i + 1
			if m.Spec.HTTPReq != nil {
				m.Spec.HTTPReq.URL = targetURL
			}
			sp, hasSp := specByName[m.Name]
			placement := learnkit.PlacementOwnScope
			if hasSp {
				placement = sp.Placement
				m.TestModeInfo.Concurrent = sp.Concurrent
				if sp.Used {
					usedNames[m.Name] = true
				}
				if sp.Reusable {
					reusableNames[m.Name] = true
				}
				if sp.LoadError {
					loadErrByName[m.Name] = true
				}
			}
			switch sc.Scope {
			case learnkit.ScopeOpenTest:
				switch placement {
				case learnkit.PlacementOwnScope:
					m.Spec.ReqTimestampMock = tsTest1.Add(time.Duration(i) * time.Millisecond)
					m.Spec.ResTimestampMock = m.Spec.ReqTimestampMock.Add(5 * time.Millisecond)
					m.TestModeInfo.Lifetime = models.LifetimePerTest
					m.TestModeInfo.IsFiltered = true
					activeMocks = append(activeMocks, m)
				case learnkit.PlacementOtherPause:
					m.Spec.ReqTimestampMock = tsPause2.Add(time.Duration(i) * time.Millisecond)
					m.Spec.ResTimestampMock = m.Spec.ReqTimestampMock.Add(5 * time.Millisecond)
					m.TestModeInfo.Lifetime = models.LifetimePerTest
					m.TestModeInfo.IsFiltered = false
					earlierMocks = append(earlierMocks, m)
				case learnkit.PlacementOtherTest:
					m.Spec.ReqTimestampMock = tsTest2.Add(time.Duration(i) * time.Millisecond)
					m.Spec.ResTimestampMock = m.Spec.ReqTimestampMock.Add(5 * time.Millisecond)
					m.TestModeInfo.Lifetime = models.LifetimePerTest
					m.TestModeInfo.IsFiltered = false
					mappedOther[m.Name] = true
					earlierMocks = append(earlierMocks, m)
				}
			case learnkit.ScopePresentPause:
				switch placement {
				case learnkit.PlacementOwnScope:
					m.Spec.ReqTimestampMock = tsPause1.Add(time.Duration(i) * time.Millisecond)
					m.Spec.ResTimestampMock = m.Spec.ReqTimestampMock.Add(5 * time.Millisecond)
					m.TestModeInfo.Lifetime = models.LifetimePerTest
					m.TestModeInfo.IsFiltered = false
					activeMocks = append(activeMocks, m)
				case learnkit.PlacementOtherPause:
					m.Spec.ReqTimestampMock = tsPause2.Add(time.Duration(i) * time.Millisecond)
					m.Spec.ResTimestampMock = m.Spec.ReqTimestampMock.Add(5 * time.Millisecond)
					m.TestModeInfo.Lifetime = models.LifetimePerTest
					m.TestModeInfo.IsFiltered = false
					otherPauseMocks = append(otherPauseMocks, m)
					earlierMocks = append(earlierMocks, m)
				case learnkit.PlacementOtherTest:
					m.Spec.ReqTimestampMock = tsTest1.Add(time.Duration(i) * time.Millisecond)
					m.Spec.ResTimestampMock = m.Spec.ReqTimestampMock.Add(5 * time.Millisecond)
					m.TestModeInfo.Lifetime = models.LifetimePerTest
					m.TestModeInfo.IsFiltered = false
					mappedOther[m.Name] = true
					earlierMocks = append(earlierMocks, m)
				}
			}
		}

		var inbound *dynamicval.KnownSet
		if !sc.OriginIncomplete {
			inbound = dynamicval.NewKnownSet()
			for _, v := range sc.InboundValues {
				inbound.AddInbound(v)
			}
		}

		openTest := sc.Scope == learnkit.ScopeOpenTest
		reached := 1
		liveNow := tsTest1.Add(2 * time.Second)
		if !openTest {
			reached = 2
			liveNow = tsPause1.Add(2 * time.Second)
		}

		baseDB := newLearnWordTestDB(openTest, true, reached, liveNow, activeMocks, earlierMocks, windows, inbound)
		if sc.SetGeneration > 0 {
			baseDB.setGen = uint64(sc.SetGeneration)
		}
		for name := range usedNames {
			baseDB.used[name] = true
		}
		if !openTest {
			baseDB.mocks = append(append([]*models.Mock(nil), activeMocks...), otherPauseMocks...)
			baseDB.sessionPool = append([]*models.Mock(nil), baseDB.mocks...)
		}
		if openTest && len(usedNames) > 0 {
			var remaining []*models.Mock
			for _, m := range baseDB.mocks {
				if !usedNames[m.Name] {
					remaining = append(remaining, m)
				}
			}
			baseDB.mocks = remaining
		}
		exactMode := sc.Door != "non_exact_serving"
		baseDB.exact = exactMode

		return &learnkitHTTPDB{
			learnWordTestDB:  baseDB,
			learnEnded:       sc.LearnEnded,
			testDirty:        sc.TestDirty,
			listComplete:     sc.ListComplete,
			originIncomplete: sc.OriginIncomplete,
			mappedOther:      mappedOther,
			reusableNames:    reusableNames,
			loadErrByName:    loadErrByName,
			stagingEpoch:     baseDB.setGen,
			scans:            scans,
		}
	}

	adapter := learnkit.Adapter{
		Kind: models.HTTP,
		Doors: func() []string {
			return []string{"exact_serving", "non_exact_serving"}
		},
		ColdWaveScanCount: func(waveID string) int {
			c := getWaveCounter(waveID)
			if c == nil {
				return 0
			}
			return int(c.Load())
		},
		FieldPath: func(leaf string) string {
			return "body." + leaf
		},
		SupportsTransportCounter: false,
		SupportsCompressedBody:   true,
		BuildMock: func(t *testing.T, spec learnkit.MockSpec) *models.Mock {
			t.Helper()
			payload := encodeLearnKitPayload(t, spec.Body, spec.RawBody, spec.Compressed)
			urlStr := "http://127.0.0.1:8097/orders"
			if spec.Reusable {
				urlStr = "http://127.0.0.1:8097/orders/search"
			}
			hdr := map[string]string{
				"Host":         "127.0.0.1:8097",
				"Content-Type": "application/json",
			}
			if spec.IdentityVariant != "" {
				hdr["X-Tenant-Id"] = spec.IdentityVariant
			}
			if spec.Compressed {
				hdr["Content-Encoding"] = "gzip"
			}
			var noiseCopy map[string][]string
			if len(spec.ManualNoise) > 0 {
				noiseCopy = make(map[string][]string, len(spec.ManualNoise))
				for k, v := range spec.ManualNoise {
					vc := make([]string, len(v))
					copy(vc, v)
					noiseCopy[k] = vc
				}
			}
			var metaCopy map[string]string
			if len(spec.Metadata) > 0 {
				metaCopy = make(map[string]string, len(spec.Metadata))
				for k, v := range spec.Metadata {
					metaCopy[k] = v
				}
			}
			var mockNoiseCopy []string
			if len(spec.MockNoise) > 0 {
				mockNoiseCopy = append([]string(nil), spec.MockNoise...)
			}
			respBody := spec.ResponseTag
			if respBody == "" {
				respBody = `{"ok":true}`
			}
			m := &models.Mock{
				Version: models.GetVersion(),
				Name:    spec.Name,
				Kind:    models.HTTP,
				Noise:   mockNoiseCopy,
				Spec: models.MockSpec{
					Metadata:         metaCopy,
					ReqTimestampMock: tsTest1,
					ResTimestampMock: tsTest1.Add(10 * time.Millisecond),
					ReqBodyNoise:     noiseCopy,
					HTTPReq: &models.HTTPReq{
						Method:     models.Method(nethttp.MethodPost),
						ProtoMajor: 1,
						ProtoMinor: 1,
						URL:        urlStr,
						Header:     hdr,
						Body:       string(payload),
					},
					HTTPResp: &models.HTTPResp{
						StatusCode: 200,
						ProtoMajor: 1,
						ProtoMinor: 1,
						Header:     map[string]string{"Content-Type": "application/json"},
						Body:       respBody,
					},
				},
				TestModeInfo: models.TestModeInfo{
					ID:         1,
					Lifetime:   models.LifetimePerTest,
					IsFiltered: true,
					Concurrent: spec.Concurrent,
				},
			}
			if spec.Compressed {
				// Record as raw gzip wire bytes (BodyUndecoded=true) so HTTP
				// parser must decompress before guard / Rule 5.
				m.Spec.HTTPReq.BodyUndecoded = true
				m.Spec.HTTPReq.BodyRaw = models.BinaryBytes(payload)
				m.Spec.HTTPReq.Body = ""
			}
			return m
		},
		Execute: func(t *testing.T, sc learnkit.Scenario) learnkit.Outcome {
			t.Helper()
			specByName := make(map[string]learnkit.MockSpec, len(sc.Specs))
			anyReusable := false
			for _, sp := range sc.Specs {
				specByName[sp.Name] = sp
				if sp.Reusable {
					anyReusable = true
				}
			}

			targetURL := "http://127.0.0.1:8097/orders"
			if anyReusable {
				targetURL = "http://127.0.0.1:8097/orders/search"
			}

			exactMode := sc.Door != "non_exact_serving"
			var (
				db *learnkitHTTPDB
				h  *HTTP
			)
			sharedKey := sc.SessionID
			if sharedKey == "" && sc.ColdWaveID != "" {
				sharedKey = "wave:" + sc.ColdWaveID
			}
			if sharedKey != "" {
				scans := getWaveCounter(sc.ColdWaveID)
				sessMu.Lock()
				st := sessions[sharedKey]
				if st == nil {
					st = &sharedHTTPSession{
						h: &HTTP{Logger: zap.NewNop()},
					}
					sessions[sharedKey] = st
				}
				sessMu.Unlock()

				st.mu.Lock()
				if st.db == nil {
					st.db = buildFreshDB(sc, targetURL, specByName, scans)
					st.setGen = sc.SetGeneration
					if sc.ColdWaveID == "lk-wave-cancel-leader-200" {
						st.db.cancelGate = make(chan struct{})
					}
				} else if sc.SetGeneration > 0 && st.setGen != sc.SetGeneration {
					fresh := buildFreshDB(sc, targetURL, specByName, scans)
					st.db.mu.Lock()
					st.db.setGen = uint64(sc.SetGeneration)
					st.db.allRecorded = fresh.allRecorded
					st.db.mocks = fresh.mocks
					st.db.sessionPool = fresh.sessionPool
					st.db.used = fresh.used
					st.db.origNoise = fresh.origNoise
					st.db.savedNoise = fresh.savedNoise
					st.db.savedMeta = fresh.savedMeta
					st.db.inbound = fresh.inbound
					st.db.openTest = fresh.openTest
					st.db.reached = fresh.reached
					st.db.now = fresh.now
					st.db.mu.Unlock()
					st.db.lkMu.Lock()
					st.db.stagingEpoch = uint64(sc.SetGeneration)
					st.db.mappedOther = fresh.mappedOther
					st.db.reusableNames = fresh.reusableNames
					st.db.loadErrByName = fresh.loadErrByName
					st.db.learnEnded = sc.LearnEnded
					st.db.testDirty = sc.TestDirty
					st.db.listComplete = sc.ListComplete
					st.db.originIncomplete = sc.OriginIncomplete
					st.db.lkMu.Unlock()
					st.setGen = sc.SetGeneration
					st.db.fireRestage()
				} else if sc.SessionID == "lk-load-fail-once" {
					fresh := buildFreshDB(sc, targetURL, specByName, scans)
					st.db.mu.Lock()
					st.db.allRecorded = fresh.allRecorded
					st.db.mocks = fresh.mocks
					st.db.sessionPool = fresh.sessionPool
					st.db.used = fresh.used
					st.db.mu.Unlock()
					st.db.lkMu.Lock()
					st.db.loadErrByName = fresh.loadErrByName
					st.db.testDirty = sc.TestDirty
					st.db.lkMu.Unlock()
				}
				db = st.db
				h = st.h
				st.mu.Unlock()
			} else {
				db = buildFreshDB(sc, targetURL, specByName, getWaveCounter(sc.ColdWaveID))
				h = &HTTP{Logger: zap.NewNop()}
			}

			rawLive := encodeLearnKitPayload(t, sc.Live.Body, sc.Live.RawBody, sc.Live.Compressed)
			hdr := nethttp.Header{
				"Host":         {"127.0.0.1:8097"},
				"Content-Type": {"application/json"},
			}
			if sc.Live.IdentityVariant != "" {
				hdr.Set("X-Tenant-Id", sc.Live.IdentityVariant)
			}
			liveBody := rawLive
			if sc.Live.Compressed {
				hdr.Set("Content-Encoding", "gzip")
				// Mirror decode.go:290 live request decompression before matchServing.
				decoded, decErr := pkg.DecompressQuiet(zap.NewNop(), "gzip", rawLive, pkg.MaxDecompressedSize)
				if decErr == nil {
					liveBody = decoded
				}
			}

			u, err := url.Parse(targetURL)
			if err != nil {
				t.Fatalf("url.Parse(%q): %v", targetURL, err)
			}
			in := &req{
				method:  nethttp.MethodPost,
				url:     u,
				header:  hdr,
				body:    liveBody,
				encoded: rawLive,
			}

			ownFn := func(m *models.Mock) bool { return db.OwnedByOpenTest(m) }
			baseCtx := context.Background()
			var cancelFn context.CancelFunc
			if sc.CancelCaller {
				baseCtx, cancelFn = context.WithCancel(baseCtx)
				go func() {
					time.Sleep(5 * time.Millisecond)
					cancelFn()
					db.lkMu.Lock()
					ch := db.cancelGate
					db.cancelGate = nil
					db.lkMu.Unlock()
					if ch != nil {
						close(ch)
					}
				}()
				defer cancelFn()
			}
			ctx := context.WithValue(baseCtx, ownedKey{}, ownFn)
			ctx = context.WithValue(ctx, storeKey{}, db)
			var how servedAs
			ok, served, diag, matchErr := h.matchServing(ctx, &how, in, db, db, nil, sc.UserNoise, nil, exactMode, sc.LearningOn, false, true, true)
			if matchErr != nil && !errors.Is(matchErr, context.Canceled) {
				t.Fatalf("matchServing(%s): %v", sc.Name, matchErr)
			}

			var out learnkit.Outcome
			if ok && served != nil {
				out.Served = true
				out.ServedMockName = served.Name
				if served.Spec.HTTPResp != nil {
					out.ResponseTag = served.Spec.HTTPResp.Body
				}
				updated := served.DeepCopy()
				db.mu.Lock()
				savedN := db.savedNoise[served.Name]
				savedM := db.savedMeta[served.Name]
				db.mu.Unlock()
				if len(savedN) > 0 {
					if updated.Spec.ReqBodyNoise == nil {
						updated.Spec.ReqBodyNoise = make(map[string][]string, len(savedN))
					}
					for k, v := range savedN {
						updated.Spec.ReqBodyNoise[k] = append([]string(nil), v...)
						out.LearnedPaths = append(out.LearnedPaths, k)
					}
					sort.Strings(out.LearnedPaths)
				}
				if len(savedM) > 0 {
					if updated.Spec.Metadata == nil {
						updated.Spec.Metadata = make(map[string]string, len(savedM))
					}
					for k, v := range savedM {
						updated.Spec.Metadata[k] = v
					}
				}
				out.UpdatedMock = updated
				return out
			}

			out.Refused = true
			httpReq, reqErr := nethttp.NewRequest(nethttp.MethodPost, targetURL, bytes.NewReader(in.body))
			if reqErr == nil {
				httpReq.Header = hdr.Clone()
				httpReq.Host = "127.0.0.1:8097"
				allMocks, _ := db.GetAllTestMocks()
				rep := h.buildHTTPMismatchReport(ctx, httpReq, in.body, db, allMocks, nil, sc.UserNoise, diag)
				var parts []string
				if diag != nil {
					for _, sf := range diag.differs {
						parts = append(parts, fmt.Sprintf("%s: %s", sf.diff.Path, sf.why))
					}
				}
				if rep != nil {
					if rep.Diff != "" {
						parts = append(parts, rep.Diff)
					}
					for _, fd := range rep.FieldDiffs {
						parts = append(parts, fmt.Sprintf("%s (%s)", fd.Path, fd.Kind))
					}
				}
				out.RefusalText = strings.Join(parts, "; ")
			}
			return out
		},
	}

	learnkit.Run(t, adapter)
}
