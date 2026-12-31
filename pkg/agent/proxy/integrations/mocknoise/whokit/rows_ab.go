package whokit

import (
	"fmt"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"

	"go.keploy.io/server/v3/pkg/models"
)

const (
	row04MaxRecBytes  = 2 << 20
	row04MaxLiveBytes = 4 << 20
)

func makeOversizedJSON(minBytes int) []byte {
	prefix := `{"request_id":"` + uuidRec1 + `","email":"alice@example.com","pad":"`
	const suffix = `"}`
	padLen := minBytes - len(prefix) - len(suffix) + 64
	if padLen < 64 {
		padLen = 64
	}
	var b strings.Builder
	b.Grow(len(prefix) + padLen + len(suffix))
	b.WriteString(prefix)
	b.WriteString(strings.Repeat("x", padLen))
	b.WriteString(suffix)
	return []byte(b.String())
}

// runGroupA executes Canonical Rows 1-6 (stream completeness, transient load
// error fail-open, early visitor stop, corrupt/oversized recordings & live
// decode cap, incomplete origin index, and shape-key isolation / no raw
// payload churn) across every form returned by adapter.Forms().
func runGroupA(r testRunner, a Adapter, forms []string) {
	r.Helper()

	// Row 1: StreamWholeFalseFailOpen
	forEachForm(r, forms, "Row01_StreamWholeFalseFailOpen/whole_false_never_refuses_and_not_cached_complete", func(sub testRunner, form string) Outcome {
		sessID := "row01-whole-false-" + form

		sc1 := defaultScenario("row01_step1_partial", form, ScopeBetweenTests, OpWrite)
		sc1.SessionID = sessID
		sc1.StepIndex = 0
		sc1.WholeStream = false
		sc1.Specs = []MockSpec{
			barePauseMock("m-alice", "alice@example.com", uuidRec1),
			barePauseMock("m-bob", "bob@example.com", uuidRec2),
		}
		sc1.Live = LiveSpec{
			Op: OpWrite,
			Body: map[string]any{
				"request_id": uuidLive1,
				"email":      "stranger@unknown.test",
			},
		}
		out1 := a.runScenario(sub, sc1)
		if out1.FastRefused {
			sub.Fatalf("form=%s WholeStream=false must NOT fast-refuse: got out=%+v", form, out1)
		}
		if out1.Refused && !out1.FallbackCalled {
			sub.Fatalf("form=%s WholeStream=false hard-refused without fallback: got out=%+v", form, out1)
		}

		// Step 2: full stream now includes stranger; Step 1 MUST NOT have cached
		// a partial scan as a complete negative index.
		sc2 := defaultScenario("row01_step2_full_includes_stranger", form, ScopeBetweenTests, OpWrite)
		sc2.SessionID = sessID
		sc2.StepIndex = 1
		sc2.WholeStream = true
		sc2.Specs = []MockSpec{
			barePauseMock("m-alice", "alice@example.com", uuidRec1),
			barePauseMock("m-bob", "bob@example.com", uuidRec2),
			barePauseMock("m-stranger", "stranger@unknown.test", uuidRec3),
		}
		sc2.Live = LiveSpec{
			Op: OpWrite,
			Body: map[string]any{
				"request_id": uuidLive2,
				"email":      "stranger@unknown.test",
			},
		}
		out2 := a.runScenario(sub, sc2)
		if out2.FastRefused || !out2.Served || out2.ServedMockName != "m-stranger" {
			sub.Fatalf("form=%s partial WholeStream=false poisoned cache on subsequent full stream: got out=%+v", form, out2)
		}
		return out2
	})

	// Row 2: StreamLoadErrorAndTransientAdmitFailOpen
	forEachForm(r, forms, "Row02_StreamLoadErrorAndTransientAdmitFailOpen/transient_stream_error_retries_cleanly", func(sub testRunner, form string) Outcome {
		sessID := "row02-load-err-" + form

		sc1 := defaultScenario("row02_step1_err", form, ScopeBetweenTests, OpWrite)
		sc1.SessionID = sessID
		sc1.StepIndex = 0
		sc1.StreamLoadError = true
		sc1.Specs = []MockSpec{
			barePauseMock("m-alice", "alice@example.com", uuidRec1),
			barePauseMock("m-bob", "bob@example.com", uuidRec2),
		}
		sc1.Live = LiveSpec{
			Op:   OpWrite,
			Body: map[string]any{"request_id": uuidLive1, "email": "stranger@unknown.test"},
		}
		out1 := a.runScenario(sub, sc1)
		if out1.FastRefused || (out1.Refused && !out1.FallbackCalled) {
			sub.Fatalf("form=%s transient StreamLoadError must fail open (no hard refuse): got out=%+v", form, out1)
		}

		// Step 2: transient error clears; next call MUST rebuild cleanly and refuse stranger.
		sc2 := defaultScenario("row02_step2_retry", form, ScopeBetweenTests, OpWrite)
		sc2.SessionID = sessID
		sc2.StepIndex = 1
		sc2.StreamLoadError = false
		sc2.Specs = sc1.Specs
		sc2.Live = LiveSpec{
			Op:   OpWrite,
			Body: map[string]any{"request_id": uuidLive2, "email": "stranger@unknown.test"},
		}
		out2 := a.runScenario(sub, sc2)
		if out2.Served || !out2.Refused {
			sub.Fatalf("form=%s retry after transient StreamLoadError must rebuild cleanly and refuse stranger: got out=%+v", form, out2)
		}
		return out2
	})

	forEachForm(r, forms, "Row02_StreamLoadErrorAndTransientAdmitFailOpen/mock_level_load_error_fails_open", func(sub testRunner, form string) Outcome {
		sc := defaultScenario("row02_mock_load_err", form, ScopeBetweenTests, OpWrite)
		bad := barePauseMock("m-bob-err", "bob@example.com", uuidRec2)
		bad.LoadError = true
		sc.Specs = []MockSpec{
			barePauseMock("m-alice", "alice@example.com", uuidRec1),
			bad,
		}
		sc.Live = LiveSpec{
			Op:   OpWrite,
			Body: map[string]any{"request_id": uuidLive1, "email": "stranger@unknown.test"},
		}
		out := a.runScenario(sub, sc)
		if out.FastRefused || (out.Refused && !out.FallbackCalled) {
			sub.Fatalf("form=%s mock-level LoadError must fail open (never hard-refuse): got out=%+v", form, out)
		}
		return out
	})

	// Row 3: StreamStopsOnVisitorFalse
	forEachForm(r, forms, "Row03_StreamStopsOnVisitorFalse/visitor_stop_early_no_restream_and_undecided", func(sub testRunner, form string) Outcome {
		sc := defaultScenario("row03_stop_early", form, ScopeBetweenTests, OpWrite)
		sc.StopEarlyVisitor = true
		sc.IndexBudgetCapped = true
		specs := make([]MockSpec, 16)
		for i := range specs {
			specs[i] = barePauseMock(
				fmt.Sprintf("m-cap-%02d", i+1),
				fmt.Sprintf("user-%02d@example.com", i+1),
				kitUUID("rec-seq", i+1),
			)
		}
		sc.Specs = specs
		sc.Live = LiveSpec{
			Op:   OpWrite,
			Body: map[string]any{"request_id": uuidLive1, "email": "stranger@unknown.test"},
		}
		out := a.runScenario(sub, sc)
		if out.ReStreamedAfterStop {
			sub.Fatalf("form=%s stream MUST NOT re-stream a second source after visitor returned false: got out=%+v", form, out)
		}
		if out.FastRefused || (out.Refused && !out.FallbackCalled) {
			sub.Fatalf("form=%s budget-capped/early-stopped build MUST force Undecided (no hard-refuse): got out=%+v", form, out)
		}
		return out
	})

	// Row 4: CorruptOrOversizedRecordingUndecided
	oversizedRecBody := makeOversizedJSON(row04MaxRecBytes)
	oversizedLiveBody := makeOversizedJSON(row04MaxLiveBytes)

	corruptCases := []struct {
		name      string
		badRaw    []byte
		liveRaw   []byte
		checkCap  bool
		maxDecode int64
	}{
		{
			name:   "empty_raw_body_recording",
			badRaw: []byte{},
		},
		{
			name:   "malformed_truncated_json_recording",
			badRaw: []byte(`{"request_id":"` + uuidRec2 + `","email":"bob@example.com"`),
		},
		{
			name:   "nul_joined_non_utf8_recording",
			badRaw: []byte("{\"request_id\":\"" + uuidRec2 + "\",\"email\":\"bob\x00\xff\xfe\"}"),
		},
		{
			name:   "oversized_over_2mib_recording",
			badRaw: oversizedRecBody,
		},
		{
			name:      "oversized_over_4mib_live_no_unbounded_decode",
			liveRaw:   oversizedLiveBody,
			checkCap:  true,
			maxDecode: row04MaxLiveBytes,
		},
	}
	for _, cc := range corruptCases {
		tc := cc
		forEachForm(r, forms, "Row04_CorruptOrOversizedRecordingUndecided/"+tc.name, func(sub testRunner, form string) Outcome {
			sc := defaultScenario("row04_"+tc.name, form, ScopeBetweenTests, OpWrite)
			specs := []MockSpec{barePauseMock("m-alice", "alice@example.com", uuidRec1)}
			if tc.liveRaw == nil {
				specs = append(specs, MockSpec{
					Name:        "m-corrupt",
					Op:          OpWrite,
					Placement:   PlacementPresentPause,
					Lifetime:    models.LifetimeSession,
					BareReceipt: true,
					ResponseTag: "ok-corrupt",
					RawBody:     tc.badRaw,
				})
				sc.Live = LiveSpec{
					Op:   OpWrite,
					Body: map[string]any{"request_id": uuidLive1, "email": "stranger@unknown.test"},
				}
			} else {
				sc.Live = LiveSpec{
					Op:      OpWrite,
					RawBody: tc.liveRaw,
				}
			}
			sc.Specs = specs
			out := a.runScenario(sub, sc)
			if out.FastRefused || (out.Refused && !out.FallbackCalled) {
				sub.Fatalf("form=%s %s MUST force Undecided (never skip corrupt/oversized as Complete=true): got out=%+v", form, tc.name, out)
			}
			if tc.checkCap && out.LiveDecodeBytes > tc.maxDecode {
				sub.Fatalf("form=%s live >4 MiB payload decoded %d bytes (> %d cap) before cap check", form, out.LiveDecodeBytes, tc.maxDecode)
			}
			return out
		})
	}

	// Row 5: IndexIncompleteNeverHardRefuses
	forEachForm(r, forms, "Row05_IndexIncompleteNeverHardRefuses/origin_index_incomplete_falls_back", func(sub testRunner, form string) Outcome {
		sc := defaultScenario("row05_index_incomplete", form, ScopeBetweenTests, OpWrite)
		sc.IndexIncomplete = true
		sc.Specs = []MockSpec{
			barePauseMock("m-alice", "alice@example.com", uuidRec1),
			barePauseMock("m-bob", "bob@example.com", uuidRec2),
		}
		sc.Live = LiveSpec{
			Op:   OpWrite,
			Body: map[string]any{"request_id": uuidLive1, "email": "stranger@unknown.test"},
		}
		out := a.runScenario(sub, sc)
		if out.FastRefused || (out.Refused && !out.FallbackCalled) {
			sub.Fatalf("form=%s IndexIncomplete=true MUST NOT hard-refuse DefinitelyNone: got out=%+v", form, out)
		}
		return out
	})

	// Row 6: ShapeKeyIsolationAndNoRawPayloadChurn
	forEachForm(r, forms, "Row06_ShapeKeyIsolationAndNoRawPayloadChurn/distinct_shapes_never_collapse", func(sub testRunner, form string) Outcome {
		sc := defaultScenario("row06_distinct_shapes", form, ScopeBetweenTests, OpWrite)
		mA := barePauseMock("m-shape-a", "alice@example.com", uuidRec1)
		mA.ShapeVariant = "shape_a"
		mB := barePauseMock("m-shape-b", "bob@example.com", uuidRec2)
		mB.ShapeVariant = "shape_b"
		sc.Specs = []MockSpec{mA, mB}
		// bob exists ONLY in shape_b, never in shape_a -> MUST be refused!
		sc.Live = LiveSpec{
			Op:           OpWrite,
			ShapeVariant: "shape_a",
			Body:         map[string]any{"request_id": uuidLive1, "email": "bob@example.com"},
		}
		out := a.runScenario(sub, sc)
		if out.Served || !out.Refused {
			sub.Fatalf("form=%s distinct shapes collapsed (bob from shape_b leaked into shape_a): got out=%+v", form, out)
		}
		return out
	})

	forEachForm(r, forms, "Row06_ShapeKeyIsolationAndNoRawPayloadChurn/equivalent_shape_spellings_never_split", func(sub testRunner, form string) Outcome {
		sc := defaultScenario("row06_equiv_spelling", form, ScopeBetweenTests, OpWrite)
		m := barePauseMock("m-canon", "alice@example.com", uuidRec1)
		m.ShapeVariant = "canon_spaced"
		sc.Specs = []MockSpec{m}
		sc.Live = LiveSpec{
			Op:           OpWrite,
			ShapeVariant: "canon_compact",
			Body:         map[string]any{"request_id": uuidLive1, "email": "alice@example.com"},
		}
		out := a.runScenario(sub, sc)
		if !out.Served || out.ServedMockName != "m-canon" || out.Refused {
			sub.Fatalf("form=%s equivalent shape spellings split (false refusal for alice): got out=%+v", form, out)
		}
		return out
	})

	forEachForm(r, forms, "Row06_ShapeKeyIsolationAndNoRawPayloadChurn/cache_namespace_isolates_generic_parsers", func(sub testRunner, form string) Outcome {
		sessID := "row06-ns-" + form
		sc1 := defaultScenario("row06_ns_parser_a", form, ScopeBetweenTests, OpWrite)
		sc1.SessionID = sessID
		sc1.CacheNamespace = "parser_a"
		sc1.Specs = []MockSpec{barePauseMock("m-ns-alice", "alice@example.com", uuidRec1)}
		sc1.Live = LiveSpec{
			Op:   OpWrite,
			Body: map[string]any{"request_id": uuidLive1, "email": "bob@example.com"},
		}
		out1 := a.runScenario(sub, sc1)
		if out1.Served || !out1.Refused {
			sub.Fatalf("form=%s parser_a must refuse bob (not in parser_a): got out=%+v", form, out1)
		}

		// Second parser on the same SessionID & kind with distinct CacheNamespace
		// has bob recorded and MUST NOT collide with parser_a's cached index.
		sc2 := defaultScenario("row06_ns_parser_b", form, ScopeBetweenTests, OpWrite)
		sc2.SessionID = sessID
		sc2.CacheNamespace = "parser_b"
		sc2.Specs = []MockSpec{barePauseMock("m-ns-bob", "bob@example.com", uuidRec2)}
		sc2.Live = LiveSpec{
			Op:   OpWrite,
			Body: map[string]any{"request_id": uuidLive2, "email": "bob@example.com"},
		}
		out2 := a.runScenario(sub, sc2)
		if out2.FastRefused || !out2.Served || out2.ServedMockName != "m-ns-bob" {
			sub.Fatalf("form=%s CacheNamespace collision between parser_a and parser_b (bob refused/missed): got out=%+v", form, out2)
		}
		return out2
	})

	forEachForm(r, forms, "Row06_ShapeKeyIsolationAndNoRawPayloadChurn/no_raw_payload_churn_single_bucket", func(sub testRunner, form string) Outcome {
		sessID := "row06-churn-" + form
		waveID := "row06-wave-" + form
		piiMeta := map[string]string{
			"keployPIIFields": "email: " + a.fieldPath(form, "email"),
		}
		mAlice := barePauseMock("m-alice", "alice@example.com", uuidRec1)
		mAlice.Metadata = piiMeta
		mBob := barePauseMock("m-bob", "bob@example.com", uuidRec2)
		mBob.Metadata = piiMeta
		specs := []MockSpec{mAlice, mBob}
		var (
			maxBuilds int64
			lastOut   Outcome
		)
		for i := 0; i < 5; i++ {
			sc := defaultScenario(fmt.Sprintf("row06_churn_%d", i), form, ScopeBetweenTests, OpWrite)
			sc.SessionID = sessID
			sc.ColdWaveID = waveID
			sc.StepIndex = i
			sc.Specs = specs
			sc.Live = LiveSpec{
				Op: OpWrite,
				Body: map[string]any{
					"request_id": kitUUID("live-seq", i+1),
					"email":      fmt.Sprintf("stranger-%d@unknown.test", i+1),
				},
			}
			out := a.runScenario(sub, sc)
			if out.Served || !out.Refused {
				sub.Fatalf("form=%s step %d stranger must be refused: got out=%+v", form, i, out)
			}
			if out.Builds > maxBuilds {
				maxBuilds = out.Builds
			}
			lastOut = out
		}
		if a.ColdWaveStats != nil {
			builds, warmLoads := a.ColdWaveStats(waveID)
			if builds > 1 {
				sub.Fatalf("form=%s raw per-customer payload caused %d bucket builds (want <= 1)", form, builds)
			}
			if warmLoads > 0 {
				sub.Fatalf("form=%s warm cache hit triggered %d disk loads (want 0)", form, warmLoads)
			}
		} else if maxBuilds > 1 {
			sub.Fatalf("form=%s raw per-customer payload caused %d bucket builds (want <= 1)", form, maxBuilds)
		}
		return lastOut
	})
}

