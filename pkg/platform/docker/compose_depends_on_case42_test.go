package docker

import (
	"testing"

	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
	"gopkg.in/yaml.v3"
)

func TestModifyComposeForAgent_DependsOnHealthyAndWithout(t *testing.T) {
	cases := []struct {
		name          string
		composeYAML   string
		wantKeployDep bool
		wantDBCond    string
	}{
		{
			name: "app_without_depends_on",
			composeYAML: `services:
  app:
    image: example/app:latest
    container_name: demo-app
`,
			wantKeployDep: true,
		},
		{
			name: "app_with_depends_on_service_healthy",
			composeYAML: `services:
  db:
    image: postgres:16-alpine
  app:
    image: example/app:latest
    container_name: demo-app
    depends_on:
      db:
        condition: service_healthy
`,
			wantKeployDep: true,
			wantDBCond:    "service_healthy",
		},
		{
			name: "app_with_depends_on_list_form",
			composeYAML: `services:
  db:
    image: postgres:16-alpine
  app:
    image: example/app:latest
    container_name: demo-app
    depends_on:
      - db
`,
			wantKeployDep: true,
			wantDBCond:    "service_started",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var doc Compose
			if err := yaml.Unmarshal([]byte(tc.composeYAML), &doc); err != nil {
				t.Fatalf("unmarshal compose: %v", err)
			}
			idc := &Impl{logger: zap.NewNop(), conf: config.New()}
			opts := models.SetupOptions{
				Container:       "demo-app",
				KeployContainer: "keploy-v3-test",
				AgentPort:       36789,
				ProxyPort:       16789,
				DnsPort:         26789,
				Mode:            models.MODE_TEST,
				MockMode:        true,
			}
			if err := idc.ModifyComposeForAgent(&doc, opts, "demo-app"); err != nil {
				t.Fatalf("ModifyComposeForAgent: %v", err)
			}
			appNode, _, err := idc.findServiceNodeAndName(&doc, "demo-app")
			if err != nil {
				t.Fatalf("find app service: %v", err)
			}
			depNode := idc.getServiceProperty(appNode, "depends_on")
			if depNode == nil || depNode.Kind != yaml.MappingNode {
				t.Fatalf("app depends_on = %+v, want mapping node gating app on keploy-agent service_healthy", depNode)
			}
			got := map[string]string{}
			for i := 0; i+1 < len(depNode.Content); i += 2 {
				svc := depNode.Content[i].Value
				condNode := idc.getServiceProperty(depNode.Content[i+1], "condition")
				if condNode != nil {
					got[svc] = condNode.Value
				}
			}
			if tc.wantKeployDep && got["keploy-agent"] != "service_healthy" {
				t.Fatalf("depends_on[keploy-agent].condition = %q, want service_healthy (full depends_on=%v)", got["keploy-agent"], got)
			}
			if tc.wantDBCond != "" && got["db"] != tc.wantDBCond {
				t.Fatalf("depends_on[db].condition = %q, want %q (full depends_on=%v)", got["db"], tc.wantDBCond, got)
			}
		})
	}
}
