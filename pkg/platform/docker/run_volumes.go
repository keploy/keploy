package docker

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"time"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/filters"
	"github.com/docker/docker/api/types/volume"
	"go.keploy.io/server/v3/pkg/platform/engine"
	"go.uber.org/zap"
)

// AgentContainerPrefix starts the name of every docker-run agent container;
// the rest of the name is the run's random id.
const AgentContainerPrefix = "keploy-v3-"

// RunVolume is a named volume of which each docker-run run has its own,
// RunVolumeFor(Base, the run's agent container), mounted at Target in the
// run's agent container and in its application container. With one name for
// every run, two runs on one host shared what it holds while both ran.
// Keploy's own is the CA volume (TLSVolumeFor), which keploy mounts itself;
// an embedder names its own in DockerConfig.RunVolumes.
type RunVolume struct {
	Base   string
	Target string
}

// RunVolumeFor names the run's own volume of base: base, a dash, and the run's
// id, the agent container's name less AgentContainerPrefix. A compose
// project's is <project>_<base> and an older keploy's the bare base: neither
// is one.
func RunVolumeFor(base, agentContainer string) string {
	return base + "-" + strings.TrimPrefix(agentContainer, AgentContainerPrefix)
}

// TLSVolumeFor names the volume a docker-run run's agent writes its CA bundle
// to (ca.crt, keploy-ca.crt, truststore.jks at KeployTLSMountPath) and its
// application container reads it from. It is the run's own: with one name
// for every run, a second run on the host overwrote the first's ca.crt with
// its own CA while the first ran, and the first's application then refused
// its own agent's certificates (curl: unable to get local issuer
// certificate), so the first run's HTTPS calls failed in a test and went
// unrecorded in a record. The id is the agent container's, so the volume
// names the run it belongs to.
//
// Compose keeps KeployTLSVolumeName: compose scopes a top-level volume by
// project, so two projects never share it.
func TLSVolumeFor(agentContainer string) string {
	return RunVolumeFor(KeployTLSVolumeName, agentContainer)
}

// runVolumeBases names the bases of every volume a run has its own of: the
// CA volume's and each embedder's.
func runVolumeBases() []string {
	bases := []string{KeployTLSVolumeName}
	for _, v := range DockerConfig.RunVolumes {
		bases = append(bases, v.Base)
	}
	return bases
}

