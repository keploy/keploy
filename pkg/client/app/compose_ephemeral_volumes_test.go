package app

import (
	"slices"
	"testing"

	"github.com/docker/docker/api/types/volume"
)

// TestComposeDownReapsEphemeralProjectVolumesOnCLIPath reproduces founder Item 7:
// on macOS (darwin), Windows, and non-composelib Linux builds, ComposeDown runs
// `docker compose down --timeout 1` via the CLI rather than composelib.Down.
// Without an explicit ephemeral-volume sweep, Keploy's own ephemeral volumes
// (<project>_keploy-sockets-vol and <project>_keploy-tls-certs, labeled
// io.keploy.ephemeral=true) are left behind on the host after every replay.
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
