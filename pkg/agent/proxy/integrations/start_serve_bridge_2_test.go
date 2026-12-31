package integrations

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mocknoise"
	"go.keploy.io/server/v3/pkg/models"
)

func TestExtractStartWHOFromJSON_R2Hardening(t *testing.T) {
	// MarkedFields suppressing nested WHO child leaf (user.id),
	// PIIFieldsRaw-identified field (body.x), wildcard (*), or redacted non-WHO
	// placeholder (note="[REDACTED]") MUST fail closed (Complete=false).
	t.Run("marked_nested_who_user_id_fails_closed", func(t *testing.T) {
		raw := []byte(`{"order":{"id":"o-1"},"user":{"id":"u-alice"}}`)
		set := ExtractStartWHOFromJSON(raw, JSONWHOExtractOptions{
			MarkedFields: map[string]struct{}{"id": {}},
		})
		if set.Complete {
			t.Fatalf("MarkedFields suppressing user.id must fail closed, got %+v", set)
		}
	})

	t.Run("marked_pii_field_and_wildcard_fails_closed", func(t *testing.T) {
		raw := []byte(`{"x":"alice@start.test"}`)
		set := ExtractStartWHOFromJSON(raw, JSONWHOExtractOptions{
			PathPrefix:   "body",
			PIIFieldsRaw: "email: body.x",
			MarkedFields: map[string]struct{}{"*": {}},
		})
		if set.Complete {
			t.Fatalf("wildcard MarkedFields suppressing PIIFieldsRaw WHO must fail closed, got %+v", set)
		}
	})

	t.Run("marked_redacted_note_fails_closed", func(t *testing.T) {
		raw := []byte(`{"note":"[REDACTED]","email":"alice@start.test"}`)
		set := ExtractStartWHOFromJSON(raw, JSONWHOExtractOptions{
			MarkedFields: map[string]struct{}{"note": {}},
		})
		if set.Complete {
			t.Fatalf("redacted placeholder under MarkedFields must fail closed, got %+v", set)
		}
	})

	// PlaceMatcher-masked non-placeholder WHO fake must fail closed
	// even when caller leaves TreatPIIMaskedWHOAsMarked=false.
	t.Run("placematcher_masked_nonplaceholder_who_fails_closed", func(t *testing.T) {
		mMasked := &models.Mock{
			Name:  "m-masked",
			Kind:  models.HTTP,
			Noise: []string{"^fake-alice@example\\.com$"},
			Spec: models.MockSpec{
				Metadata: map[string]string{
					"keployPII":       "v1:test",
					"keployPIIFields": "email: email",
					"keployPIINoise":  "1",
				},
			},
		}
		rpm := mocknoise.NewRequestPlaceMatcher(mMasked)
		raw := []byte(`{"email":"fake-alice@example.com"}`)
		set := ExtractStartWHOFromJSON(raw, JSONWHOExtractOptions{
			PathPrefix:   "body",
			PlaceMatcher: rpm,
			PIIFieldsRaw: mMasked.Spec.Metadata["keployPIIFields"],
		})
		if set.Complete {
			t.Fatalf("PlaceMatcher-masked non-placeholder WHO fake must fail closed, got %+v", set)
		}
	})

	// Empty/whitespace raw MUST still check PlaceMatcher unclear and
	// malformed/truncated PIIFieldsRaw before returning Complete=true.
	t.Run("empty_raw_with_blanked_placematcher_or_truncated_pii_fails_closed", func(t *testing.T) {
		mBlank := &models.Mock{
			Name: "m-blank",
			Kind: models.HTTP,
			Spec: models.MockSpec{Metadata: map[string]string{"keployPII": "blanked"}},
		}
		extra := mocknoise.StartWHOPlace{Path: "conn.db", Value: "app_db"}
		if set := ExtractStartWHOFromJSON(nil, JSONWHOExtractOptions{
			PlaceMatcher: mocknoise.NewRequestPlaceMatcher(mBlank),
		}, extra); set.Complete {
			t.Fatalf("empty raw with blanked PlaceMatcher must fail closed, got %+v", set)
		}
		if set := ExtractStartWHOFromJSON([]byte("   "), JSONWHOExtractOptions{
			PIIFieldsRaw: "email: body.email, and 3 more",
		}, extra); set.Complete {
			t.Fatalf("whitespace raw with truncated PIIFieldsRaw must fail closed, got %+v", set)
		}
	})

	// Duplicate empty key, case/whitespace dup keys with null/empty, duplicate
	// keys inside inner JSON envelope, and >4MiB / >32768 token caps.
	t.Run("duplicate_empty_case_inner_and_oversized_caps", func(t *testing.T) {
		cases := []struct {
			name string
			raw  []byte
		}{
			{
				name: "duplicate_empty_key",
				raw:  []byte(`{"":"a","":"b"}`),
			},
			{
				name: "case_dup_key_with_null",
				raw:  []byte(`{"email":"alice@start.test","EMAIL":null}`),
			},
			{
				name: "whitespace_dup_key_with_empty",
				raw:  []byte(`{"email":"alice@start.test"," email ":""}`),
			},
			{
				name: "inner_raw_body_dup_key",
				raw:  []byte(`{"raw_body":"{\"email\":\"alice@start.test\",\"email\":null}"}`),
			},
			{
				name: "oversized_over_4mib",
				raw:  append([]byte(`{"email":"alice@start.test","pad":"`), append(bytes.Repeat([]byte("a"), 4<<20), []byte(`"}`)...)...),
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				if set := ExtractStartWHOFromJSON(tc.raw, JSONWHOExtractOptions{}); set.Complete {
					t.Fatalf("%s must fail closed, got %+v", tc.name, set)
				}
			})
		}

		// High token count (>32768 tokens inside <4MiB body) must fail closed fast.
		var bigArr strings.Builder
		bigArr.WriteByte('[')
		for i := 0; i < 34000; i++ {
			if i > 0 {
				bigArr.WriteByte(',')
			}
			bigArr.WriteByte('1')
		}
		bigArr.WriteByte(']')
		if set := ExtractStartWHOFromJSON([]byte(bigArr.String()), JSONWHOExtractOptions{}); set.Complete {
			t.Fatalf("high-token JSON array must fail closed, got %+v", set)
		}
	})

	// Invalid extra or duplicate path between JSON and extra fails closed.
	t.Run("invalid_or_colliding_extra_fails_closed", func(t *testing.T) {
		if set := ExtractStartWHOFromJSON(nil, JSONWHOExtractOptions{}, mocknoise.StartWHOPlace{
			Path:  "hdr.auth",
			Value: "bad\x00val",
		}); set.Complete {
			t.Fatalf("NUL in extra place must fail closed, got %+v", set)
		}
		if set := ExtractStartWHOFromJSON([]byte(`{"email":"alice@start.test"}`), JSONWHOExtractOptions{}, mocknoise.StartWHOPlace{
			Path:  "email",
			Value: "bob@start.test",
		}); set.Complete {
			t.Fatalf("colliding extra path with JSON WHO must fail closed, got %+v", set)
		}
	})

	// Repeated JSON array element paths (e.g. filters:[{field,value},{field,value}])
	// must NOT fail closed as duplicate paths; ExtractStartWHOFromJSON must
	// return Complete=true with disambiguated ordered paths while still
	// rejecting duplicate object keys and extra-path collisions.
	t.Run("repeated_array_item_paths_disambiguated_and_complete", func(t *testing.T) {
		raw := []byte(`{"filters":[{"field":"customer_id","value":"alice@start.test"},{"field":"status","value":"open"}]}`)
		set := ExtractStartWHOFromJSON(raw, JSONWHOExtractOptions{})
		if !set.Complete {
			t.Fatalf("valid JSON array with repeated item paths returned Complete=false: %+v", set)
		}
		if len(set.Places) < 2 {
			t.Fatalf("expected >=2 extracted WHO places from filters array, got %+v", set.Places)
		}
		seen := make(map[string]string, len(set.Places))
		for _, p := range set.Places {
			if _, dup := seen[p.Path]; dup {
				t.Fatalf("duplicate path %q in disambiguated places: %+v", p.Path, set.Places)
			}
			seen[p.Path] = p.Value
		}
		// Different customer in the same array shape produces distinct disambiguated values.
		rawDiff := []byte(`{"filters":[{"field":"customer_id","value":"bob@start.test"},{"field":"status","value":"open"}]}`)
		setDiff := ExtractStartWHOFromJSON(rawDiff, JSONWHOExtractOptions{})
		if !setDiff.Complete {
			t.Fatalf("valid JSON array (bob) returned Complete=false: %+v", setDiff)
		}
		foundDiff := false
		for _, p := range setDiff.Places {
			if prev, ok := seen[p.Path]; ok && prev != p.Value {
				foundDiff = true
				break
			}
		}
		if !foundDiff {
			t.Fatalf("expected differing value between alice and bob in filters array: alice=%+v bob=%+v", set.Places, setDiff.Places)
		}
	})

	// Synchronous same-generation WhenRestaged callback must not spin and must
	// keep a live StartServeIndex open (not closed), while gen==0 closes it.
	t.Run("sync_same_gen_callback_no_spin_and_keeps_live_index", func(t *testing.T) {
		db := &syncCallbackMockDB{
			appStartIndexTestDb: newAppStartIndexTestDb(1, nil),
			fireSync:            true,
		}
		idx := StartServeIndexFor(db, models.HTTP)
		if idx == nil {
			t.Fatal("StartServeIndexFor returned nil")
		}
		if db.whenRestagedCalls != 1 {
			t.Fatalf("WhenRestaged called %d times, want 1 (must not spin on sync same-gen callback)", db.whenRestagedCalls)
		}
		// Returned index must remain live (not falsely closed): a subsequent
		// DoShapeOnce call must still execute cleanly.
		ran := false
		if err := idx.DoShapeOnce(context.Background(), "shape-live", func(context.Context) error {
			ran = true
			return nil
		}); err != nil || !ran {
			t.Fatalf("live index became unusable after sync same-gen callback: ran=%v err=%v", ran, err)
		}
		// Calling StartServeIndexFor again must return the same live idx (not nil/recreated)
		// and re-arm WhenRestaged cleanly.
		db.fireSync = false
		if got2 := StartServeIndexFor(db, models.HTTP); got2 != idx {
			t.Fatalf("StartServeIndexFor recreated idx after sync same-gen callback (live idx was closed/nilled)")
		}
		// When the store closes (gen becomes 0) and fires WhenRestaged, the
		// holder closes and drops its cached index without re-arming.
		before := db.whenRestagedCalls
		db.mu.Lock()
		db.setGen = 0
		db.mu.Unlock()
		if db.lastCB == nil {
			t.Fatal("expected WhenRestaged callback to be armed")
		}
		db.lastCB()
		if db.whenRestagedCalls != before {
			t.Fatalf("closed store (gen=0) re-armed WhenRestaged: before=%d after=%d", before, db.whenRestagedCalls)
		}
	})
}

