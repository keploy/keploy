//go:build !windows

package docker

import (
	"os"
	"strconv"
	"strings"
	"testing"

	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
	"gopkg.in/yaml.v3"
)

func generateAgentServiceForProfileTest(t *testing.T) (*yaml.Node, []string) {
	t.Helper()
	serviceNode, err := (&Impl{logger: zap.NewNop(), conf: &config.Config{}}).GenerateKeployAgentService(models.SetupOptions{
		KeployContainer: "keploy-agent",
		AgentPort:       16789,
		ProxyPort:       16790,
		DnsPort:         16791,
		Mode:            models.MODE_TEST,
	})
	if err != nil {
		t.Fatalf("GenerateKeployAgentService: %v", err)
	}
	env := mappingValue(serviceNode, "environment")
	if env == nil {
		t.Fatal("expected an environment block")
	}
	out := make([]string, 0, len(env.Content))
	for _, n := range env.Content {
		out = append(out, n.Value)
	}
	return serviceNode, out
}

func countEnvPrefix(envs []string, prefix string) []string {
	var matched []string
	for _, e := range envs {
		if strings.HasPrefix(e, prefix) {
			matched = append(matched, e)
		}
	}
	return matched
}

// TestGenerateKeployAgentService_ForwardsCallerOwnerForProfiles verifies that
// when CPU_PROFILE or HEAP_PROFILE is enabled on the host, the generated
// keploy-agent compose service receives the caller's numeric UID and GID so the
// root container writes 0600 profile files owned by the caller rather than
// root:root.
func TestGenerateKeployAgentService_ForwardsCallerOwnerForProfiles(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("non-root caller check runs unprivileged")
	}
	wantUID := "SUDO_UID=" + strconv.Itoa(os.Getuid())
	wantGID := "SUDO_GID=" + strconv.Itoa(os.Getgid())

	for _, tc := range []struct {
		name    string
		cpu     string
		heap    string
		sudoUID string
		sudoGID string
	}{
		{name: "cpu_profile_only", cpu: "/tmp/cpu.prof"},
		{name: "heap_profile_only", heap: "/tmp/heap.prof"},
		{name: "both_profiles", cpu: "/tmp/cpu.prof", heap: "/tmp/heap.prof"},
		// A non-root process must ignore stale/spoofed SUDO_UID/SUDO_GID and
		// forward its own real UID/GID.
		{name: "non_root_ignores_spoofed_sudo_uid", cpu: "/tmp/cpu.prof", sudoUID: "4242", sudoGID: "4343"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("CPU_PROFILE", tc.cpu)
			t.Setenv("HEAP_PROFILE", tc.heap)
			t.Setenv("SUDO_UID", tc.sudoUID)
			t.Setenv("SUDO_GID", tc.sudoGID)

			_, env := generateAgentServiceForProfileTest(t)
			gotUID := countEnvPrefix(env, "SUDO_UID=")
			gotGID := countEnvPrefix(env, "SUDO_GID=")
			if len(gotUID) != 1 || gotUID[0] != wantUID {
				t.Fatalf("keploy-agent SUDO_UID entries = %q, want [%q] (all env: %q)", gotUID, wantUID, env)
			}
			if len(gotGID) != 1 || gotGID[0] != wantGID {
				t.Fatalf("keploy-agent SUDO_GID entries = %q, want [%q] (all env: %q)", gotGID, wantGID, env)
			}
		})
	}

	t.Run("no_profiles_no_owner_env", func(t *testing.T) {
		t.Setenv("CPU_PROFILE", "")
		t.Setenv("HEAP_PROFILE", "")
		t.Setenv("SUDO_UID", "")
		t.Setenv("SUDO_GID", "")

		_, env := generateAgentServiceForProfileTest(t)
		if got := countEnvPrefix(env, "SUDO_UID="); len(got) != 0 {
			t.Fatalf("unexpected SUDO_UID entries without profiling: %q", got)
		}
		if got := countEnvPrefix(env, "SUDO_GID="); len(got) != 0 {
			t.Fatalf("unexpected SUDO_GID entries without profiling: %q", got)
		}
	})
}

