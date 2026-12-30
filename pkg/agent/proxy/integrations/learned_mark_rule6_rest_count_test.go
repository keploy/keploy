package integrations

import (
	"errors"
	"strconv"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mocknoise"
	"go.keploy.io/server/v3/pkg/models"
)

type clockRecordedSetTestStore struct {
	*recordedSetTestStore
	now time.Time
}

func (s *clockRecordedSetTestStore) AppClockNow(time.Time) (time.Time, bool) {
	if s.now.IsZero() {
		return time.Time{}, false
	}
	return s.now, true
}

func (s *clockRecordedSetTestStore) DynamicValKnownValue(string) bool    { return false }
func (s *clockRecordedSetTestStore) DynamicValRecordedValue(string) bool { return false }

// TestLearnedMark_Rule6_RestCountOverShape verifies the complete Rule 6
// rest-counting contract across all structured ID pieces (pod suffixes, UUID,
// ULID, long hex), with no timestamps in any call:
//   - Rest equal -> equal (served).
//   - Rest different (including when only one side carries a piece): count the
//     rests over all recordings of the shape (1 rest -> app-made -> served;
//     2 or more distinct rests, even without repeats -> refused).
//   - No recorded value carries a piece -> Rule 6 does not apply; Rule 5
//     decides on plain values.
//   - Incomplete statistics never refuse.
func TestLearnedMark_Rule6_RestCountOverShape(t *testing.T) {
	noise := map[string][]string{"body.host": nil}
	mkMock := func(name, val string) *models.Mock {
		return &models.Mock{
			Name: name,
			Kind: models.HTTP,
			Spec: models.MockSpec{
				HTTPReq: &models.HTTPReq{
					Method: models.Method("POST"),
					URL:    "http://127.0.0.1:8097/event",
					Header: map[string]string{"Content-Type": "application/json"},
					Body:   `{"host":"` + val + `"}`,
				},
				Metadata:     map[string]string{"host": val},
				ReqBodyNoise: noise,
			},
		}
	}
	extract := func(m *models.Mock) []ClearIDEntry {
		return []ClearIDEntry{{Field: "body.host", Value: m.Spec.Metadata["host"]}}
	}

	assertServed := func(t *testing.T, label string, all []*models.Mock, liveVal string) {
		t.Helper()
		live := []ClearIDEntry{{Field: "body.host", Value: liveVal}}
		got, ok := SelectByLearnedMarkPrecedenceWithRule5(nil, live, all, all, nil, extract, nil, nil, nil)
		if !ok || got == nil {
			t.Fatalf("%s: live %q must be served via SelectByLearnedMarkPrecedenceWithRule5, got (%v, %v)", label, liveVal, got, ok)
		}
		rule5 := NewLearnedMarkRule5Lookup(nil, models.HTTP, all, extract, nil, nil)
		if rule5.RefusesField(all[0], "body.host", all[0].Spec.Metadata["host"], liveVal) {
			t.Fatalf("%s: RefusesField(%q -> %q) must be false", label, all[0].Spec.Metadata["host"], liveVal)
		}
	}

	assertRefused := func(t *testing.T, label string, all []*models.Mock, liveVal string) {
		t.Helper()
		live := []ClearIDEntry{{Field: "body.host", Value: liveVal}}
		if got, ok := SelectByLearnedMarkPrecedenceWithRule5(nil, live, all, all, nil, extract, nil, nil, nil); ok || got != nil {
			t.Fatalf("%s: live %q must be refused via SelectByLearnedMarkPrecedenceWithRule5, got (%v, %v)", label, liveVal, got, ok)
		}
		rule5 := NewLearnedMarkRule5Lookup(nil, models.HTTP, all, extract, nil, nil)
		if !rule5.RefusesField(all[0], "body.host", all[0].Spec.Metadata["host"], liveVal) {
			t.Fatalf("%s: RefusesField(%q -> %q) must be true", label, all[0].Spec.Metadata["host"], liveVal)
		}
	}

	t.Run("one_recorded_pod_live_other_hosts_served", func(t *testing.T) {
		all := []*models.Mock{
			mkMock("pod-1", "web-7d4b9c8f6d-k9x2m"),
		}
		// Live container id, replay host, and pod of another deployment.
		for _, liveVal := range []string{
			"3f2a9c1b7d4e",
			"web-rpl-ab12cd",
			"api-6b8d2f4g9h-z7w4n",
		} {
			assertServed(t, "one_pod", all, liveVal)
		}
	})

	t.Run("recorded_in_docker_live_deployment_pod_served", func(t *testing.T) {
		all := []*models.Mock{
			mkMock("docker-1", "3f2a9c1b7d4e"),
			mkMock("docker-2", "3f2a9c1b7d4e"),
		}
		assertServed(t, "docker_to_pod", all, "web-7d4b9c8f6d-k9x2m")
	})

	t.Run("recorded_host_uuid_live_ci_uuid_served", func(t *testing.T) {
		all := []*models.Mock{
			mkMock("h1", "host1-23cd92ee-0a16-4961-a529-84516083ddca"),
			mkMock("h2", "host1-af8a808a-68ad-4f48-866b-d8d0435602c3"),
		}
		assertServed(t, "host1_uuid_to_ci7_uuid", all, "ci-7-859580e2-b985-4ce1-86da-c838bb2e1133")
		// Also verify Case D masked fallback serves when only one rest exists.
		df := mocknoise.NewDeliveredFakes()
		df.AddLiteral("fake.mail@example.com")
		db := &recordedSetTestStore{
			fakes:      df,
			setGen:     1601,
			allMocks:   all,
			owned:      all,
			ownMock:    map[string]bool{"h1": true, "h2": true},
			rangeWhole: true,
		}
		lk := func(field, val string) bool {
			return field == "body.host" && (val == all[0].Spec.Metadata["host"] || val == all[1].Spec.Metadata["host"])
		}
		got, ok := SelectOwnMaskedShapeFallbackWithLookup(
			db,
			[]ClearIDEntry{{Field: "body.host", Value: "ci-7-859580e2-b985-4ce1-86da-c838bb2e1133"}},
			all, lk, extract,
		)
		if !ok || got == nil {
			t.Fatalf("Case D one-rest host1-UUID -> ci-7-UUID must be served, got (%v, %v)", got, ok)
		}
	})

	t.Run("three_pods_of_one_deployment_live_fourth_and_ci_host_served", func(t *testing.T) {
		all := []*models.Mock{
			mkMock("p1", "web-7d4b9c8f6d-k9x2m"),
			mkMock("p2", "web-9f2c4b6d8x-p5q9r"),
			mkMock("p3", "web-6b8d2f4g9h-z7w4n"),
		}
		assertServed(t, "3pods_to_4th_pod", all, "web-4c7f8b2d9x-m6n8p")
		assertServed(t, "3pods_to_ci_host", all, "ci-runner-7")
	})

	t.Run("two_distinct_rests_uuid_refused_even_without_repeats", func(t *testing.T) {
		// Each rest appears ONLY ONCE (no repeat); because rests have no ID in
		// them anymore, two distinct rests MUST still refuse a third rest.
		all := []*models.Mock{
			mkMock("ca", "cust-a-23cd92ee-0a16-4961-a529-84516083ddca"),
			mkMock("cb", "cust-b-859580e2-b985-4ce1-86da-c838bb2e1133"),
		}
		assertRefused(t, "cust_a_b_uuid_to_c", all, "cust-c-c9f1a7b3-4e2d-48a1-9b6c-7f0e3a5d2c84")
		assertRefused(t, "cust_a_b_uuid_to_plain_c", all, "cust-c")

		// Rule 6a + Step 1/2 in Case D: plain live "cust-a" matching recorded
		// "cust-a-<uuid>" rest MUST be served, while "cust-c" MUST be refused.
		t0 := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
		prevA := mkMock("prev-ca", "cust-a-23cd92ee-0a16-4961-a529-84516083ddca")
		prevA.Spec.ReqTimestampMock = t0.Add(-time.Minute)
		ca1 := mkMock("ca1", "cust-a-23cd92ee-0a16-4961-a529-84516083ddca")
		ca1.Spec.ReqTimestampMock = t0
		ca2 := mkMock("ca2", "cust-a-af8a808a-68ad-4f48-866b-d8d0435602c3")
		ca2.Spec.ReqTimestampMock = t0.Add(time.Second)
		cb1 := mkMock("cb1", "cust-b-859580e2-b985-4ce1-86da-c838bb2e1133")
		cb1.Spec.ReqTimestampMock = t0.Add(2 * time.Second)
		openCD := []*models.Mock{ca1, ca2, cb1}
		allCD := []*models.Mock{prevA, ca1, ca2, cb1}
		df := mocknoise.NewDeliveredFakes()
		df.AddLiteral("fake.mail@example.com")
		db := &recordedSetTestStore{
			fakes:      df,
			setGen:     1603,
			allMocks:   allCD,
			owned:      openCD,
			ownMock:    map[string]bool{"ca1": true, "ca2": true, "cb1": true},
			rangeWhole: true,
		}
		lk := func(field, val string) bool {
			return field == "body.host" && (val == ca1.Spec.Metadata["host"] || val == ca2.Spec.Metadata["host"] || val == cb1.Spec.Metadata["host"])
		}
		if got, ok := SelectOwnMaskedShapeFallbackWithLookup(
			db, []ClearIDEntry{{Field: "body.host", Value: "cust-a"}},
			openCD[:1], lk, extract,
		); !ok || got == nil || got.Name != "ca1" {
			t.Fatalf("Case D Rule 6a: plain live cust-a matching recorded cust-a-<uuid> must serve ca1, got (%v, %v)", got, ok)
		}
		if gotC, okC := SelectOwnMaskedShapeFallbackWithLookup(
			db, []ClearIDEntry{{Field: "body.host", Value: "cust-c"}},
			openCD[:1], lk, extract,
		); okC || gotC != nil {
			t.Fatalf("Case D Rule 6b: plain live cust-c on repeating multi-rest shape must be refused, got (%v, %v)", gotC, okC)
		}
	})

	t.Run("two_distinct_tenants_pod_suffix_refused", func(t *testing.T) {
		all := []*models.Mock{
			mkMock("t-acme", "tenant-acme-7d4b9c8f6d-k9x2m"),
			mkMock("t-globex", "tenant-globex-9f2c4b6d8x-p5q9r"),
		}
		assertRefused(t, "two_tenants_to_third", all, "tenant-initech-6b8d2f4g9h-z7w4n")
		assertRefused(t, "two_tenants_to_ci_host", all, "ci-runner-7")
	})

	t.Run("incomplete_statistic_never_refuses", func(t *testing.T) {
		all := []*models.Mock{
			mkMock("ca", "cust-a-23cd92ee-0a16-4961-a529-84516083ddca"),
			mkMock("cb", "cust-b-859580e2-b985-4ce1-86da-c838bb2e1133"),
		}
		// recordedSetTestStore with rangeErr simulates an incomplete whole-set scan.
		db := &recordedSetTestStore{
			setGen:   1602,
			allMocks: all,
			owned:    all,
			ownMock:  map[string]bool{"ca": true, "cb": true},
			rangeErr: errors.New("simulated incomplete scan"),
		}
		rule5 := NewLearnedMarkRule5Lookup(db, models.HTTP, all, extract, nil, nil)
		if rule5.RefusesField(all[0], "body.host", all[0].Spec.Metadata["host"], "cust-c-c9f1a7b3-4e2d-48a1-9b6c-7f0e3a5d2c84") {
			t.Fatalf("incomplete whole-set statistics must never refuse Rule 6 rest mismatch")
		}
	})
}

