package learn

import (
	"fmt"
	"math/rand/v2"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
)

// TestFullUUIDJudgedAsOneValueBesideStartupAnswers checks that a full UUID
// field is judged as one value rather than split into 5 hex words when no
// earlier place shows a part of it standing alone: two distinct UUIDs whose
// 4xxx version groups also appear inside unrelated UUIDs in an @startup
// answer must each be decided whole (fresh when new, bound whole to the
// minting call when copied, and without spurious word bindings under a
// minted rule). When an earlier place genuinely holds a part standing alone
// as its own id token, the learner falls back to word-by-word decisions.
func TestFullUUIDJudgedAsOneValueBesideStartupAnswers(t *testing.T) {
	const (
		fieldA = "body.cmd.documents.0.entity_id"
		fieldB = "body.cmd.documents.0.app_id"

		// Two full v4 UUIDs (all 5 groups differ across runs) whose 4xxx
		// words ("4f13"/"4a2e" and "4edc"/"4b71") also occur inside unrelated
		// UUIDs in an @startup answer that changed between runs.
		uuidARec  = "9c59d404-4673-4f13-8c81-1a2b3c4d5e6f"
		uuidALive = "3b71e208-914a-4a2e-9d12-7f8e6d5c4b3a"

		uuidBRec  = "7d42b109-83c4-4edc-a519-0e1d2c3b4a59"
		uuidBLive = "e8a3c615-2f90-4b71-8e42-9a8b7c6d5e4f"

		startupOtherARec  = "10000001-aaaa-4f13-8111-111111111111"
		startupOtherALive = "20000002-bbbb-4a2e-9222-222222222222"
		startupOtherBRec  = "30000003-cccc-4edc-a333-333333333333"
		startupOtherBLive = "40000004-dddd-4b71-b444-444444444444"
	)

	startupAnswer := func() Earlier {
		recList := startupOtherARec + " " + startupOtherBRec + " item-r"
		liveList := startupOtherALive + " " + startupOtherBLive + " item-f"
		e := oCarried("mock-startup", "body.cursor.firstBatch.0.items", recList, liveList, 10*time.Second, time.Second, 1)
		e.Own = false
		e.Run = true
		e.StartUp = true
		return e
	}

	t.Run("fresh_two_uuids_beside_startup_4xxx_collision", func(t *testing.T) {
		for _, tc := range []struct {
			name, path, rec, live string
		}{
			{"uuidA", fieldA, uuidARec, uuidALive},
			{"uuidB", fieldB, uuidBRec, uuidBLive},
		} {
			t.Run(tc.name, func(t *testing.T) {
				in := oInput(tc.path, tc.rec, tc.live, []Earlier{startupAnswer()}, nil)
				ds := Decide(in)
				if len(ds) != 1 || ds[0].Outcome != OutcomeFresh || ds[0].At.Word != -1 || ds[0].Recorded != tc.rec || ds[0].Full != tc.live {
					t.Fatalf("got %s; want 1 whole OutcomeFresh for %s -> %s", oDescribe(ds), tc.rec, tc.live)
				}
				if strings.Contains(ds[0].Line, "mock-startup") {
					t.Fatalf("fresh whole UUID unexpectedly referenced mock-startup: %q", ds[0].Line)
				}
			})
		}
	})

	t.Run("minted_uuid_no_spurious_word_bind_to_startup", func(t *testing.T) {
		in := oInput(fieldA, uuidARec, uuidALive, []Earlier{startupAnswer()}, nil)
		in.Source = mMinted(fieldA)
		ds := Decide(in)
		if len(ds) != 1 || ds[0].Outcome != OutcomeFresh || ds[0].Minted == nil || ds[0].At.Word != -1 || ds[0].Recorded != uuidARec || ds[0].Full != uuidALive {
			t.Fatalf("got %s; want 1 whole minted OutcomeFresh with no spurious word bind", oDescribe(ds))
		}
	})

	t.Run("copied_uuids_bind_whole_to_minting_call_not_startup", func(t *testing.T) {
		mintA := oCarried("mock-create-a", fieldA, uuidARec, uuidALive, 2*time.Second, time.Second, 2)
		mintB := oCarried("mock-create-b", fieldB, uuidBRec, uuidBLive, 2*time.Second, time.Second, 3)
		for _, tc := range []struct {
			name, path, rec, live, wantMock string
			mint                            Earlier
		}{
			{"uuidA", fieldA, uuidARec, uuidALive, "mock-create-a", mintA},
			{"uuidB", fieldB, uuidBRec, uuidBLive, "mock-create-b", mintB},
		} {
			t.Run(tc.name, func(t *testing.T) {
				in := oInput(tc.path, tc.rec, tc.live, []Earlier{startupAnswer(), tc.mint}, nil)
				ds := Decide(in)
				if len(ds) != 1 || ds[0].Outcome != OutcomeValue || ds[0].At.Word != -1 || ds[0].From.Mock != tc.wantMock || ds[0].Recorded != tc.rec || ds[0].Full != tc.live {
					t.Fatalf("got %s; want 1 whole OutcomeValue bound to %s", oDescribe(ds), tc.wantMock)
				}
			})
		}
	})

	t.Run("fresh_uuid_beside_unserved_other_test_and_startup_4xxx_collision", func(t *testing.T) {
		unservedMock := getAnswer("mock-unserved", "http://svc/items/1", `{"id":"`+startupOtherBRec+`"}`, oAt.Add(-5*time.Second))
		unserved := oDrifts().RawOf(unservedMock, false).OfAnotherTest()
		in := oInput(fieldB, uuidBRec, uuidBLive, []Earlier{startupAnswer()}, nil)
		in.Given = func() ([]GivenPlaces, error) { return []GivenPlaces{PlacesOf(unserved)}, nil }
		ds := Decide(in)
		if len(ds) != 1 || ds[0].Outcome != OutcomeFresh || ds[0].At.Word != -1 || ds[0].Recorded != uuidBRec || ds[0].Full != uuidBLive {
			t.Fatalf("got %s; want 1 whole OutcomeFresh despite unserved other-test UUID holding 4edc", oDescribe(ds))
		}
	})

	t.Run("standalone_part_in_recording_keeps_word_split", func(t *testing.T) {
		standalone := oCarried("mock-code", "body.code", "4f13", "4a2e", 2*time.Second, time.Second, 1)
		in := oInput(fieldA, uuidARec, uuidALive, []Earlier{standalone}, nil)
		ds := Decide(in)
		d := oWord(t, ds, "4f13", "4a2e")
		if d.Outcome != OutcomeValue || d.From.Mock != "mock-code" {
			t.Fatalf("got %s; want word 4f13->4a2e bound to mock-code when standing alone", oDescribe(ds))
		}
	})
}

