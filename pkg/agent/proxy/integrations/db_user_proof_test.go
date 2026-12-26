package integrations_test

import (
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func makePGProofQueryMock(name, user, db, sql string, idVal int64, ts time.Time) *models.Mock {
	return &models.Mock{
		Name: name,
		Kind: models.PostgresV3,
		Spec: models.MockSpec{
			Metadata:         map[string]string{"user": user, "database": db},
			ReqTimestampMock: ts,
			ResTimestampMock: ts.Add(time.Millisecond),
			PostgresV3: &models.PostgresV3Spec{
				Type: models.PostgresV3TypeQuery,
				Query: &models.PostgresV3QuerySpec{
					SQLNormalized:    sql,
					PrecedingTxState: "idle",
					Response: &models.PostgresV3Response{
						RowDescription:  []models.PostgresV3ColumnDescriptor{{Name: "id", TypeOID: 23}},
						Rows:            []models.PostgresV3Cells{{models.NewValueCell(idVal)}},
						CommandComplete: "SELECT 1",
					},
				},
			},
		},
	}
}

func makePGAlt4(t0 time.Time, sql string, valA, valB int64) []*models.Mock {
	return []*models.Mock{
		makePGProofQueryMock("m-a1", "tenant_a", "app", sql, valA, t0.Add(1*time.Second)),
		makePGProofQueryMock("m-b1", "tenant_b", "app", sql, valB, t0.Add(2*time.Second)),
		makePGProofQueryMock("m-a2", "tenant_a", "app", sql, valA, t0.Add(3*time.Second)),
		makePGProofQueryMock("m-b2", "tenant_b", "app", sql, valB, t0.Add(4*time.Second)),
	}
}

func TestDBUserViewProofFor_SingleKindPerSetCacheAndRestage(t *testing.T) {
	t0 := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
	sqlItems := "SELECT id FROM items"
	qItems := models.DBUserProofQuestion{Kind: models.PostgresV3, Database: "app", Statement: sqlItems}
	qOther := models.DBUserProofQuestion{Kind: models.PostgresV3, Database: "app", Statement: "SELECT id FROM countries"}

	t.Run("single_kind_only_no_second_decode_and_rearms_across_restages", func(t *testing.T) {
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		defer mm.Close()

		set1 := makePGAlt4(t0, sqlItems, 1, 2)
		var scans, allScans, otherKindLoads, pgLoads atomic.Int32
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			allScans.Add(1)
			return nil
		})
		mm.SetRecordedOfKind(func(kind models.Kind, visit func(name string, load func() (*models.Mock, error)) bool) error {
			if kind != models.PostgresV3 {
				otherKindLoads.Add(1)
				return nil
			}
			scans.Add(1)
			for _, mk := range set1 {
				m := mk
				if !visit(m.Name, func() (*models.Mock, error) { pgLoads.Add(1); return m, nil }) {
					break
				}
			}
			return nil
		})
		mm.SetFilteredMocks([]*models.Mock{set1[0]})

		var wg sync.WaitGroup
		for i := 0; i < 8; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				p := integrations.DBUserViewProofFor(mm, models.PostgresV3)
				if !p.UsersSeeDifferentDataOn(qItems, "tenant_a", "tenant_b") {
					t.Errorf("concurrent proof missed proven question")
				}
				if p.UsersSeeDifferentDataOn(qOther, "tenant_a", "tenant_b") {
					t.Errorf("proof leaked to another question")
				}
			}()
		}
		wg.Wait()
		if scans.Load() != 1 || allScans.Load() != 0 || otherKindLoads.Load() != 0 {
			t.Fatalf("expected 1 single-kind scan, 0 RangeAll, 0 other-kind; got scans=%d all=%d other=%d", scans.Load(), allScans.Load(), otherKindLoads.Load())
		}
		if pgLoads.Load() != 3 { // set1[0] is resident (zero decode!), only set1[1..3] load from disk
			t.Fatalf("expected resident mock skipped without second decode (3 disk loads), got %d", pgLoads.Load())
		}

		// Restaging Set 2 with identical answers must invalidate Set 1's cache.
		set2 := makePGAlt4(t0.Add(10*time.Second), sqlItems, 1, 1)
		mm.SetRecordedOfKind(func(kind models.Kind, visit func(name string, load func() (*models.Mock, error)) bool) error {
			if kind != models.PostgresV3 {
				return nil
			}
			scans.Add(1)
			for _, mk := range set2 {
				m := mk
				if !visit(m.Name, func() (*models.Mock, error) { return m, nil }) {
					break
				}
			}
			return nil
		})
		mm.SetFilteredMocks(set2)

		p2 := integrations.DBUserViewProofFor(mm, models.PostgresV3)
		if p2.UsersSeeDifferentDataOn(qItems, "tenant_a", "tenant_b") {
			t.Fatal("restaged Set 2 with identical answers must NOT inherit Set 1's proof")
		}
		if scans.Load() != 2 {
			t.Fatalf("expected 2nd scan after Set 2 restage, got %d", scans.Load())
		}

		// Restaging Set 3 verifies WhenRestaged re-armed after Set 2.
		set3 := makePGAlt4(t0.Add(20*time.Second), sqlItems, 10, 20)
		mm.SetRecordedOfKind(func(kind models.Kind, visit func(name string, load func() (*models.Mock, error)) bool) error {
			if kind != models.PostgresV3 {
				return nil
			}
			scans.Add(1)
			for _, mk := range set3 {
				m := mk
				if !visit(m.Name, func() (*models.Mock, error) { return m, nil }) {
					break
				}
			}
			return nil
		})
		mm.SetFilteredMocks(set3)

		p3 := integrations.DBUserViewProofFor(mm, models.PostgresV3)
		if !p3.UsersSeeDifferentDataOn(qItems, "tenant_a", "tenant_b") {
			t.Fatal("restaged Set 3 must invalidate Set 2's cache via re-armed WhenRestaged")
		}
		if scans.Load() != 3 {
			t.Fatalf("expected 3rd scan after Set 3 restage, got %d", scans.Load())
		}
	})

	t.Run("load_error_fails_closed_incomplete_and_restage_recovers", func(t *testing.T) {
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		defer mm.Close()

		set := makePGAlt4(t0, sqlItems, 1, 2)
		mm.SetRecordedOfKind(func(kind models.Kind, visit func(name string, load func() (*models.Mock, error)) bool) error {
			if !visit(set[0].Name, func() (*models.Mock, error) { return set[0], nil }) {
				return nil
			}
			visit("broken-write", func() (*models.Mock, error) { return nil, errors.New("spilled file unreadable") })
			return nil
		})
		mm.SetFilteredMocks(set[:1])

		p1 := integrations.DBUserViewProofFor(mm, models.PostgresV3)
		if !p1.Incomplete() || p1.UsersSeeDifferentDataOn(qItems, "tenant_a", "tenant_b") {
			t.Fatal("load error must fail closed with Incomplete() == true")
		}

		mm.SetRecordedOfKind(func(kind models.Kind, visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, mk := range set {
				m := mk
				if !visit(m.Name, func() (*models.Mock, error) { return m, nil }) {
					break
				}
			}
			return nil
		})
		mm.SetFilteredMocks(set)

		p2 := integrations.DBUserViewProofFor(mm, models.PostgresV3)
		if p2.Incomplete() || !p2.UsersSeeDifferentDataOn(qItems, "tenant_a", "tenant_b") {
			t.Fatal("clean restaged set must recover and prove difference")
		}
	})

	t.Run("moved_held_scope_fails_closed_without_poisoning_root", func(t *testing.T) {
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		defer mm.Close()

		set2 := makePGAlt4(t0, sqlItems, 1, 2)
		mm.SetRecordedOfKind(func(kind models.Kind, visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, mk := range set2 {
				m := mk
				if !visit(m.Name, func() (*models.Mock, error) { return m, nil }) {
					break
				}
			}
			return nil
		})
		mm.SetFilteredMocks(set2)

		movedMidScan := &stubMovedScope{MockManager: mm, gen: mm.RecordedSetGen(), partial: set2[:1]}
		pHeld := integrations.DBUserViewProofFor(movedMidScan, models.PostgresV3)
		if !pHeld.Incomplete() || pHeld.UsersSeeDifferentDataOn(qItems, "tenant_a", "tenant_b") {
			t.Fatal("moved heldScope must fail closed")
		}
		pRoot := integrations.DBUserViewProofFor(mm, models.PostgresV3)
		if pRoot.Incomplete() || !pRoot.UsersSeeDifferentDataOn(qItems, "tenant_a", "tenant_b") {
			t.Fatal("wrapper incomplete result must NOT poison root MockManager cache")
		}
		// B6: concurrent failing wrapper must NOT share incompleteProof with healthy root via inFlight.
		mm2 := proxy.NewMockManager(nil, nil, zap.NewNop())
		defer mm2.Close()
		set3 := makePGAlt4(t0, sqlItems, 1, 2)
		mm2.SetRecordedOfKind(func(kind models.Kind, visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, mk := range set3 {
				m := mk
				if !visit(m.Name, func() (*models.Mock, error) { return m, nil }) {
					break
				}
			}
			return nil
		})
		mm2.SetFilteredMocks(set3)
		entered := make(chan struct{})
		release := make(chan struct{})
		slowMoved := &stubMovedScope{MockManager: mm2, gen: mm2.RecordedSetGen(), partial: set3[:1], entered: entered, release: release}
		var wg2 sync.WaitGroup
		wg2.Add(2)
		go func() {
			defer wg2.Done()
			if !integrations.DBUserViewProofFor(slowMoved, models.PostgresV3).Incomplete() {
				t.Errorf("B6: moved wrapper must fail closed")
			}
		}()
		go func() {
			defer wg2.Done()
			<-entered
			p := integrations.DBUserViewProofFor(mm2, models.PostgresV3)
			close(release)
			if p.Incomplete() || !p.UsersSeeDifferentDataOn(qItems, "tenant_a", "tenant_b") {
				t.Errorf("B6: healthy root must not receive wrapper's incompleteProof via inFlight")
			}
		}()
		wg2.Wait()
		movedBefore := &stubMovedScope{MockManager: mm, gen: integrations.RestagedGeneration}
		if !integrations.DBUserViewProofFor(movedBefore, models.PostgresV3).Incomplete() {
			t.Fatal("RestagedGeneration must fail closed immediately")
		}
	})

	t.Run("held_store_caches_incomplete_and_shares_flight", func(t *testing.T) {
		// (a) 100 calls on a held store with one unreadable recording = 1 scan;
		// root is not poisoned and restaging clears the cached incomplete result.
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		defer mm.Close()

		set := makePGAlt4(t0, sqlItems, 1, 2)
		var scans atomic.Int32
		broken := true
		mm.SetRecordedOfKind(func(kind models.Kind, visit func(name string, load func() (*models.Mock, error)) bool) error {
			if kind != models.PostgresV3 {
				return nil
			}
			scans.Add(1)
			if broken {
				if !visit(set[0].Name, func() (*models.Mock, error) { return set[0], nil }) {
					return nil
				}
				visit("unreadable-rec", func() (*models.Mock, error) { return nil, errors.New("corrupt recording") })
				return nil
			}
			for _, mk := range set {
				m := mk
				if !visit(m.Name, func() (*models.Mock, error) { return m, nil }) {
					break
				}
			}
			return nil
		})
		mm.SetFilteredMocks(set[:1])

		held := &stubHeldWrapper{MockManager: mm, gen: mm.RecordedSetGen()}
		for i := 0; i < 100; i++ {
			p := integrations.DBUserViewProofFor(held, models.PostgresV3)
			if !p.Incomplete() || p.UsersSeeDifferentDataOn(qItems, "tenant_a", "tenant_b") {
				t.Fatalf("call %d: expected incomplete proof on unreadable recording", i)
			}
		}
		if got := scans.Load(); got != 1 {
			t.Fatalf("100 calls on held store with unreadable recording: want 1 scan, got %d", got)
		}

		// Restaging clears the cached held incomplete result so the next held call recovers.
		broken = false
		mm.SetFilteredMocks(set)
		held2 := &stubHeldWrapper{MockManager: mm, gen: mm.RecordedSetGen()}
		pRec := integrations.DBUserViewProofFor(held2, models.PostgresV3)
		if pRec.Incomplete() || !pRec.UsersSeeDifferentDataOn(qItems, "tenant_a", "tenant_b") {
			t.Fatal("restaged clean set must invalidate cached held incomplete proof")
		}
		if got := scans.Load(); got != 2 {
			t.Fatalf("after restage: want 2 total scans, got %d", got)
		}

		// (b) 32 concurrent held-store callers at once = 1 scan (own flight, not shared with root).
		mm32 := proxy.NewMockManager(nil, nil, zap.NewNop())
		defer mm32.Close()
		var scans32 atomic.Int32
		firstEntered := make(chan struct{})
		gate := make(chan struct{})
		var entered32 atomic.Int32
		mm32.SetRecordedOfKind(func(kind models.Kind, visit func(name string, load func() (*models.Mock, error)) bool) error {
			if kind != models.PostgresV3 {
				return nil
			}
			scans32.Add(1)
			if entered32.Add(1) == 1 {
				close(firstEntered)
				<-gate
			}
			for _, mk := range set {
				m := mk
				if !visit(m.Name, func() (*models.Mock, error) { return m, nil }) {
					break
				}
			}
			return nil
		})
		mm32.SetFilteredMocks(set)

		const workers = 32
		start := make(chan struct{})
		var wg sync.WaitGroup
		for i := 0; i < workers; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				h := &stubHeldWrapper{MockManager: mm32, gen: mm32.RecordedSetGen()}
				<-start
				p := integrations.DBUserViewProofFor(h, models.PostgresV3)
				if p.Incomplete() || !p.UsersSeeDifferentDataOn(qItems, "tenant_a", "tenant_b") {
					t.Errorf("concurrent held caller missed proven question")
				}
			}()
		}
		close(start)
		<-firstEntered
		time.Sleep(40 * time.Millisecond)
		close(gate)
		wg.Wait()
		if got := scans32.Load(); got != 1 {
			t.Fatalf("32 concurrent held-store calls: want 1 scan, got %d", got)
		}

		// Also verify 32 concurrent held-store callers on an unreadable recording = 1 scan.
		mm32Err := proxy.NewMockManager(nil, nil, zap.NewNop())
		defer mm32Err.Close()
		var scans32Err atomic.Int32
		firstErrEntered := make(chan struct{})
		gateErr := make(chan struct{})
		var entered32Err atomic.Int32
		mm32Err.SetRecordedOfKind(func(kind models.Kind, visit func(name string, load func() (*models.Mock, error)) bool) error {
			if kind != models.PostgresV3 {
				return nil
			}
			scans32Err.Add(1)
			if entered32Err.Add(1) == 1 {
				close(firstErrEntered)
				<-gateErr
			}
			visit("broken-rec", func() (*models.Mock, error) { return nil, errors.New("corrupt") })
			return nil
		})
		mm32Err.SetFilteredMocks(set[:1])

		startErr := make(chan struct{})
		var wgErr sync.WaitGroup
		for i := 0; i < workers; i++ {
			wgErr.Add(1)
			go func() {
				defer wgErr.Done()
				h := &stubHeldWrapper{MockManager: mm32Err, gen: mm32Err.RecordedSetGen()}
				<-startErr
				p := integrations.DBUserViewProofFor(h, models.PostgresV3)
				if !p.Incomplete() {
					t.Errorf("concurrent held caller on unreadable recording must be incomplete")
				}
			}()
		}
		close(startErr)
		<-firstErrEntered
		time.Sleep(40 * time.Millisecond)
		close(gateErr)
		wgErr.Wait()
		if got := scans32Err.Load(); got != 1 {
			t.Fatalf("32 concurrent held-store calls on unreadable recording: want 1 scan, got %d", got)
		}
	})

	t.Run("resident_set_with_SetRecordedAll_only_proves_without_incomplete", func(t *testing.T) {
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		defer mm.Close()

		set := makePGAlt4(t0, sqlItems, 1, 2)
		httpMock := &models.Mock{Name: "http-1", Kind: models.HTTP}
		mm.SetRecordedOfKind(nil)
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, mk := range append([]*models.Mock{httpMock}, set...) {
				m := mk
				if !visit(m.Name, func() (*models.Mock, error) { return m, nil }) {
					break
				}
			}
			return nil
		})
		mm.SetFilteredMocks(set)

		p := integrations.DBUserViewProofFor(mm, models.PostgresV3)
		if p.Incomplete() || !p.UsersSeeDifferentDataOn(qItems, "tenant_a", "tenant_b") {
			t.Fatal("resident set with SetRecordedAll only (SetRecordedOfKind(nil)) must prove without returning incomplete")
		}
	})

	t.Run("staging_to_recorded_gen_transition_and_fallback_pools", func(t *testing.T) {
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		defer mm.Close()
		set := makePGAlt4(t0, sqlItems, 1, 2)
		ks := &stubKeySrcStore{MockManager: mm, stagingEpoch: 10, recordedGen: 0, mocks: set[:1]}
		if integrations.DBUserViewProofFor(ks, models.PostgresV3).UsersSeeDifferentDataOn(qItems, "tenant_a", "tenant_b") {
			t.Fatal("single mock under StagingEpoch must not prove")
		}
		ks.recordedGen = 1
		ks.mocks = set
		if !integrations.DBUserViewProofFor(ks, models.PostgresV3).UsersSeeDifferentDataOn(qItems, "tenant_a", "tenant_b") {
			t.Fatal("StagingEpoch(10) -> RecordedSetGen(1) switch must invalidate cache")
		}
		if !integrations.DBUserViewProofFor(nil, models.PostgresV3, set[:2], set[2:]).UsersSeeDifferentDataOn(qItems, "tenant_a", "tenant_b") {
			t.Fatal("fallbackPools must work when db is nil")
		}
	})

	t.Run("scale_50k_mixed_250MB_zero_other_kind_decodes", func(t *testing.T) {
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		defer mm.Close()
		const (
			httpCount = 45000
			pgCount   = 5000
			bodySize  = 5200 // 50,000 * 5.2 KB >= 260 MB
		)
		padA := strings.Repeat("x", bodySize)
		padB := strings.Repeat("y", bodySize)
		var httpDecoded, pgDecoded atomic.Int32
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			httpDecoded.Add(httpCount)
			return nil
		})
		mm.SetRecordedOfKind(func(kind models.Kind, visit func(name string, load func() (*models.Mock, error)) bool) error {
			if kind != models.PostgresV3 {
				httpDecoded.Add(1)
				return nil
			}
			for i := 0; i < pgCount; i++ {
				idx := i
				if !visit("pg-"+string(rune('a'+idx%26))+string(rune('0'+idx%10))+time.Duration(idx).String(), func() (*models.Mock, error) {
					pgDecoded.Add(1)
					u, val := "tenant_a", padA
					if idx%2 == 1 {
						u, val = "tenant_b", padB
					}
					sql := sqlItems
					if idx >= 4 {
						sql = "SELECT id FROM other_tbl"
						val = padA
					}
					return &models.Mock{
						Kind: models.PostgresV3,
						Spec: models.MockSpec{
							Metadata:         map[string]string{"user": u, "database": "app"},
							ReqTimestampMock: t0.Add(time.Duration(idx) * 10 * time.Millisecond),
							PostgresV3: &models.PostgresV3Spec{
								Query: &models.PostgresV3QuerySpec{
									SQLNormalized:    sql,
									PrecedingTxState: "idle",
									Response: &models.PostgresV3Response{
										Rows:            []models.PostgresV3Cells{{models.NewValueCell(val)}},
										CommandComplete: "SELECT 1",
									},
								},
							},
						},
					}, nil
				}) {
					break
				}
			}
			return nil
		})
		mm.SetFilteredMocks(nil)

		start := time.Now()
		p := integrations.DBUserViewProofFor(mm, models.PostgresV3)
		elapsed := time.Since(start)
		if p.Incomplete() || !p.UsersSeeDifferentDataOn(qItems, "tenant_a", "tenant_b") {
			t.Fatal("mixed 50k store proof missed proven PG question")
		}
		// Second call hits cache with zero additional decodes.
		_ = integrations.DBUserViewProofFor(mm, models.PostgresV3)
		if httpDecoded.Load() != 0 {
			t.Fatalf("expected 0 HTTP/other-kind decodes, got %d", httpDecoded.Load())
		}
		if pgDecoded.Load() != pgCount {
			t.Fatalf("expected exactly %d PG decodes (no second decode), got %d", pgCount, pgDecoded.Load())
		}
		t.Logf("MIXED_50K_250MB: http_skipped=%d pg_decoded=%d other_decoded=%d elapsed=%v",
			httpCount, pgDecoded.Load(), httpDecoded.Load(), elapsed)
	})
}