// runGroupB executes Canonical Rows 7-11 (200-caller concurrent cold wave under
// -race, waiter cancellation isolation, set-restage/rulesGen/reset/close cache
// invalidation, >256 shape eviction without side-cache desync, and caller-1
// restricted view isolation) across every form returned by adapter.Forms().
func runGroupB(r testRunner, a Adapter, forms []string) {
	r.Helper()

	// Row 7: ColdWave200CallersSingleBuildAndNoWaiterPoison
	forEachForm(r, forms, "Row07_ColdWave200CallersSingleBuildAndNoWaiterPoison/200_callers_race_single_build_and_pii_intact", func(sub testRunner, form string) Outcome {
		const callers = 200
		sessID := "row07-cold200-" + form
		waveID := "row07-wave-" + form

		specs := []MockSpec{
			{
				Name:        "m-pii-alice",
				Op:          OpWrite,
				Placement:   PlacementPresentPause,
				Lifetime:    models.LifetimeSession,
				BareReceipt: true,
				ResponseTag: "ok-pii-alice",
				Metadata: map[string]string{
					"keployPII":       "masked",
					"keployPIINoise":  "1",
					"keployPIIFields": "email: " + a.fieldPath(form, "email"),
				},
				MockNoise: []string{"fake-001@masked.test"},
				Body: map[string]any{
					"request_id":  uuidRec1,
					"email":       "fake-001@masked.test",
					"customer_id": "cust-alice",
				},
			},
			{
				Name:        "m-pii-bob",
				Op:          OpWrite,
				Placement:   PlacementPresentPause,
				Lifetime:    models.LifetimeSession,
				BareReceipt: true,
				ResponseTag: "ok-pii-bob",
				Metadata: map[string]string{
					"keployPII":       "masked",
					"keployPIINoise":  "1",
					"keployPIIFields": "email: " + a.fieldPath(form, "email"),
				},
				MockNoise: []string{"fake-002@masked.test"},
				Body: map[string]any{
					"request_id":  uuidRec2,
					"email":       "fake-002@masked.test",
					"customer_id": "cust-bob",
				},
			},
		}
		// Pre-build mocks on the test goroutine so BuildMock(t, ...) is never
		// invoked concurrently from child goroutines.
		mocks := a.buildMocks(sub, form, specs)
		t := sub.TestingT()

		start := make(chan struct{})
		errs := make([]string, callers)
		buildsSeen := make([]int64, callers)
		warmSeen := make([]int64, callers)

		var wg sync.WaitGroup
		wg.Add(callers)
		for i := 0; i < callers; i++ {
			idx := i
			go func() {
				defer wg.Done()
				sc := defaultScenario(fmt.Sprintf("row07_c%03d", idx), form, ScopeBetweenTests, OpWrite)
				sc.SessionID = sessID
				sc.ColdWaveID = waveID
				sc.ConcurrentCallers = callers
				sc.StepIndex = idx
				sc.Mocks = mocks
				sc.Specs = specs

				wantRefuse := idx%2 == 0
				custID := "cust-alice"
				liveEmail := "real-alice@corp.com"
				if wantRefuse {
					custID = fmt.Sprintf("cust-stranger-%03d", idx)
					sc.DeliveredFakes = []string{"live-fake@masked.test"}
					liveEmail = "live-fake@masked.test"
				}
				sc.Live = LiveSpec{
					Form: form,
					Op:   OpWrite,
					Body: map[string]any{
						"request_id":  kitUUID("live-seq", idx+1),
						"email":       liveEmail,
						"customer_id": custID,
					},
				}

				<-start
				out := a.Execute(t, sc)
				buildsSeen[idx] = out.Builds
				warmSeen[idx] = out.WarmDiskLoads
				if wantRefuse {
					if out.Served || !out.Refused {
						errs[idx] = fmt.Sprintf("caller %d (stranger %s) must be refused: got served=%v refused=%v mock=%q", idx, custID, out.Served, out.Refused, out.ServedMockName)
					}
				} else {
					if out.FastRefused || !out.Served || out.ServedMockName != "m-pii-alice" {
						errs[idx] = fmt.Sprintf("caller %d (recorded cust-alice + remasked email) waiter-poisoned/refused: got served=%v fastRefused=%v refused=%v mock=%q", idx, out.Served, out.FastRefused, out.Refused, out.ServedMockName)
					}
				}
			}()
		}
		close(start)
		wg.Wait()

		var (
			maxBuilds int64
			maxWarm   int64
		)
		for i := 0; i < callers; i++ {
			if errs[i] != "" {
				sub.Fatalf("form=%s Row07 200-caller failure: %s", form, errs[i])
			}
			if buildsSeen[i] > maxBuilds {
				maxBuilds = buildsSeen[i]
			}
			if warmSeen[i] > maxWarm {
				maxWarm = warmSeen[i]
			}
		}
		if a.ColdWaveStats != nil {
			builds, warmLoads := a.ColdWaveStats(waveID)
			if builds > 1 {
				sub.Fatalf("form=%s 200-caller cold wave ran %d builds (want <= 1)", form, builds)
			}
			if warmLoads > 0 {
				sub.Fatalf("form=%s 200-caller cold wave triggered %d warm disk loads (want 0)", form, warmLoads)
			}
		} else {
			if maxBuilds > 1 {
				sub.Fatalf("form=%s 200-caller cold wave reported %d builds (want <= 1)", form, maxBuilds)
			}
			if maxWarm > 0 {
				sub.Fatalf("form=%s 200-caller cold wave reported %d warm disk loads (want 0)", form, maxWarm)
			}
		}
		return Outcome{Served: true, ServedMockName: "m-pii-alice"}
	})

	// Row 8: WaiterContextCancelNeverPoisonsLeaderOrPeers
	forEachForm(r, forms, "Row08_WaiterContextCancelNeverPoisonsLeaderOrPeers/cancelled_waiter_unblocks_and_peers_succeed", func(sub testRunner, form string) Outcome {
		const total = 10 // 1 leader + 1 cancelled waiter + 8 peer waiters
		sessID := "row08-cancel-" + form
		waveID := "row08-wave-" + form
		specs := []MockSpec{
			barePauseMock("m-alice", "alice@example.com", uuidRec1),
			barePauseMock("m-bob", "bob@example.com", uuidRec2),
		}
		mocks := a.buildMocks(sub, form, specs)
		t := sub.TestingT()

		start := make(chan struct{})
		errs := make([]string, total)
		buildsSeen := make([]int64, total)

		var wg sync.WaitGroup
		wg.Add(total)
		for i := 0; i < total; i++ {
			idx := i
			go func() {
				defer wg.Done()
				sc := defaultScenario(fmt.Sprintf("row08_c%02d", idx), form, ScopeBetweenTests, OpWrite)
				sc.SessionID = sessID
				sc.ColdWaveID = waveID
				sc.ConcurrentCallers = total
				sc.StepIndex = idx
				sc.Mocks = mocks
				sc.Specs = specs
				sc.Live = LiveSpec{
					Form:          form,
					Op:            OpWrite,
					CancelMidWalk: idx == 1,
					Body: map[string]any{
						"request_id": kitUUID("live-seq", idx+100),
						"email":      "stranger@unknown.test",
					},
				}

				<-start
				out := a.Execute(t, sc)
				buildsSeen[idx] = out.Builds
				if idx == 1 {
					if !out.CancelledUnblocked && out.Err == nil && out.Served {
						errs[idx] = fmt.Sprintf("cancelled waiter did not unblock cleanly: got out=%+v", out)
					}
					return
				}
				if out.Served || !out.Refused {
					errs[idx] = fmt.Sprintf("non-cancelled peer %d poisoned by cancelled waiter: got served=%v refused=%v err=%v", idx, out.Served, out.Refused, out.Err)
				}
			}()
		}
		close(start)
		wg.Wait()

		var maxBuilds int64
		for i := 0; i < total; i++ {
			if errs[i] != "" {
				sub.Fatalf("form=%s Row08 failure: %s", form, errs[i])
			}
			if buildsSeen[i] > maxBuilds {
				maxBuilds = buildsSeen[i]
			}
		}
		if a.ColdWaveStats != nil {
			builds, _ := a.ColdWaveStats(waveID)
			if builds > 1 {
				sub.Fatalf("form=%s cancelled waiter caused %d builds (want <= 1)", form, builds)
			}
		} else if maxBuilds > 1 {
			sub.Fatalf("form=%s cancelled waiter caused %d builds (want <= 1)", form, maxBuilds)
		}
		return Outcome{Refused: true}
	})

	// Row 9: SetRestageRulesGenAndCloseDropCache
	invalidationCases := []struct {
		name      string
		step0Hook func(sc *Scenario)
		step1Hook func(sc *Scenario, form string)
		wantServe bool
	}{
		{
			name:      "mid_build_restage_drops_stale_bucket",
			step0Hook: func(sc *Scenario) { sc.RestageMidBuild = true },
			wantServe: true,
		},
		{
			name: "rules_gen_bump_drops_cache",
			step1Hook: func(sc *Scenario, form string) {
				sc.BumpRulesGen = true
				sc.UserBodyNoise = map[string][]string{a.fieldPath(form, "email"): nil}
			},
			wantServe: false,
		},
		{
			name:      "reset_session_drops_cache",
			step0Hook: func(sc *Scenario) { sc.ResetSessionAfterCall = true },
			wantServe: true,
		},
		{
			name:      "close_drops_cache",
			step0Hook: func(sc *Scenario) { sc.CloseAfterCall = true },
			wantServe: true,
		},
	}
	for _, ic := range invalidationCases {
		tc := ic
		forEachForm(r, forms, "Row09_SetRestageRulesGenAndCloseDropCache/"+tc.name, func(sub testRunner, form string) Outcome {
			sessID := "row09-" + tc.name + "-" + form

			sc0 := defaultScenario("row09_step0_"+tc.name, form, ScopeBetweenTests, OpWrite)
			sc0.SessionID = sessID
			sc0.StepIndex = 0
			sc0.Specs = []MockSpec{barePauseMock("m-alice", "alice@example.com", uuidRec1)}
			sc0.Live = LiveSpec{
				Op:   OpWrite,
				Body: map[string]any{"request_id": uuidLive1, "email": "stranger@unknown.test"},
			}
			if tc.step0Hook != nil {
				tc.step0Hook(&sc0)
			}
			out0 := a.runScenario(sub, sc0)
			if !sc0.RestageMidBuild && (out0.Served || !out0.Refused) {
				sub.Fatalf("form=%s %s step 0 prime must refuse stranger: got out=%+v", form, tc.name, out0)
			}

			sc1 := defaultScenario("row09_step1_"+tc.name, form, ScopeBetweenTests, OpWrite)
			sc1.SessionID = sessID
			sc1.StepIndex = 1
			if tc.wantServe {
				sc1.Specs = []MockSpec{
					barePauseMock("m-alice", "alice@example.com", uuidRec1),
					barePauseMock("m-stranger", "stranger@unknown.test", uuidRec2),
				}
			} else {
				sc1.Specs = []MockSpec{barePauseMock("m-alice", "alice@example.com", uuidRec1)}
			}
			sc1.Live = LiveSpec{
				Op:   OpWrite,
				Body: map[string]any{"request_id": uuidLive2, "email": "stranger@unknown.test"},
			}
			if tc.step1Hook != nil {
				tc.step1Hook(&sc1, form)
			}
			out1 := a.runScenario(sub, sc1)
			if tc.wantServe {
				if out1.FastRefused || !out1.Served || out1.ServedMockName != "m-stranger" {
					sub.Fatalf("form=%s %s stale cache survived invalidation (failed to serve m-stranger): got out=%+v", form, tc.name, out1)
				}
			} else {
				if out1.FastRefused || (out1.Refused && !out1.FallbackCalled) {
					sub.Fatalf("form=%s %s stale cache ignored rulesGen bump and fast-refused noise-marked email: got out=%+v", form, tc.name, out1)
				}
			}
			return out1
		})
	}

	// Row 10: Above256ShapesEvictionNeverDesyncsSideCache
	forEachForm(r, forms, "Row10_Above256ShapesEvictionNeverDesyncsSideCache/over_256_shapes_eviction_keeps_side_meta_synced", func(sub testRunner, form string) Outcome {
		sessID := "row10-evict256-" + form
		hotSpec := MockSpec{
			Name:         "m-hot-0",
			Op:           OpWrite,
			Placement:    PlacementPresentPause,
			Lifetime:     models.LifetimeSession,
			BareReceipt:  true,
			ResponseTag:  "ok-hot-0",
			ShapeVariant: "hot_shape_0",
			Metadata: map[string]string{
				"keployPII":       "masked",
				"keployPIINoise":  "1",
				"keployPIIFields": "email: " + a.fieldPath(form, "email"),
			},
			MockNoise: []string{"fake-hot@masked.test"},
			Body: map[string]any{
				"request_id":  uuidRec1,
				"email":       "fake-hot@masked.test",
				"customer_id": "cust-hot",
			},
		}

		// Step 0: prime hot_shape_0 and verify PII side metadata allows real-hot@corp.com.
		sc0 := defaultScenario("row10_prime_hot", form, ScopeBetweenTests, OpWrite)
		sc0.SessionID = sessID
		sc0.StepIndex = 0
		sc0.Specs = []MockSpec{hotSpec}
		sc0.Live = LiveSpec{
			Op:           OpWrite,
			ShapeVariant: "hot_shape_0",
			Body: map[string]any{
				"request_id":  uuidLive1,
				"email":       "real-hot@corp.com",
				"customer_id": "cust-hot",
			},
		}
		out0 := a.runScenario(sub, sc0)
		if out0.FastRefused || (out0.Refused && !out0.FallbackCalled) {
			sub.Fatalf("form=%s step 0 prime hot_shape_0 must NOT fast-refuse masked email: got out=%+v", form, out0)
		}

		// Step 1: push >256 distinct shapes to trigger cache eviction.
		const overflowShapes = 260
		for i := 0; i < overflowShapes; i++ {
			sv := fmt.Sprintf("evict_shape_%03d", i)
			em := barePauseMock(fmt.Sprintf("m-evict-%03d", i), "alice@example.com", uuidRec1)
			em.ShapeVariant = sv
			scEv := defaultScenario("row10_evict", form, ScopeBetweenTests, OpWrite)
			scEv.SessionID = sessID
			scEv.StepIndex = i + 1
			scEv.ForceOver256Shapes = true
			scEv.Specs = []MockSpec{em}
			scEv.Live = LiveSpec{
				Op:           OpWrite,
				ShapeVariant: sv,
				Body: map[string]any{
					"request_id": uuidLive1,
					"email":      "alice@example.com",
				},
			}
			_ = a.runScenario(sub, scEv)
		}

		// Step 2: re-query hot_shape_0 for recorded cust-hot with masked email.
		// If >256 eviction wiped side metadata while leaving refusal index cached,
		// this call would falsely fast-refuse real-hot@corp.com!
		sc2 := defaultScenario("row10_requery_hot_allowed", form, ScopeBetweenTests, OpWrite)
		sc2.SessionID = sessID
		sc2.StepIndex = overflowShapes + 1
		sc2.Specs = []MockSpec{hotSpec}
		sc2.Live = LiveSpec{
			Op:           OpWrite,
			ShapeVariant: "hot_shape_0",
			Body: map[string]any{
				"request_id":  uuidLive2,
				"email":       "real-hot@corp.com",
				"customer_id": "cust-hot",
			},
		}
		out2 := a.runScenario(sub, sc2)
		if out2.FastRefused || (out2.Refused && !out2.FallbackCalled) {
			sub.Fatalf("form=%s >256 eviction desynced PII side cache for hot_shape_0 (falsely refused cust-hot): got out=%+v", form, out2)
		}

		// Step 3: never-recorded clear sibling customer_id must STILL be refused.
		sc3 := defaultScenario("row10_requery_hot_refused", form, ScopeBetweenTests, OpWrite)
		sc3.SessionID = sessID
		sc3.StepIndex = overflowShapes + 2
		sc3.Specs = []MockSpec{hotSpec}
		sc3.Live = LiveSpec{
			Op:           OpWrite,
			ShapeVariant: "hot_shape_0",
			Body: map[string]any{
				"request_id":  uuidLive2,
				"email":       "real-hot@corp.com",
				"customer_id": "cust-never-recorded",
			},
		}
		out3 := a.runScenario(sub, sc3)
		if out3.Served || !out3.Refused {
			sub.Fatalf("form=%s after >256 eviction, never-recorded clear sibling customer_id must still be refused: got out=%+v", form, out3)
		}
		return out3
	})

	// Row 11: NoCaller1ViewLeakIntoSetWideCache
	forEachForm(r, forms, "Row11_NoCaller1ViewLeakIntoSetWideCache/restricted_caller1_never_poisons_caller2", func(sub testRunner, form string) Outcome {
		sessID := "row11-view-leak-" + form

		// Caller 1 runs under a restricted view (e.g. non-DB-0 / AUTH / held /
		// open-test subset) that sees only m-alice.
		sc1 := defaultScenario("row11_caller1_restricted", form, ScopeBetweenTests, OpWrite)
		sc1.SessionID = sessID
		sc1.StepIndex = 0
		sc1.RestrictedCaller1View = true
		sc1.Specs = []MockSpec{
			barePauseMock("m-alice", "alice@example.com", uuidRec1),
		}
		sc1.Live = LiveSpec{
			Op:   OpWrite,
			Body: map[string]any{"request_id": uuidLive1, "email": "bob@example.com"},
		}
		_ = a.runScenario(sub, sc1)

		// Caller 2 runs on the full set containing both m-alice and m-bob.
		// Caller 1's restricted view MUST NOT have poisoned the set-wide cache!
		sc2 := defaultScenario("row11_caller2_full", form, ScopeBetweenTests, OpWrite)
		sc2.SessionID = sessID
		sc2.StepIndex = 1
		sc2.RestrictedCaller1View = false
		sc2.Specs = []MockSpec{
			barePauseMock("m-alice", "alice@example.com", uuidRec1),
			barePauseMock("m-bob", "bob@example.com", uuidRec2),
		}
		sc2.Live = LiveSpec{
			Op:   OpWrite,
			Body: map[string]any{"request_id": uuidLive2, "email": "bob@example.com"},
		}
		out2 := a.runScenario(sub, sc2)
		if out2.FastRefused || !out2.Served || out2.ServedMockName != "m-bob" {
			sub.Fatalf("form=%s restricted caller-1 view poisoned set-wide cache for caller-2 (bob refused/missed): got out=%+v", form, out2)
		}
		return out2
	})
}