type syncCallbackMockDB struct {
	*appStartIndexTestDb
	fireSync          bool
	whenRestagedCalls int
	lastCB            func()
}

func (d *syncCallbackMockDB) WhenRestaged(_ any, cb func()) {
	d.whenRestagedCalls++
	d.lastCB = cb
	if d.fireSync && cb != nil {
		cb()
	}
}

func TestJSONBodiesStartEqual(t *testing.T) {
	recAt := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	now := time.Date(2026, 12, 31, 0, 45, 0, 0, time.UTC)

	// Equal JSON with reordered keys and equivalent numeric forms must match.
	if !JSONBodiesStartEqual(
		[]byte(`{"b":1,"a":"alpha","nested":{"ok":true,"empty":null,"arr":[1,2.0]}}`),
		[]byte(`{"a":"alpha","b":1.0,"nested":{"arr":[1.0,2],"empty":null,"ok":true}}`),
		JSONBodyStartEqualOptions{},
	) {
		t.Fatal("reordered structurally equal JSON bodies must match")
	}

	// Equal means equal: digit skeletons (customer1 vs customer2), pure digits
	// (100 vs 999999), 64-bit snowflake integers, cross-type string/number,
	// short alnum, low-entropy UUIDs, zero timestamps, duplicate keys, invalid
	// UTF-8, embedded NUL, and trailing garbage MUST ALL be rejected even when
	// dynamic UUID/timestamp opts are enabled.
	fullDynOpts := JSONBodyStartEqualOptions{
		AllowDynamicUUID:      true,
		AllowDynamicTimestamp: true,
		RecordedAt:            recAt,
		Now:                   now,
	}
	rejectCases := []struct {
		name string
		rec  []byte
		live []byte
		opts JSONBodyStartEqualOptions
	}{
		{
			name: "digit_skeleton_customer1_vs_customer2",
			rec:  []byte(`{"customer":"customer1","op":"sync"}`),
			live: []byte(`{"customer":"customer2","op":"sync"}`),
			opts: fullDynOpts,
		},
		{
			name: "pure_digits_string_100_vs_999999",
			rec:  []byte(`{"amount":"100"}`),
			live: []byte(`{"amount":"999999"}`),
			opts: fullDynOpts,
		},
		{
			name: "pure_digits_number_100_vs_999999",
			rec:  []byte(`{"amount":100}`),
			live: []byte(`{"amount":999999}`),
			opts: fullDynOpts,
		},
		{
			name: "64bit_integer_precision",
			rec:  []byte(`{"id":9007199254740992}`),
			live: []byte(`{"id":9007199254740993}`),
			opts: fullDynOpts,
		},
		{
			name: "cross_type_string_vs_number",
			rec:  []byte(`{"amount":"100"}`),
			live: []byte(`{"amount":100}`),
			opts: fullDynOpts,
		},
		{
			name: "word_alpha_vs_beta",
			rec:  []byte(`{"tenant":"alpha"}`),
			live: []byte(`{"tenant":"beta"}`),
			opts: fullDynOpts,
		},
		{
			name: "short_alnum_a1b2_vs_c3d4",
			rec:  []byte(`{"code":"a1b2"}`),
			live: []byte(`{"code":"c3d4"}`),
			opts: fullDynOpts,
		},
		{
			name: "low_entropy_synthetic_uuids",
			rec:  []byte(`{"req":"00000000-0000-0000-0000-000000000001"}`),
			live: []byte(`{"req":"00000000-0000-0000-0000-000000000002"}`),
			opts: fullDynOpts,
		},
		{
			name: "zero_time_timestamp_rejected",
			rec:  []byte(`{"at":"2026-12-30T10:00:00Z"}`),
			live: []byte(`{"at":"2026-12-31T00:45:00Z"}`),
			opts: JSONBodyStartEqualOptions{AllowDynamicTimestamp: true},
		},
		{
			name: "duplicate_object_key_fails_closed",
			rec:  []byte(`{"id":"alpha","id":"alpha"}`),
			live: []byte(`{"id":"alpha"}`),
			opts: fullDynOpts,
		},
		{
			name: "invalid_utf8_fails_closed",
			rec:  []byte("{\"id\":\"\xff\"}"),
			live: []byte("{\"id\":\"\xff\"}"),
			opts: fullDynOpts,
		},
		{
			name: "nul_byte_fails_closed",
			rec:  []byte("{\"id\":\"a\x00b\"}"),
			live: []byte("{\"id\":\"a\x00b\"}"),
			opts: fullDynOpts,
		},
		{
			name: "trailing_garbage_fails_closed",
			rec:  []byte(`{"id":"alpha"} trailing`),
			live: []byte(`{"id":"alpha"}`),
			opts: fullDynOpts,
		},
		{
			name: "uuid_rejected_under_strict_default",
			rec:  []byte(`{"req":"f47ac10b-58cc-4372-a567-0e02b2c3d479"}`),
			live: []byte(`{"req":"9b1deb4d-3b7d-4bad-9bdd-2b0d7b3dcb6d"}`),
			opts: JSONBodyStartEqualOptions{},
		},
	}
	for _, tc := range rejectCases {
		t.Run("reject/"+tc.name, func(t *testing.T) {
			if JSONBodiesStartEqual(tc.rec, tc.live, tc.opts) {
				t.Fatalf("%s must return false", tc.name)
			}
		})
	}

	// Positive opt-in controls: high-entropy UUIDs, real non-zero timestamps,
	// and caller-declared IgnorePaths.
	if !JSONBodiesStartEqual(
		[]byte(`{"op":"sync","req":"f47ac10b-58cc-4372-a567-0e02b2c3d479","at":"2026-12-30T10:00:00Z"}`),
		[]byte(`{"op":"sync","req":"9b1deb4d-3b7d-4bad-9bdd-2b0d7b3dcb6d","at":"2026-12-31T00:45:00Z"}`),
		fullDynOpts,
	) {
		t.Fatal("high-entropy UUID + real RecordedAt/Now timestamp must match when opted in")
	}
	if !JSONBodiesStartEqual(
		[]byte(`{"op":"sync","meta":{"seq":1}}`),
		[]byte(`{"op":"sync","meta":{"seq":2}}`),
		JSONBodyStartEqualOptions{IgnorePaths: map[string]struct{}{"meta.seq": {}}},
	) {
		t.Fatal("explicitly ignored path must be skipped")
	}
}

