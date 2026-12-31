package http_test

import (
	"fmt"
	"net/http"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	httpparser "go.keploy.io/server/v3/pkg/agent/proxy/integrations/http"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
)

// TestHTTP_1008_EqualExists_ReadBareData_OpenAndPause verifies the 12-cell
// Rule 2 table across all 6 cells (read, bare receipt write, data write x open,
// pause) when an equal recording exists in the set (used up or owned by tc-2):
//   - a recording fitting only by a learned mark (cust-b) is never stolen;
//   - a byte-equal READ is answered (open and pause);
//   - a byte-equal BARE-RECEIPT WRITE is confirmed (open and pause);
//   - a byte-equal DATA WRITE whose equal recording is used up is refused;
//   - tc-2 still receives its own recording afterward.
func TestHTTP_1008_EqualExists_ReadBareData_OpenAndPause(t *testing.T) {
	provenswitch.Pin(false)
	t.Cleanup(provenswitch.Unpin)

	base := time.Date(2026, 7, 7, 10, 0, 0, 0, time.UTC)

	type callKind struct {
		name         string
		method       string
		urlA, urlB   string
		bodyA, bodyB string
		respA, respB string
		noiseKey     string
		wantEqualOK  bool
	}
	kinds := []callKind{
		{
			name:        "read",
			method:      http.MethodGet,
			urlA:        "http://127.0.0.1:8097/api/1008/orders?customer=cust-a",
			urlB:        "http://127.0.0.1:8097/api/1008/orders?customer=cust-b",
			respA:       `{"customer":"cust-a","balance":100}`,
			respB:       `{"customer":"cust-b","balance":200}`,
			noiseKey:    "url.query.customer",
			wantEqualOK: true,
		},
		{
			name:        "bare_receipt",
			method:      http.MethodPost,
			urlA:        "http://127.0.0.1:8097/api/1008/ack",
			urlB:        "http://127.0.0.1:8097/api/1008/ack",
			bodyA:       `{"customer":"cust-a"}`,
			bodyB:       `{"customer":"cust-b"}`,
			respA:       `{"ok":true}`,
			respB:       `{"ok":true}`,
			noiseKey:    "body.customer",
			wantEqualOK: true,
		},
		{
			name:        "data_write",
			method:      http.MethodPost,
			urlA:        "http://127.0.0.1:8097/api/1008/orders",
			urlB:        "http://127.0.0.1:8097/api/1008/orders",
			bodyA:       `{"customer":"cust-a"}`,
			bodyB:       `{"customer":"cust-b"}`,
			respA:       `{"order_id":"ord-100","customer":"cust-a"}`,
			respB:       `{"order_id":"ord-200","customer":"cust-b"}`,
			noiseKey:    "body.customer",
			wantEqualOK: false,
		},
	}

	mkMock := func(name string, k callKind, isA bool, ts time.Time, perTest bool, marked bool) *models.Mock {
		u, b, resp := k.urlB, k.bodyB, k.respB
		if isA {
			u, b, resp = k.urlA, k.bodyA, k.respA
		}
		m := makeR5ProdMock(name, k.method, u, "", b, resp, ts, perTest)
		if marked {
			m.Spec.ReqBodyNoise = map[string][]string{k.noiseKey: {}}
		}
		return m
	}

	setRecorded := func(mm *proxy.MockManager, all []*models.Mock) {
		mm.SetRecordedOfKind(func(kind models.Kind, visit func(string, func() (*models.Mock, error)) bool) error {
			if kind != models.HTTP {
				return nil
			}
			for _, m := range all {
				mc := m
				if !visit(mc.Name, func() (*models.Mock, error) { return mc, nil }) {
					return nil
				}
			}
			return nil
		})
	}

	for _, k := range kinds {
		for _, state := range []string{"open", "pause"} {
			t.Run(fmt.Sprintf("%s/%s/equal_used_up", k.name, state), func(t *testing.T) {
				mm := proxy.NewMockManager(nil, nil, zap.NewNop())
				t.Cleanup(mm.Close)
				mm.SetExactMatching(true)
				mm.ResetForReplaySession()

				t1Start := base.Add(10 * time.Second)
				t1End := base.Add(20 * time.Second)
				t2Start := base.Add(30 * time.Second)
				t2End := base.Add(40 * time.Second)
				mm.SeedStartupCutoff(base.Add(5 * time.Second))
				mm.SeedRecordedWindows([]models.TestWindow{
					{TestCase: "tc-1", Start: t1Start, End: t1End},
					{TestCase: "tc-2", Start: t2Start, End: t2End},
				})

				var mA, mB, mTC2 *models.Mock
				if state == "open" {
					mA = mkMock("tc1-a", k, true, t1Start.Add(time.Second), true, false)
					mB = mkMock("tc1-b-marked", k, false, t1Start.Add(2*time.Second), true, true)
					mTC2 = mkMock("tc2-a", k, true, t2Start.Add(time.Second), true, false)
					setRecorded(mm, []*models.Mock{mA, mB, mTC2})
					mm.SetMocksWithWindow([]*models.Mock{mA, mB, mTC2}, nil, models.BaseTime, base.Add(60*time.Second))
					mm.ServeExactTest("tc-1", []*models.Mock{mA, mB})
				} else {
					mA = mkMock("tc1-a", k, true, t1Start.Add(time.Second), true, false)
					mB = mkMock("pause-b-marked", k, false, t1End.Add(time.Second), false, true)
					mTC2 = mkMock("tc2-a", k, true, t2Start.Add(time.Second), true, false)
					setRecorded(mm, []*models.Mock{mA, mB, mTC2})
					mm.SetMocksWithWindow([]*models.Mock{mA, mTC2}, []*models.Mock{mB}, models.BaseTime, base.Add(60*time.Second))
					mm.ServeExactTest("tc-1", []*models.Mock{mA})
				}

				h := httpparser.New(zap.NewNop())

				// Call 1 uses up equal recording mA inside tc-1.
				c1, mk1, rb1 := sendR5HTTP(t, h, mm, k.method, k.urlA, "", k.bodyA)
				if c1 != http.StatusOK || mk1 != mA.Name {
					t.Fatalf("call 1 (cust-a): got code=%d mock=%q body=%q, want 200 %q", c1, mk1, rb1, mA.Name)
				}
				if state == "pause" {
					mm.ServeExactPool("after-tc-1", []string{mB.Name})
				}

				// Call 2 repeats byte-equal cust-a while marked mB is still unspent.
				c2, mk2, rb2 := sendR5HTTP(t, h, mm, k.method, k.urlA, "", k.bodyA)
				if mk2 == mB.Name {
					t.Fatalf("call 2 (cust-a): STOLE marked %q (violates Rule 2)", mB.Name)
				}
				if k.wantEqualOK {
					if c2 != http.StatusOK || mk2 != mA.Name {
						t.Fatalf("call 2 (%s/%s): got code=%d mock=%q body=%q, want 200 %q", k.name, state, c2, mk2, rb2, mA.Name)
					}
				} else {
					if c2 != http.StatusBadGateway {
						t.Fatalf("call 2 (%s/%s): got code=%d mock=%q body=%q, want 502 refusal", k.name, state, c2, mk2, rb2)
					}
				}

				// Afterward tc-2 MUST still get its own recording.
				mm.ServeExactTest("tc-2", []*models.Mock{mTC2})
				c3, mk3, rb3 := sendR5HTTP(t, h, mm, k.method, k.urlA, "", k.bodyA)
				if c3 != http.StatusOK || mk3 != mTC2.Name {
					t.Fatalf("tc-2 own call: got code=%d mock=%q body=%q, want 200 %q", c3, mk3, rb3, mTC2.Name)
				}
			})

			t.Run(fmt.Sprintf("%s/%s/equal_in_other_test_tc2", k.name, state), func(t *testing.T) {
				mm := proxy.NewMockManager(nil, nil, zap.NewNop())
				t.Cleanup(mm.Close)
				mm.SetExactMatching(true)
				mm.ResetForReplaySession()

				t1Start := base.Add(10 * time.Second)
				t1End := base.Add(20 * time.Second)
				t2Start := base.Add(30 * time.Second)
				t2End := base.Add(40 * time.Second)
				mm.SeedStartupCutoff(base.Add(5 * time.Second))
				mm.SeedRecordedWindows([]models.TestWindow{
					{TestCase: "tc-1", Start: t1Start, End: t1End},
					{TestCase: "tc-2", Start: t2Start, End: t2End},
				})

				mTC2 := mkMock("tc2-a", k, true, t2Start.Add(time.Second), true, false)
				var mB *models.Mock
				if state == "open" {
					mB = mkMock("tc1-b-marked", k, false, t1Start.Add(time.Second), true, true)
					setRecorded(mm, []*models.Mock{mB, mTC2})
					mm.SetMocksWithWindow([]*models.Mock{mB, mTC2}, nil, models.BaseTime, base.Add(60*time.Second))
					mm.ServeExactTest("tc-1", []*models.Mock{mB})
				} else {
					mB = mkMock("pause-b-marked", k, false, t1End.Add(time.Second), false, true)
					setRecorded(mm, []*models.Mock{mB, mTC2})
					mm.SetMocksWithWindow([]*models.Mock{mTC2}, []*models.Mock{mB}, models.BaseTime, base.Add(60*time.Second))
					mm.ServeExactTest("tc-1", nil)
					mm.ServeExactPool("after-tc-1", []string{mB.Name})
				}

				h := httpparser.New(zap.NewNop())

				// Live call with cust-a when equal recording lives in tc-2 and current
				// scope only holds learned-marked cust-b: NEVER steal mB.
				c1, mk1, rb1 := sendR5HTTP(t, h, mm, k.method, k.urlA, "", k.bodyA)
				if mk1 == mB.Name {
					t.Fatalf("cust-a (%s/%s): STOLE marked %q when equal exists in tc-2", k.name, state, mB.Name)
				}
				if k.wantEqualOK {
					if c1 != http.StatusOK || mk1 != mTC2.Name {
						t.Fatalf("cust-a (%s/%s): got code=%d mock=%q body=%q, want 200 %q", k.name, state, c1, mk1, rb1, mTC2.Name)
					}
				} else {
					if c1 != http.StatusBadGateway {
						t.Fatalf("cust-a (%s/%s): got code=%d mock=%q body=%q, want 502 refusal", k.name, state, c1, mk1, rb1)
					}
				}

				// Afterward tc-2 MUST still get its own recording (unconsumed).
				mm.ServeExactTest("tc-2", []*models.Mock{mTC2})
				c2, mk2, rb2 := sendR5HTTP(t, h, mm, k.method, k.urlA, "", k.bodyA)
				if c2 != http.StatusOK || mk2 != mTC2.Name {
					t.Fatalf("tc-2 own call after %s/%s: got code=%d mock=%q body=%q, want 200 %q", k.name, state, c2, mk2, rb2, mTC2.Name)
				}
			})
		}
	}
}
