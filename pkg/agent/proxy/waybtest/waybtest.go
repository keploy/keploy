// Package waybtest provides a shared test-only harness for verifying disk-window
// protocol integrations (Aerospike, Kafka, Pulsar, SQS, ZooKeeper) against
// four mandatory invariants:
//   - Flat live heap: 200 changed writes over a >4,096 differing deferred
//     cohort keep live heap growth flat (catching pointer-keyed decode cache
//     leaks and full-cohort buffering).
//   - Randomized memory-vs-disk parity: seeded parity across >4,096 differing
//     recordings comparing Answered, MockName, Answer bytes, and exact sorted
//     used-name sets while proving the streamed off-heap path actually executed
//     (DiskMocks decode counter > 0, window kind active, deferred giant cohort).
//   - Multi-actor lifecycle coverage: app start, open tests, and between-test
//     gaps with 2 logins, 2 databases/namespaces, 2 workers, and multi-op batches.
//   - Per-worker isolation (A, A, B with Fits=true): repeated calls for worker A
//     in both app start and a real gap (after test-1 closes, before test-2 is
//     announced) never steal or mark worker B's recording.
//
// Each protocol supplies only its recording encoder, live call executor, and
// giant-cohort request keys via Adapter.
package waybtest

import (
	"bytes"
	"context"
	"fmt"
	"math/rand"
	"runtime"
	"runtime/debug"
	"sort"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// Phase identifies the replay lifecycle state in which a recording was
// captured or a live call arrives.
type Phase int

const (
	PhaseAppStart Phase = iota
	PhaseOpenTest
	PhaseGap
)

func (p Phase) String() string {
	switch p {
	case PhaseAppStart:
		return "app_start"
	case PhaseOpenTest:
		return "open_test"
	case PhaseGap:
		return "gap"
	default:
		return fmt.Sprintf("phase(%d)", int(p))
	}
}

// CallKind classifies the traffic pattern exercised by the shared harness.
type CallKind int

const (
	CallExact CallKind = iota
	CallChangedWrite
	CallNoFitWrite
	CallBatch
	CallRead
)

func (k CallKind) String() string {
	switch k {
	case CallExact:
		return "exact"
	case CallChangedWrite:
		return "changed_write"
	case CallNoFitWrite:
		return "no_fit_write"
	case CallBatch:
		return "batch"
	case CallRead:
		return "read"
	default:
		return fmt.Sprintf("kind(%d)", int(k))
	}
}

// RecordingSpec describes one synthetic recording that Adapter.EncodeRecording
// turns into a protocol-native *models.Mock.
type RecordingSpec struct {
	Name      string
	Phase     Phase
	TestCase  string // non-empty when Phase == PhaseOpenTest (own per-test recording)
	PauseIdx  int    // 0 = app start, 1 = gap after test-1, 2 = gap after test-2
	Login     string
	Database  string
	Worker    string
	Kind      CallKind
	Seq       int
	BatchIDs  []int
	Timestamp time.Time
	Lifetime  models.Lifetime
	AnswerTag string
}

// CallSpec describes one live call that Adapter.Execute runs against either
// the memory-resident or disk-window MockManager.
type CallSpec struct {
	Step     int
	Phase    Phase
	TestCase string // active test name when Phase == PhaseOpenTest
	PauseIdx int
	Login    string
	Database string
	Worker   string
	Kind     CallKind
	Seq      int
	BatchIDs []int
	Now      time.Time
}

// Result captures the outcome of one live call for memory-vs-disk comparison.
type Result struct {
	Answered bool
	MockName string
	Answer   []byte
	Err      error
}

// Adapter is the minimal protocol contract required by the shared harness.
type Adapter struct {
	// Kind is the models.Kind registered with ExactPoolWindow for this protocol.
	Kind models.Kind

	// GiantKeys returns the ExactPoolWindow request key(s) under which the
	// >4,096 differing giant cohort for (login, database) is indexed.
	GiantKeys func(login, database string) []string

	// EncodeRecording encodes one synthetic recording into a *models.Mock.
	// Recordings with Phase == PhaseOpenTest must carry LifetimePerTest; all
	// outside-of-test recordings must carry LifetimeSession (or LifetimeConnection).
	EncodeRecording func(spec RecordingSpec) *models.Mock

	// Execute runs one live call against db and returns its answer, chosen
	// recording name, and answered status.
	Execute func(ctx context.Context, db *proxy.MockManager, call CallSpec) Result

	// UsedNames optionally reports additional protocol-tracked used/spent
	// recording names (for example protocol-local outside-spent caches) on top
	// of MockManager.MockSpent, MockManager.IsOutsidePoolUsed, and
	// MockManager.SpentBackground.
	UsedNames func(db *proxy.MockManager, allNames []string) []string
}

// Config configures the shared Way-B parity and flat-heap checks. Zero fields
// fall back to production-strength defaults (>4,096 differing recordings,
// 2 logins, 2 databases, 2 workers, 200 changed writes, 16 MiB heap bound).
type Config struct {
	// DifferingCount is the number of differing recordings placed under the
	// giant cohort key. Must be > 4096 (defaults to 4200; set 6000 for larger
	// differing-cohort stress checks).
	DifferingCount int

	// WindowBudgetBytes is the ExactPoolWindow byte budget for the disk arm.
	// Defaults to 4 MiB so >4,096 cohorts stay strictly deferred off-heap.
	WindowBudgetBytes int64

	// RandomSteps is the number of seeded random calls in RunParitySuite.
	// Defaults to 60 (20 app-start + 10 test-1 + 10 gap-1 + 10 test-2 + 10 gap-2).
	RandomSteps int

	// Seed controls deterministic random call generation. Defaults to 20261227.
	Seed int64

	// ExactMatching enables MockManager.SetExactMatching(true). Defaults to true.
	ExactMatching *bool

	// ChangedWriteCount is the number of changed writes executed in
	// RunFlatHeap200ChangedWrites. Defaults to 200.
	ChangedWriteCount int

	// WarmupCalls is the number of warmup changed writes before sampling the
	// baseline live heap in RunFlatHeap200ChangedWrites. Defaults to 10.
	WarmupCalls int

	// MaxLiveHeapGrowthBytes is the maximum allowed post-GC live HeapAlloc
	// growth across ChangedWriteCount changed writes. Defaults to 16 MiB.
	MaxLiveHeapGrowthBytes int64

	// Logins, Databases, Workers default to 2 entries each.
	Logins    []string
	Databases []string
	Workers   []string
}

func (c Config) withDefaults() Config {
	out := c
	if out.DifferingCount <= 4096 {
		out.DifferingCount = 4200
	}
	if out.WindowBudgetBytes <= 0 {
		out.WindowBudgetBytes = 4 << 20
	}
	if out.RandomSteps <= 0 {
		out.RandomSteps = 60
	}
	if out.Seed == 0 {
		out.Seed = 20261227
	}
	if out.ExactMatching == nil {
		tr := true
		out.ExactMatching = &tr
	}
	if out.ChangedWriteCount <= 0 {
		out.ChangedWriteCount = 200
	}
	if out.WarmupCalls <= 0 {
		out.WarmupCalls = 10
	}
	if out.MaxLiveHeapGrowthBytes <= 0 {
		out.MaxLiveHeapGrowthBytes = 16 << 20
	}
	if len(out.Logins) < 2 {
		out.Logins = []string{"alice", "bob"}
	}
	if len(out.Databases) < 2 {
		out.Databases = []string{"db-alpha", "db-beta"}
	}
	if len(out.Workers) < 2 {
		out.Workers = []string{"worker-1", "worker-2"}
	}
	return out
}

// ParityReport summarizes a completed RunParitySuite run for PART receipts.
type ParityReport struct {
	DifferingCount  int
	TotalSteps      int
	AnsweredSteps   int
	RefusedSteps    int
	ChangedWrites   int
	NoFitWrites     int
	BatchCalls      int
	ReadCalls       int
	DiskStreamLoads int64
	GiantDeferred   bool
	KindActive      bool
	Elapsed         time.Duration
}

// HeapReport summarizes a completed RunFlatHeap200ChangedWrites run.
type HeapReport struct {
	DifferingCount  int
	WarmupCalls     int
	ChangedWrites   int
	BaselineLiveMB  float64
	PeakLiveMB      float64
	FinalLiveMB     float64
	GrowthMB        float64
	DiskStreamLoads int64
	KindActive      bool
	GiantDeferred   bool
	Elapsed         time.Duration
}

// RunParitySuite runs the full memory-vs-disk randomized parity check and
// fails t on any divergence, unstreamed execution, pinned kind, or used-name
// mismatch.
func RunParitySuite(t *testing.T, cfg Config, adapter Adapter) ParityReport {
	t.Helper()
	rep, err := RunParitySuiteWithError(context.Background(), cfg, adapter)
	if err != nil {
		t.Fatalf("waybtest.RunParitySuite: %v", err)
	}
	t.Logf("WAYBTEST_PARITY kind=%s differing=%d steps=%d answered=%d refused=%d changed=%d nofit=%d batches=%d reads=%d disk_loads=%d deferred=%v active=%v wall=%s",
		adapter.Kind, rep.DifferingCount, rep.TotalSteps, rep.AnsweredSteps, rep.RefusedSteps,
		rep.ChangedWrites, rep.NoFitWrites, rep.BatchCalls, rep.ReadCalls,
		rep.DiskStreamLoads, rep.GiantDeferred, rep.KindActive, rep.Elapsed.Round(time.Millisecond))
	return rep
}

// RunFlatHeap200ChangedWrites runs 200 changed writes against a >4,096
// differing deferred giant cohort and fails t if post-GC peak or final live
// heap grows beyond MaxLiveHeapGrowthBytes, if the kind pins, or if streaming
// never runs.
func RunFlatHeap200ChangedWrites(t *testing.T, cfg Config, adapter Adapter) HeapReport {
	t.Helper()
	rep, err := RunFlatHeap200ChangedWritesWithError(context.Background(), cfg, adapter)
	if err != nil {
		t.Fatalf("waybtest.RunFlatHeap200ChangedWrites: %v", err)
	}
	t.Logf("WAYBTEST_FLAT_HEAP kind=%s differing=%d writes=%d baseline_mb=%.2f peak_mb=%.2f final_mb=%.2f delta_mb=%.2f disk_loads=%d deferred=%v active=%v wall=%s",
		adapter.Kind, rep.DifferingCount, rep.ChangedWrites,
		rep.BaselineLiveMB, rep.PeakLiveMB, rep.FinalLiveMB, rep.GrowthMB,
		rep.DiskStreamLoads, rep.GiantDeferred, rep.KindActive, rep.Elapsed.Round(time.Millisecond))
	return rep
}

// RunParityBothModes runs RunParitySuite under both default mode (M0,
// ExactMatching=false) and exact/proven mode (M1, ExactMatching=true).
func RunParityBothModes(t *testing.T, cfg Config, adapter Adapter) (m0, m1 ParityReport) {
	t.Helper()
	t.Run("M0_default", func(t *testing.T) {
		c := cfg
		f := false
		c.ExactMatching = &f
		m0 = RunParitySuite(t, c, adapter)
	})
	t.Run("M1_exact", func(t *testing.T) {
		c := cfg
		tr := true
		c.ExactMatching = &tr
		m1 = RunParitySuite(t, c, adapter)
	})
	return m0, m1
}

type builtCorpus struct {
	base      time.Time
	liveNow   time.Time
	windows   []models.TestWindow
	poolMocks []*models.Mock
	poolNames []string
	t1Own     []*models.Mock
	t2Own     []*models.Mock
	allNames  []string
	giantKeys []string
}

func buildParityCorpus(cfg Config, adapter Adapter) (*builtCorpus, error) {
	if adapter.EncodeRecording == nil || adapter.Execute == nil || adapter.GiantKeys == nil {
		return nil, fmt.Errorf("adapter must provide EncodeRecording, Execute, and GiantKeys")
	}
	base := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	liveNow := base.Add(time.Hour)
	windows := []models.TestWindow{
		{TestCase: "test-1", Start: base.Add(10 * time.Second), End: base.Add(15 * time.Second)},
		{TestCase: "test-2", Start: base.Add(25 * time.Second), End: base.Add(30 * time.Second)},
	}

	c := &builtCorpus{
		base:    base,
		liveNow: liveNow,
		windows: windows,
	}

	addPool := func(spec RecordingSpec) error {
		m := adapter.EncodeRecording(spec)
		if m == nil {
			return fmt.Errorf("EncodeRecording returned nil for %q", spec.Name)
		}
		if m.Name == "" {
			m.Name = spec.Name
		}
		m.TestModeInfo.IsFiltered = false
		c.poolMocks = append(c.poolMocks, m)
		c.poolNames = append(c.poolNames, m.Name)
		c.allNames = append(c.allNames, m.Name)
		return nil
	}

	// 1. Giant differing cohort (>4,096 differing writes) on (login[0], db[0]),
	// distributed across app-start (Pause 0), gap-1 (Pause 1), and gap-2 (Pause 2)
	// and across both workers so every phase exercises the off-heap deferred cohort.
	gLogin := cfg.Logins[0]
	gDB := cfg.Databases[0]
	c.giantKeys = adapter.GiantKeys(gLogin, gDB)
	if len(c.giantKeys) == 0 {
		return nil, fmt.Errorf("GiantKeys(%q, %q) returned empty key slice", gLogin, gDB)
	}
	p0Count := cfg.DifferingCount / 2
	p1Count := cfg.DifferingCount / 4
	for i := 0; i < cfg.DifferingCount; i++ {
		var phase Phase
		var pauseIdx int
		var ts time.Time
		switch {
		case i < p0Count:
			phase = PhaseAppStart
			pauseIdx = 0
			ts = base.Add(time.Duration(i+1) * time.Millisecond)
		case i < p0Count+p1Count:
			phase = PhaseGap
			pauseIdx = 1
			ts = base.Add(16*time.Second + time.Duration(i-p0Count+1)*time.Millisecond)
		default:
			phase = PhaseGap
			pauseIdx = 2
			ts = base.Add(31*time.Second + time.Duration(i-p0Count-p1Count+1)*time.Millisecond)
		}
		worker := cfg.Workers[i%len(cfg.Workers)]
		spec := RecordingSpec{
			Name:      fmt.Sprintf("giant-diff-%05d", i),
			Phase:     phase,
			PauseIdx:  pauseIdx,
			Login:     gLogin,
			Database:  gDB,
			Worker:    worker,
			Kind:      CallChangedWrite,
			Seq:       i + 1,
			Timestamp: ts,
			Lifetime:  models.LifetimeSession,
			AnswerTag: fmt.Sprintf("giant-ok-%05d", i),
		}
		if err := addPool(spec); err != nil {
			return nil, err
		}
	}

	// 2. Multi-actor recordings across ALL 2 logins x 2 databases x 2 workers:
	// exact writes, reads, and multi-op batches across app-start, gap-1, gap-2.
	seq := 100000
	for li, login := range cfg.Logins {
		for di, dbName := range cfg.Databases {
			for wi, worker := range cfg.Workers {
				for _, pause := range []struct {
					idx   int
					phase Phase
					off   time.Duration
				}{
					{0, PhaseAppStart, 6 * time.Second},
					{1, PhaseGap, 20 * time.Second},
					{2, PhaseGap, 35 * time.Second},
				} {
					baseTS := base.Add(pause.off + time.Duration(li*100+di*30+wi*10)*time.Millisecond)
					for _, ck := range []CallKind{CallExact, CallRead, CallBatch} {
						seq++
						var batchIDs []int
						if ck == CallBatch {
							batchIDs = []int{seq*10 + 1, seq*10 + 2}
						}
						spec := RecordingSpec{
							Name:      fmt.Sprintf("p%d-%s-%s-%s-%s-%d", pause.idx, login, dbName, worker, ck, seq),
							Phase:     pause.phase,
							PauseIdx:  pause.idx,
							Login:     login,
							Database:  dbName,
							Worker:    worker,
							Kind:      ck,
							Seq:       seq,
							BatchIDs:  batchIDs,
							Timestamp: baseTS.Add(time.Duration(ck) * time.Millisecond),
							Lifetime:  models.LifetimeSession,
							AnswerTag: fmt.Sprintf("ans-p%d-%s-%s-%s-%s-%d", pause.idx, login, dbName, worker, ck, seq),
						}
						if err := addPool(spec); err != nil {
							return nil, err
						}
					}
				}
			}
		}
	}

	// 3. Per-test own recordings for test-1 and test-2 across 2 logins x 2 DBs.
	addOwn := func(dst *[]*models.Mock, testCase string, baseTS time.Time) error {
		for li, login := range cfg.Logins {
			for di, dbName := range cfg.Databases {
				for wi, worker := range cfg.Workers {
					seq++
					spec := RecordingSpec{
						Name:      fmt.Sprintf("%s-own-%s-%s-%s-%d", testCase, login, dbName, worker, seq),
						Phase:     PhaseOpenTest,
						TestCase:  testCase,
						Login:     login,
						Database:  dbName,
						Worker:    worker,
						Kind:      CallRead,
						Seq:       seq,
						Timestamp: baseTS.Add(time.Duration(li*50+di*20+wi*5) * time.Millisecond),
						Lifetime:  models.LifetimePerTest,
						AnswerTag: fmt.Sprintf("%s-own-ans-%s-%s-%s", testCase, login, dbName, worker),
					}
					m := adapter.EncodeRecording(spec)
					if m == nil {
						return fmt.Errorf("EncodeRecording returned nil for %q", spec.Name)
					}
					if m.Name == "" {
						m.Name = spec.Name
					}
					m.TestModeInfo.IsFiltered = true
					*dst = append(*dst, m)
					c.allNames = append(c.allNames, m.Name)
				}
			}
		}
		return nil
	}
	if err := addOwn(&c.t1Own, "test-1", base.Add(11*time.Second)); err != nil {
		return nil, err
	}
	if err := addOwn(&c.t2Own, "test-2", base.Add(26*time.Second)); err != nil {
		return nil, err
	}
	return c, nil
}

func cloneMockSlice(src []*models.Mock) []*models.Mock {
	out := make([]*models.Mock, len(src))
	for i, m := range src {
		if m == nil {
			continue
		}
		cp := *m
		out[i] = &cp
	}
	return out
}

func stagePair(
	cfg Config,
	corpus *builtCorpus,
	adapter Adapter,
) (mmMem *proxy.MockManager, mmDisk *proxy.MockManager, pw *proxy.ExactPoolWindow, disk *proxy.DiskMocks, diskLoads *atomic.Int64, setClock func(time.Time), cleanup func(), err error) {
	logger := zap.NewNop()
	exact := *cfg.ExactMatching

	var clockNano atomic.Int64
	clockNano.Store(corpus.liveNow.UnixNano())
	appClock := func(time.Time) (time.Time, bool) {
		return time.Unix(0, clockNano.Load()).UTC(), true
	}
	setClock = func(now time.Time) {
		clockNano.Store(now.UnixNano())
	}

	// Memory arm: all recordings resident in RAM.
	mmMem = proxy.NewMockManager(nil, nil, logger)
	mmMem.SetExactMatching(exact)
	mmMem.SetAppClock(appClock)
	mmMem.StageExactBackground(models.RecordedWithS12Routing)
	mmMem.SeedRecordedWindows(corpus.windows)
	allOwnMem := append(cloneMockSlice(corpus.t1Own), cloneMockSlice(corpus.t2Own)...)
	poolMem := cloneMockSlice(corpus.poolMocks)
	mmMem.SetMocksWithWindow(allOwnMem, poolMem, models.BaseTime, corpus.liveNow.Add(time.Hour))
	mmMem.ServeExactBackground(models.RecordedWithS12Routing, corpus.poolNames, corpus.poolNames)
	mmMem.ServeExactPool(models.PoolKeyNone, corpus.poolNames)

	// Disk arm: DiskMocks + ExactPoolWindow keeping >4,096 cohorts off-heap.
	disk, err = proxy.NewDiskMocksWithBudget(logger, 1)
	if err != nil {
		mmMem.Close()
		return nil, nil, nil, nil, nil, nil, nil, fmt.Errorf("NewDiskMocksWithBudget: %w", err)
	}
	disk.SetIndexBudget(16 << 20)
	allOwnDisk := append(cloneMockSlice(corpus.t1Own), cloneMockSlice(corpus.t2Own)...)
	poolDisk := cloneMockSlice(corpus.poolMocks)
	for _, m := range allOwnDisk {
		if addErr := disk.Add(m); addErr != nil {
			_ = disk.Close()
			mmMem.Close()
			return nil, nil, nil, nil, nil, nil, nil, fmt.Errorf("disk.Add(%s): %w", m.Name, addErr)
		}
	}
	for _, m := range poolDisk {
		if addErr := disk.Add(m); addErr != nil {
			_ = disk.Close()
			mmMem.Close()
			return nil, nil, nil, nil, nil, nil, nil, fmt.Errorf("disk.Add(%s): %w", m.Name, addErr)
		}
	}
	if fErr := disk.Flush(); fErr != nil {
		_ = disk.Close()
		mmMem.Close()
		return nil, nil, nil, nil, nil, nil, nil, fmt.Errorf("disk.Flush: %w", fErr)
	}
	disk.Finalize()

	diskLoads = &atomic.Int64{}
	disk.SetOnLoad(func(*models.Mock) {
		diskLoads.Add(1)
	})

	test1Start := corpus.windows[0].Start
	pw, err = proxy.NewExactPoolWindow(disk, cfg.WindowBudgetBytes, corpus.poolNames, true, test1Start, logger)
	if err != nil {
		_ = disk.Close()
		mmMem.Close()
		return nil, nil, nil, nil, nil, nil, nil, fmt.Errorf("NewExactPoolWindow: %w", err)
	}

	mmDisk = proxy.NewMockManager(nil, nil, logger)
	mmDisk.SetExactMatching(exact)
	mmDisk.SetAppClock(appClock)
	mmDisk.SetExactPoolWindow(pw)
	mmDisk.SetRecordedDiskStores([]*proxy.DiskMocks{disk}, nil)
	mmDisk.SetRecordedOfKind(disk.RangeKind)
	mmDisk.SetRecordingSource(disk.RangeKeys)
	mmDisk.StageExactBackground(models.RecordedWithS12Routing)
	mmDisk.SeedRecordedWindows(corpus.windows)
	mmDisk.SetMocksWithWindow(allOwnDisk, nil, models.BaseTime, corpus.liveNow.Add(time.Hour))
	mmDisk.ServeExactBackground(models.RecordedWithS12Routing, corpus.poolNames, corpus.poolNames)
	mmDisk.ServeExactPool(models.PoolKeyNone, corpus.poolNames)

	cleanup = func() {
		mmDisk.Close()
		_ = disk.Close()
		mmMem.Close()
	}
	return mmMem, mmDisk, pw, disk, diskLoads, setClock, cleanup, nil
}

func collectUsedNames(db *proxy.MockManager, adapter Adapter, allNames []string) string {
	seen := make(map[string]struct{}, 32)
	for _, name := range allNames {
		if db.MockSpent(name) || db.IsOutsidePoolUsed(name) {
			seen[name] = struct{}{}
		}
	}
	for _, m := range db.SpentBackground(adapter.Kind) {
		if m != nil && m.Name != "" {
			seen[m.Name] = struct{}{}
		}
	}
	if adapter.UsedNames != nil {
		for _, name := range adapter.UsedNames(db, allNames) {
			if name != "" {
				seen[name] = struct{}{}
			}
		}
	}
	names := make([]string, 0, len(seen))
	for name := range seen {
		names = append(names, name)
	}
	sort.Strings(names)
	return strings.Join(names, ",")
}

// RunParitySuiteWithError executes the shared parity suite and returns a
// structured error instead of calling t.Fatalf (useful for negative/fault tests).
func RunParitySuiteWithError(ctx context.Context, cfg Config, adapter Adapter) (ParityReport, error) {
	cfg = cfg.withDefaults()
	start := time.Now()
	corpus, err := buildParityCorpus(cfg, adapter)
	if err != nil {
		return ParityReport{}, err
	}
	mmMem, mmDisk, pw, _, diskLoads, setClock, cleanup, err := stagePair(cfg, corpus, adapter)
	if err != nil {
		return ParityReport{}, err
	}
	defer cleanup()

	rep := ParityReport{
		DifferingCount: cfg.DifferingCount,
		TotalSteps:     cfg.RandomSteps,
	}

	// Reset disk-load counter after staging so we only count live-call loads.
	diskLoads.Store(0)

	// Trigger initial cohort check on the giant keys to verify >4,096 deferral.
	if err := pw.EnsureCohort(mmDisk, adapter.Kind, corpus.giantKeys...); err != nil {
		return rep, fmt.Errorf("initial EnsureCohort on giant keys %v: %w", corpus.giantKeys, err)
	}
	rep.GiantDeferred = pw.HasDeferredGiantCohort(adapter.Kind, corpus.giantKeys...)
	if !rep.GiantDeferred {
		return rep, fmt.Errorf("giant cohort (%d differing mocks, keys=%v) was NOT deferred off-heap (HasDeferredGiantCohort=false)", cfg.DifferingCount, corpus.giantKeys)
	}
	// Reset load counter after the initial 4-sample deferral probe.
	diskLoads.Store(0)

	rng := rand.New(rand.NewSource(cfg.Seed))
	t1OpenStep := cfg.RandomSteps / 3
	gap1Step := t1OpenStep + cfg.RandomSteps/6
	t2OpenStep := gap1Step + cfg.RandomSteps/6
	gap2Step := t2OpenStep + cfg.RandomSteps/6

	curPhase := PhaseAppStart
	curTest := ""
	curPause := 0

	gLogin := cfg.Logins[0]
	gDB := cfg.Databases[0]

	for step := 0; step < cfg.RandomSteps; step++ {
		switch step {
		case t1OpenStep:
			mmMem.ServeExactTest("test-1", cloneMockSlice(corpus.t1Own))
			mmDisk.ServeExactTest("test-1", cloneMockSlice(corpus.t1Own))
			curPhase, curTest, curPause = PhaseOpenTest, "test-1", 0
		case gap1Step:
			mmMem.ServeExactPool(models.PoolKeyNone, corpus.poolNames)
			mmDisk.ServeExactPool(models.PoolKeyNone, corpus.poolNames)
			curPhase, curTest, curPause = PhaseGap, "", 1
		case t2OpenStep:
			mmMem.ServeExactTest("test-2", cloneMockSlice(corpus.t2Own))
			mmDisk.ServeExactTest("test-2", cloneMockSlice(corpus.t2Own))
			curPhase, curTest, curPause = PhaseOpenTest, "test-2", 1
		case gap2Step:
			mmMem.ServeExactPool(models.PoolKeyNone, corpus.poolNames)
			mmDisk.ServeExactPool(models.PoolKeyNone, corpus.poolNames)
			curPhase, curTest, curPause = PhaseGap, "", 2
		}

		// Deterministic mix guaranteeing giant changed writes, no-fit writes,
		// multi-login/multi-DB reads, exact writes, and batches across all phases.
		var call CallSpec
		call.Step = step
		call.Phase = curPhase
		call.TestCase = curTest
		call.PauseIdx = curPause
		call.Now = corpus.liveNow.Add(time.Duration(step) * time.Second)
		setClock(call.Now)
		call.Worker = cfg.Workers[rng.Intn(len(cfg.Workers))]

		switch step % 5 {
		case 0:
			// Giant cohort changed write (>4,096 differing recordings).
			call.Login = gLogin
			call.Database = gDB
			call.Kind = CallChangedWrite
			call.Seq = 900000 + step
			rep.ChangedWrites++
		case 1:
			// Giant cohort no-fit write (plain differing value across >4,096 recordings).
			call.Login = gLogin
			call.Database = gDB
			call.Kind = CallNoFitWrite
			call.Seq = 950000 + step
			rep.NoFitWrites++
		case 2:
			// Multi-login x multi-DB batch call spanning all pauses (app-start, gap-1, gap-2).
			call.Login = cfg.Logins[rng.Intn(len(cfg.Logins))]
			call.Database = cfg.Databases[rng.Intn(len(cfg.Databases))]
			call.Kind = CallBatch
			call.Seq = 100001 + rng.Intn(72)
			call.BatchIDs = []int{call.Seq*10 + 1, call.Seq*10 + 2}
			rep.BatchCalls++
		case 3:
			// Multi-login x multi-DB read spanning pauses and test-1/test-2 own mocks.
			call.Login = cfg.Logins[rng.Intn(len(cfg.Logins))]
			call.Database = cfg.Databases[rng.Intn(len(cfg.Databases))]
			call.Kind = CallRead
			call.Seq = 100001 + rng.Intn(88)
			rep.ReadCalls++
		default:
			// Multi-login x multi-DB exact write spanning all pauses.
			call.Login = cfg.Logins[rng.Intn(len(cfg.Logins))]
			call.Database = cfg.Databases[rng.Intn(len(cfg.Databases))]
			call.Kind = CallExact
			call.Seq = 100001 + rng.Intn(72)
		}

		memRes := adapter.Execute(ctx, mmMem, call)
		if memRes.Err != nil {
			return rep, fmt.Errorf("step %d (%s/%s) memory arm error: %w", step, call.Phase, call.Kind, memRes.Err)
		}
		diskRes := adapter.Execute(ctx, mmDisk, call)
		if diskRes.Err != nil {
			return rep, fmt.Errorf("step %d (%s/%s) disk arm error: %w", step, call.Phase, call.Kind, diskRes.Err)
		}

		if memRes.Answered {
			rep.AnsweredSteps++
		} else {
			rep.RefusedSteps++
		}

		if memRes.Answered != diskRes.Answered {
			return rep, fmt.Errorf("step %d (%s/%s login=%s db=%s worker=%s) Answered mismatch: mem=%v(mock=%q) disk=%v(mock=%q)",
				step, call.Phase, call.Kind, call.Login, call.Database, call.Worker,
				memRes.Answered, memRes.MockName, diskRes.Answered, diskRes.MockName)
		}
		if memRes.MockName != diskRes.MockName {
			return rep, fmt.Errorf("step %d (%s/%s) MockName mismatch: mem=%q disk=%q",
				step, call.Phase, call.Kind, memRes.MockName, diskRes.MockName)
		}
		if !bytes.Equal(memRes.Answer, diskRes.Answer) {
			return rep, fmt.Errorf("step %d (%s/%s) Answer mismatch: mem=%x disk=%x",
				step, call.Phase, call.Kind, memRes.Answer, diskRes.Answer)
		}

		memUsed := collectUsedNames(mmMem, adapter, corpus.allNames)
		diskUsed := collectUsedNames(mmDisk, adapter, corpus.allNames)
		if memUsed != diskUsed {
			return rep, fmt.Errorf("step %d (%s/%s) used-name set mismatch:\n  mem =[%s]\n  disk=[%s]",
				step, call.Phase, call.Kind, memUsed, diskUsed)
		}
	}

	rep.DiskStreamLoads = diskLoads.Load()
	rep.KindActive = pw.KindActive(adapter.Kind)
	rep.Elapsed = time.Since(start)

	if !rep.KindActive {
		return rep, fmt.Errorf("ExactPoolWindow pinned kind %s during parity run (KindActive=false)", adapter.Kind)
	}
	if rep.DiskStreamLoads == 0 {
		return rep, fmt.Errorf("streamed off-heap disk path NEVER ran (DiskStreamLoads=0 across %d steps)", rep.TotalSteps)
	}
	if rep.AnsweredSteps == 0 {
		return rep, fmt.Errorf("parity suite produced 0 answered steps (vacuous run)")
	}
	return rep, nil
}

func sampleLiveHeapBytes() uint64 {
	runtime.GC()
	runtime.GC()
	debug.FreeOSMemory()
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	return ms.HeapAlloc
}

// RunFlatHeap200ChangedWritesWithError runs 200 changed writes against a >4,096
// differing deferred giant cohort and verifies flat live heap growth (row f).
func RunFlatHeap200ChangedWritesWithError(ctx context.Context, cfg Config, adapter Adapter) (HeapReport, error) {
	cfg = cfg.withDefaults()
	start := time.Now()
	if adapter.EncodeRecording == nil || adapter.Execute == nil || adapter.GiantKeys == nil {
		return HeapReport{}, fmt.Errorf("adapter must provide EncodeRecording, Execute, and GiantKeys")
	}

	logger := zap.NewNop()
	base := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	liveNow := base.Add(time.Hour)
	windows := []models.TestWindow{
		{TestCase: "test-1", Start: base.Add(10 * time.Second), End: base.Add(15 * time.Second)},
	}

	gLogin := cfg.Logins[0]
	gDB := cfg.Databases[0]
	giantKeys := adapter.GiantKeys(gLogin, gDB)
	if len(giantKeys) == 0 {
		return HeapReport{}, fmt.Errorf("GiantKeys(%q, %q) returned empty key slice", gLogin, gDB)
	}

	disk, err := proxy.NewDiskMocksWithBudget(logger, 1)
	if err != nil {
		return HeapReport{}, fmt.Errorf("NewDiskMocksWithBudget: %w", err)
	}
	defer func() { _ = disk.Close() }()
	disk.SetIndexBudget(16 << 20)

	poolNames := make([]string, 0, cfg.DifferingCount)
	for i := 0; i < cfg.DifferingCount; i++ {
		spec := RecordingSpec{
			Name:      fmt.Sprintf("heap-giant-%05d", i),
			Phase:     PhaseAppStart,
			PauseIdx:  0,
			Login:     gLogin,
			Database:  gDB,
			Worker:    cfg.Workers[i%len(cfg.Workers)],
			Kind:      CallChangedWrite,
			Seq:       i + 1,
			Timestamp: base.Add(time.Duration(i+1) * time.Millisecond),
			Lifetime:  models.LifetimeSession,
			AnswerTag: fmt.Sprintf("heap-ok-%05d", i),
		}
		m := adapter.EncodeRecording(spec)
		if m == nil {
			return HeapReport{}, fmt.Errorf("EncodeRecording returned nil for %q", spec.Name)
		}
		if m.Name == "" {
			m.Name = spec.Name
		}
		poolNames = append(poolNames, m.Name)
		if addErr := disk.Add(m); addErr != nil {
			return HeapReport{}, fmt.Errorf("disk.Add(%s): %w", m.Name, addErr)
		}
	}
	if fErr := disk.Flush(); fErr != nil {
		return HeapReport{}, fmt.Errorf("disk.Flush: %w", fErr)
	}
	disk.Finalize()

	diskLoads := &atomic.Int64{}
	disk.SetOnLoad(func(*models.Mock) {
		diskLoads.Add(1)
	})

	pw, err := proxy.NewExactPoolWindow(disk, cfg.WindowBudgetBytes, poolNames, true, windows[0].Start, logger)
	if err != nil {
		return HeapReport{}, fmt.Errorf("NewExactPoolWindow: %w", err)
	}
	mmDisk := proxy.NewMockManager(nil, nil, logger)
	defer mmDisk.Close()
	mmDisk.SetExactMatching(*cfg.ExactMatching)
	var heapClockNano atomic.Int64
	heapClockNano.Store(liveNow.UnixNano())
	mmDisk.SetAppClock(func(time.Time) (time.Time, bool) {
		return time.Unix(0, heapClockNano.Load()).UTC(), true
	})
	mmDisk.SetExactPoolWindow(pw)
	mmDisk.SetRecordedDiskStores([]*proxy.DiskMocks{disk}, nil)
	mmDisk.SetRecordedOfKind(disk.RangeKind)
	mmDisk.SetRecordingSource(disk.RangeKeys)
	mmDisk.StageExactBackground(models.RecordedWithS12Routing)
	mmDisk.SeedRecordedWindows(windows)
	mmDisk.SetMocksWithWindow(nil, nil, models.BaseTime, liveNow.Add(time.Hour))
	mmDisk.ServeExactBackground(models.RecordedWithS12Routing, poolNames, poolNames)
	mmDisk.ServeExactPool(models.PoolKeyNone, poolNames)

	if err := pw.EnsureCohort(mmDisk, adapter.Kind, giantKeys...); err != nil {
		return HeapReport{}, fmt.Errorf("initial EnsureCohort: %w", err)
	}
	rep := HeapReport{
		DifferingCount: cfg.DifferingCount,
		WarmupCalls:    cfg.WarmupCalls,
		ChangedWrites:  cfg.ChangedWriteCount,
		GiantDeferred:  pw.HasDeferredGiantCohort(adapter.Kind, giantKeys...),
	}
	if !rep.GiantDeferred {
		return rep, fmt.Errorf("giant cohort (%d differing mocks) was NOT deferred off-heap", cfg.DifferingCount)
	}

	runWrite := func(idx int) error {
		now := liveNow.Add(time.Duration(idx) * time.Second)
		heapClockNano.Store(now.UnixNano())
		call := CallSpec{
			Step:     idx,
			Phase:    PhaseAppStart,
			PauseIdx: 0,
			Login:    gLogin,
			Database: gDB,
			Worker:   cfg.Workers[idx%len(cfg.Workers)],
			Kind:     CallChangedWrite,
			Seq:      800000 + idx,
			Now:      now,
		}
		res := adapter.Execute(ctx, mmDisk, call)
		if res.Err != nil {
			return fmt.Errorf("changed write %d error: %w", idx, res.Err)
		}
		return nil
	}

	// Warmup before taking the baseline live-heap sample.
	for i := 0; i < cfg.WarmupCalls; i++ {
		if err := runWrite(i); err != nil {
			return rep, err
		}
	}
	diskLoads.Store(0)
	baseline := sampleLiveHeapBytes()
	peak := baseline

	for i := 0; i < cfg.ChangedWriteCount; i++ {
		if err := runWrite(cfg.WarmupCalls + i); err != nil {
			return rep, err
		}
		if (i+1)%25 == 0 {
			cur := sampleLiveHeapBytes()
			if cur > peak {
				peak = cur
			}
		}
	}
	final := sampleLiveHeapBytes()
	if final > peak {
		peak = final
	}

	highWater := final
	if peak > highWater {
		highWater = peak
	}
	var growth int64
	if highWater > baseline {
		growth = int64(highWater - baseline)
	}
	rep.BaselineLiveMB = float64(baseline) / (1 << 20)
	rep.PeakLiveMB = float64(peak) / (1 << 20)
	rep.FinalLiveMB = float64(final) / (1 << 20)
	rep.GrowthMB = float64(growth) / (1 << 20)
	rep.DiskStreamLoads = diskLoads.Load()
	rep.KindActive = pw.KindActive(adapter.Kind)
	rep.Elapsed = time.Since(start)

	if !rep.KindActive {
		return rep, fmt.Errorf("ExactPoolWindow pinned kind %s during 200 changed writes", adapter.Kind)
	}
	if rep.DiskStreamLoads == 0 {
		return rep, fmt.Errorf("streamed off-heap disk path NEVER ran across %d changed writes (DiskStreamLoads=0)", cfg.ChangedWriteCount)
	}
	if growth > cfg.MaxLiveHeapGrowthBytes {
		return rep, fmt.Errorf("live heap grew by %.2f MiB (baseline=%.2f MiB peak=%.2f MiB final=%.2f MiB, limit=%.2f MiB) across %d changed writes: likely pointer-keyed mock cache leak or cohort buffering",
			rep.GrowthMB, rep.BaselineLiveMB, rep.PeakLiveMB, rep.FinalLiveMB,
			float64(cfg.MaxLiveHeapGrowthBytes)/(1<<20), cfg.ChangedWriteCount)
	}
	return rep, nil
}

// AABReport summarizes a completed RunAABFitsTrueRealGap run.
type AABReport struct {
	DifferingCount  int
	AppStartSteps   int
	RealGapSteps    int
	DiskStreamLoads int64
	GiantDeferred   bool
	KindActive      bool
	Elapsed         time.Duration
}

// RunAABFitsTrueRealGap verifies per-worker isolation (A, A, B with Fits=true)
// across a >4,096 differing deferred giant cohort in BOTH app-start (Pause 0)
// and a real gap (Pause 1: test-1 opened and closed, test-2 NOT yet announced).
// In both phases, worker A and worker B share the giant cohort key with
// distinct data-carrying answers:
//   - Call 1 (A, changed): served from A's unused recording.
//   - Call 2 (A again, changed; A used, B still unused): MUST NOT steal or mark
//     B's recording (repeats A's recording instead).
//   - Call 3 (B, changed): MUST be served from B's own recording (never refused).
//
// Memory and disk arms must match on Answered, MockName, Answer bytes, and the
// exact sorted used-name set at every step while proving streaming ran.
func RunAABFitsTrueRealGap(t *testing.T, cfg Config, adapter Adapter) AABReport {
	t.Helper()
	rep, err := RunAABFitsTrueRealGapWithError(context.Background(), cfg, adapter)
	if err != nil {
		t.Fatalf("waybtest.RunAABFitsTrueRealGap: %v", err)
	}
	t.Logf("WAYBTEST_AAB_FITS_TRUE kind=%s differing=%d app_start_steps=%d real_gap_steps=%d disk_loads=%d deferred=%v active=%v wall=%s",
		adapter.Kind, rep.DifferingCount, rep.AppStartSteps, rep.RealGapSteps,
		rep.DiskStreamLoads, rep.GiantDeferred, rep.KindActive, rep.Elapsed.Round(time.Millisecond))
	return rep
}

// RunAABFitsTrueRealGapWithError is the error-returning twin of
// RunAABFitsTrueRealGap (for negative fault-injection proofs).
func RunAABFitsTrueRealGapWithError(ctx context.Context, cfg Config, adapter Adapter) (AABReport, error) {
	cfg = cfg.withDefaults()
	start := time.Now()
	if adapter.EncodeRecording == nil || adapter.Execute == nil || adapter.GiantKeys == nil {
		return AABReport{}, fmt.Errorf("adapter must provide EncodeRecording, Execute, and GiantKeys")
	}

	base := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	liveNow := base.Add(time.Hour)
	windows := []models.TestWindow{
		{TestCase: "test-1", Start: base.Add(10 * time.Second), End: base.Add(15 * time.Second)},
		{TestCase: "test-2", Start: base.Add(25 * time.Second), End: base.Add(30 * time.Second)},
	}

	gLogin := cfg.Logins[0]
	gDB := cfg.Databases[0]
	workerA := cfg.Workers[0]
	workerB := cfg.Workers[1]
	fillerWorker := "filler-worker"
	giantKeys := adapter.GiantKeys(gLogin, gDB)
	if len(giantKeys) == 0 {
		return AABReport{}, fmt.Errorf("GiantKeys(%q, %q) returned empty key slice", gLogin, gDB)
	}

	corpus := &builtCorpus{
		base:      base,
		liveNow:   liveNow,
		windows:   windows,
		giantKeys: giantKeys,
	}
	addPool := func(spec RecordingSpec) error {
		m := adapter.EncodeRecording(spec)
		if m == nil {
			return fmt.Errorf("EncodeRecording returned nil for %q", spec.Name)
		}
		if m.Name == "" {
			m.Name = spec.Name
		}
		m.TestModeInfo.IsFiltered = false
		corpus.poolMocks = append(corpus.poolMocks, m)
		corpus.poolNames = append(corpus.poolNames, m.Name)
		corpus.allNames = append(corpus.allNames, m.Name)
		return nil
	}

	// Stage >4,096 differing filler recordings under the same giant key across
	// Pause 0 (app start) and Pause 1 (real gap after test-1 closes) so the
	// giant cohort stays strictly deferred off-heap.
	half := cfg.DifferingCount / 2
	for i := 0; i < cfg.DifferingCount; i++ {
		phase := PhaseAppStart
		pauseIdx := 0
		ts := base.Add(time.Duration(i+1) * time.Millisecond)
		if i >= half {
			phase = PhaseGap
			pauseIdx = 1
			ts = base.Add(16*time.Second + time.Duration(i-half+1)*time.Millisecond)
		}
		if err := addPool(RecordingSpec{
			Name:      fmt.Sprintf("aab-filler-%05d", i),
			Phase:     phase,
			PauseIdx:  pauseIdx,
			Login:     gLogin,
			Database:  gDB,
			Worker:    fillerWorker,
			Kind:      CallChangedWrite,
			Seq:       i + 1,
			Timestamp: ts,
			Lifetime:  models.LifetimeSession,
			AnswerTag: fmt.Sprintf("aab-filler-ok-%05d", i),
		}); err != nil {
			return AABReport{}, err
		}
	}

	// Stage distinct data-carrying recordings for Worker A and Worker B inside
	// the SAME giant key cohort in Pause 0 (app start) and Pause 1 (real gap).
	p0NameA := "aab-p0-worker-A"
	p0NameB := "aab-p0-worker-B"
	p1NameA := "aab-p1-worker-A"
	p1NameB := "aab-p1-worker-B"
	for _, spec := range []RecordingSpec{
		{
			Name: p0NameA, Phase: PhaseAppStart, PauseIdx: 0,
			Login: gLogin, Database: gDB, Worker: workerA, Kind: CallChangedWrite,
			Seq: 500001, Timestamp: base.Add(8 * time.Second),
			Lifetime: models.LifetimeSession, AnswerTag: "aab-p0-rows-A",
		},
		{
			Name: p0NameB, Phase: PhaseAppStart, PauseIdx: 0,
			Login: gLogin, Database: gDB, Worker: workerB, Kind: CallChangedWrite,
			Seq: 500002, Timestamp: base.Add(8*time.Second + 10*time.Millisecond),
			Lifetime: models.LifetimeSession, AnswerTag: "aab-p0-rows-B",
		},
		{
			Name: p1NameA, Phase: PhaseGap, PauseIdx: 1,
			Login: gLogin, Database: gDB, Worker: workerA, Kind: CallChangedWrite,
			Seq: 500003, Timestamp: base.Add(22 * time.Second),
			Lifetime: models.LifetimeSession, AnswerTag: "aab-p1-rows-A",
		},
		{
			Name: p1NameB, Phase: PhaseGap, PauseIdx: 1,
			Login: gLogin, Database: gDB, Worker: workerB, Kind: CallChangedWrite,
			Seq: 500004, Timestamp: base.Add(22*time.Second + 10*time.Millisecond),
			Lifetime: models.LifetimeSession, AnswerTag: "aab-p1-rows-B",
		},
	} {
		if err := addPool(spec); err != nil {
			return AABReport{}, err
		}
	}

	// Per-test own recordings for test-1 and test-2 so test-1 genuinely opens
	// and closes before Pause 1 (leaving test-2 unannounced during Pause 1).
	t1Own := adapter.EncodeRecording(RecordingSpec{
		Name: "aab-test1-own", Phase: PhaseOpenTest, TestCase: "test-1",
		Login: gLogin, Database: gDB, Worker: workerA, Kind: CallRead,
		Seq: 600001, Timestamp: base.Add(11 * time.Second),
		Lifetime: models.LifetimePerTest, AnswerTag: "aab-test1-own-ans",
	})
	if t1Own == nil {
		return AABReport{}, fmt.Errorf("EncodeRecording returned nil for aab-test1-own")
	}
	t1Own.TestModeInfo.IsFiltered = true
	corpus.t1Own = []*models.Mock{t1Own}
	corpus.allNames = append(corpus.allNames, t1Own.Name)

	t2Own := adapter.EncodeRecording(RecordingSpec{
		Name: "aab-test2-own", Phase: PhaseOpenTest, TestCase: "test-2",
		Login: gLogin, Database: gDB, Worker: workerA, Kind: CallRead,
		Seq: 600002, Timestamp: base.Add(26 * time.Second),
		Lifetime: models.LifetimePerTest, AnswerTag: "aab-test2-own-ans",
	})
	if t2Own == nil {
		return AABReport{}, fmt.Errorf("EncodeRecording returned nil for aab-test2-own")
	}
	t2Own.TestModeInfo.IsFiltered = true
	corpus.t2Own = []*models.Mock{t2Own}
	corpus.allNames = append(corpus.allNames, t2Own.Name)

	mmMem, mmDisk, pw, _, diskLoads, setClock, cleanup, err := stagePair(cfg, corpus, adapter)
	if err != nil {
		return AABReport{}, err
	}
	defer cleanup()

	rep := AABReport{
		DifferingCount: cfg.DifferingCount,
	}
	if err := pw.EnsureCohort(mmDisk, adapter.Kind, giantKeys...); err != nil {
		return rep, fmt.Errorf("initial EnsureCohort: %w", err)
	}
	rep.GiantDeferred = pw.HasDeferredGiantCohort(adapter.Kind, giantKeys...)
	if !rep.GiantDeferred {
		return rep, fmt.Errorf("giant cohort (%d differing mocks) was NOT deferred off-heap", cfg.DifferingCount)
	}
	diskLoads.Store(0)

	runStep := func(label string, call CallSpec, wantAnswerSubstr string, forbidMockName string, forbidUsedName string) error {
		setClock(call.Now)
		memRes := adapter.Execute(ctx, mmMem, call)
		if memRes.Err != nil {
			return fmt.Errorf("%s memory arm error: %w", label, memRes.Err)
		}
		diskRes := adapter.Execute(ctx, mmDisk, call)
		if diskRes.Err != nil {
			return fmt.Errorf("%s disk arm error: %w", label, diskRes.Err)
		}
		if !memRes.Answered || !diskRes.Answered {
			return fmt.Errorf("%s refused call (mem=%v mock=%q, disk=%v mock=%q): Fits=true A,A,B must answer",
				label, memRes.Answered, memRes.MockName, diskRes.Answered, diskRes.MockName)
		}
		if memRes.MockName != diskRes.MockName {
			return fmt.Errorf("%s MockName mismatch: mem=%q disk=%q", label, memRes.MockName, diskRes.MockName)
		}
		if !bytes.Equal(memRes.Answer, diskRes.Answer) {
			return fmt.Errorf("%s Answer mismatch: mem=%q disk=%q", label, string(memRes.Answer), string(diskRes.Answer))
		}
		if wantAnswerSubstr != "" && !strings.Contains(string(diskRes.Answer), wantAnswerSubstr) {
			return fmt.Errorf("%s wrong worker answer: got %q (mock=%q), want substring %q",
				label, string(diskRes.Answer), diskRes.MockName, wantAnswerSubstr)
		}
		if forbidMockName != "" && diskRes.MockName == forbidMockName {
			return fmt.Errorf("%s stole other worker's recording %q", label, forbidMockName)
		}
		memUsed := collectUsedNames(mmMem, adapter, corpus.allNames)
		diskUsed := collectUsedNames(mmDisk, adapter, corpus.allNames)
		if memUsed != diskUsed {
			return fmt.Errorf("%s used-name set mismatch:\n  mem =[%s]\n  disk=[%s]", label, memUsed, diskUsed)
		}
		if forbidUsedName != "" && strings.Contains(","+diskUsed+",", ","+forbidUsedName+",") {
			return fmt.Errorf("%s marked other worker's recording %q as used (used=[%s])",
				label, forbidUsedName, diskUsed)
		}
		return nil
	}

	// Phase 1: App Start (Pause 0, before test-1 opens) - A, A, B with Fits=true.
	if err := runStep("app_start_step1_A", CallSpec{
		Step: 0, Phase: PhaseAppStart, PauseIdx: 0,
		Login: gLogin, Database: gDB, Worker: workerA, Kind: CallChangedWrite,
		Seq: 700001, Now: liveNow,
	}, "rows-A", p0NameB, p0NameB); err != nil {
		return rep, err
	}
	if err := runStep("app_start_step2_A_repeat", CallSpec{
		Step: 1, Phase: PhaseAppStart, PauseIdx: 0,
		Login: gLogin, Database: gDB, Worker: workerA, Kind: CallChangedWrite,
		Seq: 700002, Now: liveNow.Add(time.Second),
	}, "rows-A", p0NameB, p0NameB); err != nil {
		return rep, err
	}
	if err := runStep("app_start_step3_B", CallSpec{
		Step: 2, Phase: PhaseAppStart, PauseIdx: 0,
		Login: gLogin, Database: gDB, Worker: workerB, Kind: CallChangedWrite,
		Seq: 700003, Now: liveNow.Add(2 * time.Second),
	}, "rows-B", "", ""); err != nil {
		return rep, err
	}
	rep.AppStartSteps = 3

	// Open REAL test-1, run 1 own call, then close test-1 into a REAL GAP
	// (Pause 1: test-1 closed, test-2 NOT yet announced).
	mmMem.ServeExactTest("test-1", cloneMockSlice(corpus.t1Own))
	mmDisk.ServeExactTest("test-1", cloneMockSlice(corpus.t1Own))
	if err := runStep("open_test1_own", CallSpec{
		Step: 3, Phase: PhaseOpenTest, TestCase: "test-1", PauseIdx: 0,
		Login: gLogin, Database: gDB, Worker: workerA, Kind: CallRead,
		Seq: 600001, Now: liveNow.Add(3 * time.Second),
	}, "aab-test1-own-ans", "", ""); err != nil {
		return rep, err
	}
	mmMem.ServeExactPool(models.PoolKeyNone, corpus.poolNames)
	mmDisk.ServeExactPool(models.PoolKeyNone, corpus.poolNames)

	// Phase 2: Real Gap (Pause 1: test-1 closed, test-2 NOT yet announced) - A, A, B with Fits=true.
	if err := runStep("real_gap_step1_A", CallSpec{
		Step: 4, Phase: PhaseGap, PauseIdx: 1,
		Login: gLogin, Database: gDB, Worker: workerA, Kind: CallChangedWrite,
		Seq: 700004, Now: liveNow.Add(4 * time.Second),
	}, "rows-A", p1NameB, p1NameB); err != nil {
		return rep, err
	}
	if err := runStep("real_gap_step2_A_repeat", CallSpec{
		Step: 5, Phase: PhaseGap, PauseIdx: 1,
		Login: gLogin, Database: gDB, Worker: workerA, Kind: CallChangedWrite,
		Seq: 700005, Now: liveNow.Add(5 * time.Second),
	}, "rows-A", p1NameB, p1NameB); err != nil {
		return rep, err
	}
	if err := runStep("real_gap_step3_B", CallSpec{
		Step: 6, Phase: PhaseGap, PauseIdx: 1,
		Login: gLogin, Database: gDB, Worker: workerB, Kind: CallChangedWrite,
		Seq: 700006, Now: liveNow.Add(6 * time.Second),
	}, "rows-B", "", ""); err != nil {
		return rep, err
	}
	rep.RealGapSteps = 3

	rep.DiskStreamLoads = diskLoads.Load()
	rep.KindActive = pw.KindActive(adapter.Kind)
	rep.Elapsed = time.Since(start)
	if !rep.KindActive {
		return rep, fmt.Errorf("ExactPoolWindow pinned kind %s during A,A,B real-gap run", adapter.Kind)
	}
	if rep.DiskStreamLoads == 0 {
		return rep, fmt.Errorf("streamed off-heap disk path NEVER ran during A,A,B real-gap run (DiskStreamLoads=0)")
	}
	return rep, nil
}
