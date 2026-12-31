package integrations

import (
	"context"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mocknoise"
	"go.keploy.io/server/v3/pkg/models"
)

func TestExtractStartWHOFromJSON_Rows27And28(t *testing.T) {
	jwtLong := "Bearer " + strings.Repeat("a", 300)

	t.Run("valid_with_long_bearer_jwt_and_extra_places", func(t *testing.T) {
		raw := []byte(`{"raw_id":"44444444-4444-4444-8444-000000000001","email":"alice@start.test","auth_jwt":"` + jwtLong + `"}`)
		set := ExtractStartWHOFromJSON(raw, JSONWHOExtractOptions{}, mocknoise.StartWHOPlace{
			Path:  "conn.db",
			Value: "app_db",
		})
		if !set.Complete {
			t.Fatalf("expected Complete=true for valid JSON WHO")
		}
		got := make(map[string]string, len(set.Places))
		for _, p := range set.Places {
			got[p.Path] = p.Value
		}
		if got["email"] != "alice@start.test" {
			t.Fatalf("email WHO mismatch: got %q", got["email"])
		}
		if got["auth_jwt"] != jwtLong {
			t.Fatalf(">256B Bearer JWT WHO mismatch/truncated: len=%d want=%d", len(got["auth_jwt"]), len(jwtLong))
		}
		if got["conn.db"] != "app_db" {
			t.Fatalf("extra protocol WHO place missing: got %q", got["conn.db"])
		}
	})

	unreadable := []struct {
		name string
		raw  []byte
		opts JSONWHOExtractOptions
	}{
		{
			name: "truncated_corrupt_json",
			raw:  []byte(`{"raw_id":"55555555-5555-4555-8555-000000000001","email":"alice@start.test"`),
		},
		{
			name: "oversized_over_4096b_who",
			raw:  []byte(`{"raw_id":"55555555-5555-4555-8555-000000000001","email":"` + strings.Repeat("z", 4200) + `@start.test"}`),
		},
		{
			name: "nul_non_utf8_who",
			raw:  []byte("{\"raw_id\":\"55555555-5555-4555-8555-000000000001\",\"email\":\"alice\x00\xff@start.test\"}"),
		},
		{
			name: "duplicate_json_keys_who",
			raw:  []byte(`{"raw_id":"55555555-5555-4555-8555-000000000001","email":"alice@start.test","email":"bob@start.test"}`),
		},
		{
			name: "redacted_who_placeholder",
			raw:  []byte(`{"raw_id":"55555555-5555-4555-8555-000000000001","email":"[REDACTED]"}`),
		},
		{
			name: "explicitly_marked_who_field_fails_closed",
			raw:  []byte(`{"raw_id":"55555555-5555-4555-8555-000000000001","email":"alice@start.test"}`),
			opts: JSONWHOExtractOptions{
				MarkedFields: map[string]struct{}{"email": {}},
			},
		},
		{
			name: "trailing_garbage",
			raw:  []byte(`{"email":"alice@start.test"} garbage`),
		},
	}
	for _, tc := range unreadable {
		t.Run("unreadable_"+tc.name, func(t *testing.T) {
			set := ExtractStartWHOFromJSON(tc.raw, tc.opts)
			if set.Complete {
				t.Fatalf("expected Complete=false for %s, got Complete=true places=%+v", tc.name, set.Places)
			}
		})
	}

	t.Run("explicit_non_who_noise_mark_allowed", func(t *testing.T) {
		raw := []byte(`{"timestamp":"2026-12-30T00:00:00Z","email":"alice@start.test"}`)
		set := ExtractStartWHOFromJSON(raw, JSONWHOExtractOptions{
			MarkedFields: map[string]struct{}{"timestamp": {}},
		})
		if !set.Complete {
			t.Fatalf("explicit non-WHO noise mark should stay Complete=true")
		}
		if len(set.Places) != 1 || set.Places[0].Path != "email" || set.Places[0].Value != "alice@start.test" {
			t.Fatalf("unexpected WHO places: %+v", set.Places)
		}
	})
}