// TestFullUUIDRandomParitySmallSets checks over randomized small sets (fixed
// seed) that:
//  1. Without chance 4-hex collisions or standalone parts, judging a full UUID
//     whole agrees on outcome, bound source mock, and refusal kind with
//     word-by-word decisions on the equivalent prefixed non-UUID id.
//  2. Adding unrelated UUIDs whose 4xxx/8xxx groups match the call's UUID to
//     startup or other-test answers never alters the full UUID's verdict.
//  3. When an earlier place shows a 4xxx part standing alone, a fresh UUID
//     falls back to word-by-word and binds that part to the standalone place.
//  4. Delivering other-test recordings through Input.Given vs Input.Raw yields
//     the same verdict.
func TestFullUUIDRandomParitySmallSets(t *testing.T) {
	rng := rand.New(rand.NewPCG(29, 101))
	const (
		trials = 300
		path   = "body.cmd.documents.0.entity_id"
	)

	makeUUID := func(tag uint32) string {
		// Distinct 4-hex groups per tag so baseline trials have zero accidental
		// 4-hex collisions before explicit collision injection.
		g0 := 0x10000000 + tag*0x101 + uint32(rng.IntN(0xfe))
		g1 := uint32(0x1000) + (tag*17)&0x0fff
		g2 := uint32(0x4000) + (tag*13+1)&0x0fff
		g3 := uint32(0x8000) + (tag*19+3)&0x3fff
		g4 := uint64(0x200000000000) + uint64(tag)*0x10001 + uint64(rng.IntN(0xffff))
		return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x", g0, g1, g2, g3, g4)
	}

	classifyOutcome := func(ds []Decision) (WordOutcome, string, RefusalKind) {
		if len(ds) == 0 {
			return 0, "", ""
		}
		for _, d := range ds {
			if d.Outcome == OutcomeRefused && d.Refusal != nil {
				return OutcomeRefused, "", d.Refusal.Kind
			}
		}
		first := ds[0]
		for _, d := range ds[1:] {
			if d.Outcome != first.Outcome || d.From.Mock != first.From.Mock {
				return 0, "mixed", ""
			}
		}
		return first.Outcome, first.From.Mock, ""
	}

	for trial := range trials {
		baseTag := uint32(trial*20 + 1)
		recID := makeUUID(baseTag)
		liveID := makeUUID(baseTag + 1)
		otherRec := makeUUID(baseTag + 2)
		otherLive := makeUUID(baseTag + 3)

		// Choose scenario: 0=fresh, 1=copied-own-leaf, 2=copied-own-url,
		// 3=copied-startup, 4=cross-test, 5=conflict-own, 6=untimed-own.
		scenario := rng.IntN(7)
		viaGiven := rng.IntN(2) == 1

		build := func(prefix string, withCollidingStartup bool) Input {
			rVal, lVal := prefix+recID, prefix+liveID
			var earlier []Earlier
			var raw []Raw
			var given []GivenPlaces

			// Background unrelated places (2..4) with distinct UUIDs.
			nBg := 2 + rng.IntN(3)
			for b := range nBg {
				uR := makeUUID(baseTag + uint32(4+b*2))
				uL := makeUUID(baseTag + uint32(5+b*2))
				m := getAnswer(fmt.Sprintf("mock-bg-%d", b), fmt.Sprintf("http://svc/bg/%d", b),
					fmt.Sprintf(`{"id":"%s","seq":%d}`, uR, b), oAt.Add(-time.Duration(20-b)*time.Second))
				mLive := getAnswer(fmt.Sprintf("mock-bg-%d", b), fmt.Sprintf("http://svc/bg/%d", b),
					fmt.Sprintf(`{"id":"%s","seq":%d}`, uL, b), oAt.Add(-time.Duration(20-b)*time.Second))
				x := oDrifts().RawOf(m, true).ServedAs(b + 1).ServedLive(oDrifts().RawOf(mLive, true)).OfAnotherTest()
				if viaGiven {
					given = append(given, PlacesOf(x))
				} else {
					raw = append(raw, x)
				}
			}

			if withCollidingStartup {
				rParts := strings.Split(recID, "-")
				lParts := strings.Split(liveID, "-")
				colR := fmt.Sprintf("aaaa%04x-bbbb-%s-%s-cccccccccccc", trial&0xffff, rParts[2], rParts[3])
				colL := fmt.Sprintf("dddd%04x-eeee-%s-%s-ffffffffffff", trial&0xffff, lParts[2], lParts[3])
				st := oCarried("mock-startup-col", "body.items", colR+" x", colL+" y", 30*time.Second, time.Second, 50)
				st.Own, st.Run, st.StartUp = false, true, true
				earlier = append(earlier, st)
			}

			switch scenario {
			case 0: // fresh
			case 1: // copied from own leaf
				earlier = append(earlier, oCarried("mock-src", "body.id", rVal, lVal, 5*time.Second, time.Second, 60))
			case 2: // copied from own URL path
				earlier = append(earlier, oCarried("mock-src", "url.path", "/items/"+rVal, "/items/"+lVal, 5*time.Second, time.Second, 60))
			case 3: // copied from startup
				st := oCarried("mock-startup-src", "body.id", rVal, lVal, 15*time.Second, time.Second, 60)
				st.Own, st.Run, st.StartUp = false, true, true
				earlier = append(earlier, st)
			case 4: // cross-test copy
				ot := oCarried("mock-other", "body.id", rVal, lVal, 5*time.Second, time.Second, 60)
				ot.Own, ot.Run = false, true
				earlier = append(earlier, ot)
			case 5: // conflict: earlier place held rec whole, F did not follow
				earlier = append(earlier, oCarried("mock-conflict", "body.id", rVal, prefix+otherLive, 5*time.Second, time.Second, 60))
			case 6: // unknown: untimed earlier response holding rec
				earlier = append(earlier, oServed("mock-untimed", true, false, Response, oText("body.id", rVal), prefix+otherRec, 0)...)
			}

			in := oInput(path, rVal, lVal, earlier, raw)
			if len(given) > 0 {
				in.Given = func() ([]GivenPlaces, error) { return given, nil }
			}
			return in
		}

		// 1. Clean parity: whole UUID vs prefixed non-UUID word-by-word.
		wholeDS := Decide(build("", false))
		refDS := Decide(build("id-", false))
		if len(wholeDS) != 1 || wholeDS[0].At.Word != -1 {
			t.Fatalf("trial %d (scenario=%d): got %s; want 1 whole UUID decision", trial, scenario, oDescribe(wholeDS))
		}
		wOut, wMock, wRef := classifyOutcome(wholeDS)
		rOut, rMock, rRef := classifyOutcome(refDS)
		if wOut != rOut || wMock != rMock || wRef != rRef {
			t.Fatalf("trial %d (scenario=%d, viaGiven=%v): parity mismatch: whole=(%v,%q,%s) ref=(%v,%q,%s)\nwhole=%s\nref=%s",
				trial, scenario, viaGiven, wOut, wMock, wRef, rOut, rMock, rRef, oDescribe(wholeDS), oDescribe(refDS))
		}

		// 2. Colliding unrelated UUIDs in @startup must NOT change the verdict.
		colDS := Decide(build("", true))
		cOut, cMock, cRef := classifyOutcome(colDS)
		if len(colDS) != 1 || cOut != wOut || cMock != wMock || cRef != wRef {
			t.Fatalf("trial %d (scenario=%d): colliding startup UUID altered verdict: got (%v,%q,%s) %s; want (%v,%q,%s)",
				trial, scenario, cOut, cMock, cRef, oDescribe(colDS), wOut, wMock, wRef)
		}

		// 3. For fresh UUIDs, adding a standalone 4xxx part forces word split & bind.
		if scenario == 0 && trial%5 == 0 {
			rParts := strings.Split(recID, "-")
			lParts := strings.Split(liveID, "-")
			in := build("", false)
			in.Earlier = append(in.Earlier, oCarried("mock-standalone", "body.code", rParts[2], lParts[2], 3*time.Second, time.Second, 70))
			ds := Decide(in)
			if !slices.ContainsFunc(ds, func(d Decision) bool {
				return d.Outcome == OutcomeValue && d.Recorded == rParts[2] && d.Full == lParts[2] && d.From.Mock == "mock-standalone"
			}) {
				t.Fatalf("trial %d: standalone 4xxx part did not fall back to word bind: %s", trial, oDescribe(ds))
			}
		}

		// 4. Input.Given vs Input.Raw parity on other-test recordings.
		if trial%3 == 0 {
			viaGiven = !viaGiven
			altDS := Decide(build("", true))
			aOut, aMock, aRef := classifyOutcome(altDS)
			if aOut != cOut || aMock != cMock || aRef != cRef {
				t.Fatalf("trial %d (scenario=%d): Given vs Raw parity mismatch: (%v,%q,%s) vs (%v,%q,%s)",
					trial, scenario, aOut, aMock, aRef, cOut, cMock, cRef)
			}
		}
	}
}

