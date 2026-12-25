package http

import (
	"context"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
)

// absentTestDb wraps mockMemDb with an in-memory AbsentPropagatedMatcher that
// mirrors MockManager's pure-read AbsentOK (with protect-list enforcement) and
// served-only RecordServedAbsentExcused behavior.
type absentTestDb struct {
	*mockMemDb
	openHeaders  map[string]string
	hopMinted    map[string]string
	mintedKeys   map[string]struct{}
	excusedTrail map[string][]string
}

var _ integrations.AbsentPropagatedMatcher = (*absentTestDb)(nil)

func newAbsentTestDb(open map[string]string, mocks ...*models.Mock) *absentTestDb {
	return newAbsentAgentTestDb(open, nil, nil, mocks...)
}

func newAbsentAgentTestDb(propagated, hopMinted map[string]string, mintedKeys []string, mocks ...*models.Mock) *absentTestDb {
	normMap := func(in map[string]string) map[string]string {
		if len(in) == 0 {
			return nil
		}
		out := make(map[string]string, len(in))
		for k, v := range in {
			lk := strings.ToLower(strings.TrimSpace(k))
			nv := integrations.NormalizePropagatedHeaderValue(v)
			if lk != "" && nv != "" {
				out[lk] = nv
			}
		}
		return out
	}
	var normKeys map[string]struct{}
	if len(mintedKeys) > 0 {
		normKeys = make(map[string]struct{}, len(mintedKeys))
		for _, k := range mintedKeys {
			lk := strings.ToLower(strings.TrimSpace(k))
			if lk != "" {
				normKeys[lk] = struct{}{}
			}
		}
	}
	return &absentTestDb{
		mockMemDb:    &mockMemDb{mocks: mocks, updateUnFilteredReturn: true},
		openHeaders:  normMap(propagated),
		hopMinted:    normMap(hopMinted),
		mintedKeys:   normKeys,
		excusedTrail: make(map[string][]string),
	}
}

func (d *absentTestDb) AbsentOK(m *models.Mock) func(key, recVal string) bool {
	if m == nil || (len(d.openHeaders) == 0 && len(d.hopMinted) == 0 && len(d.mintedKeys) == 0) {
		return nil
	}
	var markedProp, markedHop map[string]struct{}
	if m.Spec.Metadata != nil {
		if len(d.openHeaders) > 0 {
			markedProp = integrations.ParsePropagatedHeaderKeys(m.Spec.Metadata[models.MetadataPropagatedHeaders])
		}
		if len(d.hopMinted) > 0 {
			markedHop = integrations.ParsePropagatedHeaderKeys(m.Spec.Metadata[models.MetadataHopMintedHeaders])
		}
	}
	if len(markedProp) == 0 && len(markedHop) == 0 && len(d.mintedKeys) == 0 {
		return nil
	}
	return func(key, recVal string) bool {
		lk := strings.ToLower(strings.TrimSpace(key))
		if lk == "" || models.IsProtectedAbsentHeader(lk) {
			return false
		}
		if len(markedProp) > 0 {
			if _, ok := markedProp[lk]; ok {
				if openVal, ok := d.openHeaders[lk]; ok && openVal == integrations.NormalizePropagatedHeaderValue(recVal) {
					return true
				}
			}
		}
		if len(markedHop) > 0 {
			if _, ok := markedHop[lk]; ok {
				if openVal, ok := d.hopMinted[lk]; ok && openVal == integrations.NormalizePropagatedHeaderValue(recVal) {
					return true
				}
			}
		}
		if len(d.mintedKeys) > 0 {
			if _, ok := d.mintedKeys[lk]; ok {
				return true
			}
		}
		return false
	}
}

func (d *absentTestDb) RecordServedAbsentExcused(m *models.Mock, keys []string) {
	if m == nil || m.Name == "" || len(keys) == 0 {
		return
	}
	d.excusedTrail[m.Name] = integrations.MergeExcusedAbsentHeaders(d.excusedTrail[m.Name], keys)
}

