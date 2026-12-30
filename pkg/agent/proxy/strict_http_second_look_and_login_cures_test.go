package proxy

import (
	"encoding/base64"
	"fmt"
	"net/http"
	"testing"
	"time"

	httpint "go.keploy.io/server/v3/pkg/agent/proxy/integrations/http"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func huntBasicAuth(user, pass string) string {
	return "Basic " + base64.StdEncoding.EncodeToString([]byte(user+":"+pass))
}

func TestStrictHTTP_OneCILoginTwoRecordedLoginsReadsNextUnusedBeforeRepeat(t *testing.T) {
	t.Setenv("KEPLOY_PROVEN", "")
	t0 := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
	elasticAuth := huntBasicAuth("elastic", "pw-elastic")
	catalogAuth := huntBasicAuth("catalog_ro", "pw-catalog")

	t.Run("unseen_second_login_read_serves_stock_9_before_repeat", func(t *testing.T) {
		mRead1 := makeDynHTTPMockWithHeaders("es-read-10", http.MethodGet, "es.local", "/inventory/_doc/42",
			"", "", `{"stock":10}`, t0.Add(time.Second), map[string]string{"Authorization": elasticAuth})
		mWrite := makeDynHTTPMockWithHeaders("es-write", http.MethodPost, "es.local", "/inventory/_doc/42",
			"application/json", `{"delta":-1}`, `{"ok":true}`, t0.Add(2*time.Second), map[string]string{"Authorization": elasticAuth})
		mRead2 := makeDynHTTPMockWithHeaders("es-read-9", http.MethodGet, "es.local", "/inventory/_doc/42",
			"", "", `{"stock":9}`, t0.Add(3*time.Second), map[string]string{"Authorization": catalogAuth})
		all := []*models.Mock{mRead1, mWrite, mRead2}
		for _, m := range all {
			m.TestModeInfo.Lifetime = models.LifetimePerTest
		}

		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.ResetForReplaySession()
		mm.ArmSetFence()
		mm.SeedRecordedWindows([]models.TestWindow{{TestCase: "test-1", Start: t0, End: t0.Add(5 * time.Second)}})
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, m := range all {
				mc := m
				if !visit(mc.Name, func() (*models.Mock, error) { return mc, nil }) {
					break
				}
			}
			return nil
		})
		mm.SetMocksWithWindow(all, nil, t0, t0.Add(5*time.Second))
		mm.ServeExactTest("test-1", all)

		h := httpint.New(zap.NewNop())
		st, body := sendRawHTTPWithHeaders(t, h, mm, http.MethodGet, "es.local", "/inventory/_doc/42",
			"", "", map[string]string{"Authorization": elasticAuth})
		if st != http.StatusOK || body != `{"stock":10}` {
			t.Fatalf("first read as elastic: got %d %q, want 200 stock=10", st, body)
		}
		st, body = sendRawHTTPWithHeaders(t, h, mm, http.MethodPost, "es.local", "/inventory/_doc/42",
			"application/json", `{"delta":-1}`, map[string]string{"Authorization": elasticAuth})
		if st != http.StatusOK || body != `{"ok":true}` {
			t.Fatalf("update write as elastic: got %d %q, want 200 ok", st, body)
		}
		st, body = sendRawHTTPWithHeaders(t, h, mm, http.MethodGet, "es.local", "/inventory/_doc/42",
			"", "", map[string]string{"Authorization": elasticAuth})
		if st != http.StatusOK || body != `{"stock":9}` {
			t.Fatalf("second read as single CI login must serve unused stock=9 before repeating: got %d %q", st, body)
		}
	})

	t.Run("seen_live_second_login_never_stolen_by_first_login_repeat", func(t *testing.T) {
		mSetup := makeDynHTTPMockWithHeaders("es-t0-catalog", http.MethodGet, "es.local", "/inventory/_doc/1",
			"", "", `{"stock":1}`, t0.Add(time.Second), map[string]string{"Authorization": catalogAuth})
		mRead1 := makeDynHTTPMockWithHeaders("es-read-10", http.MethodGet, "es.local", "/inventory/_doc/42",
			"", "", `{"stock":10}`, t0.Add(11*time.Second), map[string]string{"Authorization": elasticAuth})
		mRead2 := makeDynHTTPMockWithHeaders("es-read-9", http.MethodGet, "es.local", "/inventory/_doc/42",
			"", "", `{"stock":9}`, t0.Add(12*time.Second), map[string]string{"Authorization": catalogAuth})
		all := []*models.Mock{mSetup, mRead1, mRead2}
		for _, m := range all {
			m.TestModeInfo.Lifetime = models.LifetimePerTest
		}

		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.ResetForReplaySession()
		mm.ArmSetFence()
		mm.SeedRecordedWindows([]models.TestWindow{
			{TestCase: "test-0", Start: t0, End: t0.Add(5 * time.Second)},
			{TestCase: "test-1", Start: t0.Add(10 * time.Second), End: t0.Add(15 * time.Second)},
		})
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, m := range all {
				mc := m
				if !visit(mc.Name, func() (*models.Mock, error) { return mc, nil }) {
					break
				}
			}
			return nil
		})
		mm.SetMocksWithWindow(all, nil, t0, t0.Add(15*time.Second))
		h := httpint.New(zap.NewNop())

		// test-0 runs as catalog_ro so two live users are proven in this replay.
		mm.ServeExactTest("test-0", []*models.Mock{mSetup})
		if st, _ := sendRawHTTPWithHeaders(t, h, mm, http.MethodGet, "es.local", "/inventory/_doc/1",
			"", "", map[string]string{"Authorization": catalogAuth}); st != http.StatusOK {
			t.Fatalf("test-0 catalog_ro setup failed: %d", st)
		}

		mm.ServeExactTest("test-1", []*models.Mock{mRead1, mRead2})
		st, body := sendRawHTTPWithHeaders(t, h, mm, http.MethodGet, "es.local", "/inventory/_doc/42",
			"", "", map[string]string{"Authorization": elasticAuth})
		if st != http.StatusOK || body != `{"stock":10}` {
			t.Fatalf("first read as elastic: got %d %q", st, body)
		}
		st, body = sendRawHTTPWithHeaders(t, h, mm, http.MethodGet, "es.local", "/inventory/_doc/42",
			"", "", map[string]string{"Authorization": elasticAuth})
		if st != http.StatusOK || body != `{"stock":10}` {
			t.Fatalf("when catalog_ro is already seen live, elastic repeat must return stock=10, not steal catalog_ro: got %d %q", st, body)
		}
	})
}