// TestLearnedMark_Rule6_RestExemptions verifies that before two Rule 6 rests
// count as different, the exemptions apply to the rests as well: dates
// (DiffersOnlyByDate), times and epoch s/ms, measured values, and numbers up to
// 4 digits, while differing non-exempt customer rests still refuse.
func TestLearnedMark_Rule6_RestExemptions(t *testing.T) {
	recTime1 := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	recTime2 := time.Date(2026, 12, 29, 11, 0, 5, 0, time.UTC)
	liveNow := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)

	mkMock := func(name, field, val string, ts time.Time) *models.Mock {
		return &models.Mock{
			Name: name,
			Kind: models.HTTP,
			Spec: models.MockSpec{
				ReqTimestampMock: ts,
				HTTPReq: &models.HTTPReq{
					Method: models.Method("POST"),
					URL:    "http://127.0.0.1:8097/upload",
					Header: map[string]string{"Content-Type": "application/json"},
					Body:   `{"v":"` + val + `"}`,
				},
				Metadata:     map[string]string{"field": field, "val": val},
				ReqBodyNoise: map[string][]string{field: nil},
			},
		}
	}
	extract := func(m *models.Mock) []ClearIDEntry {
		return []ClearIDEntry{{Field: m.Spec.Metadata["field"], Value: m.Spec.Metadata["val"]}}
	}

	t.Run("millis_uuid_file_key_served", func(t *testing.T) {
		ms1 := strconv.FormatInt(recTime1.UnixMilli(), 10)
		ms2 := strconv.FormatInt(recTime2.UnixMilli(), 10)
		msLive := strconv.FormatInt(liveNow.UnixMilli()+999, 10)
		all := []*models.Mock{
			mkMock("ms-1", "body.key", ms1+"-23cd92ee-0a16-4961-a529-84516083ddca", recTime1),
			mkMock("ms-2", "body.key", ms2+"-af8a808a-68ad-4f48-866b-d8d0435602c3", recTime2),
		}
		liveVal := msLive + "-859580e2-b985-4ce1-86da-c838bb2e1133"
		df := mocknoise.NewDeliveredFakes()
		df.AddLiteral("fake.mail@example.com")
		db := &clockRecordedSetTestStore{
			recordedSetTestStore: &recordedSetTestStore{
				fakes:      df,
				setGen:     1701,
				allMocks:   all,
				owned:      all,
				ownMock:    map[string]bool{"ms-1": true, "ms-2": true},
				rangeWhole: true,
			},
			now: liveNow,
		}
		live := []ClearIDEntry{{Field: "body.key", Value: liveVal}}
		got, ok := SelectByLearnedMarkPrecedenceWithRule5(db, live, all, all, nil, extract, nil, nil, nil)
		if !ok || got == nil {
			t.Fatalf("<millis>-<uuid> must be served via Rules 1..6, got (%v, %v)", got, ok)
		}
		// Timeless fallback: 13-digit epoch ms rest must also serve without ReqTimestampMock.
		timeless := []*models.Mock{
			mkMock("ms-t1", "body.key", ms1+"-23cd92ee-0a16-4961-a529-84516083ddca", time.Time{}),
			mkMock("ms-t2", "body.key", ms2+"-af8a808a-68ad-4f48-866b-d8d0435602c3", time.Time{}),
		}
		if gotT, okT := SelectByLearnedMarkPrecedenceWithRule5(nil, live, timeless, timeless, nil, extract, nil, nil, nil); !okT || gotT == nil {
			t.Fatalf("timeless <millis>-<uuid> must be served, got (%v, %v)", gotT, okT)
		}
		// Case D masked fallback parity.
		lk := func(field, val string) bool {
			return field == "body.key" && (val == all[0].Spec.Metadata["val"] || val == all[1].Spec.Metadata["val"])
		}
		if gotD, okD := SelectOwnMaskedShapeFallbackWithLookup(db, live, all, lk, extract); !okD || gotD == nil {
			t.Fatalf("Case D <millis>-<uuid> must be served, got (%v, %v)", gotD, okD)
		}
	})

	t.Run("uploads_dated_path_uuid_served_and_customer_path_refused", func(t *testing.T) {
		all := []*models.Mock{
			mkMock("up-1", "body.key", "uploads/2026/12/29/23cd92ee-0a16-4961-a529-84516083ddca", recTime1),
			mkMock("up-2", "body.key", "uploads/2026/12/30/af8a808a-68ad-4f48-866b-d8d0435602c3", recTime2),
		}
		live := []ClearIDEntry{{Field: "body.key", Value: "uploads/2026/12/31/859580e2-b985-4ce1-86da-c838bb2e1133"}}
		if got, ok := SelectByLearnedMarkPrecedenceWithRule5(nil, live, all, all, nil, extract, nil, nil, nil); !ok || got == nil {
			t.Fatalf("uploads/YYYY/MM/DD/<uuid> must be served, got (%v, %v)", got, ok)
		}
		df := mocknoise.NewDeliveredFakes()
		df.AddLiteral("fake.mail@example.com")
		db := &clockRecordedSetTestStore{
			recordedSetTestStore: &recordedSetTestStore{
				fakes:      df,
				setGen:     1702,
				allMocks:   all,
				owned:      all,
				ownMock:    map[string]bool{"up-1": true, "up-2": true},
				rangeWhole: true,
			},
			now: liveNow,
		}
		lk := func(field, val string) bool {
			return field == "body.key" && (val == all[0].Spec.Metadata["val"] || val == all[1].Spec.Metadata["val"])
		}
		if gotD, okD := SelectOwnMaskedShapeFallbackWithLookup(db, live, all, lk, extract); !okD || gotD == nil {
			t.Fatalf("Case D uploads/YYYY/MM/DD/<uuid> must be served, got (%v, %v)", gotD, okD)
		}

		// Counter-row: differing customer segment beside the date MUST stay refused.
		custAll := []*models.Mock{
			mkMock("cu-1", "body.key", "uploads/2026/12/29/cust-a/23cd92ee-0a16-4961-a529-84516083ddca", recTime1),
			mkMock("cu-2", "body.key", "uploads/2026/12/30/cust-b/af8a808a-68ad-4f48-866b-d8d0435602c3", recTime2),
		}
		liveC := []ClearIDEntry{{Field: "body.key", Value: "uploads/2026/12/31/cust-c/859580e2-b985-4ce1-86da-c838bb2e1133"}}
		if gotC, okC := SelectByLearnedMarkPrecedenceWithRule5(nil, liveC, custAll, custAll, nil, extract, nil, nil, nil); okC || gotC != nil {
			t.Fatalf("uploads/YYYY/MM/DD/cust-c/<uuid> must be refused, got (%v, %v)", gotC, okC)
		}
	})

	t.Run("host_pod_pid_single_process_in_set_served", func(t *testing.T) {
		all := []*models.Mock{
			mkMock("hp-1", "body.worker", "host:web-7d4b9c8f6d-k9x2m pid:1042", recTime1),
			mkMock("hp-2", "body.worker", "host:web-9f2c4b6d8x-p5q9r pid:1042", recTime2),
		}
		for _, liveVal := range []string{
			"host:web-6b8d2f4g9h-z7w4n pid:2088",
			"host:ci-host-1 pid:9999",
		} {
			live := []ClearIDEntry{{Field: "body.worker", Value: liveVal}}
			if got, ok := SelectByLearnedMarkPrecedenceWithRule5(nil, live, all, all, nil, extract, nil, nil, nil); !ok || got == nil {
				t.Fatalf("host:<pod> pid:<n> single process rest %q must be served, got (%v, %v)", liveVal, got, ok)
			}
		}
	})

	t.Run("measured_and_4digit_rests_served_5digit_rest_refused", func(t *testing.T) {
		// Measured rest (duration in text).
		meas := []*models.Mock{
			mkMock("m1", "body.timing", "12ms-23cd92ee-0a16-4961-a529-84516083ddca", recTime1),
			mkMock("m2", "body.timing", "15ms-af8a808a-68ad-4f48-866b-d8d0435602c3", recTime2),
		}
		if got, ok := SelectByLearnedMarkPrecedenceWithRule5(
			nil, []ClearIDEntry{{Field: "body.timing", Value: "18ms-859580e2-b985-4ce1-86da-c838bb2e1133"}},
			meas, meas, nil, extract, nil, nil, nil,
		); !ok || got == nil {
			t.Fatalf("measured rest 18ms-<uuid> must be served, got (%v, %v)", got, ok)
		}
		// Numbers up to 4 digits on rests.
		num4 := []*models.Mock{
			mkMock("n1", "body.seq", "100-23cd92ee-0a16-4961-a529-84516083ddca", recTime1),
			mkMock("n2", "body.seq", "200-af8a808a-68ad-4f48-866b-d8d0435602c3", recTime2),
		}
		if got, ok := SelectByLearnedMarkPrecedenceWithRule5(
			nil, []ClearIDEntry{{Field: "body.seq", Value: "300-859580e2-b985-4ce1-86da-c838bb2e1133"}},
			num4, num4, nil, extract, nil, nil, nil,
		); !ok || got == nil {
			t.Fatalf("<=4-digit numeric rest 300-<uuid> must be served, got (%v, %v)", got, ok)
		}
		// 5-digit customer code rest MUST still refuse.
		num5 := []*models.Mock{
			mkMock("c1", "body.acct", "10001-23cd92ee-0a16-4961-a529-84516083ddca", recTime1),
			mkMock("c2", "body.acct", "20002-af8a808a-68ad-4f48-866b-d8d0435602c3", recTime2),
		}
		if got, ok := SelectByLearnedMarkPrecedenceWithRule5(
			nil, []ClearIDEntry{{Field: "body.acct", Value: "30003-859580e2-b985-4ce1-86da-c838bb2e1133"}},
			num5, num5, nil, extract, nil, nil, nil,
		); ok || got != nil {
			t.Fatalf("5-digit numeric rest 30003-<uuid> must be refused, got (%v, %v)", got, ok)
		}
	})
}

