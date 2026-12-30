package http

import (
	"bytes"
	"context"
	nethttp "net/http"
	"strconv"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

type learn4RefuseTestDB struct {
	*mayServeDoorDB
}

func (d *learn4RefuseTestDB) RangeAllRecordedSet(visit func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
	return d.RangeRecordedSet("", visit)
}

// TestHTTP_Learn4_ChangedPlainWordRefused19Of19 verifies that with learning OFF,
// all 19 writes across 13 tests (7 one-write tests + 6 two-write tests) refuse
// an unmarked changed plain word when either body.channel (card -> bank, even
// when body.region matches) or body.region (recorded -> shipped) changes,
// naming the field and both values, while app-made IDs, user noise, and exact
// matches continue to serve.
func TestHTTP_Learn4_ChangedPlainWordRefused19Of19(t *testing.T) {
	t0 := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	regions := []string{"eu", "ap", "us"}

	type recWrite struct {
		testIdx  int
		writeIdx int
		cust     string
		region   string
		mock     *models.Mock
	}
	var allWrites []recWrite
	var allMocks []*models.Mock
	var windows []models.TestWindow
	perTest := make(map[int][]*models.Mock, 13)
	testStart := make(map[int]time.Time, 13)

	seq := 0
	for tc := 1; tc <= 13; tc++ {
		wStart := t0.Add(time.Duration(tc*10) * time.Second)
		testStart[tc] = wStart
		windows = append(windows, models.TestWindow{
			TestCase: "test-" + strconv.Itoa(tc),
			Start:    wStart.Add(-500 * time.Millisecond),
			End:      wStart.Add(5 * time.Second),
		})
		count := 1
		if tc%2 == 0 {
			count = 2
		}
		cust := "session::" + strconv.Itoa(1000+tc)
		for wi := 1; wi <= count; wi++ {
			seq++
			reg := regions[(seq-1)%len(regions)]
			name := "t" + strconv.Itoa(tc) + "-w" + strconv.Itoa(wi)
			ts := wStart.Add(time.Duration(wi) * 100 * time.Millisecond)
			m := makeHTTPMayServeMock(
				name, seq, nethttp.MethodPost, "http://127.0.0.1:8097/sms", "application/json",
				`{"customer":"`+cust+`","channel":"card","region":"`+reg+`"}`,
				`{"receipt":"`+strconv.Itoa(5000+seq)+`"}`,
				ts, true, httpMayServeMaskMode{}, nil,
			)
			allWrites = append(allWrites, recWrite{
				testIdx:  tc,
				writeIdx: wi,
				cust:     cust,
				region:   reg,
				mock:     m,
			})
			allMocks = append(allMocks, m)
			perTest[tc] = append(perTest[tc], m)
		}
	}
	if len(allWrites) != 19 {
		t.Fatalf("expected 19 recorded writes, got %d", len(allWrites))
	}

	buildDBForTest := func(tc int) (*learn4RefuseTestDB, []*models.Mock) {
		own := make([]*models.Mock, 0, len(perTest[tc]))
		ownSet := make(map[string]bool, len(perTest[tc]))
		for _, m := range perTest[tc] {
			cp := *m
			own = append(own, &cp)
			ownSet[m.Name] = true
		}
		earlier := make([]*models.Mock, 0, len(allMocks)-len(own))
		for _, m := range allMocks {
			if ownSet[m.Name] {
				continue
			}
			cp := *m
			earlier = append(earlier, &cp)
		}
		base := buildMayServeDoorDB(true, true, true, testStart[tc], httpMayServeMaskMode{}, own, earlier, windows)
		return &learn4RefuseTestDB{mayServeDoorDB: base}, own
	}

	assertRefusedWithFieldAndValues := func(t *testing.T, label string, db *learn4RefuseTestDB, own []*models.Mock, liveBody, wantPath string, wantRecSet map[string]bool, wantLive string) {
		t.Helper()
		core, logs := observer.New(zap.InfoLevel)
		h := New(zap.New(core)).(*HTTP)
		in := makeSoleOwnWritePostReq(t, "/sms", liveBody)
		var how servedAs
		ok, served, diag, err := h.matchServing(context.Background(), &how, in, db, db, nil, nil, nil, true, false, false, true, false)
		if err != nil {
			t.Fatalf("%s: unexpected error: %v", label, err)
		}
		if ok || served != nil {
			for _, e := range logs.All() {
				t.Logf("%s: LOG %s %v", label, e.Message, e.ContextMap())
			}
			t.Fatalf("%s: changed plain word MUST be refused, but served %v", label, served)
		}
		if diag == nil {
			t.Fatalf("%s: expected mismatch diagnostic on refusal", label)
		}
		r, err := nethttp.NewRequest(nethttp.MethodPost, "http://127.0.0.1:8097/sms", bytes.NewReader([]byte(liveBody)))
		if err != nil {
			t.Fatalf("%s: new request: %v", label, err)
		}
		r.Host = "127.0.0.1:8097"
		r.Header.Set("Content-Type", "application/json")
		rep := h.buildHTTPMismatchReport(context.Background(), r, []byte(liveBody), db, own, nil, nil, diag)
		if rep == nil {
			t.Fatalf("%s: expected non-nil mismatch report", label)
		}
		found := false
		for _, fd := range rep.FieldDiffs {
			if fd.Path == wantPath && wantRecSet[fd.Expected] && fd.Actual == wantLive {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("%s: mismatch report missing field=%q rec in %v live=%q; got FieldDiffs=%+v", label, wantPath, wantRecSet, wantLive, rep.FieldDiffs)
		}
	}

	testRegions := make(map[int]map[string]bool, 13)
	for _, w := range allWrites {
		if testRegions[w.testIdx] == nil {
			testRegions[w.testIdx] = make(map[string]bool)
		}
		testRegions[w.testIdx][w.region] = true
	}

	t.Run("row3_channel_card_to_bank_refused_19_of_19", func(t *testing.T) {
		for _, w := range allWrites {
			db, own := buildDBForTest(w.testIdx)
			liveBody := `{"customer":"` + w.cust + `","channel":"bank","region":"` + w.region + `"}`
			label := "row3_t" + strconv.Itoa(w.testIdx) + "_w" + strconv.Itoa(w.writeIdx)
			assertRefusedWithFieldAndValues(t, label, db, own, liveBody, "body.channel", map[string]bool{"card": true}, "bank")
		}
	})

	t.Run("row4_region_stable_to_shipped_refused_19_of_19", func(t *testing.T) {
		for _, w := range allWrites {
			db, own := buildDBForTest(w.testIdx)
			liveBody := `{"customer":"` + w.cust + `","channel":"card","region":"shipped"}`
			label := "row4_t" + strconv.Itoa(w.testIdx) + "_w" + strconv.Itoa(w.writeIdx)
			assertRefusedWithFieldAndValues(t, label, db, own, liveBody, "body.region", testRegions[w.testIdx], "shipped")
		}
	})

	t.Run("controls_app_minted_id_and_user_noise_still_serve", func(t *testing.T) {
		// App-minted UUID on a 1-write test still serves.
		mID := makeHTTPMayServeMock(
			"t1-uuid", 100, nethttp.MethodPost, "http://127.0.0.1:8097/sms", "application/json",
			`{"customer":"session::1001","channel":"card","req_id":"11111111-2222-4333-8444-555555555555"}`,
			`{"receipt":"6001"}`,
			t0, true, httpMayServeMaskMode{}, nil,
		)
		wins := []models.TestWindow{{TestCase: "test-1", Start: t0.Add(-500 * time.Millisecond), End: t0.Add(5 * time.Second)}}
		db := &learn4RefuseTestDB{mayServeDoorDB: buildMayServeDoorDB(true, true, true, t0, httpMayServeMaskMode{}, []*models.Mock{mID}, nil, wins)}
		h := New(zap.NewNop()).(*HTTP)
		in := makeSoleOwnWritePostReq(t, "/sms", `{"customer":"session::1001","channel":"card","req_id":"aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"}`)
		var how servedAs
		ok, served, _, err := h.matchServing(context.Background(), &how, in, db, db, nil, nil, nil, true, false, false, true, false)
		if err != nil || !ok || served == nil || served.Name != "t1-uuid" {
			t.Fatalf("app-minted UUID control must serve t1-uuid, got ok=%v served=%v err=%v", ok, served, err)
		}

		// User-configured noise on body.channel still serves.
		dbNoise, _ := buildDBForTest(1)
		inNoise := makeSoleOwnWritePostReq(t, "/sms", `{"customer":"session::1001","channel":"bank","region":"eu"}`)
		userBodyNoise := map[string][]string{"channel": {}}
		okN, servedN, _, errN := h.matchServing(context.Background(), &how, inNoise, dbNoise, dbNoise, nil, userBodyNoise, nil, true, false, false, true, false)
		if errN != nil || !okN || servedN == nil || servedN.Name != "t1-w1" {
			t.Fatalf("user-configured noise control must serve t1-w1, got ok=%v served=%v err=%v", okN, servedN, errN)
		}
	})
}