func TestStrictHTTP_RenewedOpaqueBearerTokenEarlierInCI(t *testing.T) {
	t.Setenv("KEPLOY_PROVEN", "")
	t0 := time.Date(2026, 12, 26, 11, 0, 0, 0, time.UTC)

	t.Run("strictly_sequential_opaque_renewal_earlier_in_ci_answered", func(t *testing.T) {
		var all []*models.Mock
		var windows []models.TestWindow
		for i := 1; i <= 12; i++ {
			tok := "Bearer opaque-tok-1"
			if i >= 7 {
				tok = "Bearer opaque-tok-2"
			}
			ws := t0.Add(time.Duration(i*10) * time.Second)
			we := ws.Add(5 * time.Second)
			windows = append(windows, models.TestWindow{TestCase: fmt.Sprintf("test-%d", i), Start: ws, End: we})
			m := makeDynHTTPMockWithHeaders(
				fmt.Sprintf("msg-%d", i), http.MethodPost, "msg.local", "/v1/messages",
				"application/json", fmt.Sprintf(`{"seq":%d}`, i), fmt.Sprintf(`{"ack":%d}`, i),
				ws.Add(time.Second), map[string]string{"Authorization": tok},
			)
			m.TestModeInfo.Lifetime = models.LifetimePerTest
			all = append(all, m)
		}

		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.ResetForReplaySession()
		mm.ArmSetFence()
		mm.SeedRecordedWindows(windows)
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, m := range all {
				mc := m
				if !visit(mc.Name, func() (*models.Mock, error) { return mc, nil }) {
					break
				}
			}
			return nil
		})
		mm.SetMocksWithWindow(all, nil, models.BaseTime, t0.Add(200*time.Second))
		h := httpint.New(zap.NewNop())

		// Live CI renews after test 3 instead of test 6.
		for i := 1; i <= 6; i++ {
			tok := "Bearer opaque-tok-1"
			if i >= 4 {
				tok = "Bearer opaque-tok-2"
			}
			mm.ServeExactTest(fmt.Sprintf("test-%d", i), []*models.Mock{all[i-1]})
			st, body := sendRawHTTPWithHeaders(t, h, mm, http.MethodPost, "msg.local", "/v1/messages",
				"application/json", fmt.Sprintf(`{"seq":%d}`, i), map[string]string{"Authorization": tok})
			want := fmt.Sprintf(`{"ack":%d}`, i)
			if st != http.StatusOK || body != want {
				t.Fatalf("test-%d with %s: got %d %q, want 200 %s", i, tok, st, body, want)
			}
		}
	})

	t.Run("interleaved_opaque_tokens_still_refused", func(t *testing.T) {
		var all []*models.Mock
		var windows []models.TestWindow
		for i := 1; i <= 6; i++ {
			tok := "Bearer opaque-a"
			if i%2 == 0 {
				tok = "Bearer opaque-b"
			}
			ws := t0.Add(time.Duration(i*10) * time.Second)
			we := ws.Add(5 * time.Second)
			windows = append(windows, models.TestWindow{TestCase: fmt.Sprintf("test-%d", i), Start: ws, End: we})
			m := makeDynHTTPMockWithHeaders(
				fmt.Sprintf("inter-%d", i), http.MethodPost, "msg.local", "/v1/messages",
				"application/json", fmt.Sprintf(`{"seq":%d}`, i), fmt.Sprintf(`{"ack":%d}`, i),
				ws.Add(time.Second), map[string]string{"Authorization": tok},
			)
			m.TestModeInfo.Lifetime = models.LifetimePerTest
			all = append(all, m)
		}

		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.ResetForReplaySession()
		mm.ArmSetFence()
		mm.SeedRecordedWindows(windows)
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, m := range all {
				mc := m
				if !visit(mc.Name, func() (*models.Mock, error) { return mc, nil }) {
					break
				}
			}
			return nil
		})
		mm.SetMocksWithWindow(all, nil, models.BaseTime, t0.Add(100*time.Second))
		h := httpint.New(zap.NewNop())

		mm.ServeExactTest("test-1", []*models.Mock{all[0]})
		if st, _ := sendRawHTTPWithHeaders(t, h, mm, http.MethodPost, "msg.local", "/v1/messages",
			"application/json", `{"seq":1}`, map[string]string{"Authorization": "Bearer opaque-a"}); st != http.StatusOK {
			t.Fatalf("test-1 opaque-a failed: %d", st)
		}
		mm.ServeExactTest("test-3", []*models.Mock{all[2]})
		if st, body := sendRawHTTPWithHeaders(t, h, mm, http.MethodPost, "msg.local", "/v1/messages",
			"application/json", `{"seq":3}`, map[string]string{"Authorization": "Bearer opaque-b"}); st == http.StatusOK {
			t.Fatalf("interleaved opaque-b on opaque-a test-3 must refuse, got 200 %q", body)
		}
	})
}