// TestLearnedMark_UnmarkedDynamicValAcceptedFieldNotRefused verifies that an
// unmarked field differing in a way dynamicval accepts (such as measured
// duration_ms 12 -> 15, compact date, ULID, or epoch) counts as equal under
// Rules 1 to 6 instead of turning the recording into LearnedMarkNoMatch, while
// differing non-accepted unmarked customer fields still refuse.
func TestLearnedMark_UnmarkedDynamicValAcceptedFieldNotRefused(t *testing.T) {
	recTime := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	liveNow := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)

	mkMock := func(name, cust, reqID, dur, extraField, extraVal string, markReq bool) *models.Mock {
		var noise map[string][]string
		if markReq {
			noise = map[string][]string{"body.req_id": nil}
		}
		meta := map[string]string{
			"customer":    cust,
			"req_id":      reqID,
			"duration_ms": dur,
		}
		if extraField != "" {
			meta["extra_field"] = extraField
			meta["extra_val"] = extraVal
		}
		return &models.Mock{
			Name: name,
			Kind: models.HTTP,
			Spec: models.MockSpec{
				ReqTimestampMock: recTime,
				HTTPReq: &models.HTTPReq{
					Method: models.Method("POST"),
					URL:    "http://127.0.0.1:8097/job",
					Header: map[string]string{"Content-Type": "application/json"},
					Body:   `{"customer":"` + cust + `","req_id":"` + reqID + `","duration_ms":` + dur + `}`,
				},
				Metadata:     meta,
				ReqBodyNoise: noise,
			},
		}
	}
	extract := func(m *models.Mock) []ClearIDEntry {
		out := []ClearIDEntry{
			{Field: "body.customer", Value: m.Spec.Metadata["customer"]},
			{Field: "body.req_id", Value: m.Spec.Metadata["req_id"]},
			{Field: "body.duration_ms", Value: m.Spec.Metadata["duration_ms"]},
		}
		if ef := m.Spec.Metadata["extra_field"]; ef != "" {
			out = append(out, ClearIDEntry{Field: ef, Value: m.Spec.Metadata["extra_val"]})
		}
		return out
	}

	t.Run("one_marked_field_plus_unmarked_duration_ms_12_to_15_served", func(t *testing.T) {
		m1 := mkMock("m1", "cust-a", "23cd92ee-0a16-4961-a529-84516083ddca", "12", "", "", true)
		all := []*models.Mock{m1}
		live := []ClearIDEntry{
			{Field: "body.customer", Value: "cust-a"},
			{Field: "body.req_id", Value: "c9f1a7b3-4e2d-48a1-9b6c-7f0e3a5d2c84"},
			{Field: "body.duration_ms", Value: "15"},
		}
		kind, used := ClassifyLearnedMarkMatchDetailed(live, extract(m1), m1.Spec.ReqBodyNoise, nil, nil, nil)
		if kind != LearnedMarkOnlyByMark || len(used) != 1 || used[0] != "body.req_id" {
			t.Fatalf("ClassifyLearnedMarkMatchDetailed = (%v, %v), want (LearnedMarkOnlyByMark, [body.req_id])", kind, used)
		}
		got, ok := SelectByLearnedMarkPrecedenceWithRule5(nil, live, all, all, nil, extract, nil, nil, nil)
		if !ok || got == nil || got.Name != "m1" {
			t.Fatalf("marked req_id + unmarked duration_ms 12->15 must be served, got (%v, %v)", got, ok)
		}
	})

	t.Run("unmarked_compact_date_ulid_epoch_served_alongside_marked_field", func(t *testing.T) {
		cases := []struct {
			name, field, recVal, liveVal string
		}{
			{name: "compact_date", field: "body.run_date", recVal: "20261229", liveVal: "20261230"},
			{name: "ulid", field: "body.trace_ulid", recVal: "01MB0KW4807A9C3E5G8J2M4P6R", liveVal: "01MB368V809W4T6R2P8M5K3H7F"},
			{name: "epoch_ms", field: "body.sent_ms", recVal: strconv.FormatInt(recTime.UnixMilli(), 10), liveVal: strconv.FormatInt(liveNow.UnixMilli()+999, 10)},
			{name: "iso_date", field: "body.day", recVal: "2026-12-29", liveVal: "2026-12-30"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				m1 := mkMock("m1", "cust-a", "23cd92ee-0a16-4961-a529-84516083ddca", "12", tc.field, tc.recVal, true)
				all := []*models.Mock{m1}
				db := &clockRecordedSetTestStore{
					recordedSetTestStore: &recordedSetTestStore{
						setGen:     1705,
						allMocks:   all,
						owned:      all,
						ownMock:    map[string]bool{"m1": true},
						rangeWhole: true,
					},
					now: liveNow,
				}
				live := []ClearIDEntry{
					{Field: "body.customer", Value: "cust-a"},
					{Field: "body.req_id", Value: "c9f1a7b3-4e2d-48a1-9b6c-7f0e3a5d2c84"},
					{Field: "body.duration_ms", Value: "15"},
					{Field: tc.field, Value: tc.liveVal},
				}
				got, ok := SelectByLearnedMarkPrecedenceWithRule5(db, live, all, all, nil, extract, nil, nil, nil)
				if !ok || got == nil || got.Name != "m1" {
					t.Fatalf("%s (%s %q->%q) alongside marked field must be served, got (%v, %v)", tc.name, tc.field, tc.recVal, tc.liveVal, got, ok)
				}
			})
		}
	})

	t.Run("unmarked_customer_diff_still_refused_and_rule2_still_blocks_with_duration_jiggle", func(t *testing.T) {
		mA := mkMock("mA", "cust-a", "23cd92ee-0a16-4961-a529-84516083ddca", "12", "", "", false)
		mB := mkMock("mB", "cust-b", "af8a808a-68ad-4f48-866b-d8d0435602c3", "12", "", "", true)
		mB.Spec.ReqBodyNoise["body.customer"] = nil

		// Unmarked customer cust-a -> cust-b must stay refused even when duration_ms changed.
		mOnlyA := mkMock("mOnlyA", "cust-a", "23cd92ee-0a16-4961-a529-84516083ddca", "12", "", "", true)
		liveCustB := []ClearIDEntry{
			{Field: "body.customer", Value: "cust-b"},
			{Field: "body.req_id", Value: "c9f1a7b3-4e2d-48a1-9b6c-7f0e3a5d2c84"},
			{Field: "body.duration_ms", Value: "15"},
		}
		if got, ok := SelectByLearnedMarkPrecedenceWithRule5(nil, liveCustB, []*models.Mock{mOnlyA}, []*models.Mock{mOnlyA}, nil, extract, nil, nil, nil); ok || got != nil {
			t.Fatalf("unmarked customer cust-a -> cust-b must stay refused, got (%v, %v)", got, ok)
		}

		// Unmarked unclear customer code cust-24567 -> cust-88888 must stay refused.
		mCode := mkMock("mCode", "cust-24567", "23cd92ee-0a16-4961-a529-84516083ddca", "12", "", "", true)
		liveCode := []ClearIDEntry{
			{Field: "body.customer", Value: "cust-88888"},
			{Field: "body.req_id", Value: "c9f1a7b3-4e2d-48a1-9b6c-7f0e3a5d2c84"},
			{Field: "body.duration_ms", Value: "15"},
		}
		if got, ok := SelectByLearnedMarkPrecedenceWithRule5(nil, liveCode, []*models.Mock{mCode}, []*models.Mock{mCode}, nil, extract, nil, nil, nil); ok || got != nil {
			t.Fatalf("unmarked customer code cust-24567 -> cust-88888 must stay refused, got (%v, %v)", got, ok)
		}

		// Rule 2: spent unmarked mA (same customer, duration_ms 12->15) still
		// blocks unused marked mB when live replays extra cust-a.
		liveExtraA := []ClearIDEntry{
			{Field: "body.customer", Value: "cust-a"},
			{Field: "body.req_id", Value: "23cd92ee-0a16-4961-a529-84516083ddca"},
			{Field: "body.duration_ms", Value: "15"},
		}
		if got, ok := SelectByLearnedMarkPrecedenceWithRule5(nil, liveExtraA, []*models.Mock{mB}, []*models.Mock{mA, mB}, nil, extract, nil, nil, nil); ok || got != nil {
			t.Fatalf("Rule 2 must still block extra cust-a from stealing marked mB when duration_ms jiggles, got (%v, %v)", got, ok)
		}
	})
}