func markedRecorded(name, path string, headers map[string]string, body string, propagated string) *models.Mock {
	m := recorded(name, path, headers, body)
	if m.Spec.Metadata == nil {
		m.Spec.Metadata = map[string]string{}
	}
	if propagated != "" {
		m.Spec.Metadata[models.MetadataPropagatedHeaders] = propagated
	}
	return m
}

func runHTTPMatch(t *testing.T, proven string, db integrations.MockMemDb, input *req, headerNoise map[string][]string) (*models.Mock, *matchDiag) {
	t.Helper()
	t.Setenv(provenswitch.Env, proven)
	hn := map[string][]string{}
	if proven == "1" {
		hn = models.ProvenFlakyHeaderNoise()
	}
	for k, v := range headerNoise {
		hn[k] = v
	}
	ok, stub, diag, err := newHTTP().match(context.Background(), input, db, hn, nil, nil, true, false, false, true, true)
	if err != nil {
		t.Fatalf("match: %v", err)
	}
	if !ok {
		return nil, diag
	}
	return stub, nil
}

// Marked propagated key absent live + open test incoming value matches
// recorded value -> PASS in both non-proven and KEPLOY_PROVEN=1 modes.
func TestAbsentPropagatedHeader_MarkedAbsentMatchingOpenTestPasses(t *testing.T) {
	for _, proven := range []string{"0", "1"} {
		t.Run("KEPLOY_PROVEN="+proven, func(t *testing.T) {
			m := markedRecorded("mock-a", "/orders", map[string]string{
				"Content-Type": "application/json",
				"X-Tenant-Id":  "tenant-a",
				"X-Multi":      "v1,v2",
			}, `{"id":1}`, "x-tenant-id,x-multi")
			db := newAbsentTestDb(map[string]string{
				"X-Tenant-Id": "tenant-a",
				"X-Multi":     "v1, v2",
			}, m)
			in := sent("/orders", map[string]string{"Content-Type": "application/json"}, `{"id":1}`)

			served, diag := runHTTPMatch(t, proven, db, in, nil)
			if served == nil {
				t.Fatalf("expected mock-a to match, got miss: %+v", diag)
			}
			if served.Name != "mock-a" {
				t.Fatalf("served %q, want mock-a", served.Name)
			}
			wantExcused := []string{"x-multi", "x-tenant-id"}
			if !slices.Equal(db.excusedTrail["mock-a"], wantExcused) {
				t.Fatalf("excused trail for mock-a = %v, want %v", db.excusedTrail["mock-a"], wantExcused)
			}
		})
	}
}

// Marked key present live with a different value under KEPLOY_PROVEN=1:
// under the shared header rule, non-meaning header value changes rank instead
// of refusing (never running absentOK), while request-meaning header value
// changes still fail closed without running absentOK.
func TestAbsentPropagatedHeader_MarkedPresentLiveDifferentValueFails(t *testing.T) {
	m := markedRecorded("mock-a", "/orders", map[string]string{
		"Content-Type": "application/json",
		"X-Tenant-Id":  "tenant-a",
	}, `{"id":1}`, "x-tenant-id")
	db := newAbsentTestDb(map[string]string{"x-tenant-id": "tenant-a"}, m)
	in := sent("/orders", map[string]string{
		"Content-Type": "application/json",
		"X-Tenant-Id":  "tenant-b",
	}, `{"id":1}`)

	served, diag := runHTTPMatch(t, "1", db, in, nil)
	if served == nil || served.Name != "mock-a" {
		t.Fatalf("expected non-meaning header value change to serve mock-a under shared header rule, got served=%v diag=%+v", served, diag)
	}
	if len(db.excusedTrail) != 0 {
		t.Fatalf("present live header must never run absentOK or record excused trail: %+v", db.excusedTrail)
	}

	// Request-meaning header present live with a different value still fails closed.
	mMeaning := markedRecorded("mock-meaning", "/orders", map[string]string{
		"Content-Type": "application/json",
		"X-Amz-Target": "Orders.CreateV1",
	}, `{"id":1}`, "x-amz-target")
	dbMeaning := newAbsentTestDb(map[string]string{"x-amz-target": "Orders.CreateV1"}, mMeaning)
	inMeaning := sent("/orders", map[string]string{
		"Content-Type": "application/json",
		"X-Amz-Target": "Orders.CreateV2",
	}, `{"id":1}`)
	served, diag = runHTTPMatch(t, "1", dbMeaning, inMeaning, nil)
	if served != nil {
		t.Fatalf("expected miss when present request-meaning header value differs, got served %q", served.Name)
	}
	if !hasField(differs(diag), "header.x-amz-target") {
		t.Fatalf("expected header.x-amz-target in differs, got %v", differs(diag))
	}
	if len(dbMeaning.excusedTrail) != 0 {
		t.Fatalf("rejected candidate must not record excused trail: %+v", dbMeaning.excusedTrail)
	}
}