// runRow25MarkedEveryRecordingScale executes Row 25: every one of 30,000
// recordings carries a learned ReqBodyNoise mark on one non-WHO field
// ("trace_id"). The mark MUST ONLY take its own place out of the index -- the
// other place ("email") stays indexed so 200 concurrent callers still perform
// <=1 index build, <=1 load per answered call (0 per refused), and 0 copies.
func runRow25MarkedEveryRecordingScale(r testRunner, a Adapter, forms []string) {
	r.Helper()

	const (
		scaleRecordings = 30000
		scaleCallers    = 200
		warmProbeCalls  = 40
		maxWarmAllocPer = 200 * 1024
	)

	forEachForm(r, forms, "Row25_LearnedMarkOnEveryRecordingStillUsesIndex/30k_marked_recs_1_build_1_load", func(sub testRunner, form string) Outcome {
		waveID := "whokit-row25-marked30k-" + form
		tracePath := a.fieldPath(form, "trace_id")
		sharedNoise := map[string][]string{tracePath: nil}

		scaleMeta := map[string]string{
			"keployPIIFields": "email: " + a.fieldPath(form, "email"),
		}
		specs := make([]MockSpec, scaleRecordings)
		for i := 0; i < scaleRecordings; i++ {
			specs[i] = MockSpec{
				Name:         fmt.Sprintf("m-s25-%05d", i+1),
				Op:           OpWrite,
				Placement:    PlacementPresentPause,
				Lifetime:     models.LifetimeSession,
				BareReceipt:  true,
				ResponseTag:  fmt.Sprintf("ok-s25-%05d", i+1),
				Metadata:     scaleMeta,
				ReqBodyNoise: sharedNoise,
				Body: map[string]any{
					"request_id": kitUUID("rec-seq", i+1),
					"trace_id":   fmt.Sprintf("trace-rec-%05d", i+1),
					"email":      fmt.Sprintf("rec-%05d@scale25.test", i+1),
				},
			}
		}
		built := a.buildMocks(sub, form, specs)
		t := sub.TestingT()

		var (
			answeredOK  atomic.Int64
			refusedOK   atomic.Int64
			wrongServe  atomic.Int64
			maxBuilds   atomic.Int64
			totalLoads  atomic.Int64
			totalCopies atomic.Int64
		)

		start := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(scaleCallers)
		for i := 0; i < scaleCallers; i++ {
			idx := i
			go func() {
				defer wg.Done()
				<-start
				isRecorded := idx < scaleCallers/2
				sc := defaultScenario(fmt.Sprintf("row25_%s_%d", form, idx), form, ScopeBetweenTests, OpWrite)
				sc.ColdWaveID = waveID
				sc.ConcurrentCallers = scaleCallers
				sc.ScaleRecordings = scaleRecordings
				sc.Mocks = built
				if isRecorded {
					recNum := idx + 1
					sc.Live = LiveSpec{
						Form: form,
						Op:   OpWrite,
						Body: map[string]any{
							"request_id": kitUUID("live-rec-seq", recNum),
							"trace_id":   fmt.Sprintf("trace-live-%05d", recNum),
							"email":      fmt.Sprintf("rec-%05d@scale25.test", recNum),
						},
					}
				} else {
					sc.Live = LiveSpec{
						Form: form,
						Op:   OpWrite,
						Body: map[string]any{
							"request_id": kitUUID("live-seq", idx+1),
							"trace_id":   fmt.Sprintf("trace-live-%05d", idx+1),
							"email":      fmt.Sprintf("stranger-s25-%05d@unknown.test", idx+1),
						},
					}
				}
				out := a.Execute(t, sc)
				if out.Builds > 0 {
					for {
						cur := maxBuilds.Load()
						if out.Builds <= cur || maxBuilds.CompareAndSwap(cur, out.Builds) {
							break
						}
					}
				}
				totalLoads.Add(out.WarmDiskLoads)
				totalCopies.Add(out.PerCallerListCopies)
				if isRecorded {
					wantMock := fmt.Sprintf("m-s25-%05d", idx+1)
					if out.Served && !out.Refused && (out.ServedMockName == "" || out.ServedMockName == wantMock) {
						answeredOK.Add(1)
					} else {
						wrongServe.Add(1)
					}
				} else {
					if !out.Served && out.Refused {
						refusedOK.Add(1)
					} else {
						wrongServe.Add(1)
					}
				}
			}()
		}
		close(start)
		wg.Wait()

		wantHalf := int64(scaleCallers / 2)
		if answeredOK.Load() != wantHalf || refusedOK.Load() != wantHalf || wrongServe.Load() != 0 {
			sub.Fatalf("form=%s Row 25 marked-30k wave correctness failed: answered=%d/%d refused=%d/%d wrong=%d",
				form, answeredOK.Load(), wantHalf, refusedOK.Load(), wantHalf, wrongServe.Load())
		}

		builds := maxBuilds.Load()
		warmLoads := totalLoads.Load()
		listCopies := totalCopies.Load()
		if a.ScaleWaveStats != nil {
			builds, warmLoads, listCopies = a.ScaleWaveStats(waveID)
		} else if a.ColdWaveStats != nil {
			builds, warmLoads = a.ColdWaveStats(waveID)
		}
		if builds > 1 {
			sub.Fatalf("form=%s Row 25 marked-30k wave triggered %d index builds, want <= 1", form, builds)
		}
		if warmLoads > answeredOK.Load() {
			sub.Fatalf("form=%s Row 25 marked-30k wave triggered %d loads for %d answered calls (learned ReqBodyNoise mark disabled indexing on other places!)",
				form, warmLoads, answeredOK.Load())
		}
		if listCopies > 0 {
			sub.Fatalf("form=%s Row 25 marked-30k wave copied the 30k list %d times, want 0", form, listCopies)
		}

		var msBefore, msAfter runtime.MemStats
		runtime.ReadMemStats(&msBefore)
		for i := 0; i < warmProbeCalls; i++ {
			sc := defaultScenario(fmt.Sprintf("row25_warm_%s_%d", form, i), form, ScopeBetweenTests, OpWrite)
			sc.ColdWaveID = waveID
			sc.ScaleRecordings = scaleRecordings
			sc.Mocks = built
			sc.Live = LiveSpec{
				Form: form,
				Op:   OpWrite,
				Body: map[string]any{
					"request_id": kitUUID("rec-other", i+1),
					"trace_id":   fmt.Sprintf("trace-warm-%05d", i+1),
					"email":      fmt.Sprintf("warm-stranger-s25-%05d@unknown.test", i+1),
				},
			}
			out := a.Execute(t, sc)
			if out.Served || !out.Refused {
				sub.Fatalf("form=%s Row 25 warm probe %d must be refused: got out=%+v", form, i, out)
			}
		}
		runtime.ReadMemStats(&msAfter)
		if msAfter.TotalAlloc > msBefore.TotalAlloc {
			perCall := (msAfter.TotalAlloc - msBefore.TotalAlloc) / uint64(warmProbeCalls)
			if perCall > maxWarmAllocPer {
				sub.Fatalf("form=%s Row 25 warm call over 30k marked recs allocated %d B/call (limit %d B/call)",
					form, perCall, maxWarmAllocPer)
			}
		}
		return Outcome{Served: true, Refused: false, Builds: builds, WarmDiskLoads: warmLoads}
	})
}

