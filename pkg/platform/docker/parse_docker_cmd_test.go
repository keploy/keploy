package docker

import (
	"testing"

	"go.keploy.io/server/v3/utils"
)

// Docker accepts "--name foo" and "--name=foo" interchangeably. ParseDockerCmd
// used to match only the spaced form, so the equals form produced an empty
// container name and an error - and the caller assigned the empty name anyway,
// leaving teardown and log capture pointed at "".
func TestParseDockerCmdFlagSpellings(t *testing.T) {
	cases := []struct {
		name          string
		cmd           string
		wantContainer string
		wantNetwork   string
		wantErr       bool
	}{
		{
			name:          "space form",
			cmd:           "docker run --name my-app --network keploy-network img",
			wantContainer: "my-app",
			wantNetwork:   "keploy-network",
		},
		{
			name:          "equals form",
			cmd:           "docker run --name=my-app --network=keploy-network img",
			wantContainer: "my-app",
			wantNetwork:   "keploy-network",
		},
		{
			name:          "mixed spellings",
			cmd:           "docker run --name=my-app --network keploy-network img",
			wantContainer: "my-app",
			wantNetwork:   "keploy-network",
		},
		{
			name:          "net alias in equals form",
			cmd:           "docker run --name my-app --net=keploy-network img",
			wantContainer: "my-app",
			wantNetwork:   "keploy-network",
		},
		{
			name:          "ports and other flags in between",
			cmd:           "docker run -d -p 8080:8080 --name=my-app -e A=B --network=keploy-network img",
			wantContainer: "my-app",
			wantNetwork:   "keploy-network",
		},
		{
			name:          "network missing is an error, container still reported",
			cmd:           "docker run --name=my-app img",
			wantContainer: "my-app",
			wantErr:       true,
		},
		{
			name:    "no name at all",
			cmd:     "docker run --network=keploy-network img",
			wantErr: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			container, network, err := ParseDockerCmd(tc.cmd, utils.DockerRun, nil)
			if (err != nil) != tc.wantErr {
				t.Fatalf("ParseDockerCmd(%q) err = %v, wantErr %v", tc.cmd, err, tc.wantErr)
			}
			if container != tc.wantContainer {
				t.Errorf("container = %q, want %q", container, tc.wantContainer)
			}
			if network != tc.wantNetwork {
				t.Errorf("network = %q, want %q", network, tc.wantNetwork)
			}
		})
	}
}

func TestParseDockerCmdQuotedFlags(t *testing.T) {
	t.Run("unmatched_apostrophe_fallback", func(t *testing.T) {
		container, network, err := ParseDockerCmd("docker run --name app --network kn img echo it's up", utils.DockerRun, nil)
		if err != nil {
			t.Fatalf("ParseDockerCmd: %v", err)
		}
		if container != "app" {
			t.Errorf("container = %q, want %q", container, "app")
		}
		if network != "kn" {
			t.Errorf("network = %q, want %q", network, "kn")
		}
	})

	cases := []struct {
		name string
		cmd  string
	}{
		{"double quoted space form", `docker run --name "my-app" --network "my-net" img`},
		{"single quoted space form", `docker run --name 'my-app' --network 'my-net' img`},
		{"double quoted equals form", `docker run --name="my-app" --network="my-net" img`},
		{"single quoted equals form", `docker run --name='my-app' --network='my-net' img`},
		{"mixed quoting equals form", `docker run --name="my-app" --network='my-net' img`},
		{"net alias quoted equals form", `docker run --name="my-app" --net="my-net" img`},
		{"net alias quoted space form", `docker run --name 'my-app' --net 'my-net' img`},
		{"empty quoted values before real values", `docker run --name "" --name="my-app" --net='' --network 'my-net' img`},
		{"adjacent quotes and escapes", `docker run --name="my"'-app' --network my\-net img`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			container, network, err := ParseDockerCmd(tc.cmd, utils.DockerRun, nil)
			if err != nil {
				t.Fatalf("ParseDockerCmd(%q): %v", tc.cmd, err)
			}
			if container != "my-app" {
				t.Errorf("container = %q, want %q", container, "my-app")
			}
			if network != "my-net" {
				t.Errorf("network = %q, want %q", network, "my-net")
			}
		})
	}
}

// A flag value that merely contains the text of another flag must not be read
// as that flag. The previous regex scanned the raw string and did exactly that.
func TestParseDockerCmdDoesNotReadFlagsOutOfValues(t *testing.T) {
	container, network, err := ParseDockerCmd(
		"docker run --name=real --network=realnet -e MSG=--name -e OTHER=--network img",
		utils.DockerRun, nil,
	)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if container != "real" {
		t.Errorf("container = %q, want %q", container, "real")
	}
	if network != "realnet" {
		t.Errorf("network = %q, want %q", network, "realnet")
	}
}
