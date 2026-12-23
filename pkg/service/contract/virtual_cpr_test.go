package contract

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/viper"
	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/config/loader"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func TestContractDownloadFromVirtualCPR(t *testing.T) {
	for _, tc := range []struct {
		name     string
		source   string
		setting  string
		absolute bool
	}{
		{name: "default", source: "VirtualCPR"},
		{name: "relative", source: "shared contracts", setting: filepath.Join("..", "shared contracts")},
		{name: "absolute", source: "shared contracts", absolute: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base := t.TempDir()
			project := filepath.Join(base, "project")
			source := filepath.Join(base, tc.source)
			schema := filepath.Join(source, "svc", "keploy", "schema")
			mkfile(t, filepath.Join(schema, "serviceMappings.yaml"), "self: svc\nservicesMapping:\n  app:\n    - http://app\n")
			mkfile(t, filepath.Join(schema, "tests", "contract.yaml"), "openapi: 3.0.0\n")
			mkfile(t, filepath.Join(schema, "mocks", "app", "mock.yaml"), "kind: Http\n")

			settings := "contract:\n  mappings:\n    self: app\n    servicesMapping:\n      svc:\n        - http://svc\n"
			path := tc.setting
			if tc.absolute {
				path = source
			}
			if path != "" {
				settings += fmt.Sprintf("  virtualCPRPath: %q\n", path)
			}
			configFile := filepath.Join(project, "keploy.yml")
			mkfile(t, configFile, settings)
			t.Chdir(project)

			v := viper.New()
			v.SetConfigType("yml")
			files := loader.New(v)
			if err := files.Read(configFile); err != nil {
				t.Fatal(err)
			}
			var cfg config.Config
			if err := files.Unmarshal(&cfg); err != nil {
				t.Fatal(err)
			}

			service := New(zap.NewNop(), nil, nil, nil, &cfg)
			for _, download := range []struct {
				mode, output, contents string
			}{
				{models.ProviderMode.String(), filepath.Join("Download", "Tests", "svc", "contract.yaml"), "openapi: 3.0.0\n"},
				{models.ConsumerMode.String(), filepath.Join("Download", "Mocks", "svc", "schema.yaml"), "kind: Http\n"},
			} {
				cfg.Contract.Driven = download.mode
				if err := service.Download(t.Context(), true); err != nil {
					t.Fatalf("%s download: %v", download.mode, err)
				}
				data, err := os.ReadFile(download.output)
				if err != nil {
					t.Fatal(err)
				}
				if string(data) != download.contents {
					t.Fatalf("%s = %q, want %q", download.output, data, download.contents)
				}
			}
		})
	}
}

func TestContractDownloadRejectsInvalidVirtualCPR(t *testing.T) {
	for _, tc := range []struct {
		name       string
		configured bool
		file       bool
	}{
		{name: "missing default"},
		{name: "missing configured source", configured: true},
		{name: "configured source is a file", configured: true, file: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base := t.TempDir()
			s := contractIn(t, base, config.Mappings{})
			source := filepath.Join(base, "VirtualCPR")
			if tc.configured {
				// An explicit setting takes precedence over a valid default.
				if err := os.Mkdir(source, 0o755); err != nil {
					t.Fatal(err)
				}
				source = filepath.Join(base, "configured source")
				s.config.Contract.VirtualCPRPath = source
			}
			if tc.file {
				mkfile(t, source, "a file")
			}

			for _, mode := range []string{models.ProviderMode.String(), models.ConsumerMode.String()} {
				s.config.Contract.Driven = mode
				err := s.Download(t.Context(), false)
				if err == nil || !strings.Contains(err.Error(), "contract.virtualCPRPath") {
					t.Fatalf("%s download = %v, want an error pointing to contract.virtualCPRPath", mode, err)
				}
				if tc.file {
					if !strings.Contains(err.Error(), "must be a directory") {
						t.Fatalf("%s download = %v, want a directory error", mode, err)
					}
				} else if !errors.Is(err, fs.ErrNotExist) {
					t.Fatalf("%s download = %v, want a missing source error", mode, err)
				}
			}
			if !tc.file {
				requireAbsent(t, "missing source was created", source)
			}
			requireAbsent(t, "Download output was created", "Download")
		})
	}
}
