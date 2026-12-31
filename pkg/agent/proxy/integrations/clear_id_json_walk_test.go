package integrations

import (
	"bytes"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
)

func TestAppendJSONClearIDEntries_Deterministic_100Rounds(t *testing.T) {
	const rounds = 100

	// Exercise all customer identifier forms (bare word, digit-ending, short
	// alnum, UUID), large 64-bit integer precision, nested objects, empty keys,
	// 2D arrays, and >64-item arrays.
	var bigArr strings.Builder
	bigArr.WriteByte('[')
	for i := 0; i < 70; i++ {
		if i > 0 {
			bigArr.WriteByte(',')
		}
		fmt.Fprintf(&bigArr, `{"z":%d,"a":"customer%d"}`, i, i)
	}
	bigArr.WriteByte(']')

	payload := []byte(`{
		"z_ts": "2026-12-30T10:00:11Z",
		"job": "7c9e6679-7425-40de-944b-e07fc1f90ae7",
		"done": 10042,
		"big_id": 9876543210987654321,
		"cust_word": "alpha",
		"cust_digit": "customer1",
		"cust_code": "a1b2",
		"active": true,
		"deleted": false,
		"empty_val": "",
		"": "empty-key-val",
		"nullable": null,
		"spaced": "  padded-id  ",
		"meta": {"zeta": "v3", "alpha": "v1", "mid": "v2", "beta": "v4", "nested": {"d1": {"d2": {"d3": "deep"}}}},
		"items": ` + bigArr.String() + `,
		"matrix": [["x1", "x2"], ["y1", "y2"]]
	}`)

	profiles := []struct {
		name   string
		prefix string
		opts   ClearIDJSONWalkOptions
	}{
		{
			name:   "key_value_store",
			prefix: "body",
			opts: ClearIDJSONWalkOptions{
				MaxDepth:      8,
				MaxArrayItems: 64,
				SkipEmptyKeys: true,
			},
		},
		{
			name:   "generic_depth4",
			prefix: "body",
			opts: ClearIDJSONWalkOptions{
				MaxDepth:      4,
				MaxArrayItems: 64,
			},
		},
		{
			name:   "http_array_truncate_64",
			prefix: "body",
			opts: ClearIDJSONWalkOptions{
				MaxDepth:                4,
				MaxArrayItems:           64,
				OverflowOnArrayTruncate: true,
			},
		},
		{
			name:   "node_budget_collapsed_arrays",
			prefix: "",
			opts: ClearIDJSONWalkOptions{
				MaxDepth:                  -1,
				MaxNodes:                  16,
				OverflowOnNodeCap:         true,
				SkipEmptyPath:             true,
				CollapseNestedArraySuffix: true,
				TrimValues:                true,
			},
		},
		{
			name:   "entry_budget_with_null_and_filter",
			prefix: "arg1",
			opts: ClearIDJSONWalkOptions{
				MaxDepth:        64,
				MaxEntries:      12,
				OverflowOnDepth: true,
				TrimValues:      true,
				IncludeNull:     true,
				SkipValue: func(_, val string) bool {
					return strings.HasPrefix(val, "2026-")
				},
			},
		},
	}

	for _, tc := range profiles {
		t.Run(tc.name, func(t *testing.T) {
			want, wantDec, wantComp := DecodeAndAppendJSONClearIDEntries(nil, tc.prefix, payload, tc.opts)
			if !wantDec {
				t.Fatalf("expected valid JSON decode")
			}
			if len(want) == 0 {
				t.Fatalf("expected non-empty extracted entries")
			}
			wantHash := hashClearIDEntries(want)

			// Also verify AppendJSONClearIDEntries over decoded map[string]any stays deterministic.
			dec := json.NewDecoder(bytes.NewReader(payload))
			dec.UseNumber()
			var parsedMap any
			if err := dec.Decode(&parsedMap); err != nil {
				t.Fatalf("decode map: %v", err)
			}
			wantMap, wantMapComp := AppendJSONClearIDEntries(nil, tc.prefix, parsedMap, tc.opts)
			if !reflect.DeepEqual(wantMap, want) || wantMapComp != wantComp {
				t.Fatalf("DecodeAndAppend vs Append(map) mismatch on unique-key payload")
			}

			for r := 0; r < rounds; r++ {
				got, gotDec, gotComp := DecodeAndAppendJSONClearIDEntries(nil, tc.prefix, payload, tc.opts)
				if !gotDec || gotComp != wantComp {
					t.Fatalf("round %d: decoded=%v complete=%v want (%v,%v)", r, gotDec, gotComp, wantDec, wantComp)
				}
				if !reflect.DeepEqual(got, want) {
					t.Fatalf("round %d: DecodeAndAppend entries drifted", r)
				}
				if gotHash := hashClearIDEntries(got); gotHash != wantHash {
					t.Fatalf("round %d: hashClearIDEntries drifted: got %v want %v", r, gotHash, wantHash)
				}
				gotMap, gotMapComp := AppendJSONClearIDEntries(nil, tc.prefix, parsedMap, tc.opts)
				if gotMapComp != wantMapComp || !reflect.DeepEqual(gotMap, wantMap) {
					t.Fatalf("round %d: AppendJSONClearIDEntries(map) drifted", r)
				}
			}
		})
	}
}

