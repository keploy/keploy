package http

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
)

func TestHTTP_C6_ListTag_SetLiveEntries(t *testing.T) {
	const (
		recPhone  = "+919202260201"
		livePhone = "+919202260202"
	)

	mkListMock := func(name string, seq int, body, resp string, reqBodyNoise map[string][]string) *models.Mock {
		m := mkCustHostPostMock(name, seq, body, resp, reqBodyNoise)
		m.Spec.Metadata[piiMetadataKey] = "v1:test"
		m.Spec.Metadata[piiFieldsMetadataKey] = "phone: request.body.phone"
		return m
	}

	t.Run("shared_static_tag_alongside_new_id_served", func(t *testing.T) {
		h := &HTTP{Logger: zap.NewNop()}
		noise := map[string][]string{"body.tags": nil}
		m1 := mkListMock("lt-1", 1, `{"tags":["order-1001","order-paid"],"phone":"`+recPhone+`"}`, `{"receipt":8101}`, noise)
		m2 := mkListMock("lt-2", 2, `{"tags":["order-1002","order-paid"],"phone":"`+recPhone+`"}`, `{"receipt":8102}`, noise)
		db := &custNumMaskedTestDb{
			custHostTestDb: newCustHostTestDbWithEarlier([]*models.Mock{m1, m2}),
			fakes:          newCustNumDeliveredFakes(livePhone),
		}

		// "order-paid" repeats across recordings, but it stands in BOTH the live
		// call and candidate in body.tags while the order-* ID is unique -> served.
		s, ok := runCustNumMaskedMatch(t, h, db, `{"tags":["order-4821","order-paid"],"phone":"`+livePhone+`"}`)
		if !ok || s == nil || s.Spec.HTTPResp.Body != `{"receipt":8101}` {
			t.Fatalf("listtag shared static tag + new id: got (%v, %v), want 8101", ok, s)
		}
	})

	t.Run("shared_static_tag_first_in_list_alongside_new_id_served", func(t *testing.T) {
		h := &HTTP{Logger: zap.NewNop()}
		noise := map[string][]string{"body.tags": nil}
		m1 := mkListMock("lt-rev-1", 1, `{"tags":["order-paid","order-1001"],"phone":"`+recPhone+`"}`, `{"receipt":8111}`, noise)
		m2 := mkListMock("lt-rev-2", 2, `{"tags":["order-paid","order-1002"],"phone":"`+recPhone+`"}`, `{"receipt":8112}`, noise)
		db := &custNumMaskedTestDb{
			custHostTestDb: newCustHostTestDbWithEarlier([]*models.Mock{m1, m2}),
			fakes:          newCustNumDeliveredFakes(livePhone),
		}

		// Even when the repeating shared tag ("order-paid") is element 0,
		// recSample/liveSample select the remaining differing item -> served.
		s, ok := runCustNumMaskedMatch(t, h, db, `{"tags":["order-paid","order-4821"],"phone":"`+livePhone+`"}`)
		if !ok || s == nil || s.Spec.HTTPResp.Body != `{"receipt":8111}` {
			t.Fatalf("listtag static tag first + new id: got (%v, %v), want 8111", ok, s)
		}
	})

	t.Run("repeating_customer_tag_alongside_vip_refused", func(t *testing.T) {
		h := &HTTP{Logger: zap.NewNop()}
		noise := map[string][]string{"body.tags": nil}
		mA1 := mkListMock("lt-a1", 1, `{"tags":["cust-A","vip"],"phone":"`+recPhone+`"}`, `{"receipt":8201}`, noise)
		mA2 := mkListMock("lt-a2", 2, `{"tags":["cust-A","vip"],"phone":"`+recPhone+`"}`, `{"receipt":8202}`, noise)
		mB1 := mkListMock("lt-b1", 3, `{"tags":["cust-B","vip"],"phone":"`+recPhone+`"}`, `{"receipt":8203}`, noise)
		db := &custNumMaskedTestDb{
			custHostTestDb: newCustHostTestDbWithEarlier([]*models.Mock{mA1, mA2, mB1}),
			fakes:          newCustNumDeliveredFakes(livePhone),
		}

		// "vip" is excluded as shared, leaving "cust-A" which repeats -> refused.
		if s, ok := runCustNumMaskedMatch(t, h, db, `{"tags":["cust-C","vip"],"phone":"`+livePhone+`"}`); ok || s != nil {
			t.Fatalf("listtag stranger cust-C with vip: got (%v, %v), want refused", ok, s)
		}
		if len(db.used) != 0 {
			t.Fatalf("listtag refused stranger must use up nothing, used=%v", db.used)
		}
	})

	t.Run("repeating_customer_tag_with_stranger_appended_refused", func(t *testing.T) {
		h := &HTTP{Logger: zap.NewNop()}
		noise := map[string][]string{"body.tags": nil}
		mA1 := mkListMock("lt-s1", 1, `{"tags":["cust-A","vip"],"phone":"`+recPhone+`"}`, `{"receipt":8301}`, noise)
		mA2 := mkListMock("lt-s2", 2, `{"tags":["cust-A","vip"],"phone":"`+recPhone+`"}`, `{"receipt":8302}`, noise)
		mB1 := mkListMock("lt-s3", 3, `{"tags":["cust-B","vip"],"phone":"`+recPhone+`"}`, `{"receipt":8303}`, noise)
		db := &custNumMaskedTestDb{
			custHostTestDb: newCustHostTestDbWithEarlier([]*models.Mock{mA1, mA2, mB1}),
			fakes:          newCustNumDeliveredFakes(livePhone),
		}

		// Candidate has {"cust-A","vip"} which is a subset of live {"cust-A","vip","cust-C"},
		// so cand \ live is empty -> nothing dropped, repeating value still refuses.
		if s, ok := runCustNumMaskedMatch(t, h, db, `{"tags":["cust-A","vip","cust-C"],"phone":"`+livePhone+`"}`); ok || s != nil {
			t.Fatalf("listtag appended stranger cust-C: got (%v, %v), want refused", ok, s)
		}
		if len(db.used) != 0 {
			t.Fatalf("listtag appended stranger must use up nothing, used=%v", db.used)
		}
	})
}