func TestStrictHTTP_BackgroundWriteSameBodyOwnedByFutureTestPlainReceipt(t *testing.T) {
	t.Setenv("KEPLOY_PROVEN", "")
	t0 := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)

	t.Run("uniform_plain_receipt_served_non_consumingly_and_future_test_preserved", func(t *testing.T) {
		mBG1 := makeDynHTTPMock("metrics-bg-2", http.MethodPost, "metrics.local", "/metrics",
			"application/json", `{"queue":2}`, `{}`, t0.Add(1*time.Second))
		mBG1.Spec.HTTPResp.StatusCode = http.StatusAccepted
		mBG1.TestModeInfo.Lifetime = models.LifetimeSession
		mBG2 := makeDynHTTPMock("metrics-bg-4", http.MethodPost, "metrics.local", "/metrics",
			"application/json", `{"queue":4}`, `{}`, t0.Add(2*time.Second))
		mBG2.Spec.HTTPResp.StatusCode = http.StatusAccepted
		mBG2.TestModeInfo.Lifetime = models.LifetimeSession
		mT7 := makeDynHTTPMock("metrics-t7-3", http.MethodPost, "metrics.local", "/metrics",
			"application/json", `{"queue":3}`, `{}`, t0.Add(70*time.Second))
		mT7.Spec.HTTPResp.StatusCode = http.StatusAccepted
		mT7.TestModeInfo.Lifetime = models.LifetimePerTest

		all := []*models.Mock{mBG1, mBG2, mT7}
		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.ResetForReplaySession()
		mm.ArmSetFence()
		mm.SeedRecordedWindows([]models.TestWindow{
			{TestCase: "test-7", Start: t0.Add(65 * time.Second), End: t0.Add(75 * time.Second)},
		})
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, m := range all {
				mc := m
				if !visit(mc.Name, func() (*models.Mock, error) { return mc, nil }) {
					break
				}
			}
			return nil
		})
		mm.SetMocksWithWindow(nil, []*models.Mock{mBG1, mBG2}, models.BaseTime, t0.Add(100*time.Second))
		mm.ServeExactPool("between", []string{"metrics-bg-2", "metrics-bg-4"})

		h := httpint.New(zap.NewNop())
		st, body := sendRawHTTPWithHeaders(t, h, mm, http.MethodPost, "metrics.local", "/metrics",
			"application/json", `{"queue":3}`, nil)
		if st != http.StatusAccepted || body != `{}` {
			t.Fatalf("between-tests uniform plain receipt write must answer 202 {}: got %d %q", st, body)
		}

		// test-7 later still gets its own unconsumed recording.
		mm.ServeExactTest("test-7", []*models.Mock{mT7})
		st, body = sendRawHTTPWithHeaders(t, h, mm, http.MethodPost, "metrics.local", "/metrics",
			"application/json", `{"queue":3}`, nil)
		if st != http.StatusAccepted || body != `{}` {
			t.Fatalf("test-7 own recording must remain unconsumed: got %d %q", st, body)
		}
	})

	t.Run("distinct_per_call_answer_owned_by_future_test_still_refused", func(t *testing.T) {
		mBG1 := makeDynHTTPMock("ord-bg-2", http.MethodPost, "orders.local", "/v1/orders",
			"application/json", `{"queue":2}`, `{"id":"ord-2"}`, t0.Add(1*time.Second))
		mBG1.TestModeInfo.Lifetime = models.LifetimeSession
		mBG2 := makeDynHTTPMock("ord-bg-4", http.MethodPost, "orders.local", "/v1/orders",
			"application/json", `{"queue":4}`, `{"id":"ord-4"}`, t0.Add(2*time.Second))
		mBG2.TestModeInfo.Lifetime = models.LifetimeSession
		mT7 := makeDynHTTPMock("ord-t7-3", http.MethodPost, "orders.local", "/v1/orders",
			"application/json", `{"queue":3}`, `{"id":"ord-7"}`, t0.Add(70*time.Second))
		mT7.TestModeInfo.Lifetime = models.LifetimePerTest

		all := []*models.Mock{mBG1, mBG2, mT7}
		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.ResetForReplaySession()
		mm.ArmSetFence()
		mm.SeedRecordedWindows([]models.TestWindow{
			{TestCase: "test-7", Start: t0.Add(65 * time.Second), End: t0.Add(75 * time.Second)},
		})
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, m := range all {
				mc := m
				if !visit(mc.Name, func() (*models.Mock, error) { return mc, nil }) {
					break
				}
			}
			return nil
		})
		mm.SetMocksWithWindow(nil, []*models.Mock{mBG1, mBG2}, models.BaseTime, t0.Add(100*time.Second))
		mm.ServeExactPool("between", []string{"ord-bg-2", "ord-bg-4"})

		h := httpint.New(zap.NewNop())
		st, body := sendRawHTTPWithHeaders(t, h, mm, http.MethodPost, "orders.local", "/v1/orders",
			"application/json", `{"queue":3}`, nil)
		if st == http.StatusOK {
			t.Fatalf("distinct per-call answer owned by future test must refuse, got 200 %q", body)
		}
	})
}