// BenchmarkFullUUIDLearn10196Recordings measures learning wall time and heap
// memory over a 10,196-recording set populated with realistic UUIDs in startup
// and earlier-test answers, deciding both fresh and copied full UUID calls.
func BenchmarkFullUUIDLearn10196Recordings(b *testing.B) {
	const (
		totalRecs   = 10196
		startupRecs = 40
		callsPerOp  = 20
	)

	mocks := make([]*models.Mock, totalRecs)
	for i := range totalRecs {
		at := eRecAt.Add(-time.Duration(totalRecs-i+100) * time.Millisecond)
		u1 := fmt.Sprintf("%08x-%04x-4%03x-%x%03x-%012x",
			0x10000000+i, i&0xffff, i&0xfff, 8+(i&3), (i*7)&0xfff, int64(i)*0x10001+1)
		u2 := fmt.Sprintf("%08x-%04x-4%03x-%x%03x-%012x",
			0x50000000+i, (i*3)&0xffff, (i*13)&0xfff, 8+((i+1)&3), (i*11)&0xfff, int64(i)*0x20003+7)
		body := fmt.Sprintf(`{"_id":"%s","entity_id":"%s","seq":%d}`, u1, u2, i)
		mocks[i] = getAnswer(fmt.Sprintf("mock-%d", i), fmt.Sprintf("http://svc/items/%d", i), body, at)
	}

	tr := NewTracker()
	tr.NewSet()
	dc := tr.Drifts()

	given := make([]GivenPlaces, 0, totalRecs-startupRecs)
	startupRaw := make([]Raw, 0, startupRecs)
	for i, m := range mocks {
		if i < startupRecs {
			startupRaw = append(startupRaw, dc.RawOf(m, true).ServedAs(i+1).ServedAsRecorded())
		} else {
			x := dc.RawOf(m, i%3 != 0)
			if i%3 != 0 {
				x = x.ServedAs(i + 1).ServedAsRecorded()
			}
			given = append(given, PlacesOf(x.OfAnotherTest()))
		}
	}

	// Warm the set's caches once outside the timed loop, then measure calls.
	givenFn := func() ([]GivenPlaces, error) { return given, nil }
	tr.Begin()
	{
		in := costCall(dc, "body.entity_id",
			"aaaaaaaa-1111-4001-8001-aaaaaaaaaaaa",
			"bbbbbbbb-2222-4002-9002-bbbbbbbbbbbb",
			eRecAt, nil, startupRaw, nil, nil)
		in.Given = givenFn
		_ = Decide(in)
	}
	tr.End()

	// Prepare fresh and copied calls whose 4xxx words collide with the 10,196-recording set.
	freshCalls := make([]Input, callsPerOp)
	copiedCalls := make([]Input, callsPerOp)
	for k := range callsPerOp {
		recID := fmt.Sprintf("f000%04x-%04x-4%03x-8%03x-0000%08x", k+1, (k+1)*17, (k*7)&0xfff, (k*13)&0xfff, k+101)
		liveID := fmt.Sprintf("e000%04x-%04x-4%03x-9%03x-1111%08x", k+1, (k+1)*29, ((k*7)+3)&0xfff, (k*19)&0xfff, k+202)
		fIn := costCall(dc, "body.entity_id", recID, liveID, eRecAt, nil, startupRaw, nil, nil)
		fIn.Given = givenFn
		freshCalls[k] = fIn
		mint := oCarried(fmt.Sprintf("mock-mint-%d", k), "body.entity_id", recID, liveID, 2*time.Second, time.Second, totalRecs+k+1)
		cIn := costCall(dc, "body.entity_id", recID, liveID, eRecAt, []Earlier{mint}, startupRaw, nil, nil)
		cIn.Given = givenFn
		copiedCalls[k] = cIn
	}

	runBench := func(b *testing.B, calls []Input) {
		runtime.GC()
		var msBefore, msAfter runtime.MemStats
		runtime.ReadMemStats(&msBefore)

		tr.Begin()
		defer tr.End()

		b.ReportAllocs()
		b.ResetTimer()
		for b.Loop() {
			for k := range calls {
				_ = Decide(calls[k])
			}
		}
		b.StopTimer()

		runtime.ReadMemStats(&msAfter)
		b.ReportMetric(float64(msAfter.HeapAlloc)/(1024*1024), "heap_MB")
		b.ReportMetric(float64(msAfter.TotalAlloc-msBefore.TotalAlloc)/(1024*1024), "total_alloc_MB")
	}

	b.Run("fresh", func(b *testing.B) { runBench(b, freshCalls) })
	b.Run("copied", func(b *testing.B) { runBench(b, copiedCalls) })
}