// Two mocks differing ONLY in marked x-tenant-id (A vs B), live
// call omits x-tenant-id: open test A serves mock A and refuses mock B (both
// non-proven & KEPLOY_PROVEN=1), and excused trail is recorded ONLY on served
// mock A, never on rejected candidate B.
func TestAbsentPropagatedHeader_TwoMocksDifferentTenantServesMatchingOnly(t *testing.T) {
	for _, proven := range []string{"0", "1"} {
		t.Run("KEPLOY_PROVEN="+proven, func(t *testing.T) {
			// Put mock-b FIRST to prove mock-b is evaluated and rejected before mock-a wins.
			mockB := markedRecorded("mock-b", "/items", map[string]string{
				"Content-Type": "application/json",
				"X-Tenant-Id":  "tenant-b",
			}, `{"q":1}`, "x-tenant-id")
			mockA := markedRecorded("mock-a", "/items", map[string]string{
				"Content-Type": "application/json",
				"X-Tenant-Id":  "tenant-a",
			}, `{"q":1}`, "x-tenant-id")
			db := newAbsentTestDb(map[string]string{"x-tenant-id": "tenant-a"}, mockB, mockA)
			in := sent("/items", map[string]string{"Content-Type": "application/json"}, `{"q":1}`)

			served, diag := runHTTPMatch(t, proven, db, in, nil)
			if served == nil {
				t.Fatalf("expected mock-a to be served, got miss: %+v", diag)
			}
			if served.Name != "mock-a" {
				t.Fatalf("served %q, want mock-a (must refuse mock-b)", served.Name)
			}
			if _, leaked := db.excusedTrail["mock-b"]; leaked {
				t.Fatalf("rejected candidate mock-b must never have excused trail: %+v", db.excusedTrail)
			}
			if !slices.Equal(db.excusedTrail["mock-a"], []string{"x-tenant-id"}) {
				t.Fatalf("excused trail for mock-a = %v, want [x-tenant-id]", db.excusedTrail["mock-a"])
			}
		})
	}
}

// Marked key absent live, open test lacks key or value differs -> FAIL.
func TestAbsentPropagatedHeader_MissingOrMismatchedOpenTestValueFails(t *testing.T) {
	for _, proven := range []string{"0", "1"} {
		for _, tc := range []struct {
			name string
			open map[string]string
		}{
			{"empty_open_map", nil},
			{"missing_key", map[string]string{"x-other": "tenant-a"}},
			{"mismatched_value", map[string]string{"x-tenant-id": "tenant-b"}},
		} {
			t.Run("KEPLOY_PROVEN="+proven+"/"+tc.name, func(t *testing.T) {
				m := markedRecorded("mock-a", "/orders", map[string]string{
					"Content-Type": "application/json",
					"X-Tenant-Id":  "tenant-a",
				}, `{"id":1}`, "x-tenant-id")
				db := newAbsentTestDb(tc.open, m)
				in := sent("/orders", map[string]string{"Content-Type": "application/json"}, `{"id":1}`)

				served, _ := runHTTPMatch(t, proven, db, in, nil)
				if served != nil {
					t.Fatalf("expected miss for %s, got served %q", tc.name, served.Name)
				}
				if len(db.excusedTrail) != 0 {
					t.Fatalf("expected empty excused trail on miss, got %+v", db.excusedTrail)
				}
			})
		}
	}
}

