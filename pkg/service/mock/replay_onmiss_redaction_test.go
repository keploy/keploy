package mock

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/platform/yaml/mockdb"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.keploy.io/server/v3/pkg/service/record"
	"go.keploy.io/server/v3/utils"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

type onMissRedactingHook struct {
	record.BaseRecordHooks
	secret       string
	replacement  string
	afterErr     error
	events       *[]string
	completeInfo []record.RecordingCompleteContext
	sawEncoded   bool
}

func (h *onMissRedactingHook) BeforeMockInsert(_ context.Context, info *record.MockContext) error {
	*h.events = append(*h.events, "before:"+info.TestSetID)
	if info.Mock != nil && info.Mock.Spec.HTTPReq != nil && info.Mock.Spec.HTTPReq.Header != nil {
		if auth, ok := info.Mock.Spec.HTTPReq.Header["Authorization"]; ok && strings.Contains(auth, h.secret) {
			info.Mock.Spec.HTTPReq.Header["Authorization"] = strings.ReplaceAll(auth, h.secret, "REDACTED_HEADER")
		}
	}
	return nil
}

func (h *onMissRedactingHook) AfterMockInsert(_ context.Context, info *record.MockContext) error {
	*h.events = append(*h.events, "after-insert:"+info.TestSetID)
	if len(info.Encoded) > 0 {
		h.sawEncoded = true
	}
	return nil
}

func (h *onMissRedactingHook) AfterRecordingComplete(_ context.Context, info *record.RecordingCompleteContext) error {
	*h.events = append(*h.events, "after-complete:"+info.TestSetID)
	h.completeInfo = append(h.completeInfo, *info)
	if h.afterErr != nil {
		return h.afterErr
	}
	mockPath := filepath.Join(info.Path, info.TestSetID, "mocks.yaml")
	data, err := os.ReadFile(mockPath)
	if err != nil {
		return err
	}
	rewritten := bytes.ReplaceAll(data, []byte(h.secret), []byte(h.replacement))
	tmp := mockPath + ".redacted.tmp"
	if err := os.WriteFile(tmp, rewritten, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, mockPath)
}

type snapshotPushStore struct {
	FileStore
	keployDir string
	events    *[]string
	pushed    []string
	snapshots map[string][]byte
}

func (s *snapshotPushStore) Push(_ context.Context, name string) error {
	if s.events != nil {
		*s.events = append(*s.events, "push:"+name)
	}
	s.pushed = append(s.pushed, name)
	if s.snapshots == nil {
		s.snapshots = map[string][]byte{}
	}
	if b, err := os.ReadFile(filepath.Join(s.keployDir, name, "mocks.yaml")); err == nil {
		s.snapshots[name] = b
	}
	return nil
}

func newOnMissReplayService(
	t *testing.T,
	captured []*models.Mock,
	hooks record.RecordHooks,
	store Store,
) (Service, string, *observer.ObservedLogs) {
	t.Helper()
	t.Setenv(provenswitch.Env, "")
	t.Setenv("KEPLOY_MOCK_FORMAT", "yaml")

	repo := t.TempDir()
	t.Chdir(repo)
	keployDir := filepath.Join(repo, "keploy")
	seedDB := mockdb.New(zap.NewNop(), keployDir, "mocks")
	seedDB.MockFormat = "yaml"
	seed := httpTo("http://dep/existing")
	seed.Spec.HTTPResp.Body = `{"copy":"kx93SecretVal8821"}`
	require.NoError(t, seedDB.InsertMock(context.Background(), seed, "set"))
	require.NoError(t, seedDB.Close())

	base := newInstr(t, agentUpFromSetup, false, models.AppError{AppErrorType: models.ErrAppStopped})
	base.consumedMocks = []models.MockState{{Name: "mock-0"}}
	instr := missCaptureInstr{
		runWrites: &runWrites{composeInstr: base},
		captured:  captured,
	}

	cfg := instrConfig(base, utils.Native, "go test ./...")
	cfg.Path = keployDir
	cfg.Mock.OnMiss = string(models.MissRecord)

	utils.ErrCode = 0
	t.Cleanup(func() { utils.ErrCode = 0 })

	core, logs := observer.New(zapcore.WarnLevel)
	replayDB := mockdb.New(zap.NewNop(), keployDir, "mocks")
	replayDB.MockFormat = "yaml"
	svc := New(zap.New(core), instr, replayDB, nil, store, hooks, cfg)
	return svc, keployDir, logs
}

