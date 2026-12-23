package http

import (
	"bytes"
	"context"
	"io"
	"strings"
	"testing"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/pkg/stdcopy"
	"go.keploy.io/server/v3/config"
	kdocker "go.keploy.io/server/v3/pkg/platform/docker"
	keployLog "go.keploy.io/server/v3/utils/log"
)

type composeLogsFakeDocker struct {
	kdocker.Client
	gotContainer string
	payload      []byte
	err          error
}

func (f *composeLogsFakeDocker) ContainerLogs(_ context.Context, containerName string, _ container.LogsOptions) (io.ReadCloser, error) {
	f.gotContainer = containerName
	if f.err != nil {
		return nil, f.err
	}
	return io.NopCloser(bytes.NewReader(f.payload)), nil
}

func TestComposeAgentLogTail_DemuxesAndRedacts(t *testing.T) {
	keployLog.SetRedactor(headerLineCutter{})
	t.Cleanup(func() { keployLog.SetRedactor(nil) })

	var mux bytes.Buffer
	outW := stdcopy.NewStdWriter(&mux, stdcopy.Stdout)
	errW := stdcopy.NewStdWriter(&mux, stdcopy.Stderr)
	_, _ = outW.Write([]byte("booting keploy agent\nAuthorization: Bearer super-secret-token\n"))
	_, _ = errW.Write([]byte("fatal: proxy listener closed\n"))

	fk := &composeLogsFakeDocker{payload: mux.Bytes()}
	a := &AgentClient{
		dockerClient: fk,
		conf:         &config.Config{KeployContainer: "keploy-v3-compose-test"},
	}
	a.nameAgentContainer("keploy-v3-compose-test")

	got := a.ComposeAgentLogTail(context.Background())
	if fk.gotContainer != "keploy-v3-compose-test" {
		t.Fatalf("ContainerLogs target = %q, want keploy-v3-compose-test", fk.gotContainer)
	}
	if strings.Contains(got, "super-secret-token") {
		t.Fatalf("ComposeAgentLogTail leaked secret header: %q", got)
	}
	if !strings.Contains(got, "fatal: proxy listener closed") {
		t.Fatalf("ComposeAgentLogTail missing agent stderr tail: %q", got)
	}
}