// Unmarked key (minted x-agent-span-id or rewritten x-custom-route)
// absent live -> FAIL, and structured miss report explicitly names the missing
// header key(s) with a next_step pointing to globalNoise (and does NOT falsely
// accuse already-excused marked headers).
func TestAbsentPropagatedHeader_UnmarkedAbsentKeyFailsAndNamesHeaderInMissReport(t *testing.T) {
	for _, proven := range []string{"0", "1"} {
		t.Run("KEPLOY_PROVEN="+proven, func(t *testing.T) {
			m := markedRecorded("mock-a", "/checkout", map[string]string{
				"Content-Type":    "application/json",
				"X-Tenant-Id":     "tenant-a",
				"X-Agent-Span-Id": "span-999",
				"X-Custom-Route":  "edge-west",
			}, `{"ok":1}`, "x-tenant-id")
			db := newAbsentTestDb(map[string]string{"x-tenant-id": "tenant-a"}, m)
			in := sent("/checkout", map[string]string{"Content-Type": "application/json"}, `{"ok":1}`)

			served, diag := runHTTPMatch(t, proven, db, in, nil)
			if served != nil {
				t.Fatalf("expected miss for unmarked absent headers, got served %q", served.Name)
			}
			reqURL, _ := url.Parse("http://api.example/checkout")
			httpReq := &http.Request{
				Method: "POST",
				Host:   "api.example",
				URL:    reqURL,
				Header: in.header.Clone(),
			}
			report := newHTTP().buildHTTPMismatchReport(context.Background(), httpReq, in.body, db, []*models.Mock{m}, nil, nil, diag)
			if report == nil {
				t.Fatal("expected non-nil MockMismatchReport")
			}
			var missingPaths []string
			for _, fd := range report.FieldDiffs {
				if fd.Kind == models.DiffKindMissingInLive {
					missingPaths = append(missingPaths, strings.ToLower(fd.Path))
				}
			}
			if !slices.Contains(missingPaths, "header.x-agent-span-id") || !slices.Contains(missingPaths, "header.x-custom-route") {
				t.Fatalf("expected missing paths to name x-agent-span-id and x-custom-route, got %v (full report: %+v)", missingPaths, report)
			}
			if slices.Contains(missingPaths, "header.x-tenant-id") {
				t.Fatalf("excused header x-tenant-id should not be accused in missing paths: %v", missingPaths)
			}
			if !strings.Contains(strings.ToLower(report.NextSteps), "x-agent-span-id") ||
				!strings.Contains(strings.ToLower(report.NextSteps), "x-custom-route") ||
				!strings.Contains(report.NextSteps, "test.globalNoise.global.header") {
				t.Fatalf("expected NextSteps to name missing headers and point to test.globalNoise.global.header, got %q", report.NextSteps)
			}
		})
	}
}

