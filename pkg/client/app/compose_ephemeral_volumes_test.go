package app

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/docker/docker/api/types/volume"
	"github.com/docker/docker/errdefs"
	"go.keploy.io/server/v3/pkg/platform/docker"
	"go.keploy.io/server/v3/utils"
	"go.uber.org/zap"
)

// TestComposeDownReapsEphemeralProjectVolumesOnCLIPath verifies that on
// non-composelib builds (macOS, Windows, and CLI-backed Linux runs),
// ComposeDown removes Keploy's ephemeral project volumes labeled
// io.keploy.ephemeral=true (such as <project>_keploy-sockets-vol and
// <project>_keploy-tls-certs) after `docker compose down --timeout 1`.
//
// User-declared named volumes (no io.keploy.ephemeral=true label) and volumes
// belonging to any other compose project MUST NEVER be removed.
func TestComposeDownReapsEphemeralProjectVolumesOnCLIPath(t *testing.T) {
	a, rec, _ := keployStack(t, "", 0)
	rec.volumes = []*volume.Volume{
		{
			Name: "orderflow_keploy-sockets-vol",
			Labels: map[string]string{
				"com.docker.compose.project": "orderflow",
				"io.keploy.ephemeral":        "true",
			},
		},
		{
			Name: "orderflow_keploy-tls-certs",
			Labels: map[string]string{
				"com.docker.compose.project": "orderflow",
				"io.keploy.ephemeral":        "true",
			},
		},
		{
			Name: "orderflow_postgres-data",
			Labels: map[string]string{
				"com.docker.compose.project": "orderflow",
			},
		},
		{
			Name: "otherproject_keploy-sockets-vol",
			Labels: map[string]string{
				"com.docker.compose.project": "otherproject",
				"io.keploy.ephemeral":        "true",
			},
		},
	}

	a.ComposeDown()

	wantRemoved := []string{"orderflow_keploy-sockets-vol", "orderflow_keploy-tls-certs"}
	slices.Sort(rec.volRemoved)
	slices.Sort(wantRemoved)
	if !slices.Equal(rec.volRemoved, wantRemoved) {
		t.Fatalf("ComposeDown removed volumes %v, want %v (must reap only project ephemeral volumes)", rec.volRemoved, wantRemoved)
	}
	if !slices.Contains(rec.volLabels, "com.docker.compose.project=orderflow") ||
		!slices.Contains(rec.volLabels, "io.keploy.ephemeral=true") {
		t.Fatalf("VolumeList label filters = %v, want both project and io.keploy.ephemeral=true", rec.volLabels)
	}
	for i, forced := range rec.volForce {
		if forced {
			t.Errorf("VolumeRemove[%d] passed force=true; want force=false", i)
		}
	}
}

// unfilteredVolumeDocker intentionally ignores VolumeList label filters so the
// test directly exercises sweepProjectEphemeralVolumes's client-side label
// re-verification, nil/empty guards, and error resilience.
type unfilteredVolumeDocker struct {
	docker.Client
	listErr   error
	volumes   []*volume.Volume
	removeErr map[string]error
	removed   []string
	listCalls int
}

func (d *unfilteredVolumeDocker) VolumeList(context.Context, volume.ListOptions) (volume.ListResponse, error) {
	d.listCalls++
	if d.listErr != nil {
		return volume.ListResponse{}, d.listErr
	}
	return volume.ListResponse{Volumes: d.volumes}, nil
}

func (d *unfilteredVolumeDocker) VolumeRemove(_ context.Context, name string, force bool) error {
	if force {
		return errors.New("unexpected force=true")
	}
	d.removed = append(d.removed, name)
	return d.removeErr[name]
}