func TestStartServeIndexFor_MultiKindRestageAndClose(t *testing.T) {
	db := newAppStartIndexTestDb(1, nil)

	idxH2 := StartServeIndexFor(db, models.HTTP2)
	idxMySQL := StartServeIndexFor(db, models.MySQL)
	if idxH2 == nil || idxMySQL == nil || idxH2 == idxMySQL {
		t.Fatalf("expected distinct non-nil indexes per kind, got h2=%p mysql=%p", idxH2, idxMySQL)
	}

	var h2Runs, mysqlRuns atomic.Int64
	if err := idxH2.DoShapeOnce(context.Background(), "s", func(context.Context) error {
		h2Runs.Add(1)
		return nil
	}); err != nil {
		t.Fatalf("h2 DoShapeOnce: %v", err)
	}
	if err := idxMySQL.DoShapeOnce(context.Background(), "s", func(context.Context) error {
		mysqlRuns.Add(1)
		return nil
	}); err != nil {
		t.Fatalf("mysql DoShapeOnce: %v", err)
	}
	if h2Runs.Load() != 1 || mysqlRuns.Load() != 1 {
		t.Fatalf("expected 1 run each, got h2=%d mysql=%d", h2Runs.Load(), mysqlRuns.Load())
	}

	// Restage to generation 2: BOTH kinds must receive their own WhenRestaged
	// callback (no slot collision!) and reset cleanly.
	db.restage(2, nil)
	if err := idxH2.DoShapeOnce(context.Background(), "s", func(context.Context) error {
		h2Runs.Add(1)
		return nil
	}); err != nil {
		t.Fatalf("h2 post-restage DoShapeOnce: %v", err)
	}
	if err := idxMySQL.DoShapeOnce(context.Background(), "s", func(context.Context) error {
		mysqlRuns.Add(1)
		return nil
	}); err != nil {
		t.Fatalf("mysql post-restage DoShapeOnce: %v", err)
	}
	if h2Runs.Load() != 2 || mysqlRuns.Load() != 2 {
		t.Fatalf("expected both kinds to reset on restage, got h2=%d mysql=%d", h2Runs.Load(), mysqlRuns.Load())
	}

	// Close (generation 0): both must close and release without re-arming.
	db.restage(0, nil)
	db.mu.Lock()
	remainingHooks := len(db.restaged)
	db.mu.Unlock()
	if remainingHooks != 0 {
		t.Fatalf("expected 0 remaining WhenRestaged hooks after close (gen=0), got %d", remainingHooks)
	}
}

type errNotAtAppStartDb struct {
	MockMemDb
}

func (d *errNotAtAppStartDb) RangeAppStartByKeys(_ MockMemDb, _ models.Kind, _ []string, _ func(string, func() (*models.Mock, error)) bool) (bool, error) {
	return false, ErrNotAtAppStart
}

func TestRangeAppStartByKeysFunc_TranslatesErrNotAtAppStart(t *testing.T) {
	fn := RangeAppStartByKeysFunc(&errNotAtAppStartDb{}, models.HTTP2)
	used, err := fn("k1", func(string, func() (*models.Mock, error)) bool { return true })
	if err != nil || used {
		t.Fatalf("expected (false, nil) on ErrNotAtAppStart, got used=%v err=%v", used, err)
	}

	// Concurrent smoke on StartServeIndexFor under -race.
	db := newAppStartIndexTestDb(1, nil)
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			k := models.HTTP2
			if n%2 == 1 {
				k = models.MySQL
			}
			idx := StartServeIndexFor(db, k)
			_ = idx.DoShapeOnce(context.Background(), "concurrent", func(context.Context) error { return nil })
		}(i)
	}
	wg.Wait()
}