// Live adds key absent from recording (!inRec) under KEPLOY_PROVEN=1:
// extra non-meaning live headers rank instead of refusing (never running
// absentOK), while extra request-meaning live headers fail closed.
func TestAbsentPropagatedHeader_LiveAddsKeyAbsentFromRecordingFailsUnderExact(t *testing.T) {
	m := markedRecorded("mock-a", "/orders", map[string]string{
		"Content-Type": "application/json",
	}, `{"id":1}`, "x-tenant-id")
	db := newAbsentTestDb(map[string]string{"x-tenant-id": "tenant-a"}, m)
	in := sent("/orders", map[string]string{
		"Content-Type": "application/json",
		"X-Tenant-Id":  "tenant-a",
	}, `{"id":1}`)

	served, diag := runHTTPMatch(t, "1", db, in, nil)
	if served == nil || served.Name != "mock-a" {
		t.Fatalf("expected extra non-meaning live header to serve mock-a under shared header rule, got served=%v diag=%+v", served, diag)
	}
	if len(db.excusedTrail) != 0 {
		t.Fatalf("live-only header must never record excused trail: %+v", db.excusedTrail)
	}

	// Extra live request-meaning header absent from recording still fails closed.
	mMeaning := markedRecorded("mock-meaning", "/orders", map[string]string{
		"Content-Type": "application/json",
	}, `{"id":1}`, "x-amz-target")
	dbMeaning := newAbsentTestDb(map[string]string{"x-amz-target": "Orders.CreateV1"}, mMeaning)
	inMeaning := sent("/orders", map[string]string{
		"Content-Type": "application/json",
		"X-Amz-Target": "Orders.CreateV1",
	}, `{"id":1}`)
	served, diag = runHTTPMatch(t, "1", dbMeaning, inMeaning, nil)
	if served != nil {
		t.Fatalf("expected miss when live adds request-meaning key absent from recording, got served %q", served.Name)
	}
	if !hasField(differs(diag), "header.x-amz-target") {
		t.Fatalf("expected header.x-amz-target in differs, got %v", differs(diag))
	}
}

