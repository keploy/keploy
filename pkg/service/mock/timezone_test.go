package mock

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/platform/yaml/mapdb"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.keploy.io/server/v3/utils"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

func TestRecordedAppTimezone(t *testing.T) {
	t.Run("all app calls agree on UTC -> UTC", func(t *testing.T) {
		got := recordedAppTimezone([]capturedMock{
			{name: "mock-0", kind: string(models.HTTP), tz: "UTC"},
			{name: "mock-1", kind: string(models.MySQL), tz: "Etc/UTC"},
		})
		require.Equal(t, "UTC", got)
	})

	t.Run("DNS and ConnectionFailure entries without zone do not poison app zone", func(t *testing.T) {
		got := recordedAppTimezone([]capturedMock{
			{name: "dns-0", kind: string(models.DNS), tz: ""},
			{name: "cf-0", kind: string(models.ConnectionFailure), tz: ""},
			{name: "mock-0", kind: string(models.HTTP), tz: "America/New_York"},
		})
		require.Equal(t, "America/New_York", got)
	})

	t.Run("two app processes with disagreeing zones -> empty", func(t *testing.T) {
		got := recordedAppTimezone([]capturedMock{
			{name: "mock-0", kind: string(models.HTTP), tz: "UTC"},
			{name: "mock-1", kind: string(models.HTTP), tz: "Asia/Kolkata"},
		})
		require.Equal(t, "", got)
	})

	t.Run("one readable and one unknown zone -> empty", func(t *testing.T) {
		got := recordedAppTimezone([]capturedMock{
			{name: "mock-0", kind: string(models.HTTP), tz: "UTC"},
			{name: "mock-1", kind: string(models.HTTP), tz: ""},
		})
		require.Equal(t, "", got)
	})

	t.Run("unknown zone first followed by readable UTC -> empty (N1)", func(t *testing.T) {
		got := recordedAppTimezone([]capturedMock{
			{name: "mock-0", kind: string(models.HTTP), tz: ""},
			{name: "mock-1", kind: string(models.HTTP), tz: "UTC"},
		})
		require.Equal(t, "", got)
	})

	t.Run("all unknown (e.g. Windows, macOS, JVM -Duser.timezone=) -> empty", func(t *testing.T) {
		got := recordedAppTimezone([]capturedMock{
			{name: "mock-0", kind: string(models.HTTP), tz: ""},
		})
		require.Equal(t, "", got)
	})

	t.Run("no calls or only DNS -> empty", func(t *testing.T) {
		require.Equal(t, "", recordedAppTimezone(nil))
		require.Equal(t, "", recordedAppTimezone([]capturedMock{
			{name: "dns-0", kind: string(models.DNS)},
		}))
	})

	t.Run("fixed numeric offset is rejected -> empty", func(t *testing.T) {
		got := recordedAppTimezone([]capturedMock{
			{name: "mock-0", kind: string(models.HTTP), tz: "+05:30"},
		})
		require.Equal(t, "", got)
	})
}

// copyHostZoneFile reads an IANA zone's TZif bytes from the host's zoneinfo
// directory for constructing synthetic Linux and macOS root trees in tests.
func copyHostZoneFile(t *testing.T, name string) []byte {
	t.Helper()
	for _, dir := range []string{"/usr/share/zoneinfo", "/var/db/timezone/zoneinfo"} {
		if b, err := os.ReadFile(filepath.Join(dir, name)); err == nil {
			return b
		}
	}
	t.Skipf("host has no zoneinfo file for %s", name)
	return nil
}

