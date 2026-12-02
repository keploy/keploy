package config

import (
	"slices"
	"testing"

	"github.com/spf13/pflag"
)

// --services and --tests are comma-separated flags, and such a flag keeps the
// space after each comma: "svc-a, svc-b" gives " svc-b", which matches no
// service mapping or recorded test set, so the second name was silently
// dropped. Both are trimmed, and a blank one is no name, as -t's are (P189).
func TestSelectedServicesAndContractTestsAreTheNamesTheFlagsGive(t *testing.T) {
	for _, value := range []string{"svc-a, svc-b", " svc-a ,svc-b ", "svc-a,, svc-b,"} {
		want := []string{"svc-a", "svc-b"}

		for _, flag := range []string{"services", "tests"} {
			flags := pflag.NewFlagSet("contract", pflag.ContinueOnError)
			flags.StringSlice(flag, nil, "")
			if err := flags.Parse([]string{"--" + flag, value}); err != nil {
				t.Fatal(err)
			}
			names, err := flags.GetStringSlice(flag)
			if err != nil {
				t.Fatal(err)
			}

			conf := &Config{}
			SetSelectedServices(conf, names)
			if got := conf.Contract.Services; !slices.Equal(got, want) {
				t.Errorf("--services %q selects the services %q, want %q", value, got, want)
			}
			SetSelectedContractTests(conf, names)
			if got := conf.Contract.Tests; !slices.Equal(got, want) {
				t.Errorf("--tests %q selects the test sets %q, want %q", value, got, want)
			}
		}
	}
}

// A flag given no name selects nothing, rather than a selection holding a
// blank name that no service or test set has.
func TestSelectedServicesAndContractTestsDropBlankNames(t *testing.T) {
	conf := &Config{}
	SetSelectedServices(conf, []string{"", " ", "svc-a"})
	SetSelectedContractTests(conf, []string{"", " ", "svc-a"})

	if want := []string{"svc-a"}; !slices.Equal(conf.Contract.Services, want) {
		t.Errorf("Contract.Services = %q, want %q", conf.Contract.Services, want)
	}
	if want := []string{"svc-a"}; !slices.Equal(conf.Contract.Tests, want) {
		t.Errorf("Contract.Tests = %q, want %q", conf.Contract.Tests, want)
	}
}