func TestStrictHTTP_SecondLookExactIncludingMarkedFieldsFirst(t *testing.T) {
	t.Setenv("KEPLOY_PROVEN", "")
	t0 := time.Date(2026, 12, 26, 12, 30, 0, 0, time.UTC)

	// mock-26 (id=21) is unowned with a learned noise mark on body.id;
	// mock-29 (id=22) belongs to test-22 (which has already begun & closed);
	// mock-31 (id=23) belongs to test-23 (which has NOT begun yet).
	m21 := makeDynHTTPMock("mock-26", http.MethodPost, "127.0.0.1:8097", "/metrics",
		"application/json", `{"id":21,"name":"orders","value":1}`, `{"accepted":21}`, t0.Add(1*time.Second))
	m21.TestModeInfo.Lifetime = models.LifetimeSession
	m21.Noise = []string{"body.id"}
	m21.Spec.ReqBodyNoise = map[string][]string{"body.id": {""}}

	m22 := makeDynHTTPMock("mock-29", http.MethodPost, "127.0.0.1:8097", "/metrics",
		"application/json", `{"id":22,"name":"orders","value":1}`, `{"accepted":22}`, t0.Add(20*time.Second))
	m22.TestModeInfo.Lifetime = models.LifetimePerTest

	m23 := makeDynHTTPMock("mock-31", http.MethodPost, "127.0.0.1:8097", "/metrics",
		"application/json", `{"id":23,"name":"orders","value":1}`, `{"accepted":23}`, t0.Add(40*time.Second))
	m23.TestModeInfo.Lifetime = models.LifetimePerTest

	all := []*models.Mock{m21, m22, m23}
	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.SetExactMatching(true)
	mm.ResetForReplaySession()
	mm.ArmSetFence()
	mm.SeedRecordedWindows([]models.TestWindow{
		{TestCase: "test-22", Start: t0.Add(15 * time.Second), End: t0.Add(25 * time.Second)},
		{TestCase: "test-23", Start: t0.Add(35 * time.Second), End: t0.Add(45 * time.Second)},
	})
	mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
		for _, m := range all {
			mc := m
			if !visit(mc.Name, func() (*models.Mock, error) { return mc, nil }) {
				break
			}
		}
		return nil
	})
	// Stage the test set once, open test-22 so StagedOwnerBegun("mock-29") becomes true,
	// then close into the between-tests pool holding m21 (marked).
	mm.SetMocksWithWindow(nil, []*models.Mock{m21}, models.BaseTime, t0.Add(60*time.Second))
	mm.ServeExactTest("test-22", []*models.Mock{m22})
	mm.ServeExactPool("between", []string{"mock-26"})

	h := httpint.New(zap.NewNop())
	// Late call 22 arrives after test-22 closed: must get its own exact recording mock-29 (accepted:22),
	// NOT mock-26 (accepted:21) via noise mark and NOT 502!
	st, body := sendRawHTTPWithHeaders(t, h, mm, http.MethodPost, "127.0.0.1:8097", "/metrics",
		"application/json", `{"id":22,"name":"orders","value":1}`, nil)
	if st != http.StatusOK || body != `{"accepted":22}` {
		t.Fatalf("late call 22 after test-22 began must serve exact mock-29 (accepted:22): got %d %q", st, body)
	}

	// Call 23 belongs to test-23 which has NOT begun yet: must NOT steal mock-31 and must NOT answer with mock-26.
	st, body = sendRawHTTPWithHeaders(t, h, mm, http.MethodPost, "127.0.0.1:8097", "/metrics",
		"application/json", `{"id":23,"name":"orders","value":1}`, nil)
	if st == http.StatusOK {
		t.Fatalf("call 23 belonging to unstarted test-23 must refuse, got 200 %q", body)
	}
}