func TestResolveHostTimezone_UnixAndWindows(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Run("Linux /etc/localtime -> /usr/share/zoneinfo/Asia/Kolkata", func(t *testing.T) {
			root := t.TempDir()
			zonePath := filepath.Join(root, "usr", "share", "zoneinfo", "Asia", "Kolkata")
			require.NoError(t, os.MkdirAll(filepath.Dir(zonePath), 0o755))
			require.NoError(t, os.WriteFile(zonePath, copyHostZoneFile(t, "Asia/Kolkata"), 0o644))
			require.NoError(t, os.MkdirAll(filepath.Join(root, "etc"), 0o755))
			require.NoError(t, os.Symlink("/usr/share/zoneinfo/Asia/Kolkata", filepath.Join(root, "etc", "localtime")))

			got := resolveHostTimezoneWith(root, "linux", func(string) (string, bool) { return "", false })
			require.Equal(t, "Asia/Kolkata", got)
		})

		t.Run("macOS /var/db/timezone/zoneinfo/America/New_York", func(t *testing.T) {
			root := t.TempDir()
			zonePath := filepath.Join(root, "var", "db", "timezone", "zoneinfo", "America", "New_York")
			require.NoError(t, os.MkdirAll(filepath.Dir(zonePath), 0o755))
			require.NoError(t, os.WriteFile(zonePath, copyHostZoneFile(t, "America/New_York"), 0o644))
			require.NoError(t, os.MkdirAll(filepath.Join(root, "etc"), 0o755))
			require.NoError(t, os.Symlink("/var/db/timezone/zoneinfo/America/New_York", filepath.Join(root, "etc", "localtime")))

			got := resolveHostTimezoneWith(root, "darwin", func(string) (string, bool) { return "", false })
			require.Equal(t, "America/New_York", got)
		})
	}

	t.Run("Windows unset TZ returns empty (never UTC)", func(t *testing.T) {
		emptyRoot := t.TempDir()
		require.NoError(t, os.MkdirAll(filepath.Join(emptyRoot, "etc"), 0o755))
		require.Equal(t, "", resolveHostTimezoneWith(emptyRoot, "windows", func(string) (string, bool) { return "", false }))
		require.Equal(t, "America/New_York", resolveHostTimezoneWith(emptyRoot, "windows", func(k string) (string, bool) {
			return "America/New_York", k == "TZ"
		}))
	})
}

type setupCapturingInstr struct {
	*composeInstr
	setupOpts models.SetupOptions
}

func (s *setupCapturingInstr) Setup(_ context.Context, _ string, opts models.SetupOptions) error {
	s.setupOpts = opts
	return nil
}