func TestHTTP_C6_FlagClr_BoolChangeBesideMaskedField(t *testing.T) {
	const (
		recPhone  = "+919202260201"
		livePhone = "+919202260202"
	)

	mkFlagMock := func(name string, seq int, body, resp string, reqBodyNoise map[string][]string) *models.Mock {
		m := mkCustHostPostMock(name, seq, body, resp, reqBodyNoise)
		m.Spec.Metadata[piiMetadataKey] = "v1:test"
		m.Spec.Metadata[piiFieldsMetadataKey] = "phone: request.body.phone"
		return m
	}

	t.Run("gift_wrap_true_to_false_beside_masked_phone_served", func(t *testing.T) {
		h := &HTTP{Logger: zap.NewNop()}
		noise := map[string][]string{"body.gift_wrap": nil}
		m1 := mkFlagMock("fc-1", 1, `{"customer":"cust-a","gift_wrap":true,"phone":"`+recPhone+`"}`, `{"receipt":8401}`, noise)
		db := &custNumMaskedTestDb{
			custHostTestDb: newCustHostTestDbWithEarlier([]*models.Mock{m1}),
			fakes:          newCustNumDeliveredFakes(livePhone),
		}

		// Recording holds masked phone + gift_wrap:true; live call holds real
		// phone + gift_wrap:false -> flag exemption allows serving m1.
		s, ok := runCustNumMaskedMatch(t, h, db, `{"customer":"cust-a","gift_wrap":false,"phone":"`+livePhone+`"}`)
		if !ok || s == nil || s.Spec.HTTPResp.Body != `{"receipt":8401}` {
			t.Fatalf("flagclr gift_wrap true->false beside masked phone: got (%v, %v), want 8401", ok, s)
		}
	})

	t.Run("spent_true_recording_never_takes_false", func(t *testing.T) {
		h := &HTTP{Logger: zap.NewNop()}
		noise := map[string][]string{"body.gift_wrap": nil}
		mTrue := mkFlagMock("fc-t1", 1, `{"customer":"cust-a","gift_wrap":true,"phone":"`+recPhone+`"}`, `{"receipt":8501}`, noise)
		mFalse := mkFlagMock("fc-f1", 2, `{"customer":"cust-a","gift_wrap":false,"phone":"`+recPhone+`"}`, `{"receipt":8502}`, noise)
		db := &custNumMaskedTestDb{
			custHostTestDb: newCustHostTestDbWithEarlier([]*models.Mock{mTrue, mFalse}),
			fakes:          newCustNumDeliveredFakes(livePhone),
		}

		// First live call with gift_wrap:true consumes mTrue.
		s1, ok1 := runCustNumMaskedMatch(t, h, db, `{"customer":"cust-a","gift_wrap":true,"phone":"`+livePhone+`"}`)
		if !ok1 || s1 == nil || s1.Spec.HTTPResp.Body != `{"receipt":8501}` {
			t.Fatalf("flagclr first true call: got (%v, %v), want 8501", ok1, s1)
		}

		// Second live call with gift_wrap:true (after mTrue is spent) MUST NOT
		// steal mFalse because an equal true recording already existed in this test.
		if s2, ok2 := runCustNumMaskedMatch(t, h, db, `{"customer":"cust-a","gift_wrap":true,"phone":"`+livePhone+`"}`); ok2 || s2 != nil {
			t.Fatalf("flagclr spent true call stole false: got (%v, %v), want refused", ok2, s2)
		}

		// The unused mFalse recording remains available for its own gift_wrap:false call.
		s3, ok3 := runCustNumMaskedMatch(t, h, db, `{"customer":"cust-a","gift_wrap":false,"phone":"`+livePhone+`"}`)
		if !ok3 || s3 == nil || s3.Spec.HTTPResp.Body != `{"receipt":8502}` {
			t.Fatalf("flagclr false call after spent true: got (%v, %v), want 8502", ok3, s3)
		}
	})
}