func TestStartServe_RepeatedArrayWHOOrderAndMultiplicity(t *testing.T) {
	extract := func(raw string) mocknoise.StartWHOSet {
		t.Helper()
		set := ExtractStartWHOFromJSON([]byte(raw), JSONWHOExtractOptions{})
		if !set.Complete {
			t.Fatalf("expected Complete=true for %s, got %+v", raw, set)
		}
		return set
	}

	// Verify exact StartServe WHO agreement rejects every duplicate-value swap,
	// multiplicity mismatch, and length mismatch in repeated [] JSON arrays.
	mismatchCases := []struct {
		name string
		rec  string
		live string
	}{
		{
			name: "order_swap_with_repeat_3v3",
			rec:  `{"items":[{"email":"alice@x"},{"email":"bob@x"},{"email":"alice@x"}]}`,
			live: `{"items":[{"email":"alice@x"},{"email":"alice@x"},{"email":"bob@x"}]}`,
		},
		{
			name: "different_multiplicity_3v3",
			rec:  `{"items":[{"email":"alice@x"},{"email":"alice@x"},{"email":"bob@x"}]}`,
			live: `{"items":[{"email":"alice@x"},{"email":"bob@x"},{"email":"bob@x"}]}`,
		},
		{
			name: "different_length_2v1",
			rec:  `{"items":[{"email":"alice@x"},{"email":"alice@x"}]}`,
			live: `{"items":[{"email":"alice@x"}]}`,
		},
		{
			name: "filters_pair_different_multiplicity",
			rec:  `{"filters":[{"field":"customer_id","value":"alice@x"},{"field":"customer_id","value":"alice@x"},{"field":"customer_id","value":"bob@x"}]}`,
			live: `{"filters":[{"field":"customer_id","value":"alice@x"},{"field":"customer_id","value":"bob@x"},{"field":"customer_id","value":"bob@x"}]}`,
		},
		{
			name: "filters_pair_order_swap_with_repeat",
			rec:  `{"filters":[{"field":"customer_id","value":"alice@x"},{"field":"customer_id","value":"bob@x"},{"field":"customer_id","value":"alice@x"}]}`,
			live: `{"filters":[{"field":"customer_id","value":"alice@x"},{"field":"customer_id","value":"alice@x"},{"field":"customer_id","value":"bob@x"}]}`,
		},
	}

	for _, tc := range mismatchCases {
		t.Run(tc.name, func(t *testing.T) {
			recWHO := extract(tc.rec)
			liveWHO := extract(tc.live)
			idx := mocknoise.NewStartServeIndex()
			defer idx.Close()
			recMock := &models.Mock{Name: "m-rec"}
			res, err := mocknoise.StartServe(context.Background(), idx, mocknoise.StartServeSpec{
				ShapeKey: "arr-who",
				Keys:     []string{"k:1"},
				LiveWHO:  liveWHO,
				RangeByKey: func(_ string, visit func(string, func() (*models.Mock, error)) bool) (bool, error) {
					visit("m-rec", func() (*models.Mock, error) { return recMock, nil })
					return true, nil
				},
				LoadByName: func(_ string) (*models.Mock, error) { return recMock, nil },
				RecWHO:     func(_ *models.Mock) mocknoise.StartWHOSet { return recWHO },
				Same:       func(_ *models.Mock) bool { return true },
				Claim:      func(rec *models.Mock) (*models.Mock, bool, error) { return rec, true, nil },
			})
			if err != nil {
				t.Fatalf("unexpected err: %v", err)
			}
			if res.Hit || res.Mock != nil {
				t.Fatalf("mismatched repeated-array WHO must NEVER hit: rec=%+v live=%+v res=%+v", recWHO, liveWHO, res)
			}
		})
	}

	t.Run("identical_repeated_array_hits", func(t *testing.T) {
		raw := `{"items":[{"email":"alice@x"},{"email":"alice@x"},{"email":"bob@x"}]}`
		recWHO := extract(raw)
		liveWHO := extract(raw)
		if len(recWHO.Places) != 3 {
			t.Fatalf("expected 3 places preserving repeats, got %+v", recWHO.Places)
		}
		idx := mocknoise.NewStartServeIndex()
		defer idx.Close()
		recMock := &models.Mock{Name: "m-same"}
		res, err := mocknoise.StartServe(context.Background(), idx, mocknoise.StartServeSpec{
			ShapeKey: "arr-who-same",
			Keys:     []string{"k:1"},
			LiveWHO:  liveWHO,
			RangeByKey: func(_ string, visit func(string, func() (*models.Mock, error)) bool) (bool, error) {
				visit("m-same", func() (*models.Mock, error) { return recMock, nil })
				return true, nil
			},
			LoadByName: func(_ string) (*models.Mock, error) { return recMock, nil },
			RecWHO:     func(_ *models.Mock) mocknoise.StartWHOSet { return recWHO },
			Same:       func(_ *models.Mock) bool { return true },
			Claim:      func(rec *models.Mock) (*models.Mock, bool, error) { return rec, true, nil },
		})
		if err != nil || !res.Hit || res.Mock != recMock {
			t.Fatalf("identical repeated-array WHO must hit: res=%+v err=%v", res, err)
		}
	})
}