func TestAbsentHopMintedAndMintedAgentKeys_HTTP1InBothModes(t *testing.T) {
	for _, proven := range []string{"", "1"} {
		t.Run("KEPLOY_PROVEN="+proven, func(t *testing.T) {
			t.Run("hop_minted_matching_value_passes_and_records_trail", func(t *testing.T) {
				m := recorded("mock-hop", "/route", map[string]string{
					"Content-Type":  "application/json",
					"X-Route-Chain": "zone-west-1",
				}, `{"ok":1}`)
				m.Spec.Metadata = map[string]string{models.MetadataHopMintedHeaders: "x-route-chain"}
				db := newAbsentAgentTestDb(nil, map[string]string{"X-Route-Chain": "zone-west-1"}, nil, m)
				in := sent("/route", map[string]string{"Content-Type": "application/json"}, `{"ok":1}`)

				served, diag := runHTTPMatch(t, proven, db, in, nil)
				if served == nil || served.Name != "mock-hop" {
					t.Fatalf("expected mock-hop to match, got miss: %+v", diag)
				}
				if !slices.Equal(db.excusedTrail["mock-hop"], []string{"x-route-chain"}) {
					t.Fatalf("excused trail = %v, want [x-route-chain]", db.excusedTrail["mock-hop"])
				}
			})

			t.Run("hop_minted_mismatched_or_unmarked_fails", func(t *testing.T) {
				mMismatch := recorded("mock-mismatch", "/route", map[string]string{
					"Content-Type":  "application/json",
					"X-Route-Chain": "zone-east-2",
				}, `{"ok":1}`)
				mMismatch.Spec.Metadata = map[string]string{models.MetadataHopMintedHeaders: "x-route-chain"}
				db1 := newAbsentAgentTestDb(nil, map[string]string{"X-Route-Chain": "zone-west-1"}, nil, mMismatch)
				in := sent("/route", map[string]string{"Content-Type": "application/json"}, `{"ok":1}`)
				if served, _ := runHTTPMatch(t, proven, db1, in, nil); served != nil {
					t.Fatalf("expected miss for mismatched hop-minted value, got %q", served.Name)
				}

				mUnmarked := recorded("mock-unmarked", "/route", map[string]string{
					"Content-Type":  "application/json",
					"X-Route-Chain": "zone-west-1",
				}, `{"ok":1}`)
				db2 := newAbsentAgentTestDb(nil, map[string]string{"X-Route-Chain": "zone-west-1"}, nil, mUnmarked)
				if served, _ := runHTTPMatch(t, proven, db2, in, nil); served != nil {
					t.Fatalf("expected miss for unmarked hop-minted header, got %q", served.Name)
				}
			})

			t.Run("minted_agent_keys_excused_when_absent_only", func(t *testing.T) {
				m := recorded("mock-minted", "/trace", map[string]string{
					"Content-Type":        "application/json",
					"X-Agent-Traceparent": "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01",
					"x-sampled":           "1",
				}, `{"ok":1}`)
				db := newAbsentAgentTestDb(nil, nil, []string{"X-Agent-Traceparent", "x-sampled"}, m)
				in := sent("/trace", map[string]string{"Content-Type": "application/json"}, `{"ok":1}`)

				served, diag := runHTTPMatch(t, proven, db, in, nil)
				if served == nil || served.Name != "mock-minted" {
					t.Fatalf("expected mock-minted to match, got miss: %+v", diag)
				}
				want := []string{"x-agent-traceparent", "x-sampled"}
				if !slices.Equal(db.excusedTrail["mock-minted"], want) {
					t.Fatalf("excused trail = %v, want %v", db.excusedTrail["mock-minted"], want)
				}
			})
		})
	}

	// Under the shared header rule, non-meaning minted agent keys present with
	// different values or extra in live rank instead of refusing (and must never
	// populate absent-excused trails); guarded header patterns still fail closed.
	t.Run("minted_keys_present_different_value_and_extra_live_fail_under_proven", func(t *testing.T) {
		mDiff := recorded("mock-diff", "/trace", map[string]string{
			"Content-Type": "application/json",
			"x-sampled":    "1",
		}, `{"ok":1}`)
		dbDiff := newAbsentAgentTestDb(nil, nil, []string{"x-sampled"}, mDiff)
		inDiff := sent("/trace", map[string]string{
			"Content-Type": "application/json",
			"x-sampled":    "0",
		}, `{"ok":1}`)
		if served, diag := runHTTPMatch(t, "1", dbDiff, inDiff, nil); served == nil || served.Name != "mock-diff" {
			t.Fatalf("non-meaning minted key with different value should serve under shared header rule, got served=%v diag=%+v", served, diag)
		}
		if len(dbDiff.excusedTrail) != 0 {
			t.Fatalf("present minted key must never record absent excused trail: %+v", dbDiff.excusedTrail)
		}
		if served, _ := runHTTPMatch(t, "1", newAbsentAgentTestDb(nil, nil, []string{"x-sampled"}, mDiff), inDiff, map[string][]string{"x-sampled": {"^1$"}}); served != nil {
			t.Fatalf("pattern-guarded minted key present-but-different value must fail, got served %q", served.Name)
		}

		mExtra := recorded("mock-extra", "/trace", map[string]string{
			"Content-Type": "application/json",
		}, `{"ok":1}`)
		dbExtra := newAbsentAgentTestDb(nil, nil, []string{"x-sampled"}, mExtra)
		inExtra := sent("/trace", map[string]string{
			"Content-Type": "application/json",
			"x-sampled":    "1",
		}, `{"ok":1}`)
		if served, diag := runHTTPMatch(t, "1", dbExtra, inExtra, nil); served == nil || served.Name != "mock-extra" {
			t.Fatalf("extra live non-meaning minted key should serve under shared header rule, got served=%v diag=%+v", served, diag)
		}
		if len(dbExtra.excusedTrail) != 0 {
			t.Fatalf("extra live minted key must never record absent excused trail: %+v", dbExtra.excusedTrail)
		}
		if served, _ := runHTTPMatch(t, "1", newAbsentAgentTestDb(nil, nil, []string{"x-sampled"}, mExtra), inExtra, map[string][]string{"x-sampled": {"^1$"}}); served != nil {
			t.Fatalf("pattern-guarded minted key extra live key absent in recording must fail, got served %q", served.Name)
		}
	})
}