func TestReplay_TimezoneHandling(t *testing.T) {
	t.Run("native Unix recorded UTC under host Asia/Kolkata injects TZ=UTC and logs INFO", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("Unix native injection test")
		}
		t.Setenv("TZ", "Asia/Kolkata")
		dir := t.TempDir()
		const setName = "tz-set"
		mdb := mapdb.New(zap.NewNop(), dir, "")
		require.NoError(t, mdb.Insert(context.Background(), &models.Mapping{
			TestSetID: setName,
			Timezone:  "UTC",
			TestCases: []models.MappedTestCase{{ID: "pkg::TestA", Mocks: []models.MockEntry{{Name: "mock-0", Kind: "Http"}}}},
		}))

		instr := &setupCapturingInstr{composeInstr: newInstr(t, agentUpFromSetup, false, models.AppError{})}
		cfg := instrConfig(instr.composeInstr, utils.Native, "go test ./...")
		cfg.Path = dir
		cfg.Mock.Name = setName
		core, logs := observer.New(zapcore.DebugLevel)

		err := New(zap.New(core), instr, stubMockDB{}, mdb, FileStore{}, nil, cfg).Replay(context.Background())
		require.NoError(t, err)
		require.Equal(t, []string{"TZ=UTC"}, instr.setupOpts.ExtraEnv)

		var matched []observer.LoggedEntry
		for _, e := range logs.FilterLevelExact(zapcore.InfoLevel).All() {
			if strings.Contains(e.Message, "passing TZ=") {
				matched = append(matched, e)
			}
		}
		require.Len(t, matched, 1)
		require.Equal(t, "passing TZ=UTC to the replayed command (host is Asia/Kolkata; wrapper commands that launch containers still run those containers in their own time zone)", matched[0].Message)
		for _, e := range logs.All() {
			require.NotContains(t, e.Message, "replaying under the recorded time zone")
		}
	})

	t.Run("docker run, docker start, docker compose, env-prefixed docker, and --from-container never inject TZ or log false claim (B2, N5)", func(t *testing.T) {
		t.Setenv(provenswitch.Env, "")
		t.Setenv("TZ", "Asia/Kolkata")
		cases := []struct {
			name          string
			cmdType       utils.CmdType
			cmd           string
			fromContainer string
		}{
			{"docker-run", utils.DockerRun, "docker run --rm myimg go test ./...", ""},
			{"docker-start", utils.DockerStart, "docker start -a myapp", ""},
			{"docker-compose", utils.DockerCompose, "docker compose up", ""},
			{"from-container", utils.FromContainer, "", "running-app"},
			{"auto-detected docker run", "", "docker run --rm myimg go test ./...", ""},
			{"auto-detected docker compose", "", "docker compose up", ""},
			{"env-prefixed docker run", utils.Native, "env X=1 docker run --rm myimg go test ./...", ""},
			{"inline-env docker run", utils.Native, "FOO=1 docker run --rm myimg go test ./...", ""},
			{"sudo env docker compose", utils.Native, "sudo env -u BAR X=1 podman compose up", ""},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				dir := t.TempDir()
				const setName = "tz-docker-set"
				mdb := mapdb.New(zap.NewNop(), dir, "")
				require.NoError(t, mdb.Insert(context.Background(), &models.Mapping{
					TestSetID: setName,
					Timezone:  "UTC",
					TestCases: []models.MappedTestCase{{ID: "pkg::TestA", Mocks: []models.MockEntry{{Name: "mock-0", Kind: "Http"}}}},
				}))
				cfg := &config.Config{
					Command:       tc.cmd,
					CommandType:   string(tc.cmdType),
					FromContainer: tc.fromContainer,
					Path:          dir,
				}
				cfg.Mock.Name = setName
				core, logs := observer.New(zapcore.DebugLevel)
				svc := New(zap.New(core), nil, stubMockDB{}, mdb, FileStore{}, nil, cfg).(*mockService)

				extra := svc.replayTimezoneEnv(context.Background(), setName, "linux")
				require.Empty(t, extra, "container/compose replay must not inject TZ into ExtraEnv")
				for _, e := range logs.All() {
					require.NotContains(t, e.Message, "replaying under the recorded time zone",
						"container/compose replay must never claim TZ was applied")
					require.NotContains(t, e.Message, "passing TZ=",
						"container/compose replay must never claim TZ was passed")
				}
				infoLogs := logs.FilterLevelExact(zapcore.InfoLevel).FilterMessageSnippet("container's own time zone").All()
				require.Len(t, infoLogs, 1)
				require.Contains(t, infoLogs[0].Message, "UTC")
			})
		}
	})

	t.Run("Windows does not inject TZ and emits one honest WARN without host is unknown (S2, N3)", func(t *testing.T) {
		dir := t.TempDir()
		const setName = "tz-win-set"
		mdb := mapdb.New(zap.NewNop(), dir, "")
		require.NoError(t, mdb.Insert(context.Background(), &models.Mapping{
			TestSetID: setName,
			Timezone:  "UTC",
			TestCases: []models.MappedTestCase{{ID: "pkg::TestA", Mocks: []models.MockEntry{{Name: "mock-0", Kind: "Http"}}}},
		}))
		cfg := &config.Config{
			Command:     "go test ./...",
			CommandType: string(utils.Native),
			Path:        dir,
		}
		cfg.Mock.Name = setName
		core, logs := observer.New(zapcore.DebugLevel)
		svc := New(zap.New(core), nil, stubMockDB{}, mdb, FileStore{}, nil, cfg).(*mockService)

		extra := svc.replayTimezoneEnv(context.Background(), setName, "windows")
		require.Empty(t, extra, "Windows replay must not inject TZ into ExtraEnv")
		for _, e := range logs.All() {
			require.NotContains(t, e.Message, "replaying under the recorded time zone")
			require.NotContains(t, e.Message, "host is unknown")
		}
		warns := logs.FilterLevelExact(zapcore.WarnLevel).All()
		require.Len(t, warns, 1)
		require.Contains(t, warns[0].Message, "UTC")
		require.Contains(t, warns[0].Message, "Windows")
		require.Contains(t, warns[0].Message, "registry")
		require.Contains(t, warns[0].Message, "MSVC CRT")
	})

	t.Run("legacy recording with empty timezone injects nothing and logs nothing", func(t *testing.T) {
		t.Setenv("TZ", "Asia/Kolkata")
		dir := t.TempDir()
		const setName = "legacy-set"
		mdb := mapdb.New(zap.NewNop(), dir, "")
		require.NoError(t, mdb.Insert(context.Background(), &models.Mapping{
			TestSetID: setName,
			TestCases: []models.MappedTestCase{{ID: "pkg::TestA", Mocks: []models.MockEntry{{Name: "mock-0", Kind: "Http"}}}},
		}))

		instr := &setupCapturingInstr{composeInstr: newInstr(t, agentUpFromSetup, false, models.AppError{})}
		cfg := instrConfig(instr.composeInstr, utils.Native, "go test ./...")
		cfg.Path = dir
		cfg.Mock.Name = setName
		core, logs := observer.New(zapcore.DebugLevel)

		err := New(zap.New(core), instr, stubMockDB{}, mdb, FileStore{}, nil, cfg).Replay(context.Background())
		require.NoError(t, err)
		require.Empty(t, instr.setupOpts.ExtraEnv)
		for _, e := range logs.All() {
			require.NotContains(t, e.Message, "replaying under the recorded time zone")
			require.NotContains(t, e.Message, "passing TZ=")
		}
	})

	t.Run("non-IANA timezone in mappings.yaml is ignored with WARN", func(t *testing.T) {
		dir := t.TempDir()
		const setName = "bad-tz-set"
		mdb := mapdb.New(zap.NewNop(), dir, "")
		require.NoError(t, mdb.Insert(context.Background(), &models.Mapping{
			TestSetID: setName,
			Timezone:  "+05:30",
			TestCases: []models.MappedTestCase{{ID: "pkg::TestA", Mocks: []models.MockEntry{{Name: "mock-0", Kind: "Http"}}}},
		}))

		instr := &setupCapturingInstr{composeInstr: newInstr(t, agentUpFromSetup, false, models.AppError{})}
		cfg := instrConfig(instr.composeInstr, utils.Native, "go test ./...")
		cfg.Path = dir
		cfg.Mock.Name = setName
		core, logs := observer.New(zapcore.DebugLevel)

		err := New(zap.New(core), instr, stubMockDB{}, mdb, FileStore{}, nil, cfg).Replay(context.Background())
		require.NoError(t, err)
		require.Empty(t, instr.setupOpts.ExtraEnv)
		require.NotEmpty(t, logs.FilterLevelExact(zapcore.WarnLevel).FilterMessageSnippet("non-IANA time zone").All())
	})
}

