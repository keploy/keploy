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
// mirrors MockManager's pure-read AbsentOK and served-only
// RecordServedAbsentExcused behavior (zero policy/protect list).
type absentTestDb struct {
	*mockMemDb
	openHeaders  map[string]string
	excusedTrail map[string][]string
}

var _ integrations.AbsentPropagatedMatcher = (*absentTestDb)(nil)

func newAbsentTestDb(open map[string]string, mocks ...*models.Mock) *absentTestDb {
	norm := make(map[string]string, len(open))
	for k, v := range open {
		lk := strings.ToLower(strings.TrimSpace(k))
		nv := integrations.NormalizePropagatedHeaderValue(v)
		if lk != "" && nv != "" {
			norm[lk] = nv
		}
	}
	return &absentTestDb{
		mockMemDb:    &mockMemDb{mocks: mocks, updateUnFilteredReturn: true},
		openHeaders:  norm,
		excusedTrail: make(map[string][]string),
	}
}

func (d *absentTestDb) AbsentOK(m *models.Mock) func(key, recVal string) bool {
	if m == nil || m.Spec.Metadata == nil || len(d.openHeaders) == 0 {
		return nil
	}
	marked := integrations.ParsePropagatedHeaderKeys(m.Spec.Metadata[models.MetadataPropagatedHeaders])
	if len(marked) == 0 {
		return nil
	}
	return func(key, recVal string) bool {
		lk := strings.ToLower(strings.TrimSpace(key))
		if _, ok := marked[lk]; !ok {
			return false
		}
		openVal, ok := d.openHeaders[lk]
		if !ok {
			return false
		}
		return openVal == integrations.NormalizePropagatedHeaderValue(recVal)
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

// §5.1 row 1: Marked key absent live + open test incoming value matches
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

// §5.1 row 2: Marked key present live with a different value under
// KEPLOY_PROVEN=1 -> FAIL (present live must never run absentOK).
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
	if served != nil {
		t.Fatalf("expected miss when present live value differs, got served %q", served.Name)
	}
	if !hasField(differs(diag), "header.x-tenant-id") {
		t.Fatalf("expected header.x-tenant-id in differs, got %v", differs(diag))
	}
	if len(db.excusedTrail) != 0 {
		t.Fatalf("rejected candidate must not record excused trail: %+v", db.excusedTrail)
	}
}

// §5.1 row 3: Two mocks differing ONLY in marked x-tenant-id (A vs B), live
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

// §5.1 row 4: Marked key absent live, open test lacks key or value differs -> FAIL.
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

// §5.1 row 5: Unmarked key (minted x-agent-span-id or rewritten x-custom-route)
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

// §5.1 row 6: !inRec (live adds marked key absent from recording) -> FAIL under
// KEPLOY_PROVEN=1 exact serving.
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
	if served != nil {
		t.Fatalf("expected miss when live adds key absent from recording, got served %q", served.Name)
	}
	if !hasField(differs(diag), "header.x-tenant-id") {
		t.Fatalf("expected header.x-tenant-id in differs, got %v", differs(diag))
	}
}