type c6ExactRepeatDb struct {
	*custHostTestDb
	consumed []*models.Mock
}

func (d *c6ExactRepeatDb) ExactServing() bool   { return true }
func (d *c6ExactRepeatDb) StagingEpoch() uint64 { return 1 }

func (d *c6ExactRepeatDb) DeleteFilteredMock(m models.Mock) bool {
	if d.custHostTestDb.DeleteFilteredMock(m) {
		cp := m
		d.mu.Lock()
		d.consumed = append(d.consumed, &cp)
		d.mu.Unlock()
		return true
	}
	return false
}

func (d *c6ExactRepeatDb) UpdateUnFilteredMock(old *models.Mock, new *models.Mock) bool {
	if d.custHostTestDb.UpdateUnFilteredMock(old, new) {
		d.mu.Lock()
		d.consumed = append(d.consumed, old)
		d.mu.Unlock()
		return true
	}
	return false
}

func (d *c6ExactRepeatDb) ConsumedInCallView() ([]*models.Mock, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make([]*models.Mock, len(d.consumed))
	copy(out, d.consumed)
	return out, true
}

func sendC6DecodeHTTP(t *testing.T, h *HTTP, db integrations.MockMemDb, rawReq string) (int, string) {
	t.Helper()
	client, proxy := net.Pipe()
	defer func() { _ = client.Close() }()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	done := make(chan error, 1)
	go func() {
		defer func() { _ = proxy.Close() }()
		done <- h.decodeHTTP(ctx, []byte(rawReq), proxy, nil, db, models.OutgoingOptions{})
	}()

	br := bufio.NewReader(client)
	resp, err := http.ReadResponse(br, nil)
	if err != nil {
		t.Fatalf("read response: %v (decode err=%v)", err, <-done)
	}
	bodyBytes, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		t.Fatalf("read response body: %v", err)
	}
	_ = client.Close()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatalf("decodeHTTP did not finish")
	}
	return resp.StatusCode, string(bodyBytes)
}

