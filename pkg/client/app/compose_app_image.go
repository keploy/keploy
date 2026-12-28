package app

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"sort"
	"strings"
	"time"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/docker/docker/api/types/image"
	"github.com/docker/docker/client"
	"go.keploy.io/server/v3/pkg/platform/docker"
	"go.uber.org/zap"
)

type dockerImageInspector interface {
	HasDockerDaemon() bool
	ImageInspect(ctx context.Context, imageID string, opts ...client.ImageInspectOption) (image.InspectResponse, error)
}

// composeCommandWantsBuild reports whether a compose command explicitly
// requests rebuilding images via --build (without a later --no-build).
func composeCommandWantsBuild(rawCmd string) bool {
	wants := false
	for _, tok := range strings.Fields(rawCmd) {
		switch tok {
		case "--build":
			wants = true
		case "--no-build":
			wants = false
		}
	}
	return wants
}

// composeEnvWithInline returns os.Environ() overlaid with inline env entries
// (or nil when inline is empty).
func composeEnvWithInline(inline map[string]string) []string {
	if len(inline) == 0 {
		return nil
	}
	env := os.Environ()
	out := make([]string, 0, len(env)+len(inline))
	for _, kv := range env {
		if k, _, ok := strings.Cut(kv, "="); ok {
			if _, overridden := inline[k]; overridden {
				continue
			}
		}
		out = append(out, kv)
	}
	keys := make([]string, 0, len(inline))
	for k := range inline {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		out = append(out, k+"="+inline[k])
	}
	return out
}

// ensureComposeAppImage makes sure the app service's Docker image that will
// actually run exists and is up to date locally BEFORE ModifyComposeForAgent
// inspects it to extract its CA trust stores.
//
// Specifically:
//   - If the app service defines `build:` and either the compose command passes
//     `--build` or no candidate image exists locally, run `compose build <svc>`
//     first so extraction reads the freshly built image instead of none or a
//     stale layer.
//   - Otherwise, if the app service defines `image:` and it is not present
//     locally, run `compose pull <svc>` first so extraction reads the pulled
//     image's trust stores (JVM cacerts, OS bundle, certifi).
//
// Any failure logs a Warn naming the service and explaining that the app's
// trust roots may not be merged with Keploy's CA.
func (a *App) ensureComposeAppImage(
	ctx context.Context,
	paths []string,
	inMemory []byte,
	scope docker.ComposeScope,
	compose *docker.Compose,
	serviceName string,
	wantsBuild bool,
) {
	if a.opts.ShouldSkipTLSTrustEnv() || compose == nil || serviceName == "" {
		return
	}
	inspector, ok := a.docker.(dockerImageInspector)
	if !ok || !inspector.HasDockerDaemon() {
		return
	}

	spec := compose.ResolvedAppImageSpec(serviceName)
	if !spec.HasBuild && spec.Image == "" {
		return
	}

	existsLocally := false
	daemonReachable := false
	inspectCtx, inspectCancel := context.WithTimeout(ctx, 10*time.Second)
	for _, img := range spec.CandidateImages {
		_, err := inspector.ImageInspect(inspectCtx, img)
		if err == nil {
			existsLocally = true
			daemonReachable = true
			break
		}
		if cerrdefs.IsNotFound(err) {
			daemonReachable = true
		}
	}
	inspectCancel()
	if !daemonReachable {
		return
	}

	var subcmd string
	switch {
	case spec.HasBuild && (wantsBuild || !existsLocally):
		subcmd = "build"
	case !spec.HasBuild && spec.Image != "" && !existsLocally:
		subcmd = "pull"
	default:
		return
	}

	var args []string
	if len(inMemory) > 0 {
		args = append(args, "-f", "-")
	} else {
		for _, p := range paths {
			args = append(args, "-f", p)
		}
	}
	proj := scope.ProjectName
	if proj == "" {
		proj = spec.ProjectName
	}
	if proj != "" {
		args = append(args, "-p", proj)
	}
	if scope.ProjectDir != "" {
		args = append(args, "--project-directory", scope.ProjectDir)
	}
	for _, ef := range scope.EnvFiles {
		args = append(args, "--env-file", ef)
	}
	args = append(args, subcmd, serviceName)

	var env []string
	if !scope.InProcess {
		env = composeEnvWithInline(scope.Env)
	}

	var err error
	if a.composePrepareImageFn != nil {
		err = a.composePrepareImageFn(ctx, args, env, inMemory)
	} else {
		cmd := composeCommand(ctx, args...)
		if len(env) > 0 {
			cmd.Env = env
		}
		if len(inMemory) > 0 {
			cmd.Stdin = bytes.NewReader(inMemory)
		}
		var out []byte
		out, err = cmd.CombinedOutput()
		if err != nil {
			err = fmt.Errorf("compose %s %s failed: %w (%s)", subcmd, serviceName, err, strings.TrimSpace(string(out)))
		}
	}
	if err != nil && a.logger != nil {
		a.logger.Warn("could not prepare app container image before trust-store extraction; app trust roots may not be merged with Keploy CA",
			zap.String("service", serviceName),
			zap.String("action", subcmd),
			zap.String("image", spec.Image),
			zap.Error(err))
	}
}