// runRow30MaskedOrCutWHONoOpinion enforces the rule that "this customer was
// never recorded" may ONLY be said when EVERY recorded WHO value of the shape
// can be read in full. A single masked or cut WHO value anywhere in the shape
// means the driver has no opinion and falls through to the way before, keeping
// every right answer that was served without the driver.
func runRow30MaskedOrCutWHONoOpinion(r testRunner, a Adapter, forms []string) {
	r.Helper()

	// Subtest 1: shape contains one masked WHO recording alongside clear ones.
	// Both a recorded-customer masked call (right before == right with driver)
	// and an unseen call MUST get no opinion from Half 1 (never fast-refused).
	forEachForm(r, forms, "Row30_MaskedOrCutWHOInShapeNoOpinion/one_masked_who_in_shape_preserves_right_before", func(sub testRunner, form string) Outcome {
		mClear1 := barePauseMock("m-r30-alice", "alice@example.com", uuidRec1)
		mMasked := barePauseMock("m-r30-masked", "fake-masked@example.com", uuidRec2)
		mMasked.Metadata = map[string]string{
			"keployPII":       "masked",
			"keployPIIFields": "email: " + a.fieldPath(form, "email"),
		}
		mClear3 := barePauseMock("m-r30-bob", "bob@example.com", uuidRec3)
		specs := []MockSpec{mClear1, mMasked, mClear3}
		built := a.buildMocks(sub, form, specs)

		// (a) Recorded customer whose WHO value was masked: without driver vs with driver.
		baseSc := defaultScenario("row30_masked_without", form, ScopeBetweenTests, OpWrite)
		baseSc.DisableWhoServe = true
		baseSc.Mocks = built
		baseSc.Specs = specs
		baseSc.Live = LiveSpec{
			Op: OpWrite,
			Body: map[string]any{
				"request_id": uuidLive1,
				"email":      "real-masked-cust@corp.com",
			},
		}
		baseOut := a.runScenario(sub, baseSc)

		withSc := baseSc
		withSc.Name = "row30_masked_with"
		withSc.DisableWhoServe = false
		withOut := a.runScenario(sub, withSc)
		if withOut.FastRefused || (withOut.Refused && !withOut.FallbackCalled) {
			sub.Fatalf("form=%s Row 30 shape with 1 masked WHO value must give no opinion (got fast-refused): out=%+v", form, withOut)
		}
		if baseOut.Served && !baseOut.Refused && (!withOut.Served || withOut.Refused) {
			sub.Fatalf("form=%s Row 30 masked customer served right WITHOUT driver (mock=%q) but lost WITH driver (out=%+v)",
				form, baseOut.ServedMockName, withOut)
		}

		// (b) Unseen email when the shape contains a masked WHO recording ->
		// driver must NOT claim "never recorded" (must fall back, no fast-refuse).
		unseenSc := defaultScenario("row30_masked_unseen", form, ScopeBetweenTests, OpWrite)
		unseenSc.Mocks = built
		unseenSc.Specs = specs
		unseenSc.Live = LiveSpec{
			Op: OpWrite,
			Body: map[string]any{
				"request_id": uuidLive2,
				"email":      "never-seen-30@unknown.test",
			},
		}
		unseenOut := a.runScenario(sub, unseenSc)
		if unseenOut.FastRefused || (unseenOut.Refused && !unseenOut.FallbackCalled) {
			sub.Fatalf("form=%s Row 30 shape with 1 masked WHO recording falsely claimed 'never recorded' on unseen email: out=%+v", form, unseenOut)
		}
		return withOut
	})

	// Subtest 2: shape contains one cut/truncated (>4 KiB) WHO value alongside
	// clear recordings -> driver has no opinion (never fast-refuses).
	forEachForm(r, forms, "Row30_MaskedOrCutWHOInShapeNoOpinion/one_cut_who_value_in_shape_no_opinion", func(sub testRunner, form string) Outcome {
		mClear := barePauseMock("m-r30-clear", "alice@example.com", uuidRec1)
		mCut := MockSpec{
			Name:        "m-r30-cut",
			Op:          OpWrite,
			Placement:   PlacementPresentPause,
			Lifetime:    models.LifetimeSession,
			BareReceipt: true,
			ResponseTag: "ok-r30-cut",
			Body: map[string]any{
				"request_id": uuidRec2,
				"email":      strings.Repeat("a", 4200) + "@cut.test",
			},
		}
		sc := defaultScenario("row30_cut_who", form, ScopeBetweenTests, OpWrite)
		sc.Specs = []MockSpec{mClear, mCut}
		sc.Live = LiveSpec{
			Op: OpWrite,
			Body: map[string]any{
				"request_id": uuidLive1,
				"email":      "stranger-cut-30@unknown.test",
			},
		}
		out := a.runScenario(sub, sc)
		if out.FastRefused || (out.Refused && !out.FallbackCalled) {
			sub.Fatalf("form=%s Row 30 shape with 1 cut (>4 KiB) WHO value falsely claimed 'never recorded': out=%+v", form, out)
		}
		return out
	})
}