// TestSweepProjectEphemeralVolumesDefenseInDepthAndResilience verifies that:
//  1. Even if the daemon ignores label filters and returns nil, empty-name,
//     unlabeled, io.keploy.ephemeral=false, or other-project volumes, only
//     volumes matching both project and io.keploy.ephemeral=true are removed.
//  2. A Conflict (409) or NotFound error on one volume never aborts removing
//     the remaining ephemeral volumes.
//  3. VolumeList errors, empty project names, and nil docker clients return
//     cleanly without panicking.
func TestSweepProjectEphemeralVolumesDefenseInDepthAndResilience(t *testing.T) {
	t.Run("client-side filter and conflict resilience", func(t *testing.T) {
		d := &unfilteredVolumeDocker{
			volumes: []*volume.Volume{
				nil,
				{Name: "", Labels: map[string]string{"com.docker.compose.project": "proj", "io.keploy.ephemeral": "true"}},
				{Name: "proj_nil_labels"},
				{Name: "proj_user_data", Labels: map[string]string{"com.docker.compose.project": "proj"}},
				{Name: "proj_false_ephem", Labels: map[string]string{"com.docker.compose.project": "proj", "io.keploy.ephemeral": "false"}},
				{Name: "other_ephem", Labels: map[string]string{"com.docker.compose.project": "other", "io.keploy.ephemeral": "true"}},
				{Name: "proj_ephem_conflict", Labels: map[string]string{"com.docker.compose.project": "proj", "io.keploy.ephemeral": "true"}},
				{Name: "proj_ephem_notfound", Labels: map[string]string{"com.docker.compose.project": "proj", "io.keploy.ephemeral": "true"}},
				{Name: "proj_ephem_ok", Labels: map[string]string{"com.docker.compose.project": "proj", "io.keploy.ephemeral": "true"}},
			},
			removeErr: map[string]error{
				"proj_ephem_conflict": errdefs.Conflict(errors.New("volume is in use")),
				"proj_ephem_notfound": errdefs.NotFound(errors.New("no such volume")),
			},
		}
		a := &App{logger: zap.NewNop(), docker: d}
		a.sweepProjectEphemeralVolumes("proj")

		want := []string{"proj_ephem_conflict", "proj_ephem_notfound", "proj_ephem_ok"}
		if !slices.Equal(d.removed, want) {
			t.Fatalf("removed = %v, want %v", d.removed, want)
		}
	})

	t.Run("VolumeList error and empty-project or nil-docker guards", func(t *testing.T) {
		d := &unfilteredVolumeDocker{listErr: errors.New("daemon unavailable")}
		a := &App{logger: zap.NewNop(), docker: d}
		a.sweepProjectEphemeralVolumes("")
		if d.listCalls != 0 {
			t.Fatalf("empty project called VolumeList %d times, want 0", d.listCalls)
		}
		a.sweepProjectEphemeralVolumes("proj")
		if d.listCalls != 1 || len(d.removed) != 0 {
			t.Fatalf("listCalls=%d removed=%v, want 1 and empty", d.listCalls, d.removed)
		}
		(&App{logger: zap.NewNop()}).sweepProjectEphemeralVolumes("proj")
	})
}

// TestComposeDownEphemeralVolumeSweepComposelibGate verifies that a healthy
// composelib Down (which reaps ephemeral volumes itself) does not issue an
// extra VolumeList, whereas a failed composelib Down falls through to the
// ephemeral-volume sweep once containers are removed.
func TestComposeDownEphemeralVolumeSweepComposelibGate(t *testing.T) {
	forceComposeLibrary(t)
	mkApp := func(downErr error) (*App, *inspectRecorder) {
		rec := &inspectRecorder{
			volumes: []*volume.Volume{{
				Name: "fake_keploy-sockets-vol",
				Labels: map[string]string{
					"com.docker.compose.project": "fake",
					"io.keploy.ephemeral":        "true",
				},
			}},
		}
		stack := &fakeComposeStack{downErr: downErr}
		a := &App{
			logger:          zap.NewNop(),
			docker:          rec,
			composeContent:  []byte("services: {}"),
			cmd:             utils.NewAppCommand("docker compose -p fake up"),
			keployContainer: "keploy-v3",
			container:       "user-app",
			composeServices: []string{"app", "keploy-agent"},
			newComposeStack: func(context.Context) (composeStack, error) { return stack, nil },
		}
		return a, rec
	}

	t.Run("healthy composelib down skips duplicate volume sweep", func(t *testing.T) {
		a, rec := mkApp(nil)
		a.ComposeDown()
		if len(rec.volLabels) != 0 || len(rec.volRemoved) != 0 {
			t.Fatalf("healthy composelib down swept volumes: labels=%v removed=%v", rec.volLabels, rec.volRemoved)
		}
	})

	t.Run("failed composelib down sweeps leftover ephemeral volumes", func(t *testing.T) {
		a, rec := mkApp(errors.New("compose down cut short"))
		a.ComposeDown()
		want := []string{"fake_keploy-sockets-vol"}
		if !slices.Equal(rec.volRemoved, want) {
			t.Fatalf("failed composelib down removed %v, want %v", rec.volRemoved, want)
		}
	})
}