func TestAppendJSONClearIDEntries_RealOpenOwnCacheAndVerdict_100Rounds(t *testing.T) {
	const rounds = 100

	t0 := time.Now().UTC().Add(-24 * time.Hour).Truncate(time.Second)
	recTS := func(d time.Duration) string { return t0.Add(d).Format(time.RFC3339) }
	liveTS := t0.Add(24 * time.Hour).Format(time.RFC3339)
	mkMock := func(name string, body string, at time.Time) *models.Mock {
		return &models.Mock{
			Name: name,
			Kind: models.HTTP,
			Spec: models.MockSpec{
				ReqTimestampMock: at,
				HTTPReq: &models.HTTPReq{
					Method: models.Method("POST"),
					URL:    "http://app.local/orders/state",
					Body:   body,
				},
			},
		}
	}

	customerForms := []struct {
		name  string
		recA  string
		recB  string
		liveX string
	}{
		{name: "bare_word", recA: "alpha", recB: "beta", liveX: "gamma"},
		{name: "digit_ending", recA: "customer1", recB: "customer2", liveX: "customer9"},
		{name: "short_alnum", recA: "a1b2", recB: "c3d4", liveX: "e5f6"},
		{name: "prefixed_uuid", recA: "cust-7c9e6679-7425-40de-944b-e07fc1f90ae7", recB: "cust-9f1c2d3e-4b5a-4c6d-8e7f-0a1b2c3d4e5f", liveX: "cust-3a4b5c6d-7e8f-4a9b-8c0d-1e2f3a4b5c6d"},
	}

	walkOpts := ClearIDJSONWalkOptions{
		MaxDepth:      8,
		MaxArrayItems: 64,
		SkipEmptyKeys: true,
	}

	for _, cf := range customerForms {
		t.Run(cf.name, func(t *testing.T) {
			mP1 := mkMock("m-p1", fmt.Sprintf(`{"z_ts":%q,"customer_id":%q,"job":"7c9e6679-7425-40de-944b-e07fc1f90ae7","done":10001,"tenant":"acme"}`, recTS(5*time.Second), cf.recA), t0.Add(5*time.Second))
			mA1 := mkMock("m-a1", fmt.Sprintf(`{"z_ts":%q,"customer_id":%q,"job":"7c9e6679-7425-40de-944b-e07fc1f90ae7","done":10002,"tenant":"acme"}`, recTS(11*time.Second), cf.recA), t0.Add(11*time.Second))
			mA2 := mkMock("m-a2", fmt.Sprintf(`{"z_ts":%q,"customer_id":%q,"job":"7c9e6679-7425-40de-944b-e07fc1f90ae7","done":10003,"tenant":"acme"}`, recTS(12*time.Second), cf.recA), t0.Add(12*time.Second))
			mB1 := mkMock("m-b1", fmt.Sprintf(`{"z_ts":%q,"customer_id":%q,"job":"7c9e6679-7425-40de-944b-e07fc1f90ae7","done":10004,"tenant":"acme"}`, recTS(13*time.Second), cf.recB), t0.Add(13*time.Second))
			ownMocks := []*models.Mock{mA1, mA2, mB1}
			allMocks := []*models.Mock{mP1, mA1, mA2, mB1}

			sched := models.NewWindowSchedule([]models.TestWindow{
				{TestCase: "test-1", Start: t0.Add(10 * time.Second), End: t0.Add(20 * time.Second)},
			})
			store := newRAMOnlyEmptyRangerStore(1, false, t0.Add(10*time.Second))
			store.restage(ownMocks, nil, []*models.Mock{mP1}, false, t0.Add(10*time.Second), sched)

			var extractCalls atomic.Int64
			sortedExtract := func(m *models.Mock) []ClearIDEntry {
				extractCalls.Add(1)
				if m == nil || m.Spec.HTTPReq == nil {
					return nil
				}
				ents, ok, _ := DecodeAndAppendJSONClearIDEntries(nil, "body", []byte(m.Spec.HTTPReq.Body), walkOpts)
				if !ok {
					return nil
				}
				return ents
			}

			allowEntries, okA, _ := DecodeAndAppendJSONClearIDEntries(nil, "body", []byte(fmt.Sprintf(`{"z_ts":%q,"customer_id":%q,"job":"7c9e6679-7425-40de-944b-e07fc1f90ae7","done":20001,"tenant":"acme"}`, liveTS, cf.recA)), walkOpts)
			refuseEntries, okR, _ := DecodeAndAppendJSONClearIDEntries(nil, "body", []byte(fmt.Sprintf(`{"z_ts":%q,"customer_id":%q,"job":"7c9e6679-7425-40de-944b-e07fc1f90ae7","done":20002,"tenant":"acme"}`, liveTS, cf.liveX)), walkOpts)
			if !okA || !okR {
				t.Fatalf("expected valid live JSON decode")
			}

			// First call populates openOwnShapesCache (both openOwn and inMem entries).
			r5First := NewLearnedMarkRule5Lookup(store, models.HTTP, allMocks, sortedExtract, nil, nil)
			if !r5First.MayServe(mA1, allowEntries) {
				t.Fatalf("initial call: expected known customer %q allowed", cf.recA)
			}
			if r5First.MayServe(mA1, refuseEntries) {
				t.Fatalf("initial call: expected unknown customer %q refused", cf.liveX)
			}

			cache := openOwnShapesCacheFor(store)
			if cache == nil {
				t.Fatalf("expected real openOwnShapesCache on store")
			}
			cache.mu.Lock()
			hasOpenOwn := cache.entry != nil
			inMemCount := len(cache.inMemEntries)
			cache.mu.Unlock()
			if !hasOpenOwn || inMemCount == 0 {
				t.Fatalf("expected populated real openOwnShapesCache (hasOpenOwn=%v inMemCount=%d)", hasOpenOwn, inMemCount)
			}

			// Every subsequent round must hit the real cache (1 probe extract + 1 candidate extract = 2 per lookup, never rebuilding all 4 mocks).
			callsAfterFirst := extractCalls.Load()
			for r := 0; r < rounds; r++ {
				before := extractCalls.Load()
				r5 := NewLearnedMarkRule5Lookup(store, models.HTTP, allMocks, sortedExtract, nil, nil)
				if !r5.MayServe(mA1, allowEntries) {
					t.Fatalf("round %d: expected known customer %q allowed", r, cf.recA)
				}
				if r5.MayServe(mA1, refuseEntries) {
					t.Fatalf("round %d: expected unknown customer %q refused", r, cf.liveX)
				}
				delta := extractCalls.Load() - before
				if delta > 2 {
					t.Fatalf("round %d: real openOwnShapesCache missed and rebuilt (extract delta=%d, want <=2)", r, delta)
				}
			}
			if totalWarm := extractCalls.Load() - callsAfterFirst; totalWarm > int64(rounds*2) {
				t.Fatalf("warm extract calls=%d > %d (cache churn)", totalWarm, rounds*2)
			}
		})
	}

	// RED control: prove an unsorted map[string]any walker misses the real
	// openOwnShapesCache and repeatedly rebuilds across 100 rounds.
	t.Run("red_control_unsorted_map_misses_real_cache", func(t *testing.T) {
		mP1 := mkMock("rc-p1", fmt.Sprintf(`{"z_ts":%q,"customer_id":"alpha","job":"7c9e6679-7425-40de-944b-e07fc1f90ae7","done":10001,"tenant":"acme"}`, recTS(5*time.Second)), t0.Add(5*time.Second))
		mA1 := mkMock("rc-a1", fmt.Sprintf(`{"z_ts":%q,"customer_id":"alpha","job":"7c9e6679-7425-40de-944b-e07fc1f90ae7","done":10002,"tenant":"acme"}`, recTS(11*time.Second)), t0.Add(11*time.Second))
		mA2 := mkMock("rc-a2", fmt.Sprintf(`{"z_ts":%q,"customer_id":"alpha","job":"7c9e6679-7425-40de-944b-e07fc1f90ae7","done":10003,"tenant":"acme"}`, recTS(12*time.Second)), t0.Add(12*time.Second))
		mB1 := mkMock("rc-b1", fmt.Sprintf(`{"z_ts":%q,"customer_id":"beta","job":"7c9e6679-7425-40de-944b-e07fc1f90ae7","done":10004,"tenant":"acme"}`, recTS(13*time.Second)), t0.Add(13*time.Second))
		ownMocks := []*models.Mock{mA1, mA2, mB1}
		allMocks := []*models.Mock{mP1, mA1, mA2, mB1}

		sched := models.NewWindowSchedule([]models.TestWindow{
			{TestCase: "test-1", Start: t0.Add(10 * time.Second), End: t0.Add(20 * time.Second)},
		})
		store := newRAMOnlyEmptyRangerStore(1, false, t0.Add(10*time.Second))
		store.restage(ownMocks, nil, []*models.Mock{mP1}, false, t0.Add(10*time.Second), sched)

		var unsortedCalls atomic.Int64
		unsortedExtract := func(m *models.Mock) []ClearIDEntry {
			unsortedCalls.Add(1)
			dec := json.NewDecoder(strings.NewReader(m.Spec.HTTPReq.Body))
			dec.UseNumber()
			var obj map[string]any
			if err := dec.Decode(&obj); err != nil {
				return nil
			}
			out := make([]ClearIDEntry, 0, len(obj))
			for k, v := range obj {
				switch tv := v.(type) {
				case string:
					out = append(out, ClearIDEntry{Field: "body." + k, Value: tv})
				case json.Number:
					out = append(out, ClearIDEntry{Field: "body." + k, Value: tv.String()})
				}
			}
			return out
		}
		refuseEntries, _, _ := DecodeAndAppendJSONClearIDEntries(nil, "body", []byte(fmt.Sprintf(`{"z_ts":%q,"customer_id":"gamma","job":"7c9e6679-7425-40de-944b-e07fc1f90ae7","done":20002,"tenant":"acme"}`, liveTS)), walkOpts)

		misses := 0
		for r := 0; r < rounds; r++ {
			before := unsortedCalls.Load()
			r5 := NewLearnedMarkRule5Lookup(store, models.HTTP, allMocks, unsortedExtract, nil, nil)
			_ = r5.MayServe(mA1, refuseEntries)
			if r > 0 && unsortedCalls.Load()-before > 2 {
				misses++
			}
		}
		if misses == 0 {
			t.Fatalf("expected unsorted map walker to miss real openOwnShapesCache across %d rounds", rounds)
		}
	})
}

