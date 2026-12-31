package http

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	mrand "math/rand"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/util"
	"go.keploy.io/server/v3/pkg/envrewrite"
	"go.keploy.io/server/v3/pkg/matcher/learn"
	"go.keploy.io/server/v3/pkg/models"
)

func buildParityLargeJSON(size int) string {
	var b strings.Builder
	b.Grow(size + 128)
	b.WriteString(`{"id":"big","items":[`)
	for i := 0; b.Len() < size-48; i++ {
		if i > 0 {
			b.WriteByte(',')
		}
		fmt.Fprintf(&b, `{"k":"v%07d","n":%d}`, i, i)
	}
	b.WriteString(`]}`)
	return b.String()
}

// TestStrictParity_BodyDiffsTrackedZeroCopy verifies bodyDiffsTracked compares
// a 4 MiB recorded body backed by a PROT_READ mmap page with zero []byte(r.Body)
// copy and zero mutation.
func TestStrictParity_BodyDiffsTrackedZeroCopy(t *testing.T) {
	raw := []byte(buildParityLargeJSON(4 << 20))
	ro := newReadOnlyString(t, raw)
	r := &models.HTTPReq{
		Method: models.Method("POST"),
		Header: map[string]string{"Content-Type": "application/json"},
		Body:   ro,
	}
	in := &req{
		method: "POST",
		url:    &url.URL{Path: "/upload"},
		header: http.Header{"Content-Type": {"application/json"}},
		body:   raw,
	}
	var k strictKnown
	// Warm up any one-time state.
	if diffs := k.bodyDiffsTracked(r, in, nil); len(diffs) != 0 {
		t.Fatalf("bodyDiffsTracked returned %d diffs on identical 4 MiB body, want 0", len(diffs))
	}
	allocs := testing.AllocsPerRun(5, func() {
		if diffs := k.bodyDiffsTracked(r, in, nil); len(diffs) != 0 {
			t.Fatalf("bodyDiffsTracked returned %d diffs, want 0", len(diffs))
		}
	})
	if allocs > 0 {
		t.Fatalf("bodyDiffsTracked on identical 4 MiB body made %.1f allocs/run, want 0", allocs)
	}
	var m0, m1 runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&m0)
	for range 4 {
		if diffs := k.bodyDiffsTracked(r, in, nil); len(diffs) != 0 {
			t.Fatalf("bodyDiffsTracked returned %d diffs, want 0", len(diffs))
		}
	}
	runtime.ReadMemStats(&m1)
	if delta := m1.TotalAlloc - m0.TotalAlloc; delta >= 64<<10 {
		t.Fatalf("bodyDiffsTracked allocated %d bytes across 4 runs on 4 MiB body, want < 64 KiB", delta)
	}
}

// TestStrictParity_NoiseMaskedBodyPrintAndSoundness verifies O(1) warm visits
// and strict 1-byte / type / presence soundness across 2,000 candidates with
// learned ReqBodyNoise under both learnedMatch and strictIndexed.
func TestStrictParity_NoiseMaskedBodyPrintAndSoundness(t *testing.T) {
	verifyOff(t)

	const nMocks = 2000
	noiseMap := map[string][]string{"body.ts": {}}
	recBase := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	makeNoisyMocks := func() []*models.Mock {
		mocks := make([]*models.Mock, nMocks)
		for i := range mocks {
			b := fmt.Sprintf(`{"id":"item-%05d","ts":"2026-12-23T12:00:%02dZ","seq":%d}`, i, i%60, i)
			m := postItem("nmock-"+strconv.Itoa(i), "application/json", b, time.Duration(i)*time.Millisecond)
			m.Spec.ReqTimestampMock = recBase.Add(time.Duration(i%60) * time.Second)
			m.Spec.ReqBodyNoise = noiseMap
			mocks[i] = m
		}
		return mocks
	}

	makeEarlierNoisyMocks := func() []*models.Mock {
		m0 := postItem("earlier-nmock-0", "application/json", `{"id":"earlier-00000","ts":"2026-12-23T12:00:00Z","seq":90000}`, 0)
		m0.Spec.ReqTimestampMock = recBase.Add(-10 * time.Second)
		m0.Spec.ReqBodyNoise = noiseMap
		m1 := postItem("earlier-nmock-1", "application/json", `{"id":"earlier-00001","ts":"2026-12-23T12:00:01Z","seq":90001}`, time.Millisecond)
		m1.Spec.ReqTimestampMock = recBase.Add(-9 * time.Second)
		m1.Spec.ReqBodyNoise = noiseMap
		return []*models.Mock{m0, m1}
	}

	// 1. learnedMatch warm O(1) visits + soundness.
	h, ln, _ := learnOn(t)
	db := newViewDb(makeNoisyMocks(), makeEarlierNoisyMocks())
	// Warm the index with candidate 0 using a live RFC3339 timestamp
	// (Rule 5 exempts valid moved clocks while refusing non-timestamp strings
	// on a repeating multi-distinct learned-marked field).
	liveTS0 := time.Now().UTC().Add(-2 * time.Second).Format(time.RFC3339)
	liveTS1 := time.Now().UTC().Add(-time.Second).Format(time.RFC3339)
	c0 := postCall("application/json", fmt.Sprintf(`{"id":"item-00000","ts":%q,"seq":0}`, liveTS0))
	if served, err := h.learnedMatch(context.Background(), c0, db, ln, models.OutgoingOptions{}); err != nil || served == nil || served.Name != "nmock-0" {
		t.Fatalf("learnedMatch warm-up = (%v, %v), want nmock-0", served, err)
	}
	// Warm lookup for candidate 1999 with drifted noisy timestamp -> O(1) visits (<= 2 across tiers).
	c1999 := postCall("application/json", fmt.Sprintf(`{"id":"item-01999","ts":%q,"seq":1999}`, liveTS1))
	var served *models.Mock
	var err error
	visits := learnVisitsOf(func() {
		served, err = h.learnedMatch(context.Background(), c1999, db, ln, models.OutgoingOptions{})
	})
	if err != nil || served == nil || served.Name != "nmock-1999" {
		t.Fatalf("learnedMatch noisy hit = (%v, %v), want nmock-1999", served, err)
	}
	if visits > 2 {
		t.Fatalf("learnedMatch warm noisy lookup visited %d mocks, want <= 2", visits)
	}

	// Soundness probes: 1-byte flip on non-noisy field, wrong type on noisy field,
	// missing noisy field, extra field, and Rule 5 non-timestamp string -> ALL refused.
	for _, tc := range []struct {
		name string
		body string
	}{
		{"1byte_non_noisy_flip", fmt.Sprintf(`{"id":"item-01998","ts":%q,"seq":9999}`, liveTS1)},
		{"wrong_type_on_noisy_field", `{"id":"item-01998","ts":12345,"seq":1998}`},
		{"missing_noisy_field", `{"id":"item-01998","seq":1998}`},
		{"extra_field", fmt.Sprintf(`{"id":"item-01998","ts":%q,"seq":1998,"x":1}`, liveTS1)},
		{"rule5_invalid_non_timestamp", `{"id":"item-01998","ts":"2026-12-23T99:99:99Z","seq":1998}`},
	} {
		t.Run("learned/"+tc.name, func(t *testing.T) {
			if got, err := h.learnedMatch(context.Background(), postCall("application/json", tc.body), db, ln, models.OutgoingOptions{}); err != nil || got != nil {
				t.Fatalf("learnedMatch(%s) = (%v, %v), want (nil, nil)", tc.name, got, err)
			}
		})
	}

	// 2. strictIndexed warm O(1) visits + soundness on the same noisy corpus.
	hs := newHTTP()
	dbs := newViewDb(makeNoisyMocks(), nil)
	if got := strictMatchOf(t, hs, c0, dbs, dbs, nil); got == nil || got.Name != "nmock-0" {
		t.Fatalf("strictMatchOf warm-up = %v, want nmock-0", got)
	}
	var sGot *models.Mock
	sVisits := strictVisitsOf(func() {
		sGot = strictMatchOf(t, hs, c1999, dbs, dbs, nil)
	})
	if sGot == nil || sGot.Name != "nmock-1999" {
		t.Fatalf("strictMatchOf noisy hit = %v, want nmock-1999", sGot)
	}
	if sVisits > 2 {
		t.Fatalf("strictIndexed warm noisy lookup visited %d mocks, want <= 2", sVisits)
	}
	for _, tc := range []struct {
		name string
		body string
	}{
		{"1byte_non_noisy_flip", fmt.Sprintf(`{"id":"item-01998","ts":%q,"seq":9999}`, liveTS1)},
		{"wrong_type_on_noisy_field", `{"id":"item-01998","ts":12345,"seq":1998}`},
		{"missing_noisy_field", `{"id":"item-01998","seq":1998}`},
	} {
		t.Run("strict/"+tc.name, func(t *testing.T) {
			if got := strictMatchOf(t, hs, postCall("application/json", tc.body), dbs, dbs, nil); got != nil {
				t.Fatalf("strictMatchOf(%s) = %v, want nil", tc.name, got.Name)
			}
		})
	}

	// 3. Nested dotted ReqBodyNoise + ExactViewVerify cross-check.
	t.Run("nested_mask_with_verify", func(t *testing.T) {
		prev := integrations.ExactViewVerify.Swap(true)
		t.Cleanup(func() { integrations.ExactViewVerify.Store(prev) })
		nested := make([]*models.Mock, 16)
		for i := range nested {
			m := postItem("nest-"+strconv.Itoa(i), "application/json",
				fmt.Sprintf(`{"meta":{"ts":"2026-12-23T00:00:%02dZ","v":%d},"k":"%d"}`, i, i, i),
				time.Duration(i)*time.Millisecond)
			m.Spec.ReqBodyNoise = map[string][]string{"body.meta.ts": {}}
			nested[i] = m
		}
		ndb := newViewDb(nested, nil)
		hv := newHTTP()
		if got := strictMatchOf(t, hv, postCall("application/json", `{"meta":{"ts":"2099-01-01T00:00:00Z","v":7},"k":"7"}`), ndb, ndb, nil); got == nil || got.Name != "nest-7" {
			t.Fatalf("nested strictMatchOf = %v, want nest-7", got)
		}
		if got := strictMatchOf(t, hv, postCall("application/json", `{"meta":{"ts":999,"v":8},"k":"8"}`), ndb, ndb, nil); got != nil {
			t.Fatalf("nested wrong type matched %v, want nil", got.Name)
		}
	})
}