func TestHTTP_C6_ProvenSwitch_DisablesLiveReadRepeat(t *testing.T) {
	baseTS := time.Date(2026, 12, 30, 7, 0, 0, 0, time.UTC)
	mkGetMock := func(name string) *models.Mock {
		return &models.Mock{
			Version: models.GetVersion(),
			Kind:    models.HTTP,
			Name:    name,
			Spec: models.MockSpec{
				ReqTimestampMock: baseTS,
				ResTimestampMock: baseTS.Add(time.Millisecond),
				Metadata:         map[string]string{"type": "HTTP"},
				HTTPReq: &models.HTTPReq{
					Method:     models.Method("GET"),
					ProtoMajor: 1,
					ProtoMinor: 1,
					URL:        "http://127.0.0.1:8097/v1/profile?req_id=11111111-1111-4111-8111-000000000001",
					Header: map[string]string{
						"Host": "127.0.0.1:8097",
					},
				},
				HTTPResp: &models.HTTPResp{
					StatusCode: 200,
					Header: map[string]string{
						"Content-Type":   "application/json",
						"Content-Length": "16",
					},
					Body: `{"user":"alice"}`,
				},
			},
			TestModeInfo: models.TestModeInfo{
				ID:         1,
				IsFiltered: true,
			},
		}
	}

	const rawGet = "GET /v1/profile?req_id=22222222-2222-4222-8222-000000000002 HTTP/1.1\r\nHost: 127.0.0.1:8097\r\nConnection: close\r\n\r\n"

	t.Run("proven_on_refuses_unrecorded_extra_get_repeat", func(t *testing.T) {
		provenswitch.Pin(true)
		t.Cleanup(provenswitch.Unpin)

		h := &HTTP{Logger: zap.NewNop()}
		m := mkGetMock("proven-get-1")
		db := &c6ExactRepeatDb{custHostTestDb: newCustHostTestDb([]*models.Mock{m}, nil)}

		code1, body1 := sendC6DecodeHTTP(t, h, db, rawGet)
		if code1 != http.StatusOK || !strings.Contains(body1, `"alice"`) {
			t.Fatalf("first GET under KEPLOY_PROVEN=1: got (%d, %q), want 200 alice", code1, body1)
		}

		// Second unrecorded GET repeat MUST be refused under KEPLOY_PROVEN=1
		// (not self-answered by lookupExactLiveReadRepeat).
		code2, body2 := sendC6DecodeHTTP(t, h, db, rawGet)
		if code2 != http.StatusBadGateway {
			t.Fatalf("second unrecorded GET under KEPLOY_PROVEN=1: got (%d, %q), want 502 refusal", code2, body2)
		}
	})

	t.Run("proven_off_keeps_live_read_repeat", func(t *testing.T) {
		provenswitch.Pin(false)
		t.Cleanup(provenswitch.Unpin)

		h := &HTTP{Logger: zap.NewNop()}
		m := mkGetMock("normal-get-1")
		db := &c6ExactRepeatDb{custHostTestDb: newCustHostTestDb([]*models.Mock{m}, nil)}

		code1, body1 := sendC6DecodeHTTP(t, h, db, rawGet)
		if code1 != http.StatusOK || !strings.Contains(body1, `"alice"`) {
			t.Fatalf("first GET in normal mode: got (%d, %q), want 200 alice", code1, body1)
		}

		code2, body2 := sendC6DecodeHTTP(t, h, db, rawGet)
		if code2 != http.StatusOK || !strings.Contains(body2, `"alice"`) {
			t.Fatalf("second GET repeat in normal mode: got (%d, %q), want 200 alice", code2, body2)
		}
	})
}

type c6AppStartDiskDb struct {
	*mockMemDb
	byKey    map[string][]*models.Mock
	all      []*models.Mock
	loads    atomic.Int64
	used     map[string]bool
	gen      uint64
	kept     map[any]any
	restaged []func()
}

