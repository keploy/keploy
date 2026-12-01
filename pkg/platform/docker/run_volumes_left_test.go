package docker

import (
	"context"
	"errors"
	"strings"
	"testing"

	cerrdefs "github.com/containerd/errdefs"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

// silentVolumes is a daemon that never answers a volume's removal: it
// returns only once the question's context has ended.
type silentVolumes struct{ fakeVolumes }

func (s *silentVolumes) VolumeRemove(ctx context.Context, _ string, _ bool) error {
	<-ctx.Done()
	return ctx.Err()
}

// notFoundVolumes is a daemon where every volume is already gone.
type notFoundVolumes struct{ fakeVolumes }

func (notFoundVolumes) VolumeRemove(_ context.Context, _ string, _ bool) error {
	return cerrdefs.ErrNotFound
}

// deniedVolumes is a daemon that rejects removal with a non-Conflict error.
type deniedVolumes struct{ fakeVolumes }

func (deniedVolumes) VolumeRemove(_ context.Context, _ string, _ bool) error {
	return errors.New("permission denied")
}

// Any run volume left at a run's end — whether because the daemon did not
// answer within keploy's bound, a container still mounts it, or another engine
// error occurred — is reported at WARN, by name, with the command that removes
// it, never silently dropped at DEBUG. Volumes already removed (NotFound) log
// no WARN.
func TestRemoveRunVolumesSaysAVolumeTheBoundLeft(t *testing.T) {
	withRunVolumes(t, socketsVolume)
	const agent = "keploy-v3-0a1b2c3d4e5f6071"
	silentDaemon := errors.New("no answer from the daemon")
	for _, tc := range []struct {
		name          string
		api           VolumeRemover
		ended         bool
		warned        []string
		forbidSubstr  string
		requireSubstr string
	}{
		{name: "the daemon never answered within the bound", api: &silentVolumes{}, ended: true,
			warned: []string{"keploy-tls-certs-0a1b2c3d4e5f6071", "keploy-sockets-vol-0a1b2c3d4e5f6071"}},
		{name: "a container still mounts it", api: &fakeVolumes{mounted: map[string]bool{"keploy-sockets-vol-0a1b2c3d4e5f6071": true}},
			warned:        []string{"keploy-sockets-vol-0a1b2c3d4e5f6071"},
			requireSubstr: "later docker-mode run sweeps it"},
		{name: "non-conflict daemon error", api: &deniedVolumes{},
			warned:        []string{"keploy-tls-certs-0a1b2c3d4e5f6071", "keploy-sockets-vol-0a1b2c3d4e5f6071"},
			forbidSubstr:  "a container still mounts it",
			requireSubstr: "later docker-mode run sweeps it"},
		{name: "already gone (not found)", api: &notFoundVolumes{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			core, logs := observer.New(zapcore.DebugLevel)
			ctx, cancel := context.WithCancelCause(context.Background())
			defer cancel(nil)
			if tc.ended {
				cancel(silentDaemon)
			}
			RemoveRunVolumes(ctx, zap.New(core), tc.api, agent)
			var warned []string
			for _, e := range logs.All() {
				if e.Level != zapcore.WarnLevel {
					continue
				}
				name, _ := e.ContextMap()["volume"].(string)
				if want := "volume rm " + name; !strings.HasSuffix(e.Message, want) {
					t.Errorf("WARN %q does not end with the command that removes it (%q)", e.Message, want)
				}
				if tc.ended {
					if cause, _ := e.ContextMap()["cause"].(string); cause != silentDaemon.Error() {
						t.Errorf("WARN for %s gives cause %q, want %q", name, cause, silentDaemon)
					}
				}
				if tc.requireSubstr != "" && !strings.Contains(e.Message, tc.requireSubstr) {
					t.Errorf("WARN %q missing %q", e.Message, tc.requireSubstr)
				}
				if tc.forbidSubstr != "" && strings.Contains(e.Message, tc.forbidSubstr) {
					t.Errorf("WARN %q unexpectedly contains %q", e.Message, tc.forbidSubstr)
				}
				warned = append(warned, name)
			}
			if strings.Join(warned, ",") != strings.Join(tc.warned, ",") {
				t.Fatalf("said at WARN %v, want %v", warned, tc.warned)
			}
		})
	}
}