type stubKeySrcStore struct {
	*proxy.MockManager
	stagingEpoch uint64
	recordedGen  uint64
	mocks        []*models.Mock
}

func (s *stubKeySrcStore) RootMockMemDb() integrations.MockMemDb { return s }
func (s *stubKeySrcStore) RecordedSetGen() uint64                { return s.recordedGen }
func (s *stubKeySrcStore) StagingEpoch() uint64                  { return s.stagingEpoch }
func (s *stubKeySrcStore) RangeRecordedSet(kind models.Kind, visit func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
	for _, mk := range s.mocks {
		m := mk
		if !visit(m.Name, func() (*models.Mock, error) { return m, nil }) {
			break
		}
	}
	return true, nil
}

type stubHeldWrapper struct {
	*proxy.MockManager
	gen uint64
}

func (s *stubHeldWrapper) RootMockMemDb() integrations.MockMemDb { return s.MockManager }
func (s *stubHeldWrapper) RecordedSetGen() uint64                { return s.gen }
func (s *stubHeldWrapper) StagingEpoch() uint64                  { return s.gen }

type stubMovedScope struct {
	*proxy.MockManager
	gen     uint64
	partial []*models.Mock
	entered chan struct{}
	release chan struct{}
}

func (s *stubMovedScope) RootMockMemDb() integrations.MockMemDb { return s.MockManager }
func (s *stubMovedScope) RecordedSetGen() uint64                { return s.gen }
func (s *stubMovedScope) StagingEpoch() uint64                  { return s.gen }
func (s *stubMovedScope) RangeRecordedSet(kind models.Kind, visit func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
	if s.entered != nil {
		close(s.entered)
	}
	if s.release != nil {
		<-s.release
	}
	for _, mk := range s.partial {
		m := mk
		if !visit(m.Name, func() (*models.Mock, error) { return m, nil }) {
			break
		}
	}
	return false, nil
}