// absentOwnRepeatDb combines viewDb (SharedReads + BackgroundHider) with
// ConsumedTestMocks and AbsentPropagatedMatcher to exercise KEPLOY_PROVEN=1
// ownCall, extraCall, and OwnRepeatRead when an open test's HTTP/1 call drops
// an excused agent header and repeats while a matching background mock exists.
type absentOwnRepeatDb struct {
	*viewDb
	absent    *absentTestDb
	answered  []*models.Mock
	hideBg    bool
	ownsFn    func() bool
	ownsAsked bool
}

var (
	_ integrations.SharedReads             = (*absentOwnRepeatDb)(nil)
	_ integrations.AbsentPropagatedMatcher = (*absentOwnRepeatDb)(nil)
	_ integrations.BackgroundHider         = (*absentOwnRepeatDb)(nil)
)

func (d *absentOwnRepeatDb) AbsentOK(m *models.Mock) func(key, recVal string) bool {
	return d.absent.AbsentOK(m)
}

func (d *absentOwnRepeatDb) RecordServedAbsentExcused(m *models.Mock, keys []string) {
	d.absent.RecordServedAbsentExcused(m, keys)
}

func (d *absentOwnRepeatDb) ConsumedTestMocks() []*models.Mock {
	return slices.Clone(d.answered)
}

func (d *absentOwnRepeatDb) HideBackgroundWhen(owns func() bool) integrations.MockMemDb {
	d.ownsFn = owns
	return d
}

func (d *absentOwnRepeatDb) HidesBackground() bool {
	if !d.ownsAsked && d.ownsFn != nil {
		d.ownsAsked = true
		d.hideBg = d.ownsFn()
	}
	return d.hideBg
}

func (d *absentOwnRepeatDb) RefusesAnswer(mk *models.Mock) bool {
	if mk == nil {
		return false
	}
	for _, bg := range d.shared {
		if bg.Name == mk.Name {
			return d.HidesBackground()
		}
	}
	return false
}

func (d *absentOwnRepeatDb) GetSessionMocks() ([]*models.Mock, error) {
	if d.hideBg {
		return slices.Clone(d.perTest), nil
	}
	return d.viewDb.GetSessionMocks()
}

func (d *absentOwnRepeatDb) DeleteFilteredMock(mk models.Mock) bool {
	if d.RefusesAnswer(&mk) {
		return false
	}
	ok := d.viewDb.DeleteFilteredMock(mk)
	if ok {
		for _, o := range d.owned {
			if o.Name == mk.Name {
				d.answered = append(d.answered, o)
				break
			}
		}
	}
	return ok
}

func (d *absentOwnRepeatDb) UpdateUnFilteredMock(old, next *models.Mock) bool {
	if d.RefusesAnswer(old) {
		return false
	}
	return d.viewDb.UpdateUnFilteredMock(old, next)
}