// isRunVolumeOf reports whether name is some run's volume of base: base, a
// dash, and a run's id (agentUtils.GenerateRandomContainerName: 16 lowercase
// hex digits). A volume of the user's that only starts with the base is not.
func isRunVolumeOf(name, base string) bool {
	id, ok := strings.CutPrefix(name, base+"-")
	if !ok || len(id) != 16 {
		return false
	}
	for _, c := range id {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// VolumeRemover is the part of the engine's API the CA volume's removal
// takes.
type VolumeRemover interface {
	VolumeList(ctx context.Context, options volume.ListOptions) (volume.ListResponse, error)
	VolumeRemove(ctx context.Context, volumeID string, force bool) error
}

// runVolumeHolderInspector is the subset of the container engine API that
// RemoveRunVolumes uses when a volume removal is refused as in use: list
// containers mounting the volume, verify whether every holder belongs to this
// run (the agent container or an AutoRemove container sharing its PID/network
// namespace), and wait for those run-owned holders to finish removal before
// retrying within ctx.
type runVolumeHolderInspector interface {
	ContainerList(ctx context.Context, options container.ListOptions) ([]container.Summary, error)
	ContainerInspect(ctx context.Context, containerID string) (container.InspectResponse, error)
	ContainerWait(ctx context.Context, containerID string, condition container.WaitCondition) (<-chan container.WaitResponse, <-chan error)
}

const (
	// maxUnlistedVolumeRetries bounds retries of a Conflict when ContainerList
	// returns 0 holders (the brief window after Docker removes a container from
	// its list while finishing its volume unmount).
	maxUnlistedVolumeRetries = 10
	// maxHolderWaitAttempts caps repeated ContainerWait calls on the same
	// holder ID so a misbehaving engine cannot spin indefinitely.
	maxHolderWaitAttempts = 3
)

// unlistedVolumeRetryDelay is the pause between retries when a volume is in
// use with no listed holders yet; a var so unit tests keep fast execution.
var unlistedVolumeRetryDelay = 50 * time.Millisecond

// RemoveRunVolumes removes a run's own volumes once its agent's container is
// gone. Never forced: the engine refuses to remove a volume a container still
// mounts (an application container run without --rm, or another container).
// When the engine refuses with Conflict (in use) and api supports container
// inspection, RemoveRunVolumes checks the mounting containers: if every holder
// is a --rm container of this run (sharing the agent's PID/network namespace),
// it waits for their removal and retries within ctx. Any volume still left at
// the end is reported at WARN with its name and the exact removal command,
// never silently dropped at DEBUG.
func RemoveRunVolumes(ctx context.Context, logger *zap.Logger, api VolumeRemover, agentContainer string, agentIDs ...string) {
	for _, base := range runVolumeBases() {
		name := RunVolumeFor(base, agentContainer)
		removeOneRunVolume(ctx, logger, api, agentContainer, agentIDs, name)
	}
}

func removeOneRunVolume(ctx context.Context, logger *zap.Logger, api VolumeRemover, agentContainer string, agentIDs []string, name string) {
	err := api.VolumeRemove(ctx, name, false)
	if err == nil || isNotFoundErr(err) {
		return
	}
	if ctx.Err() == nil && isVolumeInUseErr(err) {
		if inspector, ok := api.(runVolumeHolderInspector); ok {
			err = waitHoldersAndRetryVolumeRemove(ctx, api, inspector, agentContainer, agentIDs, name, err)
			if err == nil || isNotFoundErr(err) {
				return
			}
		}
	}
	if ctx.Err() != nil {
		logger.Warn("Could not remove the run's volume: the container engine's daemon did not answer within keploy's bound. Remove it once no container mounts it: "+engine.Active().CLI+" volume rm "+name,
			zap.String("volume", name), zap.NamedError("cause", context.Cause(ctx)), zap.Error(err))
		return
	}
	if isVolumeInUseErr(err) {
		logger.Warn("Could not remove the run's volume; a container still mounts it (a later docker-mode run sweeps it once unmounted). Remove it manually once no container mounts it: "+engine.Active().CLI+" volume rm "+name,
			zap.String("volume", name), zap.Error(err))
		return
	}
	logger.Warn("Could not remove the run's volume (a later docker-mode run sweeps it once removable). Remove it manually: "+engine.Active().CLI+" volume rm "+name,
		zap.String("volume", name), zap.Error(err))
}

func waitHoldersAndRetryVolumeRemove(ctx context.Context, api VolumeRemover, inspector runVolumeHolderInspector, agentContainer string, agentIDs []string, name string, lastErr error) error {
	unlistedRetries := 0
	waited := make(map[string]int)
	for ctx.Err() == nil {
		args := filters.NewArgs(filters.Arg("volume", name))
		holders, lerr := inspector.ContainerList(ctx, container.ListOptions{All: true, Filters: args})
		if lerr != nil {
			return lastErr
		}
		if len(holders) == 0 {
			if unlistedRetries >= maxUnlistedVolumeRetries {
				return lastErr
			}
			unlistedRetries++
			timer := time.NewTimer(unlistedVolumeRetryDelay)
			select {
			case <-timer.C:
			case <-ctx.Done():
				timer.Stop()
				return lastErr
			}
			lastErr = api.VolumeRemove(ctx, name, false)
			if lastErr == nil || isNotFoundErr(lastErr) {
				return nil
			}
			if !isVolumeInUseErr(lastErr) {
				return lastErr
			}
			continue
		}
		unlistedRetries = 0
		var runHolders []string
		for _, h := range holders {
			info, ierr := inspector.ContainerInspect(ctx, h.ID)
			if isNotFoundErr(ierr) {
				continue
			}
			if ierr != nil {
				return lastErr
			}
			if !containerBelongsToRun(info, agentContainer, agentIDs) {
				return lastErr
			}
			// A non---rm (--rm=false) container will never be auto-removed by
			// the engine, so waiting on WaitConditionRemoved would burn ctx.
			if info.HostConfig != nil && !info.HostConfig.AutoRemove {
				return lastErr
			}
			runHolders = append(runHolders, h.ID)
		}
		for _, id := range runHolders {
			waited[id]++
			if waited[id] > maxHolderWaitAttempts {
				return lastErr
			}
			said, failed := inspector.ContainerWait(ctx, id, container.WaitConditionRemoved)
			select {
			case <-said:
			case werr := <-failed:
				if werr != nil && !isNotFoundErr(werr) {
					return lastErr
				}
			case <-ctx.Done():
				return lastErr
			}
		}
		lastErr = api.VolumeRemove(ctx, name, false)
		if lastErr == nil || isNotFoundErr(lastErr) {
			return nil
		}
		if !isVolumeInUseErr(lastErr) {
			return lastErr
		}
	}
	return lastErr
}

func containerBelongsToRun(info container.InspectResponse, agentContainer string, agentIDs []string) bool {
	if agentContainer == "" && len(agentIDs) == 0 {
		return false
	}
	if info.ContainerJSONBase != nil {
		if agentContainer != "" && strings.TrimPrefix(info.Name, "/") == agentContainer {
			return true
		}
		for _, id := range agentIDs {
			if id != "" && info.ID == id {
				return true
			}
		}
	}
	if info.HostConfig == nil {
		return false
	}
	pidMode := string(info.HostConfig.PidMode)
	netMode := string(info.HostConfig.NetworkMode)
	matchesRef := func(ref string) bool {
		if ref == "" {
			return false
		}
		want := "container:" + ref
		return pidMode == want || netMode == want
	}
	if matchesRef(agentContainer) {
		return true
	}
	for _, id := range agentIDs {
		if matchesRef(id) {
			return true
		}
	}
	return false
}

func isVolumeInUseErr(err error) bool {
	if err == nil {
		return false
	}
	if cerrdefs.IsConflict(err) {
		return true
	}
	return strings.Contains(strings.ToLower(err.Error()), "volume is in use")
}

func isNotFoundErr(err error) bool {
	return err != nil && cerrdefs.IsNotFound(err)
}

// SweepRunVolumes removes the volumes earlier runs left (a run that was
// killed, or whose application container still mounted one at its end). It
// removes only those no container mounts: the engine refuses an in-use
// volume, and a run's volume is in use from the moment its agent container is
// created with it until the last of its containers is removed, so a live
// run's is never taken. Never forced, for that reason.
func SweepRunVolumes(ctx context.Context, logger *zap.Logger, api VolumeRemover) {
	for _, base := range runVolumeBases() {
		args := filters.NewArgs()
		args.Add("name", base+"-")
		list, err := api.VolumeList(ctx, volume.ListOptions{Filters: args})
		if err != nil {
			logger.Debug("could not list earlier runs' volumes to remove them", zap.String("volume", base), zap.Error(err))
			continue
		}
		for _, v := range list.Volumes {
			// The engine's name filter matches anywhere in the name.
			if !isRunVolumeOf(v.Name, base) {
				continue
			}
			if err := api.VolumeRemove(ctx, v.Name, false); err != nil {
				logger.Debug("left an earlier run's volume", zap.String("volume", v.Name), zap.Error(err))
			}
		}
	}
}

// RunVolumesForApp readies an application's `docker run` command for the run
// of agentContainer's embedder volumes (DockerConfig.RunVolumes). A command
// written for a keploy that gave every run one volume mounts its bare Base at
// its Target; that mount is renamed to the run's own, and its Base is in
// renamed for a WARN. Every other gets a -v flag in flags, for the caller to
// add beside its own.
func RunVolumesForApp(cmd, agentContainer string) (out, flags string, renamed []string) {
	out = cmd
	for _, v := range DockerConfig.RunVolumes {
		own := RunVolumeFor(v.Base, agentContainer)
		var did bool
		out, did = renameVolumeMount(out, v, own)
		if did {
			renamed = append(renamed, v.Base)
			continue
		}
		flags += fmt.Sprintf("-v %s:%s ", own, v.Target)
	}
	return out, flags, renamed
}

// renameVolumeMount renames to name every mount in cmd of the volume v.Base at
// v.Target: -v, --volume and --volume= with any options, and --mount and
// --mount= with source or src, and target, dst or destination.
func renameVolumeMount(cmd string, v RunVolume, name string) (string, bool) {
	did := false
	short := regexp.MustCompile(`(^|\s)((?:-v|--volume)(?:\s+|=)["']?)` + regexp.QuoteMeta(v.Base) +
		`(:` + regexp.QuoteMeta(v.Target) + `(?::[A-Za-z,]*)?["']?)(\s|$)`)
	cmd = short.ReplaceAllStringFunc(cmd, func(m string) string {
		did = true
		g := short.FindStringSubmatch(m)
		return g[1] + g[2] + name + g[3] + g[4]
	})
	long := regexp.MustCompile(`(^|\s)(--mount(?:\s+|=)["']?)([^\s"']+)`)
	cmd = long.ReplaceAllStringFunc(cmd, func(m string) string {
		g := long.FindStringSubmatch(m)
		fields := strings.Split(g[3], ",")
		src, target := -1, false
		for i, f := range fields {
			k, val, _ := strings.Cut(f, "=")
			switch k {
			case "source", "src":
				if val == v.Base {
					src = i
				}
			case "target", "dst", "destination":
				target = val == v.Target
			}
		}
		if src < 0 || !target {
			return m
		}
		did = true
		k, _, _ := strings.Cut(fields[src], "=")
		fields[src] = k + "=" + name
		return g[1] + g[2] + strings.Join(fields, ",")
	})
	return cmd, did
}