type tzRecordInstr struct {
	Instrumentation
	mocks   []*models.Mock
	windows []models.ScopeWindow
	out     chan *models.Mock
}

func (i *tzRecordInstr) Setup(context.Context, string, models.SetupOptions) error { return nil }
func (i *tzRecordInstr) GetOutgoing(ctx context.Context, _ models.OutgoingOptions) (<-chan *models.Mock, error) {
	ch := make(chan *models.Mock, len(i.mocks)+1)
	i.out = ch
	go func() {
		<-ctx.Done()
		close(ch)
	}()
	return ch, nil
}
func (i *tzRecordInstr) Run(_ context.Context, _ models.RunOptions) models.AppError {
	for _, m := range i.mocks {
		i.out <- m
	}
	return models.AppError{}
}
func (i *tzRecordInstr) GetScopeWindows(context.Context) ([]models.ScopeWindow, error) {
	return i.windows, nil
}
func (i *tzRecordInstr) NotifyGracefulShutdown(context.Context) error { return nil }

// nonDeletingTimezoneDB wraps mapdb.MappingDb without implementing
// MappingDeleter, simulating an existing mappings.yaml kept across a
// scopeless recording.
type nonDeletingTimezoneDB struct {
	db *mapdb.MappingDb
}

func (n nonDeletingTimezoneDB) UpsertBatch(ctx context.Context, setID string, byTest map[string][]models.MockEntry) error {
	return n.db.UpsertBatch(ctx, setID, byTest)
}
func (n nonDeletingTimezoneDB) Get(ctx context.Context, setID string) (map[string][]models.MockEntry, bool, error) {
	return n.db.Get(ctx, setID)
}
func (n nonDeletingTimezoneDB) SetTimezone(ctx context.Context, setID, tz string) error {
	return n.db.SetTimezone(ctx, setID, tz)
}