func TestJSONBodiesStartEqual_NumbersCanonicalAnd40CharTextLimit(t *testing.T) {
	opts := JSONBodyStartEqualOptions{}

	cases := []struct {
		name string
		rec  string
		live string
		want bool
	}{
		{"sci_1e1000000_equal", `{"n":1e1000000}`, `{"n":1.0e1000000}`, true},
		{"sci_1e1000001_equal", `{"n":1e1000001}`, `{"n":1.0e1000001}`, true},
		{"sci_neg_exp_equal", `{"n":1e-1000000}`, `{"n":1.0e-1000000}`, true},
		{"sci_plus_exp_equal", `{"n":1e+1000000}`, `{"n":10e999999}`, true},
		{"neg_zero_equal", `{"n":-0}`, `{"n":0}`, true},
		{"zero_variants_equal", `{"n":-0.0e999999}`, `{"n":0.000}`, true},
		{"decimal_scale_equal", `{"n":1.50}`, `{"n":15e-1}`, true},
		{"int64_boundary_diff", `{"n":9223372036854775807}`, `{"n":9223372036854775808}`, false},
		{"snowflake_64bit_diff", `{"n":9007199254740993}`, `{"n":9007199254740992}`, false},
		{"over_40_chars_identical_text_equal", `{"n":12345678901234567890123456789012345678901}`, `{"n":12345678901234567890123456789012345678901}`, true},
		{"over_40_chars_different_text_false", `{"n":12345678901234567890123456789012345678901}`, `{"n":12345678901234567890123456789012345678901.0}`, false},
		{"huge_int64_overflow_exp_same_text", `{"n":1e9999999999999999999999}`, `{"n":1e9999999999999999999999}`, true},
		{"huge_int64_overflow_exp_diff_text", `{"n":1e9999999999999999999999}`, `{"n":1.0e9999999999999999999999}`, false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := JSONBodiesStartEqual([]byte(tc.rec), []byte(tc.live), opts)
			if got != tc.want {
				t.Fatalf("JSONBodiesStartEqual(%s, %s) = %v, want %v", tc.rec, tc.live, got, tc.want)
			}
		})
	}

	// Adversarial amplification payload (32,766 copies of 1e1000000 vs 1.0e1000000)
	// must complete in milliseconds with zero big.Rat amplification.
	t.Run("adversarial_32766_huge_exponents_fast", func(t *testing.T) {
		const n = 32766
		var rb, lb bytes.Buffer
		rb.Grow(n * 10)
		lb.Grow(n * 12)
		rb.WriteByte('[')
		lb.WriteByte('[')
		for i := 0; i < n; i++ {
			if i > 0 {
				rb.WriteByte(',')
				lb.WriteByte(',')
			}
			rb.WriteString("1e1000000")
			lb.WriteString("1.0e1000000")
		}
		rb.WriteByte(']')
		lb.WriteByte(']')
		start := time.Now()
		if !JSONBodiesStartEqual(rb.Bytes(), lb.Bytes(), opts) {
			t.Fatal("expected equal 32,766-element exponent arrays")
		}
		if elapsed := time.Since(start); elapsed > 2*time.Second {
			t.Fatalf("32,766 huge-exponent compare took %v (want <2s, no big.Rat DoS)", elapsed)
		}
	})
}