// TestGenerateKeployAgentService_ProfileCallerOwnerMatrix drives every host
// privilege and SUDO_UID/SUDO_GID combination through GenerateKeployAgentService:
// sudo-elevated root, direct root, invalid/zero UIDs, non-root docker-group
// callers, and spoofed SUDO_UID in non-root environments.
func TestGenerateKeployAgentService_ProfileCallerOwnerMatrix(t *testing.T) {
	origGeteuid := profileGeteuid
	origGetuid := profileGetuid
	origGetgid := profileGetgid
	t.Cleanup(func() {
		profileGeteuid = origGeteuid
		profileGetuid = origGetuid
		profileGetgid = origGetgid
	})

	cases := []struct {
		name    string
		euid    int
		uid     int
		gid     int
		sudoUID string
		sudoGID string
		cpu     string
		heap    string
		wantUID string
		wantGID string
	}{
		{
			name:    "sudo_root_forwards_sudo_uid_and_gid",
			euid:    0,
			uid:     0,
			gid:     0,
			sudoUID: "1001",
			sudoGID: "1002",
			cpu:     "/tmp/cpu.prof",
			wantUID: "SUDO_UID=1001",
			wantGID: "SUDO_GID=1002",
		},
		{
			name:    "sudo_root_both_profiles_forwards_once",
			euid:    0,
			uid:     0,
			gid:     0,
			sudoUID: "1001",
			sudoGID: "1002",
			cpu:     "/tmp/cpu.prof",
			heap:    "/tmp/heap.prof",
			wantUID: "SUDO_UID=1001",
			wantGID: "SUDO_GID=1002",
		},
		{
			name:    "sudo_root_trims_whitespace",
			euid:    0,
			uid:     0,
			gid:     0,
			sudoUID: " 1001 \n",
			sudoGID: " 1002 ",
			heap:    "/tmp/heap.prof",
			wantUID: "SUDO_UID=1001",
			wantGID: "SUDO_GID=1002",
		},
		{
			name:    "sudo_root_allows_gid_zero",
			euid:    0,
			uid:     0,
			gid:     0,
			sudoUID: "1001",
			sudoGID: "0",
			cpu:     "/tmp/cpu.prof",
			wantUID: "SUDO_UID=1001",
			wantGID: "SUDO_GID=0",
		},
		{
			name:    "sudo_root_missing_gid_forwards_uid_only",
			euid:    0,
			uid:     0,
			gid:     0,
			sudoUID: "1001",
			sudoGID: "",
			cpu:     "/tmp/cpu.prof",
			wantUID: "SUDO_UID=1001",
		},
		{
			name:    "sudo_root_invalid_gid_forwards_uid_only",
			euid:    0,
			uid:     0,
			gid:     0,
			sudoUID: "1001",
			sudoGID: "2147483648",
			cpu:     "/tmp/cpu.prof",
			wantUID: "SUDO_UID=1001",
		},
		{
			name:    "direct_root_no_sudo_uid_forwards_nothing",
			euid:    0,
			uid:     0,
			gid:     0,
			sudoUID: "",
			sudoGID: "",
			cpu:     "/tmp/cpu.prof",
		},
		{
			name:    "root_sudo_uid_zero_refused",
			euid:    0,
			uid:     0,
			gid:     0,
			sudoUID: "0",
			sudoGID: "0",
			cpu:     "/tmp/cpu.prof",
		},
		{
			name:    "root_sudo_uid_negative_refused",
			euid:    0,
			uid:     0,
			gid:     0,
			sudoUID: "-1",
			sudoGID: "1001",
			cpu:     "/tmp/cpu.prof",
		},
		{
			name:    "root_sudo_uid_non_numeric_refused",
			euid:    0,
			uid:     0,
			gid:     0,
			sudoUID: "alice",
			sudoGID: "1001",
			cpu:     "/tmp/cpu.prof",
		},
		{
			name:    "root_sudo_uid_overflow_refused",
			euid:    0,
			uid:     0,
			gid:     0,
			sudoUID: "2147483648",
			sudoGID: "1001",
			cpu:     "/tmp/cpu.prof",
		},
		{
			name:    "root_sudo_uid_uint32_max_refused",
			euid:    0,
			uid:     0,
			gid:     0,
			sudoUID: "4294967295",
			sudoGID: "1001",
			cpu:     "/tmp/cpu.prof",
		},
		{
			name:    "non_root_docker_group_forwards_uid_and_gid",
			euid:    1000,
			uid:     1000,
			gid:     1000,
			cpu:     "/tmp/cpu.prof",
			wantUID: "SUDO_UID=1000",
			wantGID: "SUDO_GID=1000",
		},
		{
			name:    "non_root_with_gid_zero",
			euid:    1000,
			uid:     1000,
			gid:     0,
			heap:    "/tmp/heap.prof",
			wantUID: "SUDO_UID=1000",
			wantGID: "SUDO_GID=0",
		},
		{
			name:    "non_root_ignores_spoofed_sudo_env",
			euid:    1000,
			uid:     1000,
			gid:     1000,
			sudoUID: "2000",
			sudoGID: "2000",
			cpu:     "/tmp/cpu.prof",
			wantUID: "SUDO_UID=1000",
			wantGID: "SUDO_GID=1000",
		},
		{
			name: "non_root_uid_zero_refused",
			euid: 1000,
			uid:  0,
			gid:  1000,
			cpu:  "/tmp/cpu.prof",
		},
		{
			name: "non_root_negative_uid_refused",
			euid: -1,
			uid:  -1,
			gid:  -1,
			cpu:  "/tmp/cpu.prof",
		},
		{
			name:    "sudo_root_without_profiles_forwards_nothing",
			euid:    0,
			uid:     0,
			gid:     0,
			sudoUID: "1001",
			sudoGID: "1002",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			profileGeteuid = func() int { return tc.euid }
			profileGetuid = func() int { return tc.uid }
			profileGetgid = func() int { return tc.gid }

			t.Setenv("CPU_PROFILE", tc.cpu)
			t.Setenv("HEAP_PROFILE", tc.heap)
			t.Setenv("SUDO_UID", tc.sudoUID)
			t.Setenv("SUDO_GID", tc.sudoGID)

			serviceNode, env := generateAgentServiceForProfileTest(t)

			gotUID := countEnvPrefix(env, "SUDO_UID=")
			if tc.wantUID == "" {
				if len(gotUID) != 0 {
					t.Fatalf("SUDO_UID entries = %q, want none (all env: %q)", gotUID, env)
				}
			} else if len(gotUID) != 1 || gotUID[0] != tc.wantUID {
				t.Fatalf("SUDO_UID entries = %q, want [%q] (all env: %q)", gotUID, tc.wantUID, env)
			}

			gotGID := countEnvPrefix(env, "SUDO_GID=")
			if tc.wantGID == "" {
				if len(gotGID) != 0 {
					t.Fatalf("SUDO_GID entries = %q, want none (all env: %q)", gotGID, env)
				}
			} else if len(gotGID) != 1 || gotGID[0] != tc.wantGID {
				t.Fatalf("SUDO_GID entries = %q, want [%q] (all env: %q)", gotGID, tc.wantGID, env)
			}

			// Verify the generated service YAML marshals and unmarshals cleanly
			// with environment entries preserved as strings.
			raw, err := yaml.Marshal(serviceNode)
			if err != nil {
				t.Fatalf("yaml.Marshal: %v", err)
			}
			var decoded struct {
				Environment []string `yaml:"environment"`
			}
			if err := yaml.Unmarshal(raw, &decoded); err != nil {
				t.Fatalf("yaml.Unmarshal: %v\n%s", err, raw)
			}
			if tc.wantUID != "" {
				if got := countEnvPrefix(decoded.Environment, "SUDO_UID="); len(got) != 1 || got[0] != tc.wantUID {
					t.Fatalf("unmarshaled SUDO_UID = %q, want [%q]", got, tc.wantUID)
				}
			}
		})
	}
}