// Under KEPLOY_PROVEN=1, answeredOnly forwards AbsentOK (with no-op
// RecordServedAbsentExcused) so an extra HTTP/1 repeat with a dropped agent
// header is recognized by ownCall and extraCall and refuses a background mock.
func TestAbsentAgentHeader_OwnCallAndExtraCallRefuseBackgroundUnderProven(t *testing.T) {
	t.Setenv(provenswitch.Env, "1")
	ownMock := markedRecorded("mock-own", "/orders", map[string]string{
		"Content-Type": "application/json",
		"X-Tenant-Id":  "tenant-a",
	}, `{"id":1}`, "x-tenant-id")
	bgMock := markedRecorded("mock-bg", "/orders", map[string]string{
		"Content-Type": "application/json",
		"X-Tenant-Id":  "tenant-a",
	}, `{"id":1}`, "x-tenant-id")
	bgMock.TestModeInfo.Lifetime = models.LifetimeSession

	db := &absentOwnRepeatDb{
		viewDb: newViewDb([]*models.Mock{ownMock}, []*models.Mock{bgMock}),
		absent: newAbsentTestDb(map[string]string{"x-tenant-id": "tenant-a"}),
	}
	h := newHTTP()
	ctx := context.Background()
	in := sent("/orders", map[string]string{"Content-Type": "application/json"}, `{"id":1}`)

	// 1. First call consumes mock-own and records the excused trail.
	ok1, stub1, diag1, err := h.match(ctx, in, db, nil, nil, nil, true, false, false, true, true)
	if err != nil || !ok1 || stub1 == nil || stub1.Name != "mock-own" {
		t.Fatalf("first call: ok=%v stub=%v diag=%+v err=%v; want mock-own", ok1, stub1, diag1, err)
	}
	if !slices.Equal(db.absent.excusedTrail["mock-own"], []string{"x-tenant-id"}) {
		t.Fatalf("first call excused trail = %v, want [x-tenant-id]", db.absent.excusedTrail["mock-own"])
	}

	// 2. Second (extra) call with X-Tenant-Id dropped: ownCall MUST return true,
	// extraCall MUST return 1, and answeredOnly must NOT mutate excusedTrail.
	if !h.ownCall(ctx, in, db, db, nil, nil, nil, true, false) {
		t.Fatal("ownCall = false, want true for HTTP/1 repeat with excused absent header")
	}
	nExtra, _ := h.extraCall(ctx, in, db, nil, nil, nil, true, false, false, true)
	if nExtra != 1 {
		t.Fatalf("extraCall = %d, want 1", nExtra)
	}

	// 3. With background hiding wired to ownCall, the repeat MUST miss rather
	// than be served by bgMock, and bgMock must stay unspent with no excused trail.
	hiddenDb := db.HideBackgroundWhen(func() bool {
		return h.ownCall(ctx, in, db, db, nil, nil, nil, true, false)
	})
	ok2, stub2, _, err := h.match(ctx, in, hiddenDb, nil, nil, nil, true, false, false, true, true)
	if err != nil {
		t.Fatalf("second call err: %v", err)
	}
	if ok2 || stub2 != nil {
		t.Fatalf("extra HTTP/1 repeat must NOT be served by background mock, got ok=%v stub=%v", ok2, stub2)
	}
	if !db.HidesBackground() {
		t.Fatal("expected background to be hidden for own repeat")
	}
	if _, leaked := db.absent.excusedTrail["mock-bg"]; leaked {
		t.Fatalf("refused background mock must not record excused trail: %+v", db.absent.excusedTrail)
	}
}

// chainNext records excused absent headers on the served mock when a once-chain
// serves a recording via strictDiff.
func TestChainNextRecordsServedAbsentExcused(t *testing.T) {
	t.Setenv(provenswitch.Env, "1")
	m := markedRecorded("mock-chain", "/touch", map[string]string{
		"Content-Type": "application/json",
		"X-Tenant-Id":  "tenant-a",
	}, `{"ok":1}`, "x-tenant-id")
	db := newAbsentTestDb(map[string]string{"x-tenant-id": "tenant-a"}, m)
	h := newHTTP()
	in := sent("/touch", map[string]string{"Content-Type": "application/json"}, `{"ok":1}`)
	n := h.newStrictNoise(nil, nil, nil).withSources(db)

	served, err := h.chainNext(context.Background(), in, db, chainCall{next: "mock-chain", series: "s1", call: "POST /touch"}, n, func() bool { return false })
	if err != nil || served == nil || served.Name != "mock-chain" {
		t.Fatalf("chainNext: served=%v err=%v; want mock-chain", served, err)
	}
	if !slices.Equal(db.excusedTrail["mock-chain"], []string{"x-tenant-id"}) {
		t.Fatalf("chainNext excused trail = %v, want [x-tenant-id]", db.excusedTrail["mock-chain"])
	}
}
