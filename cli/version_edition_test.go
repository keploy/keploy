package cli

import (
	"bytes"
	"context"
	"testing"

	"github.com/spf13/cobra"
	"go.keploy.io/server/v3/utils"
	"go.uber.org/zap"
)

type editionStubServiceFactory struct{}

func (editionStubServiceFactory) GetService(context.Context, string) (interface{}, error) {
	return nil, nil
}

type editionStubCmdConfigurator struct{}

func (editionStubCmdConfigurator) AddFlags(*cobra.Command) error { return nil }
func (editionStubCmdConfigurator) ValidateFlags(context.Context, *cobra.Command) error {
	return nil
}
func (editionStubCmdConfigurator) Validate(context.Context, *cobra.Command) error { return nil }

func TestRootVersionCarriesDefaultOSSEdition(t *testing.T) {
	origVersion, origEdition := utils.Version, utils.Edition
	t.Cleanup(func() {
		utils.Version = origVersion
		utils.Edition = origEdition
	})

	cases := []struct {
		name    string
		version string
		edition string
		want    string
	}{
		{name: "default oss", version: "3.8.0", edition: utils.DefaultEdition, want: "Keploy 3.8.0+oss\n"},
		{name: "dev oss", version: utils.DevVersion, edition: utils.DefaultEdition, want: "Keploy 3-dev+oss\n"},
		{name: "downstream override", version: "3.10.0", edition: "enterprise", want: "Keploy 3.10.0+enterprise\n"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			utils.Version = tc.version
			utils.Edition = tc.edition

			root := Root(context.Background(), zap.NewNop(), editionStubServiceFactory{}, editionStubCmdConfigurator{})
			if root == nil {
				t.Fatal("Root returned nil")
			}

			var out bytes.Buffer
			root.SetOut(&out)
			root.SetErr(&out)
			root.SetArgs([]string{"--version"})

			if err := root.Execute(); err != nil {
				t.Fatalf("--version failed: %v", err)
			}
			if got := out.String(); got != tc.want {
				t.Fatalf("keploy --version = %q, want %q", got, tc.want)
			}
			if utils.Version != tc.version {
				t.Fatalf("utils.Version mutated to %q, want %q", utils.Version, tc.version)
			}
		})
	}
}