// TestStrictParity_ReadOrderNoiseAndClockSoundness verifies that:
//   - a later byte-identical mock never beats an earlier noise/canonical match;
//   - clock-bearing mocks (Spec.Clocks on body and DeclaresSources) are never
//     bypassed by raw-byte or masked fast paths;
//   - a 16 MiB byte-identical mock with ReqBodyNoise matches via learnedMatchOf
//     without building a multi-GB JSON DOM;
//   - orderMiss skips DOM on 16 MiB scalar 1-byte flip while still detecting
//     genuine array reordering.
func TestStrictParity_ReadOrderNoiseAndClockSoundness(t *testing.T) {

	// 1. Read-order: earlier noise-matching mock beats later byte-identical mock
	// under ExactViewVerify=true in both learnedMatch and strictIndexed.
	t.Run("earlier_noisy_beats_later_byte_identical", func(t *testing.T) {
		prev := integrations.ExactViewVerify.Swap(true)
		t.Cleanup(func() { integrations.ExactViewVerify.Store(prev) })
		earlier := postItem("earlier-noisy", "application/json", `{"id":"same","ts":"t1"}`, 0)
		earlier.Spec.ReqBodyNoise = map[string][]string{"body.ts": {}}
		later := postItem("later-exact", "application/json", `{"id":"same","ts":"t2"}`, time.Millisecond)

		// Strict path: exact unmasked match beats noise-marked difference.
		sdb := newViewDb([]*models.Mock{earlier, later}, nil)
		if got := strictMatchOf(t, newHTTP(), postCall("application/json", `{"id":"same","ts":"t2"}`), sdb, sdb, nil); got == nil || got.Name != "later-exact" {
			t.Fatalf("strictMatchOf served %v, want later-exact", got)
		}
		// Learned path: Rules 1 & 2 forbid serving mark-only earlier-noisy when
		// unmarked later-exact exists in the open test's recordings; learnedMatch
		// steps aside (nil, nil) so strictMatchOf serves later-exact.
		hl, ln, _ := learnOn(t)
		ldb := newViewDb([]*models.Mock{earlier, later}, nil)
		if got, err := hl.learnedMatch(context.Background(), postCall("application/json", `{"id":"same","ts":"t2"}`), ldb, ln, models.OutgoingOptions{}); err != nil || got != nil {
			t.Fatalf("learnedMatch served (%v, %v), want (nil, nil) so unmarked later-exact wins", got, err)
		}
	})

	// 1b. Read-order both directions across canonical equality (key order,
	// whitespace, numeric 1 vs 1.0, header case), learned ReqBodyNoise, and
	// user requestBody noise under both ExactViewVerify=false and true.
	t.Run("read_order_both_directions", func(t *testing.T) {
		type variant struct {
			name          string
			altBody       string
			liveBody      string
			altHeaderKey  string
			liveHeaderKey string
			learnedNoise  map[string][]string
			userBodyNoise map[string][]string
			testLearn     bool
		}
		variants := []variant{
			{
				name:      "json_key_order",
				altBody:   `{"b":2,"a":1}`,
				liveBody:  `{"a":1,"b":2}`,
				testLearn: true,
			},
			{
				name:      "json_whitespace",
				altBody:   ` { "a" : 1 , "b" : 2 } `,
				liveBody:  `{"a":1,"b":2}`,
				testLearn: true,
			},
			{
				name:      "numeric_1_vs_1_0",
				altBody:   `{"a":1.0,"b":2}`,
				liveBody:  `{"a":1,"b":2}`,
				testLearn: false, // learn.Compare compares number text unless noisy; strictDiff holds 1 == 1.0
			},
			{
				name:          "header_case",
				altBody:       `{"a":1,"b":2}`,
				liveBody:      `{"a":1,"b":2}`,
				altHeaderKey:  "x-custom-tag",
				liveHeaderKey: "X-Custom-Tag",
				testLearn:     true,
			},
			{
				name:         "learned_reqbodynoise",
				altBody:      `{"id":"same","ts":"t1"}`,
				liveBody:     `{"id":"same","ts":"t2"}`,
				learnedNoise: map[string][]string{"body.ts": {}},
				testLearn:    true,
			},
			{
				name:          "user_body_noise",
				altBody:       `{"id":"same","req_id":"r1"}`,
				liveBody:      `{"id":"same","req_id":"r2"}`,
				userBodyNoise: map[string][]string{"req_id": {}},
				testLearn:     true,
			},
		}
		for _, verifyMode := range []bool{false, true} {
			for _, v := range variants {
				for _, dir := range []string{"alt_before_exact", "exact_before_alt"} {
					subName := fmt.Sprintf("verify=%v/%s/%s", verifyMode, v.name, dir)
					t.Run(subName, func(t *testing.T) {
						prev := integrations.ExactViewVerify.Swap(verifyMode)
						t.Cleanup(func() { integrations.ExactViewVerify.Store(prev) })

						makePair := func(learnMock bool) []*models.Mock {
							alt := postItem("alt", "application/json", v.altBody, 0)
							exact := postItem("exact", "application/json", v.liveBody, 0)
							if v.altHeaderKey != "" {
								alt.Spec.HTTPReq.Header[v.altHeaderKey] = "v1"
								exact.Spec.HTTPReq.Header[v.liveHeaderKey] = "v1"
							}
							if v.learnedNoise != nil {
								alt.Spec.ReqBodyNoise = v.learnedNoise
								if learnMock {
									exact.Spec.ReqBodyNoise = map[string][]string{"header.x-noop": {}}
								}
							} else if learnMock {
								alt.Spec.ReqBodyNoise = map[string][]string{"header.x-noop": {}}
								exact.Spec.ReqBodyNoise = map[string][]string{"header.x-noop": {}}
							}
							if dir == "alt_before_exact" {
								alt.Spec.ReqTimestampMock = time.Unix(100, 0)
								exact.Spec.ReqTimestampMock = time.Unix(101, 0)
								return []*models.Mock{alt, exact}
							}
							exact.Spec.ReqTimestampMock = time.Unix(100, 0)
							alt.Spec.ReqTimestampMock = time.Unix(101, 0)
							return []*models.Mock{exact, alt}
						}
						makeCall := func() *req {
							c := postCall("application/json", v.liveBody)
							if v.liveHeaderKey != "" {
								c.header.Set(v.liveHeaderKey, "v1")
							}
							return c
						}
						wantFirst, wantSecond := "alt", "exact"
						if dir == "exact_before_alt" {
							wantFirst, wantSecond = "exact", "alt"
						}
						strictFirst, strictSecond := wantFirst, wantSecond
						if v.learnedNoise != nil || v.userBodyNoise != nil {
							// Under one-door noise marks, an exact unmasked fit beats a noise-excused fit.
							strictFirst, strictSecond = "exact", "alt"
						}

						// Strict owned-index path: 2 consecutive calls must serve exact ahead of noise-excused.
						hs := newHTTP()
						sdb := newViewDb(makePair(false), nil)
						ok1, got1, _, err1 := hs.matchOf(context.Background(), makeCall(), sdb, sdb, nil, v.userBodyNoise, nil, false, false, false, true, true)
						if err1 != nil || !ok1 || got1 == nil || got1.Name != strictFirst {
							t.Fatalf("strict call 1 = (%v, %v, %v), want %s", ok1, got1, err1, strictFirst)
						}
						ok2, got2, _, err2 := hs.matchOf(context.Background(), makeCall(), sdb, sdb, nil, v.userBodyNoise, nil, false, false, false, true, true)
						if err2 != nil || !ok2 || got2 == nil || got2.Name != strictSecond {
							t.Fatalf("strict call 2 = (%v, %v, %v), want %s", ok2, got2, err2, strictSecond)
						}

						// Learned owned-index + raw fast path: exact unmarked match beats
						// learned-marked diff (Rules 1 & 2), and spent exact blocks mark-only alt.
						if v.testLearn {
							hl, _, _ := learnOn(t)
							ln := hl.newLearnNoise(models.OutgoingOptions{}, v.userBodyNoise, nil)
							ldb := newViewDb(makePair(true), nil)
							learnFirst, learnSecond := wantFirst, wantSecond
							if v.learnedNoise != nil {
								learnFirst = "exact"
								learnSecond = ""
							}
							g1, e1 := hl.learnedMatch(context.Background(), makeCall(), ldb, ln, models.OutgoingOptions{})
							if e1 != nil || g1 == nil || g1.Name != learnFirst {
								t.Fatalf("learned call 1 = (%v, %v), want %s", g1, e1, learnFirst)
							}
							g2, e2 := hl.learnedMatch(context.Background(), makeCall(), ldb, ln, models.OutgoingOptions{})
							if learnSecond == "" {
								if e2 != nil || g2 != nil {
									t.Fatalf("learned call 2 = (%v, %v), want (nil, nil) under Rule 2", g2, e2)
								}
							} else if e2 != nil || g2 == nil || g2.Name != learnSecond {
								t.Fatalf("learned call 2 = (%v, %v), want %s", g2, e2, learnSecond)
							}
						}
					})
				}
			}
		}
	})

	// 2. Clock soundness: body clock must NOT be bypassed by raw-byte equality
	// or masked prints; a stale timestamp outside the live window MUST be refused.
	t.Run("body_clock_never_bypassed", func(t *testing.T) {
		verifyOff(t)
		t.Setenv("KEPLOY_PROVEN", "1")
		now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
		recTS := "2020-01-01T00:00:00Z"
		clocked := postItem("clocked", "application/json", `{"id":"c1","ts":"`+recTS+`"}`, 0)
		clocked.Spec.Clocks = map[string]models.ClockOffset{
			"body.ts": {Res: time.Second},
		}
		clocked.Spec.ReqBodyNoise = map[string][]string{"body.ts": {}}
		other := postItem("other", "application/json", `{"id":"c2","ts":"`+recTS+`"}`, time.Millisecond)
		db := newViewDb([]*models.Mock{clocked, other}, nil)

		ctx := clockConn(true, now)
		// Byte-identical body with stale timestamp outside arrived window MUST be refused by strictDiff.
		call := postCall("application/json", `{"id":"c1","ts":"`+recTS+`"}`)
		call.arrived = now.Add(time.Second)
		if ok, got, _, err := newHTTP().matchOf(ctx, call, db, db, nil, nil, nil, false, false, false, true, true); err != nil || ok || got != nil {
			t.Fatalf("byte-identical stale body clock matched (%v, %v, %v), want refusal", ok, got, err)
		}
		// Fresh timestamp within the live arrived window MUST be accepted.
		fresh := postCall("application/json", `{"id":"c1","ts":"2026-12-23T12:00:01Z"}`)
		fresh.arrived = now.Add(time.Second)
		if ok, got, _, err := newHTTP().matchOf(ctx, fresh, db, db, nil, nil, nil, false, false, false, true, true); err != nil || !ok || got == nil || got.Name != "clocked" {
			t.Fatalf("fresh body clock matched (%v, %v, %v), want clocked", ok, got, err)
		}
	})

	// 3. 16 MiB byte-identical mock with ReqBodyNoise matches via learnedMatchOf
	// quickly without decoding the 16 MiB JSON DOM.
	t.Run("16mb_raw_equal_with_reqbodynoise_no_dom", func(t *testing.T) {
		verifyOff(t)
		big := buildParityLargeJSON(16 << 20)
		m := postItem("big-learned", "application/json", big, 0)
		m.Spec.ReqBodyNoise = map[string][]string{"header.x-req-id": {}}
		m.Spec.HTTPReq.Header["X-Req-Id"] = "rec-1"
		db := newViewDb([]*models.Mock{m}, nil)

		hl, ln, _ := learnOn(t)
		call := postCall("application/json", big)
		call.header.Set("X-Req-Id", "live-2")
		start := time.Now()
		served, err := hl.learnedMatch(context.Background(), call, db, ln, models.OutgoingOptions{})
		elapsed := time.Since(start)
		if err != nil || served == nil || served.Name != "big-learned" {
			t.Fatalf("learnedMatch 16 MiB = (%v, %v), want big-learned", served, err)
		}
		if elapsed > 2*time.Second {
			t.Fatalf("learnedMatch 16 MiB byte-equal took %v, want < 2s (no JSON DOM)", elapsed)
		}
	})

	// 4. orderMiss skips DOM on 16 MiB scalar 1-byte flip and still catches
	// genuine array reordering.
	t.Run("orderMiss_streaming_skip_and_reorder_detection", func(t *testing.T) {
		verifyOff(t)
		big := buildParityLargeJSON(4 << 20)
		flipped := big[:len(big)-5] + "9" + big[len(big)-4:]
		if flipped == big {
			flipped = big[:len(big)-5] + "8" + big[len(big)-4:]
		}
		m := postItem("big-plain", "application/json", big, 0)
		db := newViewDb([]*models.Mock{m}, nil)
		hl, ln, _ := learnOn(t)

		start := time.Now()
		if lm := hl.orderMiss(context.Background(), postCall("application/json", flipped), db, ln); lm != nil {
			t.Fatalf("orderMiss on 1-byte scalar flip = %+v, want nil", lm)
		}
		budget := 2 * time.Second
		if raceOn {
			budget = 5 * time.Second
		}
		if elapsed := time.Since(start); elapsed > budget {
			t.Fatalf("orderMiss streaming skip took %v, want < %v", elapsed, budget)
		}

		// Genuine array reorder (small and >64 KiB) MUST still be detected as MissUnstableOrder.
		var arrA, arrB strings.Builder
		arrA.WriteString(`{"pad":"` + strings.Repeat("a", 70<<10) + `","arr":[1,2]}`)
		arrB.WriteString(`{"pad":"` + strings.Repeat("a", 70<<10) + `","arr":[2,1]}`)
		mr := postItem("reordered", "application/json", arrA.String(), 0)
		rdb := newViewDb([]*models.Mock{mr}, nil)
		lm := hl.orderMiss(context.Background(), postCall("application/json", arrB.String()), rdb, ln)
		if lm == nil || lm.res.Reason != models.MissUnstableOrder {
			t.Fatalf("orderMiss on genuine >64KiB reorder = %+v, want MissUnstableOrder", lm)
		}
	})
}