func TestRecord_PersistsAppZoneNotKeploys(t *testing.T) {
	t.Setenv("TZ", "Asia/Kolkata")
	now := time.Now()
	mkWithTZ := func(name, tz string) *models.Mock {
		m := &models.Mock{
			Name: name,
			Kind: models.HTTP,
			Spec: models.MockSpec{
				ReqTimestampMock: now,
				ResTimestampMock: now,
			},
		}
		if tz != "" {
			m.Origin = &models.Origin{Timezone: tz}
		}
		return m
	}
	win := []models.ScopeWindow{{
		Name:  "pkg::TestA",
		Start: now.Add(-time.Second),
		End:   now.Add(time.Second),
	}}

	t.Run("docker run -e TZ=UTC on IST host records UTC from container, not Asia/Kolkata", func(t *testing.T) {
		t.Setenv(provenswitch.Env, "")
		dir := t.TempDir()
		const setName = "tz-docker-rec"
		mdb := mapdb.New(zap.NewNop(), dir, "")
		inst := &tzRecordInstr{mocks: []*models.Mock{mkWithTZ("mock-0", "UTC")}, windows: win}
		cfg := &config.Config{Command: "docker run --rm -e TZ=UTC myimg go test ./..."}
		cfg.Mock.Name = setName

		svc := New(zap.NewNop(), inst, &recordingMockDB{}, mdb, FileStore{}, nil, cfg)
		require.NoError(t, svc.Record(context.Background()))

		got, err := mdb.GetMapping(context.Background(), setName)
		require.NoError(t, err)
		require.Equal(t, "UTC", got.Timezone)
	})

	t.Run("sh -c 'TZ=UTC go test' and make test on IST host record UTC from app process", func(t *testing.T) {
		for _, cmd := range []string{"sh -c 'TZ=UTC go test ./...'", "make test"} {
			t.Run(cmd, func(t *testing.T) {
				dir := t.TempDir()
				const setName = "tz-child-rec"
				mdb := mapdb.New(zap.NewNop(), dir, "")
				inst := &tzRecordInstr{mocks: []*models.Mock{mkWithTZ("mock-0", "UTC")}, windows: win}
				cfg := &config.Config{Command: cmd}
				cfg.Mock.Name = setName

				svc := New(zap.NewNop(), inst, &recordingMockDB{}, mdb, FileStore{}, nil, cfg)
				require.NoError(t, svc.Record(context.Background()))

				got, err := mdb.GetMapping(context.Background(), setName)
				require.NoError(t, err)
				require.Equal(t, "UTC", got.Timezone)
			})
		}
	})

	t.Run("disagreeing app processes or one unknown + one UTC records empty (unknown)", func(t *testing.T) {
		cases := []struct {
			name  string
			zones []string
		}{
			{"UTC and Asia/Kolkata", []string{"UTC", "Asia/Kolkata"}},
			{"UTC and unknown", []string{"UTC", ""}},
			{"unknown first then UTC (N1)", []string{"", "UTC"}},
			{"JVM -Duser.timezone= (unknown)", []string{""}},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				dir := t.TempDir()
				const setName = "tz-disagree"
				mdb := mapdb.New(zap.NewNop(), dir, "")
				var mocks []*models.Mock
				for idx, z := range tc.zones {
					mocks = append(mocks, mkWithTZ("mock-"+string(rune('0'+idx)), z))
				}
				inst := &tzRecordInstr{mocks: mocks, windows: win}
				cfg := &config.Config{Command: "mvn -Duser.timezone=UTC test"}
				cfg.Mock.Name = setName

				svc := New(zap.NewNop(), inst, &recordingMockDB{}, mdb, FileStore{}, nil, cfg)
				require.NoError(t, svc.Record(context.Background()))

				got, err := mdb.GetMapping(context.Background(), setName)
				require.NoError(t, err)
				require.Equal(t, "", got.Timezone, "must never guess keploy's host zone on disagreement or unreadable process")
			})
		}
	})
}