func TestAppendJSONClearIDEntries_SecurityAndEdgeCases(t *testing.T) {
	t.Run("reject_trailing_concatenated_nul_and_invalid_utf8", func(t *testing.T) {
		sentinel := []ClearIDEntry{{Field: "keep", Value: "existing"}}
		badInputs := []struct {
			name string
			raw  []byte
		}{
			{name: "date_colon_suffix", raw: []byte("2026-12-30:cust-beta")},
			{name: "number_colon_suffix", raw: []byte("12345:cust-beta")},
			{name: "number_space_suffix", raw: []byte("12345 foo")},
			{name: "bool_pipe_suffix", raw: []byte("true|cust-beta")},
			{name: "object_pipe_suffix", raw: []byte(`{"id":"1"}|cust-beta`)},
			{name: "object_trailing_word", raw: []byte(`{"customer_id":"cust-101"} trailing`)},
			{name: "concatenated_objects", raw: []byte(`{"customer_id":"cust-101"}{"customer_id":"cust-999"}`)},
			{name: "ndjson_two_objects", raw: []byte("{\"id\":\"1\"}\n{\"customer_id\":\"cust-beta\"}")},
			{name: "nul_joined_objects", raw: []byte("{\"customer_id\":\"cust-101\"}\x00{\"customer_id\":\"cust-999\"}")},
			{name: "embedded_nul_in_string", raw: []byte("{\"customer_id\":\"a\x00b\"}")},
			{name: "invalid_utf8_80", raw: []byte("{\"customer_id\":\"cust-\x80\"}")},
			{name: "invalid_utf8_ff", raw: []byte("{\"customer_id\":\"cust-\xff\"}")},
			{name: "empty", raw: []byte("")},
			{name: "whitespace_only", raw: []byte("   \t\n  ")},
			{name: "truncated_object", raw: []byte(`{"customer_id":"cust-101"`)},
			{name: "extra_closing_brace", raw: []byte(`{"customer_id":"cust-101"}}`)},
		}
		for _, tc := range badInputs {
			got, dec, comp := DecodeAndAppendJSONClearIDEntries(append([]ClearIDEntry(nil), sentinel...), "body", tc.raw, ClearIDJSONWalkOptions{})
			if dec || !comp || !reflect.DeepEqual(got, sentinel) {
				t.Fatalf("%s: got=(%v, dec=%v, comp=%v), want (sentinel, false, true)", tc.name, got, dec, comp)
			}
		}
	})

	t.Run("duplicate_json_object_keys_preserved_100_rounds", func(t *testing.T) {
		raw := []byte(`{"z":"last","customer_id":"cust-999","a":"first","customer_id":"cust-101","nested":{"id":"alpha","id":"beta"}}`)
		want := []ClearIDEntry{
			{Field: "body.a", Value: "first"},
			{Field: "body.customer_id", Value: "cust-999"},
			{Field: "body.customer_id", Value: "cust-101"},
			{Field: "body.nested.id", Value: "alpha"},
			{Field: "body.nested.id", Value: "beta"},
			{Field: "body.z", Value: "last"},
		}
		for r := 0; r < 100; r++ {
			got, dec, comp := DecodeAndAppendJSONClearIDEntries(nil, "body", raw, ClearIDJSONWalkOptions{})
			if !dec || !comp || !reflect.DeepEqual(got, want) {
				t.Fatalf("round %d: got=(%v, dec=%v, comp=%v) want=(%v, true, true)", r, got, dec, comp, want)
			}
		}
	})

	t.Run("empty_keys_prefix_and_2d_array_paths", func(t *testing.T) {
		raw := []byte(`{"":"empty-key-val","b":"two","a":"one","m":[["x1"],["y1"]]}`)

		gotSkip, ok, comp := DecodeAndAppendJSONClearIDEntries(nil, "", raw, ClearIDJSONWalkOptions{
			SkipEmptyKeys: true,
		})
		if !ok || !comp {
			t.Fatalf("ok=%v comp=%v, want true,true", ok, comp)
		}
		wantSkip := []ClearIDEntry{
			{Field: "a", Value: "one"},
			{Field: "b", Value: "two"},
			{Field: "m[][]", Value: "x1"},
			{Field: "m[][]", Value: "y1"},
		}
		if !reflect.DeepEqual(gotSkip, wantSkip) {
			t.Fatalf("got %v, want %v", gotSkip, wantSkip)
		}

		gotCollapsed, okC, compC := DecodeAndAppendJSONClearIDEntries(nil, "", []byte(`[["x1"],["y1"]]`), ClearIDJSONWalkOptions{
			SkipEmptyPath:             true,
			CollapseNestedArraySuffix: true,
		})
		if !okC || !compC || len(gotCollapsed) != 0 {
			t.Fatalf("root 2D collapsed+SkipEmptyPath got=(%v,%v,%v), want ([],true,true)", gotCollapsed, okC, compC)
		}

		gotKeep, okK, compK := DecodeAndAppendJSONClearIDEntries(nil, "body", []byte(`{"":"empty-key-val","b":"two","a":"one"}`), ClearIDJSONWalkOptions{
			SkipEmptyKeys: false,
		})
		if !okK || !compK {
			t.Fatalf("ok=%v comp=%v, want true,true", okK, compK)
		}
		wantKeep := []ClearIDEntry{
			{Field: "body.", Value: "empty-key-val"},
			{Field: "body.a", Value: "one"},
			{Field: "body.b", Value: "two"},
		}
		if !reflect.DeepEqual(gotKeep, wantKeep) {
			t.Fatalf("got %v, want %v", gotKeep, wantKeep)
		}
	})

	t.Run("numbers_64bit_and_float64_and_nil", func(t *testing.T) {
		gotInt, okI, compI := DecodeAndAppendJSONClearIDEntries(nil, "body", []byte(`{"a":9876543210987654321,"b":9007199254740993}`), ClearIDJSONWalkOptions{})
		wantInt := []ClearIDEntry{
			{Field: "body.a", Value: "9876543210987654321"},
			{Field: "body.b", Value: "9007199254740993"},
		}
		if !okI || !compI || !reflect.DeepEqual(gotInt, wantInt) {
			t.Fatalf("64-bit ints got=(%v,%v,%v) want=(%v,true,true)", gotInt, okI, compI, wantInt)
		}

		var parsed any
		if err := json.Unmarshal([]byte(`{"f1":1234567.0,"f2":10000001.0,"num":12.5,"flag":true}`), &parsed); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		gotF, compF := AppendJSONClearIDEntries(nil, "body", parsed, ClearIDJSONWalkOptions{})
		wantF := []ClearIDEntry{
			{Field: "body.f1", Value: "1.234567e+06"},
			{Field: "body.f2", Value: "1.0000001e+07"},
			{Field: "body.flag", Value: "true"},
			{Field: "body.num", Value: "12.5"},
		}
		if !compF || !reflect.DeepEqual(gotF, wantF) {
			t.Fatalf("float64 got=(%v,%v) want=(%v,true)", gotF, compF, wantF)
		}

		nilGot, nilComp := AppendJSONClearIDEntries(nil, "body", nil, ClearIDJSONWalkOptions{IncludeNull: true})
		if !nilComp || !reflect.DeepEqual(nilGot, []ClearIDEntry{{Field: "body", Value: "null"}}) {
			t.Fatalf("nil IncludeNull got=(%v,%v)", nilGot, nilComp)
		}
	})

	t.Run("caps_overflow_skipvalue_and_deep_nesting", func(t *testing.T) {
		// MaxEntries is checked AFTER SkipValue / empty / nil filtering.
		gotSkipMax, okSM, compSM := DecodeAndAppendJSONClearIDEntries(
			nil,
			"body",
			[]byte(`{"a":"1","b":"2","c":"","d":null,"e":{},"f":"2026-12-30T10:00:00Z"}`),
			ClearIDJSONWalkOptions{
				MaxEntries: 2,
				SkipValue: func(_, val string) bool {
					return strings.HasPrefix(val, "2026-")
				},
			},
		)
		if !okSM || !compSM || len(gotSkipMax) != 2 {
			t.Fatalf("MaxEntries after SkipValue/empty/nil got=(%v,%v,%v), want (len=2,true,true)", gotSkipMax, okSM, compSM)
		}

		// Non-empty pre-existing out counts toward MaxEntries.
		pre := []ClearIDEntry{{Field: "key", Value: "k1"}}
		gotPre, _, compPre := DecodeAndAppendJSONClearIDEntries(pre, "body", []byte(`{"a":"1","b":"2"}`), ClearIDJSONWalkOptions{MaxEntries: 2})
		if compPre || len(gotPre) != 2 || gotPre[0].Field != "key" || gotPre[1].Field != "body.a" {
			t.Fatalf("pre-existing out MaxEntries got=(%v,%v), want ([key,body.a],false)", gotPre, compPre)
		}

		// Depth cap silent vs OverflowOnDepth.
		nested := []byte(`{"a":{"b":{"c":"deep"}}}`)
		gotSilent, okS, compSilent := DecodeAndAppendJSONClearIDEntries(nil, "body", nested, ClearIDJSONWalkOptions{
			MaxDepth:        2,
			OverflowOnDepth: false,
		})
		if !okS || !compSilent || len(gotSilent) != 0 {
			t.Fatalf("depth silent got=(%v,%v,%v), want ([],true,true)", gotSilent, okS, compSilent)
		}
		_, _, compOverflow := DecodeAndAppendJSONClearIDEntries(nil, "body", nested, ClearIDJSONWalkOptions{
			MaxDepth:        2,
			OverflowOnDepth: true,
		})
		if compOverflow {
			t.Fatalf("expected complete=false on OverflowOnDepth")
		}

		// Array truncate silent vs OverflowOnArrayTruncate.
		arr := []byte(`{"xs":["v1","v2","v3"]}`)
		gotArrSilent, _, compArrSilent := DecodeAndAppendJSONClearIDEntries(nil, "body", arr, ClearIDJSONWalkOptions{
			MaxArrayItems:           2,
			OverflowOnArrayTruncate: false,
		})
		if !compArrSilent || len(gotArrSilent) != 2 {
			t.Fatalf("array silent got=(%v,%v), want (len=2,true)", gotArrSilent, compArrSilent)
		}
		gotArrOV, _, compArrOV := DecodeAndAppendJSONClearIDEntries(nil, "body", arr, ClearIDJSONWalkOptions{
			MaxArrayItems:           2,
			OverflowOnArrayTruncate: true,
		})
		if compArrOV || len(gotArrOV) != 2 {
			t.Fatalf("array overflow got=(%v,%v), want (len=2,false)", gotArrOV, compArrOV)
		}

		// Node cap silent vs OverflowOnNodeCap.
		gotNodeSilent, _, compNodeSilent := DecodeAndAppendJSONClearIDEntries(nil, "body", []byte(`{"a":"1","b":"2","c":"3"}`), ClearIDJSONWalkOptions{
			MaxNodes:          2,
			OverflowOnNodeCap: false,
		})
		if !compNodeSilent || len(gotNodeSilent) != 1 {
			t.Fatalf("node cap silent got=(%v,%v), want (len=1,true)", gotNodeSilent, compNodeSilent)
		}
		gotNodeOV, _, compNodeOV := DecodeAndAppendJSONClearIDEntries(nil, "body", []byte(`{"a":"1","b":"2","c":"3"}`), ClearIDJSONWalkOptions{
			MaxNodes:          2,
			OverflowOnNodeCap: true,
		})
		if compNodeOV || len(gotNodeOV) != 1 {
			t.Fatalf("node cap overflow got=(%v,%v), want (len=1,false)", gotNodeOV, compNodeOV)
		}

		// Deep nesting (32 levels) bounded under MaxDepth: 0 (default 8) vs unlimited (-1).
		var deep strings.Builder
		for i := 0; i < 32; i++ {
			deep.WriteString(`{"n":`)
		}
		deep.WriteString(`"leaf"`)
		for i := 0; i < 32; i++ {
			deep.WriteByte('}')
		}
		gotDefDepth, okDD, compDD := DecodeAndAppendJSONClearIDEntries(nil, "body", []byte(deep.String()), ClearIDJSONWalkOptions{})
		if !okDD || !compDD || len(gotDefDepth) != 0 {
			t.Fatalf("default depth 8 on 32-level nesting got=(%v,%v,%v), want ([],true,true)", gotDefDepth, okDD, compDD)
		}
		gotUnlim, okU, compU := DecodeAndAppendJSONClearIDEntries(nil, "body", []byte(deep.String()), ClearIDJSONWalkOptions{MaxDepth: -1})
		if !okU || !compU || len(gotUnlim) != 1 || gotUnlim[0].Value != "leaf" {
			t.Fatalf("unlimited depth on 32-level nesting got=(%v,%v,%v), want ([leaf],true,true)", gotUnlim, okU, compU)
		}
	})
}
