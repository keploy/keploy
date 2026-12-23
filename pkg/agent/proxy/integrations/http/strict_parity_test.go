package http

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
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
	t.Setenv(provenswitch.Env, "1")
	verifyOff(t)

	const nMocks = 2000
	noiseMap := map[string][]string{"body.ts": {}}
	makeNoisyMocks := func() []*models.Mock {
		mocks := make([]*models.Mock, nMocks)
		for i := range mocks {
			b := fmt.Sprintf(`{"id":"item-%05d","ts":"2026-12-23T12:00:%02dZ","seq":%d}`, i, i%60, i)
			m := postItem("nmock-"+strconv.Itoa(i), "application/json", b, time.Duration(i)*time.Millisecond)
			m.Spec.ReqBodyNoise = noiseMap
			mocks[i] = m
		}
		return mocks
	}

	// 1. learnedMatch warm O(1) visits + soundness.
	h, ln, _ := learnOn(t)
	db := newViewDb(makeNoisyMocks(), nil)
	// Warm the index with candidate 0.
	c0 := postCall("application/json", `{"id":"item-00000","ts":"2026-12-23T99:99:99Z","seq":0}`)
	if served, err := h.learnedMatch(context.Background(), c0, db, ln, models.OutgoingOptions{}); err != nil || served == nil || served.Name != "nmock-0" {
		t.Fatalf("learnedMatch warm-up = (%v, %v), want nmock-0", served, err)
	}
	// Warm lookup for candidate 1999 with drifted noisy string ts -> O(1) visits (<= 2 across tiers).
	c1999 := postCall("application/json", `{"id":"item-01999","ts":"2026-12-23T88:88:88Z","seq":1999}`)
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

	// Soundness probes: 1-byte flip on non-noisy field, wrong type on noisy field, missing noisy field -> ALL refused.
	for _, tc := range []struct {
		name string
		body string
	}{
		{"1byte_non_noisy_flip", `{"id":"item-01998","ts":"2026-12-23T88:88:88Z","seq":9999}`},
		{"wrong_type_on_noisy_field", `{"id":"item-01998","ts":12345,"seq":1998}`},
		{"missing_noisy_field", `{"id":"item-01998","seq":1998}`},
		{"extra_field", `{"id":"item-01998","ts":"2026-12-23T88:88:88Z","seq":1998,"x":1}`},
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
		{"1byte_non_noisy_flip", `{"id":"item-01998","ts":"2026-12-23T88:88:88Z","seq":9999}`},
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
	t.Setenv(provenswitch.Env, "1")

	// 1. Read-order: earlier noise-matching mock beats later byte-identical mock
	// under ExactViewVerify=true in both learnedMatch and strictIndexed.
	t.Run("earlier_noisy_beats_later_byte_identical", func(t *testing.T) {
		prev := integrations.ExactViewVerify.Swap(true)
		t.Cleanup(func() { integrations.ExactViewVerify.Store(prev) })
		earlier := postItem("earlier-noisy", "application/json", `{"id":"same","ts":"t1"}`, 0)
		earlier.Spec.ReqBodyNoise = map[string][]string{"body.ts": {}}
		later := postItem("later-exact", "application/json", `{"id":"same","ts":"t2"}`, time.Millisecond)

		// Strict path
		sdb := newViewDb([]*models.Mock{earlier, later}, nil)
		if got := strictMatchOf(t, newHTTP(), postCall("application/json", `{"id":"same","ts":"t2"}`), sdb, sdb, nil); got == nil || got.Name != "earlier-noisy" {
			t.Fatalf("strictMatchOf served %v, want earlier-noisy", got)
		}
		// Learned path
		hl, ln, _ := learnOn(t)
		ldb := newViewDb([]*models.Mock{earlier, later}, nil)
		if got, err := hl.learnedMatch(context.Background(), postCall("application/json", `{"id":"same","ts":"t2"}`), ldb, ln, models.OutgoingOptions{}); err != nil || got == nil || got.Name != "earlier-noisy" {
			t.Fatalf("learnedMatch served (%v, %v), want earlier-noisy", got, err)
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

						// Strict owned-index path: 2 consecutive calls must serve in recorded order.
						hs := newHTTP()
						sdb := newViewDb(makePair(false), nil)
						ok1, got1, _, err1 := hs.matchOf(context.Background(), makeCall(), sdb, sdb, nil, v.userBodyNoise, nil, false, false, false, true, true)
						if err1 != nil || !ok1 || got1 == nil || got1.Name != wantFirst {
							t.Fatalf("strict call 1 = (%v, %v, %v), want %s", ok1, got1, err1, wantFirst)
						}
						ok2, got2, _, err2 := hs.matchOf(context.Background(), makeCall(), sdb, sdb, nil, v.userBodyNoise, nil, false, false, false, true, true)
						if err2 != nil || !ok2 || got2 == nil || got2.Name != wantSecond {
							t.Fatalf("strict call 2 = (%v, %v, %v), want %s", ok2, got2, err2, wantSecond)
						}

						// Learned owned-index + raw fast path: 2 consecutive calls must serve in recorded order.
						if v.testLearn {
							hl, _, _ := learnOn(t)
							ln := hl.newLearnNoise(models.OutgoingOptions{}, v.userBodyNoise, nil)
							ldb := newViewDb(makePair(true), nil)
							g1, e1 := hl.learnedMatch(context.Background(), makeCall(), ldb, ln, models.OutgoingOptions{})
							if e1 != nil || g1 == nil || g1.Name != wantFirst {
								t.Fatalf("learned call 1 = (%v, %v), want %s", g1, e1, wantFirst)
							}
							g2, e2 := hl.learnedMatch(context.Background(), makeCall(), ldb, ln, models.OutgoingOptions{})
							if e2 != nil || g2 == nil || g2.Name != wantSecond {
								t.Fatalf("learned call 2 = (%v, %v), want %s", g2, e2, wantSecond)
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
		if elapsed := time.Since(start); elapsed > 2*time.Second {
			t.Fatalf("orderMiss streaming skip took %v, want < 2s", elapsed)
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
	t.Setenv(provenswitch.Env, "1")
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
	t.Setenv(provenswitch.Env, "1")
	verifyOff(t)

	const (
		nMocks   = 2000
		bodySize = 64 << 10
	)
	pad := strings.Repeat("x", bodySize-46)
	makeBody := func(tag string) string {
		// All bodies share identical byte length and identical JSON structure.
		return fmt.Sprintf(`{"id":"%s","pad":"%s","tail":"%s"}`, tag, pad, tag)
	}
	makePool := func() []*models.Mock {
		mocks := make([]*models.Mock, nMocks)
		for i := range mocks {
			tag := fmt.Sprintf("rec-%05d", i)
			mocks[i] = postItem(tag, "application/json", makeBody(tag), time.Duration(i)*time.Millisecond)
		}
		return mocks
	}
	liveLast := makeBody("rec-01999")
	livePrev := makeBody("rec-01998")
	liveNone1 := makeBody("non-99991")
	liveNone2 := makeBody("non-99992")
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
	t.Run("cold_and_warm_live_none", func(t *testing.T) {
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
		if diffsCold > 2 {
			t.Fatalf("cold live=none strictDiffs = %d, want <= 2 (no O(N) DOM rescan)", diffsCold)
		}

		// Warm live=none on the same indexed view: zero re-filings, bounded O(1) diffs.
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
		if diffsWarm > 2 {
			t.Fatalf("warm live=none strictDiffs = %d, want <= 2 (O(1) bounded work)", diffsWarm)
		}
	})
}