func TestRecord_WithoutScopesTimezone(t *testing.T) {
	now := time.Now()
	appMock := &models.Mock{
		Name:   "mock-0",
		Kind:   models.HTTP,
		Origin: &models.Origin{Timezone: "UTC"},
		Spec: models.MockSpec{
			ReqTimestampMock: now,
			ResTimestampMock: now,
		},
	}

	t.Run("no windows and no mappings.yaml logs one clear WARN that timezone was not kept (S1)", func(t *testing.T) {
		dir := t.TempDir()
		const setName = "tz-noscope-warn"
		mdb := mapdb.New(zap.NewNop(), dir, "")
		inst := &tzRecordInstr{mocks: []*models.Mock{appMock}}
		cfg := &config.Config{Command: "pytest"}
		cfg.Mock.Name = setName
		core, logs := observer.New(zapcore.DebugLevel)

		svc := New(zap.New(core), inst, &recordingMockDB{}, mdb, FileStore{}, nil, cfg)
		require.NoError(t, svc.Record(context.Background()))

		warns := logs.FilterLevelExact(zapcore.WarnLevel).FilterMessageSnippet("recorded time zone was not kept").All()
		require.Len(t, warns, 1)
		require.Equal(t, "UTC", warns[0].ContextMap()["timezone"])
	})

	// Note (N3): production deleteMappings removes mappings.yaml before every
	// record, so scopeless production records take the WARN path above. This
	// subtest exercises a custom non-deleting MappingDB with an existing file.
	t.Run("no windows with existing mappings.yaml persists app timezone at set level (S1)", func(t *testing.T) {
		dir := t.TempDir()
		const setName = "tz-noscope-keep"
		mdb := mapdb.New(zap.NewNop(), dir, "")
		require.NoError(t, mdb.Insert(context.Background(), &models.Mapping{
			TestSetID: setName,
			TestCases: []models.MappedTestCase{},
		}))
		inst := &tzRecordInstr{mocks: []*models.Mock{appMock}}
		cfg := &config.Config{Command: "jest"}
		cfg.Mock.Name = setName
		core, logs := observer.New(zapcore.DebugLevel)

		svc := New(zap.New(core), inst, &recordingMockDB{}, nonDeletingTimezoneDB{db: mdb}, FileStore{}, nil, cfg)
		require.NoError(t, svc.Record(context.Background()))

		got, err := mdb.GetMapping(context.Background(), setName)
		require.NoError(t, err)
		require.Equal(t, "UTC", got.Timezone)
		require.Empty(t, logs.FilterLevelExact(zapcore.WarnLevel).FilterMessageSnippet("recorded time zone was not kept").All())
	})
}

func TestSetTimezone_EmptyClearsStaleZone(t *testing.T) {
	dir := t.TempDir()
	const setName = "tz-stale-clear"
	mdb := mapdb.New(zap.NewNop(), dir, "")
	require.NoError(t, mdb.Insert(context.Background(), &models.Mapping{
		TestSetID: setName,
		Timezone:  "UTC",
		TestCases: []models.MappedTestCase{{ID: "pkg::TestA", Mocks: []models.MockEntry{{Name: "mock-0", Kind: "Http"}}}},
	}))

	cfg := &config.Config{Command: "go test ./...", Path: dir}
	cfg.Mock.Name = setName
	core, logs := observer.New(zapcore.DebugLevel)
	svc := New(zap.New(core), nil, &recordingMockDB{}, mdb, FileStore{}, nil, cfg).(*mockService)

	// Calling setTimezone with "" explicitly clears a previously recorded zone (N4).
	svc.setTimezone(context.Background(), setName, "")
	got, err := mdb.GetMapping(context.Background(), setName)
	require.NoError(t, err)
	require.Equal(t, "", got.Timezone, "setTimezone('') must clear a stale recorded timezone")
	require.Empty(t, logs.FilterLevelExact(zapcore.WarnLevel).All())

	// Calling setTimezone with "" on a set with no mappings.yaml is a silent no-op.
	svc.setTimezone(context.Background(), "missing-set", "")
	require.Empty(t, logs.FilterLevelExact(zapcore.WarnLevel).All())
}
