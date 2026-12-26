package http

import (
	"bytes"
	"context"
	nethttp "net/http"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

type row126TestMockDb struct {
	mockMemDb
	filtered      []*models.Mock
	unfiltered    []*models.Mock
	consumed      map[string]bool
	allMocks      []*models.Mock
	openTest      string
	ownNames      map[string]bool
	knownAnswerOf map[string]bool
}

func (db *row126TestMockDb) GetFilteredMocks() ([]*models.Mock, error) {
	var out []*models.Mock
	for _, m := range db.filtered {
		if !db.consumed[m.Name] {
			out = append(out, m)
		}
	}
	return out, nil
}

func (db *row126TestMockDb) GetUnFilteredMocks() ([]*models.Mock, error) {
	return db.unfiltered, nil
}

func (db *row126TestMockDb) UpdateUnFilteredMock(_, _ *models.Mock) bool { return true }
func (db *row126TestMockDb) DeleteFilteredMock(m models.Mock) bool {
	if db.consumed == nil {
		db.consumed = make(map[string]bool)
	}
	db.consumed[m.Name] = true
	return true
}
func (db *row126TestMockDb) DeleteUnFilteredMock(_ models.Mock) bool { return true }
func (db *row126TestMockDb) MarkMockAsUsed(m models.Mock) bool {
	if db.consumed == nil {
		db.consumed = make(map[string]bool)
	}
	db.consumed[m.Name] = true
	return true
}
func (db *row126TestMockDb) ExactMatching() bool { return true }
func (db *row126TestMockDb) ClaimOnce(string) bool {
	return true
}
func (db *row126TestMockDb) CurrentTestWindow() (time.Time, time.Time) {
	return time.Time{}, time.Time{}
}
func (db *row126TestMockDb) DynamicValKnownValue(v string) bool {
	return db.knownAnswerOf[v]
}
func (db *row126TestMockDb) DynamicValRecordedValue(string) bool {
	return false
}
func (db *row126TestMockDb) OwnedByTest(m *models.Mock) (bool, bool) {
	if m != nil && db.ownNames[m.Name] {
		return true, true
	}
	return false, true
}
func (db *row126TestMockDb) RangeAllRecordedSet(visit func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
	for _, m := range db.allMocks {
		mc := m
		if !visit(mc.Name, func() (*models.Mock, error) { return mc, nil }) {
			break
		}
	}
	return true, nil
}

var (
	_ integrations.MockMemDb     = (*row126TestMockDb)(nil)
	_ integrations.TestOwnership = (*row126TestMockDb)(nil)
)

func makeRow126PostMock(name, path, slot, answer string, ts time.Time) *models.Mock {
	return &models.Mock{
		Version: models.GetVersion(),
		Kind:    models.HTTP,
		Name:    name,
		Spec: models.MockSpec{
			ReqTimestampMock: ts,
			HTTPReq: &models.HTTPReq{
				Method: models.Method("POST"),
				URL:    "http://127.0.0.1:8097" + path,
				Header: map[string]string{
					"Host":         "127.0.0.1:8097",
					"Content-Type": "application/json",
				},
				Body: `{"team":"core","slot":"` + slot + `"}`,
			},
			HTTPResp: &models.HTTPResp{
				StatusCode: nethttp.StatusOK,
				Header:     map[string]string{"Content-Type": "application/json"},
				Body:       `{"name":"` + answer + `"}`,
			},
		},
		TestModeInfo: models.TestModeInfo{
			IsFiltered: true,
			Lifetime:   models.LifetimePerTest,
		},
	}
}

func makeRow126PostReq(t *testing.T, path, body string) *req {
	t.Helper()
	r, err := nethttp.NewRequest(nethttp.MethodPost, "http://127.0.0.1:8097"+path, bytes.NewReader([]byte(body)))
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	r.Host = "127.0.0.1:8097"
	r.Header.Set("Host", "127.0.0.1:8097")
	r.Header.Set("Content-Type", "application/json")
	return &req{
		method: nethttp.MethodPost,
		url:    r.URL,
		header: r.Header,
		body:   []byte(body),
	}
}

func TestRow126SoleOwnWrite_SlotWordsWordsNewServe_PersonAndGuardsRefuse(t *testing.T) {
	t0 := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)

	t.Run("serves_slot_words_wordsnew_and_consumes_once", func(t *testing.T) {
		t.Setenv(provenswitch.Env, "")
		cases := []struct {
			name    string
			path    string
			recSlot string
			t2Slot  string
			live    string
		}{
			{"slot_alice_db_to_cache", "/slot_write_1", "alice/db", "alice/cache", "alice/cache"},
			{"words_weekly_to_monthly", "/words_write_1", "weekly", "monthly", "monthly"},
			{"words_import_a_to_b", "/words_write_2", "import-a", "import-b", "import-b"},
			{"words_daily_to_yearly", "/words_write_3", "daily", "yearly", "yearly"},
			{"words_export_a_to_b", "/words_write_4", "export-a", "export-b", "export-b"},
			{"words_code_x7f3_to_k9d2", "/words_write_5", "x7f3", "k9d2", "k9d2"},
			{"wordsnew_weekly_to_quarterly", "/wordsnew_write_1", "weekly", "monthly", "quarterly"},
			{"wordsnew_import_a_to_c", "/wordsnew_write_2", "import-a", "import-b", "import-c"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				core, logs := observer.New(zap.InfoLevel)
				h := New(zap.New(core)).(*HTTP)
				m1 := makeRow126PostMock("own-1", tc.path, tc.recSlot, "N-"+tc.recSlot, t0)
				m2 := makeRow126PostMock("other-2", tc.path, tc.t2Slot, "N-"+tc.t2Slot, t0.Add(time.Second))
				db := &row126TestMockDb{
					filtered: []*models.Mock{m1},
					allMocks: []*models.Mock{m1, m2},
					openTest: "tc-1",
					ownNames: map[string]bool{"own-1": true},
				}
				in := makeRow126PostReq(t, tc.path, `{"team":"core","slot":"`+tc.live+`"}`)
				liveDest := liveDestination(context.Background(), in)
				ownFn := func(m *models.Mock) bool { return m != nil && m.Name == "own-1" }
				n := h.newStrictNoiseFor(context.Background(), in, nil, nil, nil).withSources(db)

				served, answered, retry, err := h.tryRow126SoleOwnWrite(context.Background(), in, liveDest, []*models.Mock{m1}, ownFn, db, n, true)
				if err != nil || retry || answered != nil || served == nil {
					t.Fatalf("expected sole own write serve, got served=%v answered=%v retry=%v err=%v", served, answered, retry, err)
				}
				if served.Name != "own-1" {
					t.Fatalf("got mock %q, want own-1", served.Name)
				}
				if logs.Len() != 1 {
					t.Fatalf("expected 1 notice log, got %d", logs.Len())
				}
				if !db.consumed["own-1"] {
					t.Fatalf("expected own-1 to be consumed in mockDb")
				}
				// Extra 2nd call must be refused because own-1 is now consumed.
				pool2, _ := db.GetFilteredMocks()
				served2, _, _, err2 := h.tryRow126SoleOwnWrite(context.Background(), in, liveDest, pool2, ownFn, db, n, true)
				if err2 != nil || served2 != nil {
					t.Fatalf("second write call must refuse, got served=%v err=%v", served2, err2)
				}
			})
		}
	})

	t.Run("refuses_person_coldcache_region_proven1_and_multiple_own", func(t *testing.T) {
		refuseCases := []struct {
			name    string
			recBody string
			live    string
			proven  string
		}{
			{"person_alice_to_bob_slash", `{"team":"core","slot":"alice/db"}`, `{"team":"core","slot":"bob/db"}`, ""},
			{"person_user_alice_to_bob", `{"team":"core","slot":"user:alice"}`, `{"team":"core","slot":"user:bob"}`, ""},
			{"person_dave_to_erin_slash", `{"team":"core","slot":"dave/db"}`, `{"team":"core","slot":"erin/db"}`, ""},
			{"person_user_grace_to_heidi", `{"team":"core","slot":"user:grace"}`, `{"team":"core","slot":"user:heidi"}`, ""},
			{"person_judy_to_mallory", `{"team":"core","slot":"judy/cache"}`, `{"team":"core","slot":"mallory/cache"}`, ""},
			{"coldcache_numeric_suffix", `{"team":"core","slot":"alice/5"}`, `{"team":"core","slot":"alice/7"}`, ""},
			{"cloud_region_protected", `{"vpc":"app-vpc","region":"us-east-1"}`, `{"vpc":"app-vpc","region":"eu-west-1"}`, ""},
			{"dotted_event_refused", `{"region":"us-east","event":"order.created"}`, `{"region":"us-east","event":"order.cancelled"}`, ""},
			{"dotted_value_refused", `{"team":"core","slot":"order.created"}`, `{"team":"core","slot":"order.cancelled"}`, ""},
			{"json_number_amount", `{"team":"core","amount":100}`, `{"team":"core","amount":250}`, ""},
			{"proven_switch_on", `{"team":"core","slot":"weekly"}`, `{"team":"core","slot":"monthly"}`, "1"},
		}
		for _, tc := range refuseCases {
			t.Run(tc.name, func(t *testing.T) {
				t.Setenv(provenswitch.Env, tc.proven)
				h := New(zap.NewNop()).(*HTTP)
				m1 := makeRow126PostMock("own-1", "/write_1", "placeholder", "N-1", t0)
				m1.Spec.HTTPReq.Body = tc.recBody
				db := &row126TestMockDb{
					filtered: []*models.Mock{m1},
					allMocks: []*models.Mock{m1},
					openTest: "tc-1",
					ownNames: map[string]bool{"own-1": true},
				}
				in := makeRow126PostReq(t, "/write_1", tc.live)
				liveDest := liveDestination(context.Background(), in)
				ownFn := func(m *models.Mock) bool { return m != nil && m.Name == "own-1" }
				n := h.newStrictNoiseFor(context.Background(), in, nil, nil, nil).withSources(db)

				served, _, _, err := h.tryRow126SoleOwnWrite(context.Background(), in, liveDest, []*models.Mock{m1}, ownFn, db, n, true)
				if err != nil {
					t.Fatalf("unexpected err: %v", err)
				}
				if served != nil {
					t.Fatalf("%s: expected refusal, got %q", tc.name, served.Name)
				}
			})
		}

		// Known value from earlier response/inbound must be refused.
		t.Run("known_answer_value_refused", func(t *testing.T) {
			t.Setenv(provenswitch.Env, "")
			h := New(zap.NewNop()).(*HTTP)
			m1 := makeRow126PostMock("own-1", "/words_write_1", "weekly", "N-1", t0)
			db := &row126TestMockDb{
				filtered:      []*models.Mock{m1},
				allMocks:      []*models.Mock{m1},
				openTest:      "tc-1",
				ownNames:      map[string]bool{"own-1": true},
				knownAnswerOf: map[string]bool{"monthly": true},
			}
			in := makeRow126PostReq(t, "/words_write_1", `{"team":"core","slot":"monthly"}`)
			liveDest := liveDestination(context.Background(), in)
			ownFn := func(m *models.Mock) bool { return m != nil && m.Name == "own-1" }
			n := h.newStrictNoiseFor(context.Background(), in, nil, nil, nil).withSources(db)

			served, _, _, err := h.tryRow126SoleOwnWrite(context.Background(), in, liveDest, []*models.Mock{m1}, ownFn, db, n, true)
			if err != nil || served != nil {
				t.Fatalf("known answer value must refuse, got served=%v err=%v", served, err)
			}
		})

		// Two own recordings on same route -> refused (cardinality != 1).
		t.Run("multiple_own_recordings_refused", func(t *testing.T) {
			t.Setenv(provenswitch.Env, "")
			h := New(zap.NewNop()).(*HTTP)
			m1 := makeRow126PostMock("own-1", "/words_write_1", "weekly", "N-1", t0)
			m2 := makeRow126PostMock("own-2", "/words_write_1", "daily", "N-2", t0.Add(time.Second))
			db := &row126TestMockDb{
				filtered: []*models.Mock{m1, m2},
				allMocks: []*models.Mock{m1, m2},
				openTest: "tc-1",
				ownNames: map[string]bool{"own-1": true, "own-2": true},
			}
			in := makeRow126PostReq(t, "/words_write_1", `{"team":"core","slot":"monthly"}`)
			liveDest := liveDestination(context.Background(), in)
			ownFn := func(m *models.Mock) bool { return m != nil && (m.Name == "own-1" || m.Name == "own-2") }
			n := h.newStrictNoiseFor(context.Background(), in, nil, nil, nil).withSources(db)

			served, _, _, err := h.tryRow126SoleOwnWrite(context.Background(), in, liveDest, []*models.Mock{m1, m2}, ownFn, db, n, true)
			if err != nil || served != nil {
				t.Fatalf("multiple own recordings must refuse, got served=%v err=%v", served, err)
			}
		})
	})
}
