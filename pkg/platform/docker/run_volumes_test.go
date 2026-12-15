package docker

import (
	"context"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/volume"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

// fakeVolumes is the engine's volume API: it lists what it holds, refuses to
// remove one a container mounts, and records each removal asked for.
type fakeVolumes struct {
	held    []string
	mounted map[string]bool
	removed []string
	forced  bool
	filters []string
}

// VolumeList matches its name filter anywhere in a name, as the engine does.
func (f *fakeVolumes) VolumeList(_ context.Context, o volume.ListOptions) (volume.ListResponse, error) {
	filter := o.Filters.Get("name")[0]
	f.filters = append(f.filters, filter)
	var out []*volume.Volume
	for _, n := range f.held {
		if strings.Contains(n, filter) {
			out = append(out, &volume.Volume{Name: n})
		}
	}
	return volume.ListResponse{Volumes: out}, nil
}

func (f *fakeVolumes) VolumeRemove(_ context.Context, name string, force bool) error {
	f.forced = f.forced || force
	if f.mounted[name] {
		return errInUse(name)
	}
	f.removed = append(f.removed, name)
	return nil
}

type errInUse string

func (e errInUse) Error() string { return "remove " + string(e) + ": volume is in use" }

// Each docker-run run's agent writes its CA to a volume of its own, named
// from its agent container's id. One name for every run let a second run's
// agent overwrite the first's CA while the first ran.
func TestTLSVolumeForIsTheRunsOwn(t *testing.T) {
	a, b := TLSVolumeFor("keploy-v3-0a1b2c3d4e5f6071"), TLSVolumeFor("keploy-v3-8899aabbccddeeff")
	if a != "keploy-tls-certs-0a1b2c3d4e5f6071" || b != "keploy-tls-certs-8899aabbccddeeff" {
		t.Fatalf("got %q and %q, want keploy-tls-certs-<the agent container's id>", a, b)
	}
}

// The sweep takes the CA volumes earlier docker-run runs left and nothing
// else: not one a container still mounts (a live run's), not a compose
// withRunVolumes names an embedder's run volumes for one test.
func withRunVolumes(t *testing.T, vs ...RunVolume) {
	prev := DockerConfig.RunVolumes
	DockerConfig.RunVolumes = vs
	t.Cleanup(func() { DockerConfig.RunVolumes = prev })
}

var socketsVolume = RunVolume{Base: "keploy-sockets-vol", Target: "/tmp"}

// The sweep takes the volumes earlier runs left, the CA's and an embedder's,
// that no container mounts: not a live run's, not a compose project's
// <project>_<base>, not an older keploy's bare base, not a user's volume that
// only starts with a base, and not a name that only contains one. Never
// forced: a forced remove is what would take a live run's.
func TestSweepRunVolumesTakesOnlyEarlierRunsUnmountedVolumes(t *testing.T) {
	withRunVolumes(t, socketsVolume)
	f := &fakeVolumes{
		held: []string{
			"keploy-tls-certs-0badc0de0badc0de", // a killed run's
			"keploy-tls-certs-1111222233334444", // a live run's
			"shop_keploy-tls-certs",
			"keploy-tls-certs",
			"x-keploy-tls-certs-0badc0de0badc0de",
			"keploy-sockets-vol-0badc0de0badc0de", // a killed run's
			"keploy-sockets-vol-1111222233334444", // a live run's
			"keploy-sockets-vol",
			"shop_keploy-sockets-vol",
			"keploy-sockets-vol-data",              // the user's
			"keploy-sockets-vol-0badc0de",          // too short for a run's id
			"keploy-sockets-vol-0badc0de0badc0dee", // too long
			"keploy-sockets-vol-0BADC0DE0BADC0DE",  // not a run's id
			"keploy-sockets-vol-0badc0de0badc0dg",  // not hex
		},
		mounted: map[string]bool{"keploy-tls-certs-1111222233334444": true, "keploy-sockets-vol-1111222233334444": true},
	}
	SweepRunVolumes(context.Background(), zap.NewNop(), f)
	if want := []string{"keploy-tls-certs-", "keploy-sockets-vol-"}; !reflect.DeepEqual(f.filters, want) {
		t.Errorf("listed by %q, want each run volume's prefix %q", f.filters, want)
	}
	if want := []string{"keploy-tls-certs-0badc0de0badc0de", "keploy-sockets-vol-0badc0de0badc0de"}; !reflect.DeepEqual(f.removed, want) {
		t.Errorf("removed %v, want only the killed run's volumes %v", f.removed, want)
	}
	if f.forced {
		t.Error("a removal was forced")
	}
}

// A listing the engine refuses leaves that base's volumes, and the sweep
// goes on to the next base.
func TestSweepRunVolumesGoesOnPastAListingTheEngineRefuses(t *testing.T) {
	withRunVolumes(t, socketsVolume)
	f := &refusingList{fakeVolumes: fakeVolumes{held: []string{"keploy-sockets-vol-0badc0de0badc0de"}}, refuse: "keploy-tls-certs-"}
	SweepRunVolumes(context.Background(), zap.NewNop(), f)
	if want := []string{"keploy-sockets-vol-0badc0de0badc0de"}; !reflect.DeepEqual(f.removed, want) {
		t.Errorf("removed %v, want %v", f.removed, want)
	}
}

type refusingList struct {
	fakeVolumes
	refuse string
}

func (f *refusingList) VolumeList(ctx context.Context, o volume.ListOptions) (volume.ListResponse, error) {
	if o.Filters.Get("name")[0] == f.refuse {
		return volume.ListResponse{}, errInUse("list")
	}
	return f.fakeVolumes.VolumeList(ctx, o)
}

// At a run's end its own volumes go, the CA's and an embedder's, unforced.
func TestRemoveRunVolumesRemovesTheRunsVolumesUnforced(t *testing.T) {
	withRunVolumes(t, socketsVolume)
	f := &fakeVolumes{}
	RemoveRunVolumes(context.Background(), zap.NewNop(), f, "keploy-v3-0a1b2c3d4e5f6071")
	if want := []string{"keploy-tls-certs-0a1b2c3d4e5f6071", "keploy-sockets-vol-0a1b2c3d4e5f6071"}; !reflect.DeepEqual(f.removed, want) || f.forced {
		t.Fatalf("removed %v (forced %v), want %v, unforced", f.removed, f.forced, want)
	}
}

// An application's command is given the run's own embedder volume. One that
// mounts the volume by the bare name every run shared, as a script written
// for an older keploy does, has that mount renamed to the run's, and is told
// so; any other mount is the command's own and is left as it is.
func TestRunVolumesForAppGivesTheRunsOwnAndRenamesTheSharedName(t *testing.T) {
	const agent, own = "keploy-v3-0a1b2c3d4e5f6071", "keploy-sockets-vol-0a1b2c3d4e5f6071"
	withRunVolumes(t, socketsVolume)
	for _, c := range []struct{ cmd, out string }{
		{"docker run -v keploy-sockets-vol:/tmp app", "docker run -v " + own + ":/tmp app"},
		{"docker run --volume keploy-sockets-vol:/tmp:rw app", "docker run --volume " + own + ":/tmp:rw app"},
		{"docker run --volume=keploy-sockets-vol:/tmp app", "docker run --volume=" + own + ":/tmp app"},
		{"docker run -v 'keploy-sockets-vol:/tmp' app", "docker run -v '" + own + ":/tmp' app"},
		{"docker run --mount type=volume,source=keploy-sockets-vol,target=/tmp app", "docker run --mount type=volume,source=" + own + ",target=/tmp app"},
		{"docker run --mount=src=keploy-sockets-vol,dst=/tmp,readonly=false app", "docker run --mount=src=" + own + ",dst=/tmp,readonly=false app"},
		{"docker run --mount destination=/tmp,source=keploy-sockets-vol app", "docker run --mount destination=/tmp,source=" + own + " app"},
	} {
		out, flags, renamed := RunVolumesForApp(c.cmd, agent)
		if out != c.out || flags != "" || !reflect.DeepEqual(renamed, []string{"keploy-sockets-vol"}) {
			t.Errorf("%q: got %q, flags %q, renamed %v; want %q renamed, no flags", c.cmd, out, flags, renamed, c.out)
		}
	}
	for _, cmd := range []string{
		"docker run app",
		"docker run -v keploy-sockets-vol:/tmpdir app",
		"docker run -v keploy-sockets-vol2:/tmp app",
		"docker run -v /srv/keploy-sockets-vol:/tmp app",
		"docker run -v x-keploy-sockets-vol:/tmp app",
		"docker run -e K=x-v keploy-sockets-vol:/tmp", // an image of that name
		"docker run --mount type=volume,source=keploy-sockets-vol,target=/data app",
		"docker run --mount type=volume,source=cache,target=/tmp app",
		"docker run --mount type=volume,target=/tmp app",
		"docker run --mount type=volume,source=keploy-sockets-vol app",
	} {
		out, flags, renamed := RunVolumesForApp(cmd, agent)
		if out != cmd || flags != "-v "+own+":/tmp " || renamed != nil {
			t.Errorf("%q: got %q, flags %q, renamed %v; want it unchanged and the run's own mount in the flags", cmd, out, flags, renamed)
		}
	}
	// A volume at another target: its own target, both for the flag and for
	// the mount renamed.
	const embedOwn = "keploy-embed-vol-0a1b2c3d4e5f6071"
	withRunVolumes(t, RunVolume{Base: "keploy-embed-vol", Target: "/srv/keploy-embed"})
	if out, flags, renamed := RunVolumesForApp("docker run app", agent); out != "docker run app" || flags != "-v "+embedOwn+":/srv/keploy-embed " || renamed != nil {
		t.Errorf("a volume at /srv/keploy-embed: got %q, flags %q, renamed %v; want the run's own mount at /srv/keploy-embed in the flags", out, flags, renamed)
	}
	if out, flags, renamed := RunVolumesForApp("docker run -v keploy-embed-vol:/srv/keploy-embed app", agent); out != "docker run -v "+embedOwn+":/srv/keploy-embed app" || flags != "" || !reflect.DeepEqual(renamed, []string{"keploy-embed-vol"}) {
		t.Errorf("a volume at /srv/keploy-embed mounted bare: got %q, flags %q, renamed %v; want it renamed, no flags", out, flags, renamed)
	}
	if out, flags, renamed := RunVolumesForApp("docker run --mount type=volume,source=keploy-embed-vol,target=/srv/keploy-embed app", agent); out != "docker run --mount type=volume,source="+embedOwn+",target=/srv/keploy-embed app" || flags != "" || !reflect.DeepEqual(renamed, []string{"keploy-embed-vol"}) {
		t.Errorf("a volume at /srv/keploy-embed mounted bare with --mount: got %q, flags %q, renamed %v; want it renamed, no flags", out, flags, renamed)
	}
	if out, flags, renamed := RunVolumesForApp("docker run -v keploy-embed-vol:/tmp app", agent); out != "docker run -v keploy-embed-vol:/tmp app" || flags != "-v "+embedOwn+":/srv/keploy-embed " || renamed != nil {
		t.Errorf("a volume at /srv/keploy-embed mounted bare at /tmp: got %q, flags %q, renamed %v; want it left and the run's own mount in the flags", out, flags, renamed)
	}
	withRunVolumes(t)
	if out, flags, renamed := RunVolumesForApp("docker run -v keploy-sockets-vol:/tmp app", agent); out != "docker run -v keploy-sockets-vol:/tmp app" || flags != "" || renamed != nil {
		t.Errorf("with no run volumes named: got %q, %q, %v; want the command as it is", out, flags, renamed)
	}
}

type fakeHolderVolumes struct {
	mu               sync.Mutex
	holders          map[string][]container.InspectResponse
	unlistedFailures map[string]int
	removed          []string
	forced           bool
	waitCalls        []string
	onWait           func(id string) <-chan container.WaitResponse
}

func (f *fakeHolderVolumes) VolumeList(_ context.Context, _ volume.ListOptions) (volume.ListResponse, error) {
	return volume.ListResponse{}, nil
}

func (f *fakeHolderVolumes) VolumeRemove(_ context.Context, name string, force bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.forced = f.forced || force
	if f.unlistedFailures[name] > 0 {
		f.unlistedFailures[name]--
		return fmt.Errorf("remove %s: volume is in use: %w", name, cerrdefs.ErrConflict)
	}
	if hs := f.holders[name]; len(hs) > 0 {
		return fmt.Errorf("remove %s: volume is in use - [%s]: %w", name, hs[0].ID, cerrdefs.ErrConflict)
	}
	f.removed = append(f.removed, name)
	return nil
}

func (f *fakeHolderVolumes) ContainerList(_ context.Context, opts container.ListOptions) ([]container.Summary, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	vols := opts.Filters.Get("volume")
	if len(vols) == 0 {
		return nil, nil
	}
	var out []container.Summary
	for _, h := range f.holders[vols[0]] {
		out = append(out, container.Summary{ID: h.ID})
	}
	return out, nil
}

func (f *fakeHolderVolumes) ContainerInspect(_ context.Context, id string) (container.InspectResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, hs := range f.holders {
		for _, h := range hs {
			if h.ID == id {
				return h, nil
			}
		}
	}
	return container.InspectResponse{}, cerrdefs.ErrNotFound
}

func (f *fakeHolderVolumes) ContainerWait(ctx context.Context, id string, _ container.WaitCondition) (<-chan container.WaitResponse, <-chan error) {
	f.mu.Lock()
	f.waitCalls = append(f.waitCalls, id)
	onWait := f.onWait
	f.mu.Unlock()
	if onWait != nil {
		return onWait(id), make(chan error, 1)
	}
	errCh := make(chan error, 1)
	go func() {
		<-ctx.Done()
		errCh <- ctx.Err()
	}()
	return make(chan container.WaitResponse), errCh
}

func (f *fakeHolderVolumes) releaseHolder(id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for vol, hs := range f.holders {
		var keep []container.InspectResponse
		for _, h := range hs {
			if h.ID != id {
				keep = append(keep, h)
			}
		}
		if len(keep) == 0 {
			delete(f.holders, vol)
		} else {
			f.holders[vol] = keep
		}
	}
}

// When a run volume is briefly still mounted by this run's own --rm app
// container (sharing the agent's PID/network namespace), RemoveRunVolumes
// waits for that container's removal and retries unforced, leaving 0 volumes
// and logging 0 WARNs.
func TestRemoveRunVolumesWaitsForRunOwnedAutoRemoveHolderAndRetriesUnforced(t *testing.T) {
	withRunVolumes(t, socketsVolume)
	const agent = "keploy-v3-0a1b2c3d4e5f6071"
	tlsVol := RunVolumeFor(KeployTLSVolumeName, agent)
	sockVol := RunVolumeFor(socketsVolume.Base, agent)
	appHolder := container.InspectResponse{
		ContainerJSONBase: &container.ContainerJSONBase{
			ID:   "app-holder-01",
			Name: "/two-runs-app-A",
			HostConfig: &container.HostConfig{
				PidMode:     container.PidMode("container:" + agent),
				NetworkMode: container.NetworkMode("container:" + agent),
				AutoRemove:  true,
			},
		},
	}
	var f *fakeHolderVolumes
	f = &fakeHolderVolumes{
		holders: map[string][]container.InspectResponse{
			tlsVol:  {appHolder},
			sockVol: {appHolder},
		},
		onWait: func(id string) <-chan container.WaitResponse {
			ch := make(chan container.WaitResponse, 1)
			go func() {
				time.Sleep(25 * time.Millisecond)
				f.releaseHolder(id)
				ch <- container.WaitResponse{}
			}()
			return ch
		},
	}

	core, logs := observer.New(zapcore.DebugLevel)
	RemoveRunVolumes(context.Background(), zap.New(core), f, agent)

	wantRemoved := []string{tlsVol, sockVol}
	if !reflect.DeepEqual(f.removed, wantRemoved) || f.forced {
		t.Fatalf("removed %v (forced=%v), want %v unforced", f.removed, f.forced, wantRemoved)
	}
	if len(f.waitCalls) == 0 || f.waitCalls[0] != "app-holder-01" {
		t.Fatalf("ContainerWait calls = %v, want app-holder-01", f.waitCalls)
	}
	if warns := logs.FilterLevelExact(zapcore.WarnLevel).Len(); warns != 0 {
		t.Fatalf("expected 0 WARNs after holder removal succeeded, got %d: %v", warns, logs.FilterLevelExact(zapcore.WarnLevel).All())
	}

	// Docker resolves NetworkMode/PidMode "container:<name>" to
	// "container:<64-char-id>" in ContainerInspect; passing the agent's ID
	// matches that holder as run-owned too.
	const agentID = "8eafec2d82370000000000000000000000000000000000000000000000000001"
	resolvedHolder := container.InspectResponse{
		ContainerJSONBase: &container.ContainerJSONBase{
			ID:   "app-holder-resolved",
			Name: "/two-runs-app-B",
			HostConfig: &container.HostConfig{
				PidMode:     container.PidMode("container:" + agentID),
				NetworkMode: container.NetworkMode("container:" + agentID),
				AutoRemove:  true,
			},
		},
	}
	var f2 *fakeHolderVolumes
	f2 = &fakeHolderVolumes{
		holders: map[string][]container.InspectResponse{
			tlsVol:  {resolvedHolder},
			sockVol: {resolvedHolder},
		},
		onWait: func(id string) <-chan container.WaitResponse {
			ch := make(chan container.WaitResponse, 1)
			go func() {
				time.Sleep(15 * time.Millisecond)
				f2.releaseHolder(id)
				ch <- container.WaitResponse{}
			}()
			return ch
		},
	}
	core2, logs2 := observer.New(zapcore.DebugLevel)
	RemoveRunVolumes(context.Background(), zap.New(core2), f2, agent, agentID)
	if !reflect.DeepEqual(f2.removed, wantRemoved) || f2.forced {
		t.Fatalf("resolved-ID holder: removed %v (forced=%v), want %v unforced", f2.removed, f2.forced, wantRemoved)
	}
	if warns := logs2.FilterLevelExact(zapcore.WarnLevel).Len(); warns != 0 {
		t.Fatalf("resolved-ID holder: expected 0 WARNs, got %d", warns)
	}
}

// During the brief window where Docker has unlisted an auto-removed container
// before finishing its volume unmount, ContainerList returns 0 holders while
// VolumeRemove still returns Conflict. RemoveRunVolumes retries briefly within
// ctx and succeeds unforced.
func TestRemoveRunVolumesRetriesBrieflyWhenHolderAlreadyUnlisted(t *testing.T) {
	prevDelay := unlistedVolumeRetryDelay
	unlistedVolumeRetryDelay = 5 * time.Millisecond
	t.Cleanup(func() { unlistedVolumeRetryDelay = prevDelay })

	withRunVolumes(t, socketsVolume)
	const agent = "keploy-v3-0a1b2c3d4e5f6071"
	tlsVol := RunVolumeFor(KeployTLSVolumeName, agent)
	sockVol := RunVolumeFor(socketsVolume.Base, agent)
	f := &fakeHolderVolumes{
		holders: map[string][]container.InspectResponse{},
		unlistedFailures: map[string]int{
			tlsVol:  2,
			sockVol: 2,
		},
	}

	core, logs := observer.New(zapcore.DebugLevel)
	RemoveRunVolumes(context.Background(), zap.New(core), f, agent)

	wantRemoved := []string{tlsVol, sockVol}
	if !reflect.DeepEqual(f.removed, wantRemoved) || f.forced {
		t.Fatalf("removed %v (forced=%v), want %v unforced", f.removed, f.forced, wantRemoved)
	}
	if warns := logs.FilterLevelExact(zapcore.WarnLevel).Len(); warns != 0 {
		t.Fatalf("expected 0 WARNs after transient unlisted-holder retries succeeded, got %d", warns)
	}
}

// Foreign holders and non---rm (--rm=false) containers of this run are never
// waited on and never force-removed; each unremovable volume is reported at
// WARN with the exact `<cli> volume rm <name>` command, and another live run's
// volumes are never touched.
func TestRemoveRunVolumesLeavesForeignAndNonRmHoldersUnforcedAndWarns(t *testing.T) {
	withRunVolumes(t, socketsVolume)
	const agent = "keploy-v3-0a1b2c3d4e5f6071"
	tlsVol := RunVolumeFor(KeployTLSVolumeName, agent)
	sockVol := RunVolumeFor(socketsVolume.Base, agent)
	otherRunVol := "keploy-sockets-vol-1111222233334444"

	runRmHolder := container.InspectResponse{
		ContainerJSONBase: &container.ContainerJSONBase{
			ID:   "run-rm-app",
			Name: "/run-rm-app",
			HostConfig: &container.HostConfig{
				PidMode:    container.PidMode("container:" + agent),
				AutoRemove: true,
			},
		},
	}
	foreignHolder := container.InspectResponse{
		ContainerJSONBase: &container.ContainerJSONBase{
			ID:   "foreign-01",
			Name: "/unrelated-user-container",
			HostConfig: &container.HostConfig{
				PidMode:     "",
				NetworkMode: "bridge",
				AutoRemove:  true,
			},
		},
	}
	nonRmRunHolder := container.InspectResponse{
		ContainerJSONBase: &container.ContainerJSONBase{
			ID:   "run-non-rm-app",
			Name: "/run-non-rm-app",
			HostConfig: &container.HostConfig{
				PidMode:     container.PidMode("container:" + agent),
				NetworkMode: container.NetworkMode("container:" + agent),
				AutoRemove:  false,
			},
		},
	}

	for _, tc := range []struct {
		name    string
		holders []container.InspectResponse
	}{
		{name: "foreign holder", holders: []container.InspectResponse{foreignHolder}},
		{name: "non-rm run holder", holders: []container.InspectResponse{nonRmRunHolder}},
		{name: "mixed run-owned and foreign holders", holders: []container.InspectResponse{runRmHolder, foreignHolder}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeHolderVolumes{
				holders: map[string][]container.InspectResponse{
					sockVol:     tc.holders,
					otherRunVol: {foreignHolder},
				},
			}
			core, logs := observer.New(zapcore.DebugLevel)
			RemoveRunVolumes(context.Background(), zap.New(core), f, agent)

			if f.forced {
				t.Fatal("RemoveRunVolumes used force=true")
			}
			if len(f.waitCalls) != 0 {
				t.Fatalf("ContainerWait called for %v; must not wait on foreign or non---rm holders", f.waitCalls)
			}
			if want := []string{tlsVol}; !reflect.DeepEqual(f.removed, want) {
				t.Fatalf("removed = %v, want only unheld %v (and never %s or %s)", f.removed, want, sockVol, otherRunVol)
			}
			var warned []string
			for _, e := range logs.FilterLevelExact(zapcore.WarnLevel).All() {
				vol, _ := e.ContextMap()["volume"].(string)
				if wantSuffix := "volume rm " + vol; !strings.HasSuffix(e.Message, wantSuffix) {
					t.Errorf("WARN %q does not end with %q", e.Message, wantSuffix)
				}
				warned = append(warned, vol)
			}
			if want := []string{sockVol}; !reflect.DeepEqual(warned, want) {
				t.Fatalf("warned volumes = %v, want %v", warned, want)
			}
		})
	}
}