// TestStrictParity_HeavyCallAdmitAndClientDisconnect verifies that heavy
// (> heavyCallBytes) strict and learned calls honor admit() and cancel
// cleanly with errClientGone when the client disconnects.
func TestStrictParity_HeavyCallAdmitAndClientDisconnect(t *testing.T) {
	verifyOff(t)
	prevPoll := clientPollEvery
	clientPollEvery = 5 * time.Millisecond
	t.Cleanup(func() { clientPollEvery = prevPoll })

	heavyBody := `{"pad":"` + strings.Repeat("x", heavyCallBytes+4096) + `"}`

	t.Run("strict_waits_for_turn_and_releases", func(t *testing.T) {
		giveBack := takeAllTurns(t)
		m := postItem("heavy-strict", "application/json", heavyBody, 0)
		db := newViewDb([]*models.Mock{m}, nil)
		in := postCall("application/json", heavyBody)
		done := make(chan struct {
			ok   bool
			stub *models.Mock
			err  error
		}, 1)
		go func() {
			ok, stub, _, err := newHTTP().matchServing(context.Background(), nil, in, db, db, nil, nil, nil, false, false, false, true, true)
			done <- struct {
				ok   bool
				stub *models.Mock
				err  error
			}{ok, stub, err}
		}()
		select {
		case res := <-done:
			t.Fatalf("heavy strict call bypassed admit() while all turns were held: %+v", res)
		case <-time.After(60 * time.Millisecond):
		}
		giveBack()
		select {
		case res := <-done:
			if res.err != nil || !res.ok || res.stub == nil || res.stub.Name != "heavy-strict" {
				t.Fatalf("after releasing turn: got (%v, %v, %v), want heavy-strict", res.ok, res.stub, res.err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("heavy strict call did not complete after turn was released")
		}
	})

	t.Run("strict_cancels_on_client_disconnect", func(t *testing.T) {
		takeAllTurns(t)
		client, proxy := tcpPair(t)
		m := postItem("heavy-strict-gone", "application/json", heavyBody, 0)
		db := newViewDb([]*models.Mock{m}, nil)
		in := postCall("application/json", heavyBody)
		in.client = proxy
		done := make(chan error, 1)
		go func() {
			_, _, _, err := newHTTP().matchServing(context.Background(), nil, in, db, db, nil, nil, nil, false, false, false, true, true)
			done <- err
		}()
		time.Sleep(30 * time.Millisecond)
		_ = client.Close()
		select {
		case err := <-done:
			if !errors.Is(err, errClientGone) {
				t.Fatalf("disconnected heavy strict call err = %v, want errClientGone", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("heavy strict call did not cancel after client disconnected")
		}
	})

	t.Run("learned_cancels_on_client_disconnect", func(t *testing.T) {
		takeAllTurns(t)
		client, proxy := tcpPair(t)
		m := postItem("heavy-learned-gone", "application/json", heavyBody, 0)
		m.Spec.ReqBodyNoise = map[string][]string{"header.x-req-id": {}}
		db := newViewDb([]*models.Mock{m}, nil)
		in := postCall("application/json", heavyBody)
		in.client = proxy
		hl, ln, _ := learnOn(t)
		done := make(chan error, 1)
		go func() {
			_, err := hl.learnedMatchOf(context.Background(), in, db, db, ln, models.OutgoingOptions{})
			done <- err
		}()
		time.Sleep(30 * time.Millisecond)
		_ = client.Close()
		select {
		case err := <-done:
			if !errors.Is(err, errClientGone) {
				t.Fatalf("disconnected heavy learnedMatchOf err = %v, want errClientGone", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("heavy learnedMatchOf did not cancel after client disconnected")
		}
	})
}

// TestStrictParity_2000LargeRecordingsColdWarmLastNone verifies deterministic
// O(1) warm work counts (zero re-filings of cached recordings and bounded
// candidate comparisons, with no wall-clock thresholds) across 2,000
// same-length 64 KiB recordings of one method/path/headers for all four cells:
// cold live=last, warm live=last, cold live=none, and warm live=none.
func TestStrictParity_2000LargeRecordingsColdWarmLastNone(t *testing.T) {
	verifyOff(t)

	const (
		nMocks   = 2000
		bodySize = 64 << 10
	)
	pad := strings.Repeat("x", bodySize-36)
	makeBody := func(id int) string {
		// All bodies share identical byte length and identical JSON structure.
		return fmt.Sprintf(`{"id":%d,"pad":"%s","tail":%d}`, id, pad, id)
	}
	makePool := func() []*models.Mock {
		mocks := make([]*models.Mock, nMocks)
		for i := range mocks {
			tag := fmt.Sprintf("rec-%05d", i)
			mocks[i] = postItem(tag, "application/json", makeBody(100000+i), time.Duration(i)*time.Millisecond)
		}
		return mocks
	}
	liveLast := makeBody(101999)
	livePrev := makeBody(101998)
	liveNone1 := makeBody(999991)
	liveNone2 := makeBody(999992)
	if len(liveLast) != len(liveNone1) || len(liveLast) < bodySize {
		t.Fatalf("expected equal-length >= 64 KiB bodies, got last=%d none=%d", len(liveLast), len(liveNone1))
	}

	// Cell 1 & 2: cold live=last, then warm live=last (rec-01998 on same view).
	t.Run("cold_and_warm_live_last", func(t *testing.T) {
		h := newHTTP()
		db := newViewDb(makePool(), nil)

		filingsBefore := strictBodyFilings.Load()
		var got *models.Mock
		diffsCold := strictDiffsOf(func() {
			got = strictMatchOf(t, h, postCall("application/json", liveLast), db, db, nil)
		})
		filingsCold := strictBodyFilings.Load() - filingsBefore
		if got == nil || got.Name != "rec-01999" {
			t.Fatalf("cold live=last served %v, want rec-01999", got)
		}
		if filingsCold != 1 {
			t.Fatalf("cold live=last body filings = %d, want 1", filingsCold)
		}
		if diffsCold > 2 {
			t.Fatalf("cold live=last strictDiffs = %d, want <= 2", diffsCold)
		}

		// Warm live=last on the same indexed view: zero re-filings, O(1) visits & diffs.
		filingsBefore = strictBodyFilings.Load()
		var gotWarm *models.Mock
		var visitsWarm int64
		diffsWarm := strictDiffsOf(func() {
			visitsWarm = strictVisitsOf(func() {
				gotWarm = strictMatchOf(t, h, postCall("application/json", livePrev), db, db, nil)
			})
		})
		filingsWarm := strictBodyFilings.Load() - filingsBefore
		if gotWarm == nil || gotWarm.Name != "rec-01998" {
			t.Fatalf("warm live=last served %v, want rec-01998", gotWarm)
		}
		if filingsWarm != 0 {
			t.Fatalf("warm live=last re-filed %d buckets, want 0", filingsWarm)
		}
		if visitsWarm > 2 || diffsWarm > 2 {
			t.Fatalf("warm live=last work counts: visits=%d diffs=%d, want <= 2 each", visitsWarm, diffsWarm)
		}
	})

	// Cell 3 & 4: cold live=none, then warm live=none on the same indexed view.
	// With knownNoFits skipping strictFitsAndNear and strictClosest ranking all
	// route candidates via streamPlainJSONDiffs (no two-recording cap), each
	// live=none call performs at most nMocks comparisons (not 2*nMocks) with
	// zero bucket re-filings on warm calls.
	t.Run("cold_and_warm_live_none", func(t *testing.T) {
		prevVerify := integrations.ExactViewVerify.Swap(false)
		t.Cleanup(func() { integrations.ExactViewVerify.Store(prevVerify) })
		h := newHTTP()
		db := newViewDb(makePool(), nil)

		filingsBefore := strictBodyFilings.Load()
		var okCold bool
		var stubCold *models.Mock
		var errCold error
		diffsCold := strictDiffsOf(func() {
			okCold, stubCold, _, errCold = h.matchOf(context.Background(), postCall("application/json", liveNone1), db, db, nil, nil, nil, false, false, false, true, true)
		})
		filingsCold := strictBodyFilings.Load() - filingsBefore
		if errCold != nil || okCold || stubCold != nil {
			t.Fatalf("cold live=none = (%v, %v, %v), want strict refusal", okCold, stubCold, errCold)
		}
		if filingsCold != 1 {
			t.Fatalf("cold live=none body filings = %d, want 1", filingsCold)
		}
		if diffsCold > 3*nMocks {
			t.Fatalf("cold live=none strictDiffs = %d, want <= %d (linear across dynamic value and closest passes)", diffsCold, 3*nMocks)
		}

		// Warm live=none on the same indexed view: zero re-filings, bounded linear diffs.
		filingsBefore = strictBodyFilings.Load()
		var okWarm bool
		var stubWarm *models.Mock
		var errWarm error
		diffsWarm := strictDiffsOf(func() {
			okWarm, stubWarm, _, errWarm = h.matchOf(context.Background(), postCall("application/json", liveNone2), db, db, nil, nil, nil, false, false, false, true, true)
		})
		filingsWarm := strictBodyFilings.Load() - filingsBefore
		if errWarm != nil || okWarm || stubWarm != nil {
			t.Fatalf("warm live=none = (%v, %v, %v), want strict refusal", okWarm, stubWarm, errWarm)
		}
		if filingsWarm != 0 {
			t.Fatalf("warm live=none re-filed %d buckets, want 0", filingsWarm)
		}
		if diffsWarm > 3*nMocks {
			t.Fatalf("warm live=none strictDiffs = %d, want <= %d (linear across dynamic value and closest passes)", diffsWarm, 3*nMocks)
		}
	})
}

func TestStrictParity_RootArrayReqBodyNoiseFailsClosed(t *testing.T) {
	for _, pat := range []string{"body[0].ts", "body[].ts", "body.items[0].ts", "body.items[].ts"} {
		if mask, ok := parseBodyNoiseMask(map[string][]string{pat: nil}, true, nil); ok || mask != nil {
			t.Fatalf("parseBodyNoiseMask(%q) = (%v, %v), want (nil, false)", pat, mask, ok)
		}
	}

	pad := strings.Repeat("a", 70<<10)
	recBody := fmt.Sprintf(`[{"ts":"1","pad":"%s"}]`, pad)
	liveBody := fmt.Sprintf(`[{"ts":"2","pad":"%s"}]`, pad)

	for _, verify := range []bool{false, true} {
		t.Run(fmt.Sprintf("verify=%v", verify), func(t *testing.T) {
			was := integrations.ExactViewVerify.Load()
			integrations.ExactViewVerify.Store(verify)
			t.Cleanup(func() { integrations.ExactViewVerify.Store(was) })
			m := postItem("arr-noise", "application/json", recBody, 0)
			m.Spec.ReqBodyNoise = map[string][]string{"body[0].ts": nil}
			db := newViewDb([]*models.Mock{m}, nil)
			h := newHTTP()
			got := strictMatchOf(t, h, postCall("application/json", liveBody), db, db, nil)
			if got == nil || got.Name != "arr-noise" {
				t.Fatalf("verify=%v: matched %v, want arr-noise", verify, got)
			}
		})
	}
}

func TestStrictParity_ReentrantAdmitAndNilRecordedBytes(t *testing.T) {
	if got := recordedBytes([]*models.Mock{
		nil,
		{},
		{Spec: models.MockSpec{HTTPReq: &models.HTTPReq{Method: models.Method("POST"), Body: "abc"}}},
	}, models.Method("POST")); got != 3 {
		t.Fatalf("recordedBytes with nil mock/HTTPReq = %d, want 3", got)
	}

	prev := runtime.GOMAXPROCS(1)
	t.Cleanup(func() { runtime.GOMAXPROCS(prev) })

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	turn, endOuter, err := admit(ctx, nil, heavyCallBytes+1)
	if err != nil {
		t.Fatalf("outer admit failed: %v", err)
	}
	defer endOuter()

	reCtx, endInner, err := admit(turn, nil, heavyCallBytes+1)
	if err != nil {
		t.Fatalf("re-entrant admit failed: %v", err)
	}
	if reCtx != turn {
		t.Fatalf("re-entrant admit returned different context")
	}
	endInner()
}

func TestStrictParity_EnvRewriteLargeSingleBucket(t *testing.T) {
	was := integrations.ExactViewVerify.Load()
	integrations.ExactViewVerify.Store(true)
	t.Cleanup(func() { integrations.ExactViewVerify.Store(was) })
	envrewrite.Register(stubEnvReqMatcher{}, nil)
	t.Cleanup(func() { envrewrite.Register(nil, nil) })

	pad := strings.Repeat("x", 70<<10)
	recBody := fmt.Sprintf(`{"vpc":"vpc-prod","pad":"%s"}`, pad)
	liveBody := fmt.Sprintf(`{"vpc":"vpc-replay","pad":"%s"}`, pad)

	ctx := models.WithEnvRewrites(context.Background(), []models.EnvRewrite{
		{Key: "CLOUD_VPC", Recorded: "vpc-prod", Replayed: "vpc-replay"},
	})
	m := postItem("env-big", "application/json", recBody, 0)
	db := newViewDb([]*models.Mock{m}, nil)
	h := newHTTP()

	ok, got, _, err := h.matchOf(ctx, postCall("application/json", liveBody), db, db, nil, nil, nil, false, false, false, true, true)
	if err != nil || !ok || got == nil || got.Name != "env-big" {
		t.Fatalf("envrewrite >=64KiB single bucket = (%v, %v, %v), want env-big", ok, got, err)
	}
}

func TestStrictParity_OrderMissReorderedArrayWithDriftedLeaf(t *testing.T) {
	pad := strings.Repeat("q", 70<<10)
	recBody := fmt.Sprintf(`{"ts":"1","pad":"%s","items":["a","b","c"]}`, pad)
	liveBody := fmt.Sprintf(`{"ts":"2","pad":"%s","items":["c","a","b"]}`, pad)

	// 1. Plain mock with drifted scalar + reordered array: streamCanSkipOrderMiss
	// MUST NOT skip (the array's multiset matches with different order).
	mPlain := postItem("arr-drift-plain", "application/json", recBody, 0)
	dbPlain := newViewDb([]*models.Mock{mPlain}, nil)
	hl, ln, _ := learnOn(t)
	liveCall := postCall("application/json", liveBody)
	if skip, err := hl.streamCanSkipOrderMiss(context.Background(), dbPlain, liveParts(context.Background(), liveCall), ln); err != nil || skip {
		t.Fatalf("streamCanSkipOrderMiss falsely skipped >=64KiB reordered array alongside drifted scalar (skip=%v err=%v)", skip, err)
	}

	// 2. When the drifted leaf is excused by ReqBodyNoise, orderMiss MUST
	// report MissUnstableOrder on the reordered array.
	mNoisy := postItem("arr-drift-noisy", "application/json", recBody, 0)
	mNoisy.Spec.ReqBodyNoise = map[string][]string{"body.ts": nil}
	dbNoisy := newViewDb([]*models.Mock{mNoisy}, nil)
	lm := hl.orderMiss(context.Background(), liveCall, dbNoisy, ln)
	if lm == nil || lm.res.Reason != models.MissUnstableOrder {
		t.Fatalf("orderMiss on >=64KiB reordered array + excused drifted leaf = %+v, want MissUnstableOrder", lm)
	}

	// 3. Reordered object array whose elements ALSO carry drifted leaves inside
	// the elements (not a pure multiset permutation): orderMiss MUST still
	// report MissUnstableOrder on >=64KiB bodies.
	recObjArr := fmt.Sprintf(`{"pad":"%s","items":[{"id":1,"name":"a","ts":10},{"id":2,"name":"b","ts":20}]}`, pad)
	liveObjArr := fmt.Sprintf(`{"pad":"%s","items":[{"id":2,"name":"b","ts":21},{"id":1,"name":"a","ts":11}]}`, pad)
	mObjArr := postItem("obj-arr-drift", "application/json", recObjArr, 0)
	dbObjArr := newViewDb([]*models.Mock{mObjArr}, nil)
	lmObjArr := hl.orderMiss(context.Background(), postCall("application/json", liveObjArr), dbObjArr, ln)
	if lmObjArr == nil || lmObjArr.res.Reason != models.MissUnstableOrder {
		t.Fatalf("orderMiss on >=64KiB reordered object array with drifted element leaves = %+v, want MissUnstableOrder", lmObjArr)
	}

	// 4. Swapped >53-bit integer IDs (equal in float64) MUST NOT collide in
	// streamJSONArrays and MUST still report MissUnstableOrder.
	recBigInt := fmt.Sprintf(`{"pad":"%s","ids":[9007199254740992,9007199254740993]}`, pad)
	liveBigInt := fmt.Sprintf(`{"pad":"%s","ids":[9007199254740993,9007199254740992]}`, pad)
	mBigInt := postItem("bigint-arr", "application/json", recBigInt, 0)
	dbBigInt := newViewDb([]*models.Mock{mBigInt}, nil)
	lmBigInt := hl.orderMiss(context.Background(), postCall("application/json", liveBigInt), dbBigInt, ln)
	if lmBigInt == nil || lmBigInt.res.Reason != models.MissUnstableOrder {
		t.Fatalf("orderMiss on >=64KiB swapped >53-bit integers = %+v, want MissUnstableOrder", lmBigInt)
	}

	// 5. Adversarial single-element diff where another element shares all of
	// live[k]'s leaves (with an extra key): MUST NOT skip orderMiss.
	recAdv := fmt.Sprintf(`{"pad":"%s","items":[{"id":"b","v":"1"},{"id":"b","v":"2","extra":true}]}`, pad)
	liveAdv := fmt.Sprintf(`{"pad":"%s","items":[{"id":"b","v":"2"},{"id":"b","v":"2","extra":true}]}`, pad)
	mAdv := postItem("adv-extra-key", "application/json", recAdv, 0)
	dbAdv := newViewDb([]*models.Mock{mAdv}, nil)
	if skip, err := hl.streamCanSkipOrderMiss(context.Background(), dbAdv, liveParts(context.Background(), postCall("application/json", liveAdv)), ln); err != nil || skip {
		t.Fatalf("streamCanSkipOrderMiss falsely skipped single-element diff whose leaves appear in another element (skip=%v err=%v)", skip, err)
	}

	// 6. Dotted key vs nested object and empty object leaves MUST NOT collide
	// in singleElemDiffCannotReorder / collectElemLeaves and MUST still report
	// MissUnstableOrder.
	recDot := fmt.Sprintf(`{"pad":"%s","items":[{"s":"u","a.b":1,"c.d":2},{"s":"o","a":{"b":1},"c":{"d":2}}]}`, pad)
	liveDot := fmt.Sprintf(`{"pad":"%s","items":[{"s":"u","a":{"b":1},"c":{"d":2}},{"s":"o","a":{"b":1},"c":{"d":2}}]}`, pad)
	mDot := postItem("adv-dotted-key", "application/json", recDot, 0)
	dbDot := newViewDb([]*models.Mock{mDot}, nil)
	lmDot := hl.orderMiss(context.Background(), postCall("application/json", liveDot), dbDot, ln)
	if lmDot == nil || lmDot.res.Reason != models.MissUnstableOrder {
		t.Fatalf("orderMiss on >=64KiB dotted-key vs nested-object reorder = %+v, want MissUnstableOrder", lmDot)
	}
	recEmptyObj := fmt.Sprintf(`{"pad":"%s","items":[{"s":"u","e1":{},"e2":{}},{"s":"o","f1":{},"f2":{}}]}`, pad)
	liveEmptyObj := fmt.Sprintf(`{"pad":"%s","items":[{"s":"u","f1":{},"f2":{}},{"s":"o","f1":{},"f2":{}}]}`, pad)
	if singleElemDiffCannotReorder([]byte(recEmptyObj), []byte(liveEmptyObj)) {
		t.Fatalf("singleElemDiffCannotReorder falsely skipped empty-object structural diff")
	}

	// 7. Invalid UTF-8 bytes inside JSON strings MUST fail closed (never match
	// U+FFFD-decoded needles against raw non-UTF-8 bytes) and still report
	// MissUnstableOrder.
	recUTF8 := fmt.Sprintf("{\"pad\":\"%s\",\"items\":[{\"s\":\"\xff\",\"a\":1},{\"s\":\"\xff\",\"a\":2}]}", pad)
	liveUTF8 := fmt.Sprintf("{\"pad\":\"%s\",\"items\":[{\"s\":\"\xff\",\"a\":2},{\"s\":\"\xff\",\"a\":2}]}", pad)
	mUTF8 := postItem("adv-invalid-utf8", "application/json", recUTF8, 0)
	dbUTF8 := newViewDb([]*models.Mock{mUTF8}, nil)
	lmUTF8 := hl.orderMiss(context.Background(), postCall("application/json", liveUTF8), dbUTF8, ln)
	if lmUTF8 == nil || lmUTF8.res.Reason != models.MissUnstableOrder {
		t.Fatalf("orderMiss on >=64KiB invalid-UTF8 array reorder = %+v, want MissUnstableOrder", lmUTF8)
	}

	// 8. Plain >=64KiB object without any JSON array skips cleanly.
	plainRec := postItem("plain-obj", "application/json", fmt.Sprintf(`{"id":"a","pad":"%s"}`, pad), 0)
	plainDb := newViewDb([]*models.Mock{plainRec}, nil)
	lmPlain := hl.orderMiss(context.Background(), postCall("application/json", fmt.Sprintf(`{"id":"b","pad":"%s"}`, pad)), plainDb, ln)
	if lmPlain != nil {
		t.Fatalf("orderMiss on >=64KiB plain object without array = %+v, want nil", lmPlain)
	}
}

func TestStrictParity_StrictClosestMidSizedBodyFieldDiff(t *testing.T) {
	pad := strings.Repeat("p", 128<<10)
	liveBody := fmt.Sprintf(`{"a":"live-a","b":"same-b","pad":"%s"}`, pad)
	mOneDiff := postItem("one-diff", "application/json", fmt.Sprintf(`{"a":"rec-a","b":"same-b","pad":"%s"}`, pad), 0)
	mTwoDiff := postItem("two-diff", "application/json", fmt.Sprintf(`{"a":"rec-a","b":"rec-b","pad":"%s"}`, pad), time.Millisecond)

	in := postCall("application/json", liveBody)
	live := liveDestination(context.Background(), in)
	near, err := strictClosest(context.Background(), in, live, []*models.Mock{mTwoDiff, mOneDiff}, strictNoise{}, false)
	if err != nil {
		t.Fatalf("strictClosest(128 KiB) err = %v", err)
	}
	if near.mock == nil || near.mock.Name != "one-diff" {
		t.Fatalf("strictClosest(128 KiB) = %v, want one-diff", near.mock)
	}
	if len(near.diffs) != 1 || near.diffs[0].diff.Path != "body.a" {
		t.Fatalf("strictClosest(128 KiB) diffs = %+v, want single diff at body.a", near.diffs)
	}
}

func TestStrictParity_LargeBodyRedactionFormAndHugeString(t *testing.T) {
	secret := "MyPlainPassword123"
	bigForm := "password=" + secret + "&pad=" + strings.Repeat("z", 300<<10)
	outForm := redactBody(bigForm, "application/x-www-form-urlencoded", redactedPlaces{})
	if strings.Contains(outForm, secret) {
		t.Fatalf("redactBody(>256KiB form) leaked password: %q", outForm[:min(len(outForm), 120)])
	}
	if !strings.Contains(outForm, valueRedacted) && !strings.Contains(outForm, url.QueryEscape(valueRedacted)) {
		t.Fatalf("redactBody(>256KiB form) did not emit redaction marker: %q", outForm[:min(len(outForm), 120)])
	}

	bigJSON := `{"blob":"` + strings.Repeat("A", 1<<20) + `"}`
	outJSON := redactBody(bigJSON, "application/json", redactedPlaces{})
	if len(outJSON) > maxRenderBodyLen*4 {
		t.Fatalf("redactBody(1 MiB single JSON string) output len = %d, want bounded <= %d", len(outJSON), maxRenderBodyLen*4)
	}
}

// TestStreamPlainJSONDiffs_ExactParityWithDOM proves streamPlainJSONDiffs emits
// the exact same field paths, kinds, order, and Expected/Actual values as
// decodeJSONDoc + jsonDiffsTracked across edge shapes, and fails closed on
// invalid UTF-8 or malformed JSON (including under stopAt early-exit).
func TestStreamPlainJSONDiffs_ExactParityWithDOM(t *testing.T) {
	pad := strings.Repeat("p", 64<<10)
	cases := []struct {
		name string
		rec  string
		live string
	}{
		{
			name: "reordered_keys_and_numeric_equivalence",
			rec:  `{"b":1.0,"a":"x","c":1e2,"d":{"k2":2,"k1":1}}`,
			live: `{"a":"x","b":1,"c":100,"d":{"k1":1,"k2":3}}`,
		},
		{
			name: "duplicate_keys_last_wins",
			rec:  `{"a":1,"a":2,"b":"same"}`,
			live: `{"a":2,"b":"diff"}`,
		},
		{
			name: "missing_extra_and_type_change",
			rec:  `{"onlyRec":1,"kind":"str","arr":[1,2]}`,
			live: `{"onlyLive":2,"kind":42,"arr":[1,2,3]}`,
		},
		{
			name: "array_element_diff_clears_expected_actual",
			rec:  `{"items":[{"id":1,"v":"a"},{"id":2,"v":"b"}]}`,
			live: `{"items":[{"id":1,"v":"a"},{"id":2,"v":"c"}]}`,
		},
		{
			name: "escaped_strings_and_null_bool",
			rec:  `{"s":"line1\nline2","n":null,"f":true}`,
			live: `{"s":"line1\nline3","n":null,"f":false}`,
		},
		{
			name: "large_body_over_1mib_single_leaf_diff",
			rec:  fmt.Sprintf(`{"amount":100,"pad":"%s"}`, pad+strings.Repeat("q", 1<<20)),
			live: fmt.Sprintf(`{"amount":200,"pad":"%s"}`, pad+strings.Repeat("q", 1<<20)),
		},
	}

	var k strictKnown
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rv, rok := decodeJSONDoc([]byte(tc.rec))
			lv, lok := decodeJSONDoc([]byte(tc.live))
			if !rok || !lok {
				t.Fatalf("fixture JSON invalid")
			}
			var want []strictField
			k.jsonDiffsTracked(rv, lv, "body", "", "body", false, &want, nil)
			got, ok := streamPlainJSONDiffs([]byte(tc.rec), []byte(tc.live), 0)
			if !ok {
				t.Fatalf("streamPlainJSONDiffs returned ok=false on valid JSON")
			}
			if !sameStrictFields(got, want) {
				t.Fatalf("fields mismatch:\ngot  = %+v\nwant = %+v", got, want)
			}
			for i := range want {
				if got[i].diff != want[i].diff || got[i].shape != want[i].shape {
					t.Fatalf("diff[%d] mismatch:\ngot  = %+v\nwant = %+v", i, got[i], want[i])
				}
			}
		})
	}

	// Corrupt tail with stopAt > 0 must fall back (ok=false) so bodyChanged()
	// (1 diff) is never hidden behind an early stop at 2 diffs.
	if _, ok := streamPlainJSONDiffs([]byte(`{"a":1,"b":2,"c":3}`), []byte(`{"a":9,"b":8,"c":`), 2); ok {
		t.Fatal("streamPlainJSONDiffs accepted truncated JSON under stopAt=2, want ok=false")
	}
	// Invalid UTF-8 falls back (ok=false).
	if _, ok := streamPlainJSONDiffs([]byte("{\"s\":\"\xff\"}"), []byte(`{"s":"a"}`), 0); ok {
		t.Fatal("streamPlainJSONDiffs accepted invalid UTF-8, want ok=false")
	}
	// Leading ':' or ',' is invalid JSON and must fail closed (never stripped
	// like post-token object/array delimiters).
	bigValid := fmt.Sprintf(`{"a":1,"b":2,"pad":"%s"}`, pad)
	for _, prefix := range []string{":", ",", " : ", "\t,"} {
		if _, ok := streamPlainJSONDiffs([]byte(bigValid), []byte(prefix+bigValid), 0); ok {
			t.Fatalf("streamPlainJSONDiffs accepted leading %q on identical-after-prefix body", prefix)
		}
		bigDiff := fmt.Sprintf(`{"a":9,"b":8,"pad":"%s"}`, pad)
		if _, ok := streamPlainJSONDiffs([]byte(bigValid), []byte(prefix+bigDiff), 0); ok {
			t.Fatalf("streamPlainJSONDiffs accepted leading %q on differing-after-prefix body", prefix)
		}
		m := postItem("lead-delim", "application/json", bigValid, 0)
		in := postCall("application/json", prefix+bigValid)
		if strictFitsMock(context.Background(), in, liveDestination(context.Background(), in), m, strictNoise{}) {
			t.Fatalf("strictFitsMock served corrupt body with leading %q", prefix)
		}
	}
}

// TestStrictClosest_LargeBodyOWPoolOwnWinsOverBackground verifies that bodies
// over 1 MiB still rank by exact differing field count (not whole-'body' = 1),
// so the test's own recording O (2 diffs: query.seq + body.f0) beats a worker
// recording W (10 body diffs) as ClosestMock.
func TestStrictClosest_LargeBodyOWPoolOwnWinsOverBackground(t *testing.T) {
	pad := strings.Repeat("z", (1<<20)+1024)
	bodyO := fmt.Sprintf(`{"f0":"v0","f1":"v1","f2":"v2","f3":"v3","f4":"v4","f5":"v5","f6":"v6","f7":"v7","f8":"v8","f9":"v9","pad":"%s"}`, pad)
	bodyW := fmt.Sprintf(`{"f0":"w0","f1":"w1","f2":"w2","f3":"w3","f4":"w4","f5":"w5","f6":"w6","f7":"w7","f8":"w8","f9":"w9","pad":"%s"}`, pad)
	bodyLive := fmt.Sprintf(`{"f0":"LIVE","f1":"v1","f2":"v2","f3":"v3","f4":"v4","f5":"v5","f6":"v6","f7":"v7","f8":"v8","f9":"v9","pad":"%s"}`, pad)

	makeFlushMock := func(name, seq, body string, offset time.Duration) *models.Mock {
		m := postItem(name, "application/json", body, offset)
		m.Spec.HTTPReq.URL = "http://api.local/v1/flush?seq=" + seq
		return m
	}
	mockO := makeFlushMock("own-flush", "1", bodyO, 0)
	mockW := makeFlushMock("worker:flush", "2", bodyW, time.Millisecond)

	in := postCall("application/json", bodyLive)
	in.url, _ = url.Parse("http://api.local/v1/flush?seq=2")
	live := liveDestination(context.Background(), in)

	near, err := strictClosest(context.Background(), in, live, []*models.Mock{mockO, mockW}, strictNoise{}, true)
	if err != nil {
		t.Fatalf("strictClosest(>1 MiB O/W) err = %v", err)
	}
	if near.mock == nil || near.mock.Name != "own-flush" {
		gotName := "<nil>"
		if near.mock != nil {
			gotName = near.mock.Name
		}
		t.Fatalf("strictClosest(>1 MiB O/W) picked %s (%d diffs), want own-flush (2 diffs)", gotName, len(near.diffs))
	}
	if len(near.diffs) != 2 {
		t.Fatalf("strictClosest(>1 MiB O/W) diffs = %+v, want 2 (query.seq + body.f0)", near.diffs)
	}
}

// TestStrictClosest_LargePoolNoTwoRecordingCap verifies strictClosest compares
// every route candidate (own and background alike) on large pools (>32 mocks)
// with >= 64 KiB bodies, matching strictCompare in verify mode instead of
// stopping after two recordings.
func TestStrictClosest_LargePoolNoTwoRecordingCap(t *testing.T) {
	pad := strings.Repeat("p", 70<<10)
	makeBody := func(diffCount int) string {
		var b strings.Builder
		b.WriteString(`{"pad":"`)
		b.WriteString(pad)
		b.WriteString(`"`)
		for i := 0; i < 10; i++ {
			v := "same"
			if i < diffCount {
				v = fmt.Sprintf("diff-%d", i)
			}
			fmt.Fprintf(&b, `,"f%d":"%s"`, i, v)
		}
		b.WriteByte('}')
		return b.String()
	}
	liveBody := makeBody(0)
	pool := make([]*models.Mock, 0, 41)
	// Own mock has 6 diffs; W1..W4 have 8 diffs; W5 has 2 diffs; W6..W40 have 8 diffs.
	pool = append(pool, postItem("own-flush", "application/json", makeBody(6), 0))
	for i := 1; i <= 40; i++ {
		dc := 8
		if i == 5 {
			dc = 2
		}
		pool = append(pool, postItem(fmt.Sprintf("worker:flush-%d", i), "application/json", makeBody(dc), time.Duration(i)*time.Millisecond))
	}

	in := postCall("application/json", liveBody)
	live := liveDestination(context.Background(), in)
	near, err := strictClosest(context.Background(), in, live, pool, strictNoise{}, true)
	if err != nil {
		t.Fatalf("strictClosest(41 x 70 KiB) err = %v", err)
	}
	if near.mock == nil || near.mock.Name != "worker:flush-5" {
		gotName := "<nil>"
		if near.mock != nil {
			gotName = near.mock.Name
		}
		t.Fatalf("strictClosest(41 x 70 KiB) = %s (%d diffs), want worker:flush-5 (2 diffs)", gotName, len(near.diffs))
	}
}

// TestRedactBody_LargeBodyJWTCrossing4096AndMultipartOver256KiB verifies that:
//  1. A bare JWT crossing character 4096 inside a > 8 KiB string in a > 256 KiB
//     JSON body under a non-sensitive key is fully redacted (never partially
//     printed), and the preview is 2-space indented.
//  2. An unanchored noise pattern matching one field in a > 256 KiB JSON body
//     redacts only that field, not the entire body.
//  3. A > 256 KiB multipart/form-data body renders its non-sensitive form
//     fields with sensitive fields redacted instead of collapsing to "(redacted)".
func TestRedactBody_LargeBodyJWTCrossing4096AndMultipartOver256KiB(t *testing.T) {
	// 1. Bare JWT crossing char 4096 inside a > 8 KiB string under "log".
	jwtHeader := "eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9"
	jwtClaims := strings.Repeat("a", 1500)
	jwtSig := "SflKxwRJSMeKKF2QT4fwpMeJf36POk6yJV_adQssw5c"
	jwtToken := jwtHeader + "." + jwtClaims + "." + jwtSig
	logVal := strings.Repeat("x", 3000) + " " + jwtToken + " " + strings.Repeat("y", 4000)
	bigJSON := fmt.Sprintf(`{"log":%q,"pad":"%s"}`, logVal, strings.Repeat("z", 300<<10))
	out := redactBody(bigJSON, "application/json", redactedPlaces{})
	if strings.Contains(out, jwtHeader) || strings.Contains(out, jwtSig) {
		t.Fatalf("redactBody leaked JWT crossing char 4096: %q", out[:min(len(out), 200)])
	}
	if !strings.Contains(out, `"log": "(redacted)"`) {
		t.Fatalf("redactBody did not redact 'log' field with indented preview: %q", out[:min(len(out), 200)])
	}

	// 2. Unanchored noise regex on one field keeps sibling fields visible.
	places := redactedPlaces{values: util.NewNoiseChecker([]string{`secret-token-xyz`})}
	bigNoisyJSON := fmt.Sprintf(`{"visible":"keep-me","tokenField":"prefix-secret-token-xyz-suffix","pad":"%s"}`, strings.Repeat("z", 300<<10))
	outNoisy := redactBody(bigNoisyJSON, "application/json", places)
	if !strings.Contains(outNoisy, `"visible": "keep-me"`) {
		t.Fatalf("unanchored noise pattern redacted whole large JSON body: %q", outNoisy[:min(len(outNoisy), 200)])
	}
	if strings.Contains(outNoisy, "secret-token-xyz") {
		t.Fatalf("unanchored noise pattern leaked secret field: %q", outNoisy[:min(len(outNoisy), 200)])
	}

	// 3. Multipart > 256 KiB renders fields with sensitive parts redacted.
	var mpBuf bytes.Buffer
	mw := multipart.NewWriter(&mpBuf)
	_ = mw.WriteField("username", "alice")
	_ = mw.WriteField("password", "SuperSecretPass99")
	_ = mw.WriteField("upload", strings.Repeat("B", 300<<10))
	if err := mw.Close(); err != nil {
		t.Fatalf("close multipart writer: %v", err)
	}
	outMP := redactBody(mpBuf.String(), mw.FormDataContentType(), redactedPlaces{})
	if outMP == valueRedacted {
		t.Fatalf("redactBody(>256KiB multipart) collapsed entire body to %q", valueRedacted)
	}
	if !strings.Contains(outMP, "alice") {
		t.Fatalf("redactBody(>256KiB multipart) lost non-sensitive form field 'alice': %q", outMP[:min(len(outMP), 300)])
	}
	if strings.Contains(outMP, "SuperSecretPass99") {
		t.Fatalf("redactBody(>256KiB multipart) leaked sensitive field 'password'")
	}
	if !strings.Contains(outMP, valueRedacted) {
		t.Fatalf("redactBody(>256KiB multipart) did not redact 'password' field: %q", outMP[:min(len(outMP), 300)])
	}
}

// TestIndexSingleflight_ParallelFirstCallsBuildOnce verifies that 50 concurrent
// first callers hitting genIndexes.sharedOf or ownedIndexes.of coalesce behind
// a single builder (1 build, not 50), and that a canceled builder cleanly hands
// off to a waiting caller.
func TestIndexSingleflight_ParallelFirstCallsBuildOnce(t *testing.T) {
	t.Run("genIndexes_sharedOf_50_parallel_builds_once", func(t *testing.T) {
		db := newViewDb([]*models.Mock{postItem("m-1", "application/json", `{"a":1}`, 0)}, nil)
		var g genIndexes[int]
		var builds atomic.Int64
		gate := make(chan struct{})
		const N = 50
		var wg sync.WaitGroup
		wg.Add(N)
		for i := 0; i < N; i++ {
			go func() {
				defer wg.Done()
				<-gate
				ix, _, ok := g.sharedOf(context.Background(), db, db, "", func() error {
					time.Sleep(15 * time.Millisecond)
					return nil
				}, func(learnIndexKey) int {
					return int(builds.Add(1))
				})
				if !ok || ix != 1 {
					t.Errorf("sharedOf = (%d, %v), want (1, true)", ix, ok)
				}
			}()
		}
		close(gate)
		wg.Wait()
		if got := builds.Load(); got != 1 {
			t.Fatalf("genIndexes.sharedOf built %d times across %d parallel callers, want 1", got, N)
		}
	})

	t.Run("ownedIndexes_of_50_parallel_builds_once", func(t *testing.T) {
		db := newViewDb([]*models.Mock{postItem("m-1", "application/json", `{"a":1}`, 0)}, nil)
		sr, ok := any(db).(integrations.SharedReads)
		if !ok {
			t.Skip("viewDb does not implement SharedReads")
		}
		var o ownedIndexes[int]
		var builds atomic.Int64
		gate := make(chan struct{})
		const N = 50
		var wg sync.WaitGroup
		wg.Add(N)
		for i := 0; i < N; i++ {
			go func() {
				defer wg.Done()
				<-gate
				ix, _, _, ok := o.of(context.Background(), db, sr, "", func([]*models.Mock) int {
					time.Sleep(15 * time.Millisecond)
					return int(builds.Add(1))
				})
				if !ok || ix != 1 {
					t.Errorf("ownedIndexes.of = (%d, %v), want (1, true)", ix, ok)
				}
			}()
		}
		close(gate)
		wg.Wait()
		if got := builds.Load(); got != 1 {
			t.Fatalf("ownedIndexes.of built %d times across %d parallel callers, want 1", got, N)
		}
	})

	t.Run("waiter_respects_own_ctx_cancellation", func(t *testing.T) {
		db := newViewDb([]*models.Mock{postItem("m-1", "application/json", `{"a":1}`, 0)}, nil)
		var g genIndexes[int]
		started := make(chan struct{})
		release := make(chan struct{})
		var builderDone sync.WaitGroup
		builderDone.Add(1)
		go func() {
			defer builderDone.Done()
			_, _, _ = g.sharedOf(context.Background(), db, db, "", func() error {
				close(started)
				<-release
				return nil
			}, func(learnIndexKey) int { return 42 })
		}()
		<-started
		wCtx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		defer cancel()
		if _, _, ok := g.sharedOf(wCtx, db, db, "", func() error { return nil }, func(learnIndexKey) int { return 99 }); ok {
			t.Fatal("canceled waiter unexpectedly succeeded while builder held pending slot")
		}
		close(release)
		builderDone.Wait()
	})

	t.Run("builder_cancel_hands_off_to_waiter", func(t *testing.T) {
		db := newViewDb([]*models.Mock{postItem("m-1", "application/json", `{"a":1}`, 0)}, nil)
		var g genIndexes[int]
		b1Started := make(chan struct{})
		b1Ctx, b1Cancel := context.WithCancel(context.Background())
		var builds atomic.Int64
		var b1Done sync.WaitGroup
		b1Done.Add(1)
		go func() {
			defer b1Done.Done()
			_, _, _ = g.sharedOf(b1Ctx, db, db, "", func() error {
				close(b1Started)
				<-b1Ctx.Done()
				return b1Ctx.Err()
			}, func(learnIndexKey) int {
				return int(builds.Add(1))
			})
		}()
		<-b1Started
		wRes := make(chan int, 1)
		go func() {
			ix, _, ok := g.sharedOf(context.Background(), db, db, "", func() error {
				return nil
			}, func(learnIndexKey) int {
				return int(builds.Add(1))
			})
			if ok {
				wRes <- ix
			} else {
				wRes <- -1
			}
		}()
		// Cancel the builder so the waiting caller takes over and builds once.
		b1Cancel()
		b1Done.Wait()
		select {
		case got := <-wRes:
			if got != 1 {
				t.Fatalf("handoff waiter got ix=%d, want 1", got)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("waiter hung after builder cancellation")
		}
		if got := builds.Load(); got != 1 {
			t.Fatalf("builds=%d after canceled builder handoff, want 1", got)
		}
	})

	t.Run("stale_builder_does_not_clobber_newer_key", func(t *testing.T) {
		type atomicGenViewDb struct {
			*viewDb
			g atomic.Uint64
		}
		db := &atomicGenViewDb{viewDb: newViewDb([]*models.Mock{postItem("m-1", "application/json", `{"a":1}`, 0)}, nil)}
		db.g.Store(1)
		sample := func(integrations.MockMemDb) (learnIndexKey, bool) {
			v := db.g.Load()
			return learnIndexKey{gen: v, shared: integrations.SharedGen{View: v, Store: v}}, true
		}
		var g genIndexes[int]
		k1Started := make(chan struct{})
		k1Release := make(chan struct{})
		var k1Done sync.WaitGroup
		k1Done.Add(1)
		go func() {
			defer k1Done.Done()
			_, _, _ = g.keyed(context.Background(), db, db, "", sample, true, func() error {
				close(k1Started)
				<-k1Release
				return nil
			}, func(learnIndexKey) int { return 111 })
		}()
		<-k1Started
		// Advance generation while k1 is still building, and build k2 fast.
		db.g.Store(2)
		ix2, key2, ok := g.keyed(context.Background(), db, db, "", sample, true, func() error { return nil }, func(learnIndexKey) int { return 222 })
		if !ok || ix2 != 222 {
			t.Fatalf("k2 keyed = (%d, %v), want (222, true)", ix2, ok)
		}
		close(k1Release)
		k1Done.Wait()
		// k2 must still be cached intact (neither overwritten by k1 nor evicted).
		g.mu.Lock()
		cachedHas, cachedKey, cachedVal := g.has, g.key, g.last
		g.mu.Unlock()
		if !cachedHas || cachedKey != key2 || cachedVal != 222 {
			t.Fatalf("stale k1 clobbered cache: has=%v key=%+v val=%d, want key=%+v val=222", cachedHas, cachedKey, cachedVal, key2)
		}
	})
}

func buildLargeJSONWithTS(targetBytes int, ts string, tailVal string) string {
	var b strings.Builder
	b.Grow(targetBytes + 256)
	b.WriteString(`{"ts":"`)
	b.WriteString(ts)
	b.WriteString(`","items":[`)
	row := `{"id":"item-000001","name":"alpha-beta-gamma","count":42,"ok":true}`
	first := true
	for b.Len()+len(row)+128 < targetBytes {
		if !first {
			b.WriteByte(',')
		}
		first = false
		b.WriteString(row)
	}
	b.WriteString(`],"tail":"`)
	b.WriteString(tailVal)
	b.WriteString(`"}`)
	return b.String()
}

func buildLargeJSONNestedArrays(numArrays int, targetBytes int, mutateArrayIdx int, reorderArrayIdx int) string {
	var b strings.Builder
	b.Grow(targetBytes + 256)
	b.WriteByte('{')
	padSize := targetBytes / max(numArrays, 1)
	if padSize < 32 {
		padSize = 32
	}
	pad := strings.Repeat("x", padSize/2)
	for i := 0; i < numArrays; i++ {
		if i > 0 {
			b.WriteByte(',')
		}
		a0 := fmt.Sprintf(`{"id":"arr-%04d-a","pad":"%s"}`, i, pad)
		a1 := fmt.Sprintf(`{"id":"arr-%04d-b","pad":"%s"}`, i, pad)
		if i == mutateArrayIdx {
			a1 = fmt.Sprintf(`{"id":"arr-%04d-c","pad":"%s"}`, i, pad)
		}
		fmt.Fprintf(&b, `"g%04d":[`, i)
		if i == reorderArrayIdx {
			b.WriteString(a1)
			b.WriteByte(',')
			b.WriteString(a0)
		} else {
			b.WriteString(a0)
			b.WriteByte(',')
			b.WriteString(a1)
		}
		b.WriteByte(']')
	}
	b.WriteByte('}')
	return b.String()
}

// TestStreamJSONDiffsMasked_LargeBodyWithLearnedNoise verifies that large JSON
// bodies with learned ReqBodyNoise (e.g. body.ts) whose value changes stream
// cleanly on both strict comparison and exactGroupFromEntriesFast without full
// DOM allocation, while preserving exactness on unmasked fields and type changes.
func TestStreamJSONDiffsMasked_LargeBodyWithLearnedNoise(t *testing.T) {
	const size = 2 << 20
	recBody := buildLargeJSONWithTS(size, "2026-12-24T01:00:00Z", "same")
	liveMatch := buildLargeJSONWithTS(size, "2026-12-24T02:00:00Z", "same")
	liveMut := buildLargeJSONWithTS(size, "2026-12-24T02:00:00Z", "diff")
	liveTypeFlip := strings.Replace(liveMatch, `"ts":"2026-12-24T02:00:00Z"`, `"ts":123456789`, 1)

	m := postItem("learned-ts-1", "application/json", recBody, 0)
	m.Spec.ReqBodyNoise = map[string][]string{"body.ts": {"2026-12-24T01:00:00Z"}}
	n := newHTTP().newStrictNoiseFor(context.Background(), &req{method: "POST"}, nil, nil, nil)

	t.Run("strict_matches_changed_learned_ts_and_refuses_1byte_tail", func(t *testing.T) {
		inMatch := postCall("application/json", liveMatch)
		dest := liveDestination(context.Background(), inMatch)
		if !strictFitsMock(context.Background(), inMatch, dest, m, n) {
			t.Fatal("expected strictFitsMock to match when only learned body.ts changed")
		}
		if diffs := strictDiff(context.Background(), inMatch, dest, m, n); len(diffs) != 0 {
			t.Fatalf("expected 0 strictDiff diffs when only learned body.ts changed, got %d", len(diffs))
		}
		inMut := postCall("application/json", liveMut)
		if strictFitsMock(context.Background(), inMut, dest, m, n) {
			t.Fatal("expected strictFitsMock to refuse 1-byte change in unmasked body.tail")
		}
		diffs := strictDiff(context.Background(), inMut, dest, m, n)
		if len(diffs) != 1 || diffs[0].diff.Path != "body.tail" {
			t.Fatalf("got diffs=%+v, want single diff on body.tail", diffs)
		}
		inType := postCall("application/json", liveTypeFlip)
		if strictFitsMock(context.Background(), inType, dest, m, n) {
			t.Fatal("expected strictFitsMock to refuse type change on learned body.ts")
		}
		tDiffs := strictDiff(context.Background(), inType, dest, m, n)
		if len(tDiffs) != 1 || tDiffs[0].diff.Kind != models.DiffKindTypeChanged || tDiffs[0].diff.Path != "body.ts" {
			t.Fatalf("type change on learned body.ts: got %+v, want DiffKindTypeChanged on body.ts", tDiffs)
		}
	})

	t.Run("learn_exactGroupFromEntriesFast_streams_without_DOM", func(t *testing.T) {
		h := newHTTP()
		ln := h.newLearnNoise(models.OutgoingOptions{}, nil, nil)
		inMatch := postCall("application/json", liveMatch)
		live := liveParts(context.Background(), inMatch)
		shapeCalled := false
		liveShapeFn := func() learn.Shape {
			shapeCalled = true
			return ln.shape(live, sameDest)
		}
		entries := []learnEntry{{m: m, perTest: true, masked: ln.maskedPath(live.path)}}
		reads := scopeReads{
			sieve:    ln.learnSieveOf(live),
			answered: func(string) bool { return false },
			open:     true,
		}
		group, _, err := exactGroupFromEntriesFast(context.Background(), reads, entries, live, liveShapeFn, ln,
			func() (uint64, bool) { return 0, false }, nil, false)
		if err != nil {
			t.Fatalf("exactGroupFromEntriesFast err: %v", err)
		}
		if len(group) != 1 || group[0] != m {
			t.Fatalf("exactGroupFromEntriesFast got %d matches, want 1", len(group))
		}
		if shapeCalled {
			t.Fatal("exactGroupFromEntriesFast materialized full live DOM shape instead of streaming")
		}
	})
}

// TestStrictCompare_BoolOnlyLargeEqualPrintReorderedKeysStreams verifies that
// >= 1 MiB JSON bodies with equal prints and different bytes (reordered keys)
// stream cleanly under boolOnly instead of falling into full DOM decode.
func TestStrictCompare_BoolOnlyLargeEqualPrintReorderedKeysStreams(t *testing.T) {
	pad := strings.Repeat("a", (1<<20)+1024)
	rec := `{"a":"` + pad + `","b":1}`
	liveSame := `{"b":1,"a":"` + pad + `"}`
	liveDiff := `{"b":2,"a":"` + pad + `"}`
	m := postItem("reordered-1m", "application/json", rec, 0)
	n := newHTTP().newStrictNoiseFor(context.Background(), &req{method: "POST"}, nil, nil, nil)

	inSame := postCall("application/json", liveSame)
	dest := liveDestination(context.Background(), inSame)
	if !strictFitsMock(context.Background(), inSame, dest, m, n) {
		t.Fatal("expected >=1MiB reordered-key JSON to match under strictFitsMock")
	}
	inDiff := postCall("application/json", liveDiff)
	if strictFitsMock(context.Background(), inDiff, dest, m, n) {
		t.Fatal("expected >=1MiB reordered-key JSON with changed value to be refused")
	}
}

// TestOrderMiss_ByteBounded65NestedArrays verifies that > 64 nested arrays
// stay on the byte-bounded streaming path for non-reorder 1-byte misses,
// still report MissUnstableOrder when an array is actually reordered, and
// respect context cancellation.
func TestOrderMiss_ByteBounded65NestedArrays(t *testing.T) {
	const numArrs = 80
	const bodySize = 256 << 10
	recBody := buildLargeJSONNestedArrays(numArrs, bodySize, -1, -1)
	liveMut := buildLargeJSONNestedArrays(numArrs, bodySize, 70, -1)
	liveReord := buildLargeJSONNestedArrays(numArrs, bodySize, -1, 70)

	m := postItem("arr80-1", "application/json", recBody, 0)
	h := newHTTP()
	db := newViewDb([]*models.Mock{m}, nil)
	ln := h.newLearnNoise(models.OutgoingOptions{}, nil, nil)

	inMut := postCall("application/json", liveMut)
	skip, err := h.streamCanSkipOrderMiss(context.Background(), db, liveParts(context.Background(), inMut), ln)
	if err != nil || !skip {
		t.Fatalf("80 nested arrays with 1-byte non-reorder diff: streamCanSkipOrderMiss=(%v, %v), want (true, nil)", skip, err)
	}
	if miss := h.orderMiss(context.Background(), inMut, db, ln); miss != nil {
		t.Fatalf("80 nested arrays non-reorder diff wrongly produced orderMiss: %+v", miss.res)
	}

	inReord := postCall("application/json", liveReord)
	skipR, errR := h.streamCanSkipOrderMiss(context.Background(), db, liveParts(context.Background(), inReord), ln)
	if errR != nil || skipR {
		t.Fatalf("80 nested arrays with reordered array #70: streamCanSkipOrderMiss=(%v, %v), want (false, nil)", skipR, errR)
	}
	missR := h.orderMiss(context.Background(), inReord, db, ln)
	if missR == nil || missR.res.Reason != models.MissUnstableOrder {
		t.Fatalf("80 nested arrays reordered array #70: got %+v, want MissUnstableOrder", missR)
	}

	cCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, _, cErr := streamJSONArraysCtx(cCtx, []byte(liveMut)); !errors.Is(cErr, context.Canceled) {
		t.Fatalf("canceled ctx in streamJSONArraysCtx: err=%v, want context.Canceled", cErr)
	}
}

// TestStreamPlainJSONDiffs_DuplicateKeysAndRootScalars verifies duplicate-key
// early-stop validity (isValidJSONAllowDup) and root scalar edge parity.
func TestStreamPlainJSONDiffs_DuplicateKeysAndRootScalars(t *testing.T) {
	rec := []byte(`{"a":1,"a":2,"b":3,"c":4}`)
	live := []byte(`{"a":1,"a":9,"b":8,"c":4}`)
	diffs, ok := streamPlainJSONDiffs(rec, live, 1)
	if !ok || len(diffs) != 1 || diffs[0].diff.Path != "body.a" {
		t.Fatalf("duplicate-key stopAt=1: ok=%v diffs=%+v, want ok=true single diff on body.a", ok, diffs)
	}
	// Root scalars: -0 == 0, >53-bit integers differ, {} vs [] type diff.
	if d, ok := streamPlainJSONDiffs([]byte(`-0`), []byte(`0`), 0); !ok || len(d) != 0 {
		t.Fatalf("-0 vs 0: ok=%v diffs=%+v", ok, d)
	}
	if d, ok := streamPlainJSONDiffs([]byte(`9007199254740993`), []byte(`9007199254740992`), 0); !ok || len(d) != 1 {
		t.Fatalf(">53-bit int diff: ok=%v diffs=%+v", ok, d)
	}
	if d, ok := streamPlainJSONDiffs([]byte(`{}`), []byte(`[]`), 0); !ok || len(d) != 1 || d[0].diff.Kind != models.DiffKindTypeChanged {
		t.Fatalf("{} vs []: ok=%v diffs=%+v", ok, d)
	}
}

// TestRedactLargeBody_OversizedKeyAndFormSecret verifies that oversized JSON
// keys are truncated and large form-urlencoded values past 8 KiB are tested
// whole for secrets before truncation.
func TestRedactLargeBody_OversizedKeyAndFormSecret(t *testing.T) {
	bigKey := strings.Repeat("k", 300<<10)
	jsonBody := `{"` + bigKey + `":"ok"}`
	outJSON := redactBody(jsonBody, "application/json", redactedPlaces{})
	if len(outJSON) > maxRenderBodyLen*2 {
		t.Fatalf("redactBody oversized JSON key bloated output to %d bytes", len(outJSON))
	}

	jwt := "eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9." + strings.Repeat("a", 120) + "." + strings.Repeat("b", 43)
	formBody := "first=" + strings.Repeat("z", 300<<10) + "&tok=" + jwt
	outForm := redactBody(formBody, "application/x-www-form-urlencoded", redactedPlaces{})
	if strings.Contains(outForm, "eyJhbGciOi") {
		t.Fatalf("redactBody(>256KiB form) leaked JWT: %q", outForm[:min(len(outForm), 200)])
	}
	formSingleSecret := "blob=" + strings.Repeat("z", 300<<10) + "+" + jwt
	outSingle := redactBody(formSingleSecret, "application/x-www-form-urlencoded", redactedPlaces{})
	if strings.Contains(outSingle, "eyJhbGciOi") || !strings.Contains(outSingle, valueRedacted) {
		t.Fatalf("redactBody(>256KiB single form field with late JWT) failed to redact: %q", outSingle[:min(len(outSingle), 200)])
	}

	// JSON body sent with x-www-form-urlencoded Content-Type (> 256 KiB): must
	// still run JSON redaction first and redact "password".
	jsonWithFormCT := `{"password":"SuperSecretValue123","pad":"` + strings.Repeat("a", 300<<10) + `"}`
	outJSONForm := redactBody(jsonWithFormCT, "application/x-www-form-urlencoded", redactedPlaces{})
	if strings.Contains(outJSONForm, "SuperSecretValue123") || !strings.Contains(outJSONForm, valueRedacted) {
		t.Fatalf("redactBody(>256KiB JSON with form CT) leaked password: %q", outJSONForm[:min(len(outJSONForm), 200)])
	}

	// Keyless JWT in > 256 KiB form body must be redacted.
	keylessJWT := jwt + "&pad=" + strings.Repeat("a", 300<<10)
	outKeyless := redactBody(keylessJWT, "application/x-www-form-urlencoded", redactedPlaces{})
	if strings.Contains(outKeyless, "eyJhbGciOi") || !strings.Contains(outKeyless, valueRedacted) {
		t.Fatalf("redactBody(>256KiB keyless form JWT) leaked token: %q", outKeyless[:min(len(outKeyless), 200)])
	}

	// Invalid percent-escape in > 256 KiB form body fails closed to valueRedacted.
	badEscape := "secret%ZZ=" + jwt + "&pad=" + strings.Repeat("a", 300<<10)
	if outBad := redactBody(badEscape, "application/x-www-form-urlencoded", redactedPlaces{}); outBad != valueRedacted {
		t.Fatalf("redactBody(>256KiB invalid form escape) = %q, want %q", outBad[:min(len(outBad), 100)], valueRedacted)
	}

	// Opaque > 256 KiB plain-text body with JWT straddling maxRenderBodyLen*2 (8192).
	cutPos := maxRenderBodyLen*2 - 20
	opaqueCut := strings.Repeat("x", cutPos) + " " + jwt + " " + strings.Repeat("y", 300<<10)
	outOpaque := redactBody(opaqueCut, "text/plain", redactedPlaces{})
	if strings.Contains(outOpaque, "eyJhbGciOi") {
		t.Fatalf("redactBody(>256KiB opaque body with cut-straddling JWT) leaked token")
	}

	// multipart/related bodies must never be raw-printed by plainPrint/strictMaskedPrint.
	mpRel := postItem("mp-rel", "multipart/related; boundary=rel-bound-1", "--rel-bound-1\r\nContent-Type: application/json\r\n\r\n{}\r\n--rel-bound-1--\r\n", 0)
	if _, ok := plainPrint(mpRel); ok {
		t.Fatal("plainPrint accepted multipart/related body; want fail-closed")
	}
	mpRel.Spec.ReqBodyNoise = map[string][]string{"body.ts": {"1"}}
	if _, _, ok := strictMaskedPrint(mpRel, nil); ok {
		t.Fatal("strictMaskedPrint accepted multipart/related body; want fail-closed")
	}
}

func TestExactGroupFromEntriesFast_LearnParityNumbersAndDottedKeys(t *testing.T) {
	pad := strings.Repeat("p", 40<<10)
	h := newHTTP()
	ln := h.newLearnNoise(models.OutgoingOptions{}, nil, nil)

	// 1. Numeric formatting 1 vs 1.0 on >= 32 KiB body: learn.Compare treats
	// "1" != "1.0" as drift, so exactGroupFromEntriesFast must NOT match.
	rec1 := fmt.Sprintf(`{"ts":"2026-12-24T01:00:00Z","count":1,"pad":"%s"}`, pad)
	live1 := fmt.Sprintf(`{"ts":"2026-12-24T02:00:00Z","count":1.0,"pad":"%s"}`, pad)
	m1 := postItem("m-num", "application/json", rec1, 0)
	m1.Spec.ReqBodyNoise = map[string][]string{"body.ts": {"2026-12-24T01:00:00Z"}}
	in1 := postCall("application/json", live1)
	lp1 := liveParts(context.Background(), in1)
	ls1 := ln.shape(lp1, sameDest)
	entries1 := []learnEntry{{m: m1, perTest: true, masked: ln.maskedPath(lp1.path)}}
	reads1 := scopeReads{sieve: ln.learnSieveOf(lp1), answered: func(string) bool { return false }, open: true}
	sc1 := scopeOfEntries(reads1, entries1, lp1, ls1, ln)
	ref1 := exactGroup(ls1, sc1, false)
	fast1, _, err := exactGroupFromEntriesFast(context.Background(), reads1, entries1, lp1, func() learn.Shape { return ls1 }, ln, func() (uint64, bool) { return 0, false }, nil, false)
	if err != nil {
		t.Fatalf("1 vs 1.0 err: %v", err)
	}
	if len(ref1) != len(fast1) || len(fast1) != 0 {
		t.Fatalf("1 vs 1.0 parity mismatch: ref=%d fast=%d, want 0", len(ref1), len(fast1))
	}

	// 2. Dotted key {"a.b":1} vs {"a":{"b":1}} with non-body ReqBodyNoise
	// (mask == nil): learn.Compare flattens both to body.a.b, so
	// exactGroupFromEntriesFast must fall back and match like learn.Compare.
	rec2 := fmt.Sprintf(`{"a.b":1,"pad":"%s"}`, pad)
	live2 := fmt.Sprintf(`{"a":{"b":1},"pad":"%s"}`, pad)
	m2 := postItem("m-dot", "application/json", rec2, 0)
	m2.Spec.ReqBodyNoise = map[string][]string{"header.x-req-id": {"1"}}
	in2 := postCall("application/json", live2)
	lp2 := liveParts(context.Background(), in2)
	ls2 := ln.shape(lp2, sameDest)
	entries2 := []learnEntry{{m: m2, perTest: true, masked: ln.maskedPath(lp2.path)}}
	reads2 := scopeReads{sieve: ln.learnSieveOf(lp2), answered: func(string) bool { return false }, open: true}
	sc2 := scopeOfEntries(reads2, entries2, lp2, ls2, ln)
	ref2 := exactGroup(ls2, sc2, false)
	fast2, _, err := exactGroupFromEntriesFast(context.Background(), reads2, entries2, lp2, func() learn.Shape { return ls2 }, ln, func() (uint64, bool) { return 0, false }, nil, false)
	if err != nil {
		t.Fatalf("dotted key err: %v", err)
	}
	if len(ref2) != len(fast2) || len(fast2) != 1 {
		t.Fatalf("dotted key parity mismatch: ref=%d fast=%d, want 1", len(ref2), len(fast2))
	}
}

func TestStreamCanSkipOrderMiss_DeclaredSourcesBailOut(t *testing.T) {
	pad := strings.Repeat("x", 70<<10)
	rec := fmt.Sprintf(`{"items":[{"ts":"2026-01-01T00:00:01Z","tag":"A"},{"ts":"2026-01-01T00:00:02Z","tag":"B"}],"pad":"%s"}`, pad)
	live := fmt.Sprintf(`{"items":[{"ts":"2026-01-01T00:00:01Z","tag":"A"},{"ts":"2026-01-01T00:00:02Z","tag":"A"}],"pad":"%s"}`, pad)
	m := postItem("m-decl", "application/json", rec, 0)
	db := newViewDb([]*models.Mock{m}, nil)
	h := newHTTP()
	ln := h.newLearnNoise(models.OutgoingOptions{}, nil, nil)
	ln.sources = func(string) []models.DeclaredSource {
		return []models.DeclaredSource{{Field: "body.items[].ts", Kind: models.DeclaredSourceClock}}
	}
	in := postCall("application/json", live)
	lp := liveParts(context.Background(), in)
	skip, err := h.streamCanSkipOrderMiss(context.Background(), db, lp, ln)
	if err != nil || skip {
		t.Fatalf("streamCanSkipOrderMiss with declaredRules.sources = (%v, %v), want (false, nil)", skip, err)
	}
}

func TestHTTPDiff1000_StreamJSONDiffsMaskedVsDOM(t *testing.T) {
	rng := mrand.New(mrand.NewSource(1001))
	nums := []string{"0", "-0", "1", "1.0", "1e0", "100", "1e2", "42", "3.14", "3.140"}
	strs := []string{`"a"`, `"b"`, `"hello\nworld"`, `"\u0061"`, `""`, `"x"`}
	keys := []string{"ts", "id", "val", "nested", "arr", "a.b", "k[0]"}

	buildObj := func(includeDup, useDotted bool) string {
		var b strings.Builder
		b.WriteByte('{')
		n := 2 + rng.Intn(4)
		for i := 0; i < n; i++ {
			if i > 0 {
				b.WriteByte(',')
			}
			k := keys[rng.Intn(5)]
			if useDotted && i == 0 {
				k = keys[5+rng.Intn(2)]
			}
			fmt.Fprintf(&b, "%q:", k)
			switch rng.Intn(6) {
			case 0:
				b.WriteString(nums[rng.Intn(len(nums))])
			case 1:
				b.WriteString(strs[rng.Intn(len(strs))])
			case 2:
				if rng.Intn(2) == 0 {
					b.WriteString("true")
				} else {
					b.WriteString("false")
				}
			case 3:
				b.WriteString("null")
			case 4:
				fmt.Fprintf(&b, `{"x":%s,"y":%s}`, nums[rng.Intn(len(nums))], strs[rng.Intn(len(strs))])
			default:
				fmt.Fprintf(&b, `[%s,%s]`, nums[rng.Intn(len(nums))], strs[rng.Intn(len(strs))])
			}
		}
		if includeDup {
			fmt.Fprintf(&b, `,"id":%s`, nums[rng.Intn(len(nums))])
		}
		b.WriteByte('}')
		return b.String()
	}

	streamedCount := 0
	for iter := 0; iter < 1000; iter++ {
		rec := buildObj(rng.Intn(4) == 0, rng.Intn(6) == 0)
		live := rec
		if rng.Intn(3) != 0 {
			live = buildObj(rng.Intn(4) == 0, rng.Intn(6) == 0)
		}
		var reqNoise map[string][]string
		switch rng.Intn(4) {
		case 1:
			reqNoise = map[string][]string{"body.ts": {"x"}}
		case 2:
			reqNoise = map[string][]string{"body.ts": {"x"}, "body.nested.x": {"1"}}
		case 3:
			reqNoise = map[string][]string{"header.x-id": {"1"}}
		}
		mask, okMask := parseBodyNoiseMask(reqNoise, false, nil)
		if !okMask {
			continue
		}
		stopAt := rng.Intn(3) // 0, 1, 2
		sDiffs, streamed := streamJSONDiffsMasked([]byte(rec), []byte(live), mask, stopAt)
		if !streamed {
			continue
		}
		streamedCount++
		// Reference DOM jsonDiffsTracked
		rv, rOK := decodeJSONDoc([]byte(rec))
		lv, lOK := decodeJSONDoc([]byte(live))
		if !rOK || !lOK {
			t.Fatalf("iter %d: streamed=true on invalid JSON rOK=%v lOK=%v rec=%s live=%s", iter, rOK, lOK, rec, live)
		}
		k := strictKnown{learned: reqNoise, bodyDiffLimit: stopAt}
		var refDiffs []strictField
		k.jsonDiffsTracked(rv, lv, "body", "", "body", false, &refDiffs, nil)
		if stopAt > 0 {
			if (len(sDiffs) >= stopAt) != (len(refDiffs) >= stopAt) {
				t.Fatalf("iter %d (stopAt=%d): stream=%d ref=%d rec=%s live=%s noise=%v", iter, stopAt, len(sDiffs), len(refDiffs), rec, live, reqNoise)
			}
			if len(sDiffs) < stopAt {
				if len(sDiffs) != len(refDiffs) {
					t.Fatalf("iter %d (stopAt=%d): len(stream)=%d != len(ref)=%d rec=%s live=%s noise=%v", iter, stopAt, len(sDiffs), len(refDiffs), rec, live, reqNoise)
				}
				for i := range sDiffs {
					if sDiffs[i].diff.Path != refDiffs[i].diff.Path || sDiffs[i].diff.Kind != refDiffs[i].diff.Kind {
						t.Fatalf("iter %d: diff[%d] stream=%+v != ref=%+v", iter, i, sDiffs[i].diff, refDiffs[i].diff)
					}
				}
			}
		} else {
			if len(sDiffs) != len(refDiffs) {
				t.Fatalf("iter %d (stopAt=%d): len(stream)=%d != len(ref)=%d rec=%s live=%s noise=%v", iter, stopAt, len(sDiffs), len(refDiffs), rec, live, reqNoise)
			}
			for i := range sDiffs {
				if sDiffs[i].diff.Path != refDiffs[i].diff.Path || sDiffs[i].diff.Kind != refDiffs[i].diff.Kind {
					t.Fatalf("iter %d: diff[%d] stream=%+v != ref=%+v", iter, i, sDiffs[i].diff, refDiffs[i].diff)
				}
			}
		}
	}
	if streamedCount < 500 {
		t.Fatalf("streamJSONDiffsMasked streamed only %d/1000 iterations, want >= 500", streamedCount)
	}
}

func TestHTTPDiff1000_ExactGroupFromEntriesFastVsLearnCompare(t *testing.T) {
	rng := mrand.New(mrand.NewSource(1002))
	h := newHTTP()
	ln := h.newLearnNoise(models.OutgoingOptions{}, nil, nil)
	bigPad := strings.Repeat("p", 33<<10)
	nums := []string{"1", "1.0", "1e0", "0", "-0", "2"}

	for iter := 0; iter < 1000; iter++ {
		pad := "small"
		if iter%10 == 0 {
			pad = bigPad // exercise Fast Path 3 (>= 32 KiB) on 100 cases
		}
		tsR := fmt.Sprintf("t-%d", rng.Intn(3))
		tsL := fmt.Sprintf("t-%d", rng.Intn(3))
		numR := nums[rng.Intn(len(nums))]
		numL := nums[rng.Intn(len(nums))]
		recBody := fmt.Sprintf(`{"ts":%q,"n":%s,"pad":%q}`, tsR, numR, pad)
		liveBody := fmt.Sprintf(`{"ts":%q,"n":%s,"pad":%q}`, tsL, numL, pad)
		if rng.Intn(10) == 0 {
			recBody = fmt.Sprintf(`{"a.b":%s,"pad":%q}`, numR, pad)
			liveBody = fmt.Sprintf(`{"a":{"b":%s},"pad":%q}`, numL, pad)
		}
		m := postItem(fmt.Sprintf("e-%d", iter), "application/json", recBody, 0)
		switch rng.Intn(3) {
		case 1:
			m.Spec.ReqBodyNoise = map[string][]string{"body.ts": {tsR}}
		case 2:
			m.Spec.ReqBodyNoise = map[string][]string{"header.x-trace": {"1"}}
		}
		in := postCall("application/json", liveBody)
		lp := liveParts(context.Background(), in)
		ls := ln.shape(lp, sameDest)
		entries := []learnEntry{{m: m, perTest: true, masked: ln.maskedPath(lp.path)}}
		reads := scopeReads{sieve: ln.learnSieveOf(lp), answered: func(string) bool { return false }, open: true}
		sc := scopeOfEntries(reads, entries, lp, ls, ln)
		refGroup := exactGroup(ls, sc, false)
		fastGroup, _, err := exactGroupFromEntriesFast(context.Background(), reads, entries, lp, func() learn.Shape { return ls }, ln, func() (uint64, bool) { return 0, false }, nil, false)
		if err != nil {
			t.Fatalf("iter %d: exactGroupFromEntriesFast err: %v", iter, err)
		}
		if len(refGroup) != len(fastGroup) {
			t.Fatalf("iter %d: ref=%d != fast=%d recLen=%d noise=%v", iter, len(refGroup), len(fastGroup), len(recBody), m.Spec.ReqBodyNoise)
		}
	}
}

func TestHTTPDiff1000_StreamCanSkipOrderMissVsDOM(t *testing.T) {
	rng := mrand.New(mrand.NewSource(1003))
	h := newHTTP()
	ln := h.newLearnNoise(models.OutgoingOptions{}, nil, nil)

	for iter := 0; iter < 1000; iter++ {
		nElem := 2 + rng.Intn(4)
		recElems := make([]string, nElem)
		for i := range recElems {
			recElems[i] = fmt.Sprintf(`{"id":"k%d","tag":"t%d"}`, i, i)
		}
		liveElems := append([]string(nil), recElems...)
		switch rng.Intn(4) {
		case 0: // shuffle / swap
			i, j := rng.Intn(nElem), rng.Intn(nElem)
			liveElems[i], liveElems[j] = liveElems[j], liveElems[i]
		case 1: // single element value flip
			idx := rng.Intn(nElem)
			liveElems[idx] = fmt.Sprintf(`{"id":"k%d","tag":"mut-%d"}`, idx, rng.Intn(5))
		case 2: // swap + value flip
			liveElems[0], liveElems[1] = liveElems[1], liveElems[0]
			liveElems[0] = fmt.Sprintf(`{"id":"k1","tag":"mut-%d"}`, rng.Intn(5))
		}
		recBody := fmt.Sprintf(`{"items":[%s]}`, strings.Join(recElems, ","))
		liveBody := fmt.Sprintf(`{"items":[%s]}`, strings.Join(liveElems, ","))
		m := postItem(fmt.Sprintf("om-%d", iter), "application/json", recBody, 0)
		db := newViewDb([]*models.Mock{m}, nil)
		in := postCall("application/json", liveBody)
		lp := liveParts(context.Background(), in)
		skip, err := h.streamCanSkipOrderMiss(context.Background(), db, lp, ln)
		if err != nil {
			t.Fatalf("iter %d: streamCanSkipOrderMiss err: %v", iter, err)
		}
		if skip {
			// Whenever fast skip says true, reference DOM orderMiss MUST NOT find MissUnstableOrder.
			ls := ln.shape(lp, sameDest)
			sc, sErr := h.learnScope(db, nil, lp, ls, ln, true)
			if sErr != nil {
				t.Fatalf("iter %d: learnScope err: %v", iter, sErr)
			}
			res := learn.Pair(ls, sc.cands)
			if res.Outcome == learn.Miss && res.Reason == models.MissUnstableOrder {
				t.Fatalf("iter %d: streamCanSkipOrderMiss=true dropped MissUnstableOrder! rec=%s live=%s", iter, recBody, liveBody)
			}
		}
	}
}

func TestHTTPStrict_LegacyRecordingsAndEdgeGuards(t *testing.T) {
	// 1. Legacy/old-version mock shapes (non-body. ReqBodyNoise, array wildcard,
	// nil Metadata/Clocks, legacy Mock.Noise, BodyUndecoded:false with empty BodyRaw).
	legacy1 := postItem("leg-1", "application/json", `{"id":1,"ts":"old"}`, 0)
	legacy1.Spec.Metadata = nil
	legacy1.Spec.Clocks = nil
	legacy1.Spec.ReqBodyNoise = map[string][]string{"ts": {"old"}}
	if _, _, ok := strictMaskedPrint(legacy1, nil); ok {
		t.Fatal("legacy non-body. ReqBodyNoise should fail closed to rest")
	}
	legacy2 := postItem("leg-2", "application/json", `{"items":[{"ts":"old"}]}`, 0)
	legacy2.Spec.ReqBodyNoise = map[string][]string{"body.items[].ts": {"old"}}
	if _, _, ok := strictMaskedPrint(legacy2, nil); ok {
		t.Fatal("array-wildcard ReqBodyNoise should fail closed to rest")
	}
	legacy3 := postItem("leg-3", "application/json", `{"id":3}`, 0)
	legacy3.Spec.Metadata = nil
	legacy3.Spec.Clocks = nil
	legacy3.Noise = []string{"body.id"}
	h := newHTTP()
	dbLegacy := newViewDb([]*models.Mock{legacy1, legacy2, legacy3}, nil)
	n := h.newStrictNoiseFor(context.Background(), &req{method: "POST"}, nil, nil, nil)
	served, retry, err := h.strictIndexed(context.Background(), postCall("application/json", `{"id":3}`), dbLegacy, dbLegacy, n, nil, nil, nil, false)
	if err != nil || retry || served == nil || served.Name != "leg-3" {
		t.Fatalf("legacy3 match = (%v, %v, %v), want leg-3", served, retry, err)
	}

	// 2. > maxMaskedBodyGroups (9 distinct ReqBodyNoise masks overflowing to rest):
	// all 9 still match strictly and a 1-byte flip is refused.
	mocks9 := make([]*models.Mock, 9)
	for i := range mocks9 {
		mk := postItem(fmt.Sprintf("mask9-%d", i), "application/json", fmt.Sprintf(`{"id":%d,"f%d":"rec"}`, i, i), time.Duration(i)*time.Millisecond)
		mk.Spec.ReqBodyNoise = map[string][]string{fmt.Sprintf("body.f%d", i): {"rec"}}
		mocks9[i] = mk
	}
	db9 := newViewDb(mocks9, nil)
	for i := range mocks9 {
		in := postCall("application/json", fmt.Sprintf(`{"id":%d,"f%d":"live-drifted"}`, i, i))
		s, r, e := h.strictIndexed(context.Background(), in, db9, db9, n, nil, nil, nil, false)
		if e != nil || r || s == nil || s.Name != fmt.Sprintf("mask9-%d", i) {
			t.Fatalf("mask9[%d] got (%v, %v, %v), want mask9-%d", i, s, r, e, i)
		}
	}
	if s, r, e := h.strictIndexed(context.Background(), postCall("application/json", `{"id":8,"f8":"live","extra":1}`), db9, db9, n, nil, nil, nil, false); e != nil || r || s != nil {
		t.Fatalf("mask9 overflow 1-byte extra field got (%v, %v, %v), want refusal", s, r, e)
	}

	// 3. multipart/related must fail closed across all print helpers including learnPlainPrint.
	mpRel := postItem("mp-rel", "multipart/related; boundary=abc", "--abc\r\nContent-Type: application/json\r\n\r\n{\"a\":1}\r\n--abc--\r\n", 0)
	ln := h.newLearnNoise(models.OutgoingOptions{}, nil, nil)
	if _, ok := learnPlainPrint(mpRel, recordedParts(mpRel), ln); ok {
		t.Fatal("learnPlainPrint must fail closed for multipart/related")
	}
	if _, ok := plainPrint(mpRel); ok {
		t.Fatal("plainPrint must fail closed for multipart/related")
	}

	// 4. Multi-PEM >256 KiB opaque body: an earlier complete BEGIN/END CERTIFICATE
	// must NOT hide a second cut-straddling BEGIN PRIVATE KEY block.
	secretKeyPayload := "MIIEvQIBADANBgkqhkiG9w0BAQEFAASCBKcwggSjAgEAAoIBAQCSECRETKEYDATA"
	multiPEM := "-----BEGIN CERTIFICATE-----\nCERTBODY\n-----END CERTIFICATE-----\n" +
		strings.Repeat("x", 6500) +
		"-----BEGIN PRIVATE KEY-----\n" +
		secretKeyPayload +
		strings.Repeat("A", 300<<10) +
		"\n-----END PRIVATE KEY-----\n"
	redacted := redactBody(multiPEM, "text/plain", redactedPlaces{})
	if redacted != valueRedacted || strings.Contains(redacted, secretKeyPayload) {
		t.Fatalf("multi-PEM cut-straddling private key leaked or was not redacted: len=%d prefix=%q", len(redacted), redacted[:min(len(redacted), 80)])
	}
}

// TestHTTP_GiveUpAndScaleBench prints exact-HEAD timing and allocation metrics
// across N=5 samples (median/min/max spread) for give-up points and 2k-pool
// rows when BENCH_HTTP_OPT_AB=1 is set.
func TestHTTP_GiveUpAndScaleBench(t *testing.T) {
	if os.Getenv("BENCH_HTTP_OPT_AB") == "" {
		t.Skip("set BENCH_HTTP_OPT_AB=1 to run scale/give-up measurements")
	}
	measure := func(name string, fn func()) {
		const runs = 5
		ms := make([]float64, runs)
		allocs := make([]float64, runs)
		var lastHeap float64
		for i := 0; i < runs; i++ {
			runtime.GC()
			var m0, m1 runtime.MemStats
			runtime.ReadMemStats(&m0)
			start := time.Now()
			fn()
			dur := time.Since(start)
			runtime.ReadMemStats(&m1)
			ms[i] = float64(dur.Microseconds()) / 1000.0
			allocs[i] = float64(m1.TotalAlloc-m0.TotalAlloc) / (1 << 20)
			lastHeap = float64(int64(m1.HeapInuse)-int64(m0.HeapInuse)) / (1 << 20)
		}
		sortedMS := append([]float64(nil), ms...)
		sortedAlloc := append([]float64(nil), allocs...)
		sort.Float64s(sortedMS)
		sort.Float64s(sortedAlloc)
		fmt.Printf("HTTP_OPT_BENCH|case=%s|n=%d|med_ms=%.2f|min_ms=%.2f|max_ms=%.2f|med_alloc_mb=%.2f|heap_delta_mb=%.2f\n",
			name, runs, sortedMS[runs/2], sortedMS[0], sortedMS[runs-1], sortedAlloc[runs/2], lastHeap)
	}

	// 1. 16 MiB JSON with learned body.ts + changed value (strict + learn).
	{
		rec := buildLargeJSONWithTS(16<<20, "2026-12-24T01:00:00Z", "ok")
		live := buildLargeJSONWithTS(16<<20, "2026-12-24T02:00:00Z", "ok")
		m := postItem("m16-ts", "application/json", rec, 0)
		m.Spec.ReqBodyNoise = map[string][]string{"body.ts": {"2026-12-24T01:00:00Z"}}
		h := newHTTP()
		n := h.newStrictNoiseFor(context.Background(), &req{method: "POST"}, nil, nil, nil)
		in := postCall("application/json", live)
		dest := liveDestination(context.Background(), in)
		measure("16MiB_learned_body_ts_strict", func() {
			if !strictFitsMock(context.Background(), in, dest, m, n) {
				t.Fatal("16MiB learned body.ts failed to match")
			}
		})
	}

	// 2. 64 MiB JSON with learned body.ts + changed value (strict).
	{
		rec := buildLargeJSONWithTS(64<<20, "2026-12-24T01:00:00Z", "ok")
		live := buildLargeJSONWithTS(64<<20, "2026-12-24T02:00:00Z", "ok")
		m := postItem("m64-ts", "application/json", rec, 0)
		m.Spec.ReqBodyNoise = map[string][]string{"body.ts": {"2026-12-24T01:00:00Z"}}
		h := newHTTP()
		n := h.newStrictNoiseFor(context.Background(), &req{method: "POST"}, nil, nil, nil)
		in := postCall("application/json", live)
		dest := liveDestination(context.Background(), in)
		measure("64MiB_learned_body_ts_strict", func() {
			if !strictFitsMock(context.Background(), in, dest, m, n) {
				t.Fatal("64MiB learned body.ts failed to match")
			}
		})
	}

	// 3. 16 MiB refused JSON with 65 nested arrays (orderMiss).
	{
		rec := buildLargeJSONNestedArrays(65, 16<<20, -1, -1)
		live := buildLargeJSONNestedArrays(65, 16<<20, 60, -1)
		m := postItem("m16-65arr", "application/json", rec, 0)
		h := newHTTP()
		db := newViewDb([]*models.Mock{m}, nil)
		ln := h.newLearnNoise(models.OutgoingOptions{}, nil, nil)
		in := postCall("application/json", live)
		measure("16MiB_65arrays_refused_orderMiss", func() {
			if miss := h.orderMiss(context.Background(), in, db, ln); miss != nil {
				t.Fatalf("unexpected orderMiss: %+v", miss.res)
			}
		})
	}

	// 4. 2k plain cold (2000 recordings on one path, cold match on last).
	{
		mocks := make([]*models.Mock, 2000)
		for i := range mocks {
			mocks[i] = postItem(fmt.Sprintf("p-%04d", i), "application/json", fmt.Sprintf(`{"id":%d,"kind":"plain"}`, i), time.Duration(i)*time.Millisecond)
		}
		h := newHTTP()
		n := h.newStrictNoiseFor(context.Background(), &req{method: "POST"}, nil, nil, nil)
		in := postCall("application/json", `{"id":1999,"kind":"plain"}`)
		measure("2k_plain_cold", func() {
			db := newViewDb(mocks, nil)
			served, retry, err := h.strictIndexed(context.Background(), in, db, db, n, nil, nil, nil, false)
			if err != nil || retry || served == nil || served.Name != "p-1999" {
				t.Fatalf("2k_plain_cold got served=%v retry=%v err=%v", served, retry, err)
			}
		})
	}

	// 5. 2k ReqBodyNoise 1B flip (refused).
	{
		mocks := make([]*models.Mock, 2000)
		for i := range mocks {
			mk := postItem(fmt.Sprintf("n-%04d", i), "application/json", fmt.Sprintf(`{"id":%d,"ts":"t%d"}`, i, i), time.Duration(i)*time.Millisecond)
			mk.Spec.ReqBodyNoise = map[string][]string{"body.ts": {fmt.Sprintf("t%d", i)}}
			mocks[i] = mk
		}
		h := newHTTP()
		n := h.newStrictNoiseFor(context.Background(), &req{method: "POST"}, nil, nil, nil)
		in := postCall("application/json", `{"id":999999,"ts":"live"}`)
		measure("2k_reqbodynoise_1B_flip", func() {
			db := newViewDb(mocks, nil)
			served, retry, err := h.strictIndexed(context.Background(), in, db, db, n, nil, nil, nil, false)
			if err != nil || retry || served != nil {
				t.Fatalf("2k_reqbodynoise_1B_flip got served=%v retry=%v err=%v", served, retry, err)
			}
		})
	}

	// 6. 2k x 64K cold last.
	{
		pad := strings.Repeat("p", 64<<10)
		mocks := make([]*models.Mock, 2000)
		for i := range mocks {
			mocks[i] = postItem(fmt.Sprintf("k64-%04d", i), "application/json", fmt.Sprintf(`{"id":%d,"pad":"%s"}`, i, pad), time.Duration(i)*time.Millisecond)
		}
		h := newHTTP()
		n := h.newStrictNoiseFor(context.Background(), &req{method: "POST"}, nil, nil, nil)
		in := postCall("application/json", fmt.Sprintf(`{"id":1999,"pad":"%s"}`, pad))
		measure("2k_64K_cold_last", func() {
			db := newViewDb(mocks, nil)
			served, retry, err := h.strictIndexed(context.Background(), in, db, db, n, nil, nil, nil, false)
			if err != nil || retry || served == nil || served.Name != "k64-1999" {
				t.Fatalf("2k_64K_cold_last got served=%v retry=%v err=%v", served, retry, err)
			}
		})
	}

	// 7. bulk100k_6call memory check (6 x 5.6 MB 100k-record JSON arrays).
	{
		bodies := make([]string, 6)
		mocks := make([]*models.Mock, 6)
		for i := range bodies {
			bodies[i] = buildLargeJSONWithTS(5600<<10, fmt.Sprintf("batch-%d", i), fmt.Sprintf("end-%d", i))
			mocks[i] = postItem(fmt.Sprintf("bulk-%d", i), "application/json", bodies[i], time.Duration(i)*time.Millisecond)
		}
		h := newHTTP()
		n := h.newStrictNoiseFor(context.Background(), &req{method: "POST"}, nil, nil, nil)
		measure("bulk100k_6call_strictIndexed", func() {
			db := newViewDb(mocks, nil)
			for i, b := range bodies {
				in := postCall("application/json", b)
				served, retry, err := h.strictIndexed(context.Background(), in, db, db, n, nil, nil, nil, false)
				if err != nil || retry || served == nil || served.Name != fmt.Sprintf("bulk-%d", i) {
					t.Fatalf("bulk100k_6call call %d: served=%v retry=%v err=%v", i, served, retry, err)
				}
			}
		})
	}

	// 8. 16 MiB learned body.ts via exactGroupFromEntriesFast (learn path).
	{
		rec := buildLargeJSONWithTS(16<<20, "2026-12-24T01:00:00Z", "ok")
		live := buildLargeJSONWithTS(16<<20, "2026-12-24T02:00:00Z", "ok")
		m := postItem("m16-learn-ts", "application/json", rec, 0)
		m.Spec.ReqBodyNoise = map[string][]string{"body.ts": {"2026-12-24T01:00:00Z"}}
		h := newHTTP()
		ln := h.newLearnNoise(models.OutgoingOptions{}, nil, nil)
		in := postCall("application/json", live)
		lp := liveParts(context.Background(), in)
		entries := []learnEntry{{m: m, perTest: true, masked: ln.maskedPath(lp.path)}}
		reads := scopeReads{sieve: ln.learnSieveOf(lp), answered: func(string) bool { return false }, open: true}
		measure("16MiB_learned_body_ts_learn", func() {
			group, _, err := exactGroupFromEntriesFast(context.Background(), reads, entries, lp, func() learn.Shape { return ln.shape(lp, sameDest) }, ln, func() (uint64, bool) { return 0, false }, nil, false)
			if err != nil || len(group) != 1 {
				t.Fatalf("16MiB_learned_body_ts_learn got %d matches (err=%v), want 1", len(group), err)
			}
		})
	}

	// 9. > maxMaskedBodyGroups (9 distinct ReqBodyNoise masks overflowing to rest).
	{
		mocks := make([]*models.Mock, 9)
		for i := range mocks {
			mk := postItem(fmt.Sprintf("m9-%d", i), "application/json", fmt.Sprintf(`{"id":%d,"f%d":"rec"}`, i, i), time.Duration(i)*time.Millisecond)
			mk.Spec.ReqBodyNoise = map[string][]string{fmt.Sprintf("body.f%d", i): {"rec"}}
			mocks[i] = mk
		}
		h := newHTTP()
		n := h.newStrictNoiseFor(context.Background(), &req{method: "POST"}, nil, nil, nil)
		in := postCall("application/json", `{"id":8,"f8":"live"}`)
		measure("9masks_overflow_rest", func() {
			db := newViewDb(mocks, nil)
			served, retry, err := h.strictIndexed(context.Background(), in, db, db, n, nil, nil, nil, false)
			if err != nil || retry || served == nil || served.Name != "m9-8" {
				t.Fatalf("9masks_overflow_rest got (%v, %v, %v)", served, retry, err)
			}
		})
	}

	// 10. Nested variables/filter look-alike pools (200 and 2,000 recordings).
	for _, poolN := range []int{200, 2000} {
		mocks := make([]*models.Mock, poolN)
		for i := range mocks {
			body := fmt.Sprintf(`{"operationName":"GetOrders","variables":{"tenant":"acme","shard":%d},"filter":{"status":"open","region":"us-east"}}`, i)
			mocks[i] = postItem(fmt.Sprintf("nest-%d-%04d", poolN, i), "application/json", body, time.Duration(i)*time.Millisecond)
		}
		h := newHTTP()
		n := h.newStrictNoiseFor(context.Background(), &req{method: "POST"}, nil, nil, nil)
		liveBody := fmt.Sprintf(`{"operationName":"GetOrders","variables":{"tenant":"acme","shard":%d},"filter":{"status":"open","region":"us-east"}}`, poolN-1)
		in := postCall("application/json", liveBody)
		measure(fmt.Sprintf("nested_%d_lookalikes", poolN), func() {
			db := newViewDb(mocks, nil)
			served, retry, err := h.strictIndexed(context.Background(), in, db, db, n, nil, nil, nil, false)
			if err != nil || retry || served == nil || served.Name != fmt.Sprintf("nest-%d-%04d", poolN, poolN-1) {
				t.Fatalf("nested_%d_lookalikes got (%v, %v, %v)", poolN, served, retry, err)
			}
		})
	}
}