func TestReplayOnMissRecordRedactsNewlyCapturedMocksBeforePush(t *testing.T) {
	const secret = "kx93SecretVal8821"
	captured := httpTo("http://dep/new-call")
	captured.Spec.HTTPReq.Header = map[string]string{
		"Authorization": "Bearer " + secret,
	}
	captured.Spec.HTTPResp.Body = `{"leaked":"` + secret + `"}`

	var events []string
	hook := &onMissRedactingHook{
		secret:      secret,
		replacement: "REDACTED_BODY",
		events:      &events,
	}
	pushStore := &snapshotPushStore{events: &events}
	svc, keployDir, logs := newOnMissReplayService(t, []*models.Mock{captured}, hook, pushStore)
	pushStore.keployDir = keployDir

	err := svc.Replay(context.Background())
	require.NoError(t, err)
	require.Equal(t, 0, utils.ErrCode)
	require.Empty(t, logs.FilterLevelExact(zapcore.ErrorLevel).All())

	require.Equal(t, []string{
		"before:set",
		"after-insert:set",
		"after-complete:set",
		"push:set",
	}, events, "record hooks must run in order before store.Push")
	require.True(t, hook.sawEncoded, "AfterMockInsert must receive encoded document bytes")
	require.Equal(t, []record.RecordingCompleteContext{{TestSetID: "set", Path: keployDir}}, hook.completeInfo)
	require.Equal(t, []string{"set"}, pushStore.pushed)

	pushedBytes := pushStore.snapshots["set"]
	require.NotEmpty(t, pushedBytes, "expected snapshot of mocks.yaml at store.Push time")
	require.NotContains(t, string(pushedBytes), secret, "pushed mock set must not contain raw secret")
	require.Contains(t, string(pushedBytes), "REDACTED_HEADER", "BeforeMockInsert redaction must persist")
	require.Contains(t, string(pushedBytes), "REDACTED_BODY", "AfterRecordingComplete redaction must persist before Push")
}

func TestReplayOnMissRecordRefusesPushWhenRedactionFails(t *testing.T) {
	const secret = "kx93SecretVal8821"
	for name, tc := range map[string]struct {
		hookErr        error
		wantIncomplete bool
		wantFiles      []string
	}{
		"incomplete redaction with files refuses push": {
			hookErr: &record.RedactionIncompleteError{
				Err:   errors.New("yaml rewrite failed"),
				Files: []string{"set/mocks.yaml"},
			},
			wantIncomplete: true,
			wantFiles:      []string{"set/mocks.yaml"},
		},
		"sentinel incomplete redaction refuses push": {
			hookErr:        record.ErrRedactionIncomplete,
			wantIncomplete: true,
		},
		"generic hook failure refuses push": {
			hookErr:        errors.New("transient hook error"),
			wantIncomplete: false,
		},
	} {
		t.Run(name, func(t *testing.T) {
			captured := httpTo("http://dep/new-call")
			captured.Spec.HTTPReq.Header = map[string]string{
				"Authorization": "Bearer " + secret,
			}
			var events []string
			hook := &onMissRedactingHook{
				secret:   secret,
				afterErr: tc.hookErr,
				events:   &events,
			}
			pushStore := &snapshotPushStore{events: &events}
			svc, keployDir, logs := newOnMissReplayService(t, []*models.Mock{captured}, hook, pushStore)
			pushStore.keployDir = keployDir

			err := svc.Replay(context.Background())
			require.Error(t, err)
			require.Empty(t, pushStore.pushed, "must not call store.Push when post-record redaction fails")
			require.Equal(t, utils.ExitKeployError, utils.ErrCode)

			r := mustReceipt(t, keployDir)
			require.Equal(t, FailedByKeploy, r.FailedBy)
			require.False(t, r.Isolated)

			if tc.wantIncomplete {
				require.ErrorIs(t, err, record.ErrRedactionIncomplete)
				entries := logs.FilterMessageSnippet("sensitive values may remain in the clear").All()
				require.Len(t, entries, 1)
				require.Equal(t, zapcore.ErrorLevel, entries[0].Level)
				if len(tc.wantFiles) > 0 {
					require.Equal(t, []interface{}{tc.wantFiles[0]}, entries[0].ContextMap()["files"])
				}
			} else {
				require.ErrorContains(t, err, tc.hookErr.Error())
				entries := logs.FilterMessageSnippet("AfterRecordingComplete hook failed; skipping publish of mock set").All()
				require.Len(t, entries, 1)
				require.Equal(t, zapcore.WarnLevel, entries[0].Level)
			}
		})
	}
}

func TestReplayOnMissRecordWithoutHooksPreservesExistingBehavior(t *testing.T) {
	for name, hooks := range map[string]record.RecordHooks{
		"nil hooks":  nil,
		"base hooks": record.BaseRecordHooks{},
	} {
		t.Run(name, func(t *testing.T) {
			captured := httpTo("http://dep/new-no-hooks")
			pushStore := &snapshotPushStore{}
			svc, keployDir, logs := newOnMissReplayService(t, []*models.Mock{captured}, hooks, pushStore)
			pushStore.keployDir = keployDir

			err := svc.Replay(context.Background())
			require.NoError(t, err)
			require.Equal(t, 0, utils.ErrCode)
			require.Empty(t, logs.FilterLevelExact(zapcore.ErrorLevel).All())
			require.Equal(t, []string{"set"}, pushStore.pushed)
			require.Contains(t, string(pushStore.snapshots["set"]), "http://dep/new-no-hooks")
		})
	}
}