func newC6AppStartDiskDb(mocks []*models.Mock) *c6AppStartDiskDb {
	byKey := make(map[string][]*models.Mock)
	for _, m := range mocks {
		keys := RequestKeysOf(string(m.Spec.HTTPReq.Method), func() string {
			u, _ := url.Parse(m.Spec.HTTPReq.URL)
			if u == nil {
				return ""
			}
			return u.Path
		}(), "", false)
		for _, k := range keys {
			byKey[k] = append(byKey[k], m)
		}
	}
	return &c6AppStartDiskDb{
		mockMemDb: &mockMemDb{},
		byKey:     byKey,
		all:       mocks,
		used:      make(map[string]bool),
		gen:       1,
		kept:      make(map[any]any),
	}
}

func (d *c6AppStartDiskDb) ExactServing() bool            { return true }
func (d *c6AppStartDiskDb) OutsideTestView() (bool, bool) { return true, true }
func (d *c6AppStartDiskDb) StagingEpoch() uint64          { return d.gen }
func (d *c6AppStartDiskDb) MarkCallRound() integrations.CallRound {
	return integrations.NewCallRound(d.gen, nil).WithBeforeFirstTest(true)
}
func (d *c6AppStartDiskDb) FindStagedNotOwned(models.Kind, integrations.CallRound, func(*models.Mock) bool) (string, bool) {
	return "", false
}
func (d *c6AppStartDiskDb) Keep(slot any, build func() any) (any, bool) {
	if v, ok := d.kept[slot]; ok {
		return v, true
	}
	v := build()
	d.kept[slot] = v
	return v, true
}
func (d *c6AppStartDiskDb) WhenRestaged(_ any, fn func()) {
	d.restaged = append(d.restaged, fn)
}
func (d *c6AppStartDiskDb) MarkMockAsUsed(m models.Mock) bool {
	if d.used[m.Name] {
		return false
	}
	d.used[m.Name] = true
	return true
}
func (d *c6AppStartDiskDb) RangeAppStartByKeys(_ integrations.MockMemDb, kind models.Kind, keys []string, visit func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
	if kind != models.HTTP {
		return true, nil
	}
	seen := make(map[string]struct{})
	for _, k := range keys {
		for _, m := range d.byKey[k] {
			if _, ok := seen[m.Name]; ok {
				continue
			}
			seen[m.Name] = struct{}{}
			cand := m
			if !visit(cand.Name, func() (*models.Mock, error) {
				d.loads.Add(1)
				return cand, nil
			}) {
				return true, nil
			}
		}
	}
	return true, nil
}
func (d *c6AppStartDiskDb) RangeRecordedSetByKeys(self integrations.MockMemDb, kind models.Kind, keys []string, visit func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
	return d.RangeAppStartByKeys(self, kind, keys, visit)
}

func TestHTTP_C6_AppStartDiskLookup_CandidateKeyCountAndParity(t *testing.T) {
	baseTS := time.Date(2026, 12, 30, 7, 0, 0, 0, time.UTC)
	const totalMocks = 200
	mocks := make([]*models.Mock, 0, totalMocks+1)
	for i := 1; i <= totalMocks; i++ {
		mocks = append(mocks, &models.Mock{
			Version: models.GetVersion(),
			Kind:    models.HTTP,
			Name:    fmt.Sprintf("start-item-%03d", i),
			Spec: models.MockSpec{
				ReqTimestampMock: baseTS.Add(time.Duration(i) * time.Millisecond),
				ResTimestampMock: baseTS.Add(time.Duration(i)*time.Millisecond + time.Millisecond),
				Metadata:         map[string]string{"type": "HTTP"},
				HTTPReq: &models.HTTPReq{
					Method:     models.Method("GET"),
					ProtoMajor: 1,
					ProtoMinor: 1,
					URL:        fmt.Sprintf("http://127.0.0.1:8097/v1/items?id=rec-%03d&a=1&b=2", i),
					Header: map[string]string{
						"Host":     "127.0.0.1:8097",
						"X-Tenant": "tenant-alpha",
					},
				},
				HTTPResp: &models.HTTPResp{
					StatusCode: 200,
					Header:     map[string]string{"Content-Type": "application/json"},
					Body:       fmt.Sprintf(`{"item":%d}`, i),
				},
			},
			TestModeInfo: models.TestModeInfo{
				ID:       i,
				Lifetime: models.LifetimeSession,
			},
		})
	}

	db := newC6AppStartDiskDb(mocks)
	h := &HTTP{Logger: zap.NewNop()}
	liveDest := destination{host: "127.0.0.1:8097"}

	mkReq := func(rawURL, tenant string) *req {
		u, err := url.Parse(rawURL)
		if err != nil {
			t.Fatalf("parse url %q: %v", rawURL, err)
		}
		return &req{
			method: http.MethodGet,
			url:    u,
			header: http.Header{
				"Host":     []string{"127.0.0.1:8097"},
				"X-Tenant": []string{tenant},
			},
		}
	}

	// 50 novel-ID calls on the same coarse route key MUST build the compact
	// index at most ONCE (200 loads) and perform ZERO extra decodes across all
	// 50 misses (rather than 50 * 200 = 10,000 loads).
	for i := 1; i <= 50; i++ {
		in := mkReq(fmt.Sprintf("http://127.0.0.1:8097/v1/items?id=novel-%03d&a=1&b=2", i), "tenant-alpha")
		hit, err := h.tryFindExactAppStartDiskMock(context.Background(), db, in, liveDest, nil)
		if err != nil {
			t.Fatalf("novel-%03d unexpected error: %v", i, err)
		}
		if hit != nil {
			t.Fatalf("novel-%03d unexpected hit: %s", i, hit.Name)
		}
	}
	loadsAfterMisses := db.loads.Load()
	if loadsAfterMisses > totalMocks {
		t.Fatalf("50 novel-ID misses did %d loads, want <= %d (single compact index build)", loadsAfterMisses, totalMocks)
	}

	// Reversed query parameter order (?b=2&id=rec-042&a=1) MUST still hit exact
	// mock rec-042 in O(1) (at most 1 extra load).
	inHit42 := mkReq("http://127.0.0.1:8097/v1/items?b=2&id=rec-042&a=1", "tenant-alpha")
	hit42, err := h.tryFindExactAppStartDiskMock(context.Background(), db, inHit42, liveDest, nil)
	if err != nil || hit42 == nil || hit42.Name != "start-item-042" {
		t.Fatalf("exact hit rec-042 (reordered query): got (%v, %v), want start-item-042", hit42, err)
	}

	// Same path+query with a mismatched X-Tenant header MUST be rejected by Equal.
	inWrongTenant := mkReq("http://127.0.0.1:8097/v1/items?id=rec-199&a=1&b=2", "tenant-beta")
	hitWrong, err := h.tryFindExactAppStartDiskMock(context.Background(), db, inWrongTenant, liveDest, nil)
	if err != nil || hitWrong != nil {
		t.Fatalf("mismatched X-Tenant header: got (%v, %v), want (nil, nil)", hitWrong, err)
	}

	// Matching X-Tenant hits rec-199 cleanly.
	inHit199 := mkReq("http://127.0.0.1:8097/v1/items?id=rec-199&a=1&b=2", "tenant-alpha")
	hit199, err := h.tryFindExactAppStartDiskMock(context.Background(), db, inHit199, liveDest, nil)
	if err != nil || hit199 == nil || hit199.Name != "start-item-199" {
		t.Fatalf("exact hit rec-199: got (%v, %v), want start-item-199", hit199, err)
	}
	if !bytes.Equal([]byte(hit199.Spec.HTTPResp.Body), []byte(`{"item":199}`)) {
		t.Fatalf("exact hit rec-199 body: got %q, want {\"item\":199}", hit199.Spec.HTTPResp.Body)
	}

	totalLoads := db.loads.Load()
	if totalLoads > totalMocks+4 {
		t.Fatalf("total loads after 50 misses + 3 targeted probes = %d, want <= %d", totalLoads, totalMocks+4)
	}
}
