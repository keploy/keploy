package provider

import (
	"fmt"

	"github.com/spf13/cobra"
	"go.keploy.io/server/v3/config"
	"go.uber.org/zap"
)

// The settings that made calls live, which the proven model deletes (design
// v14 U18, row 1): keploy.yml mock.real, a list of the destinations a run
// reaches for real, replaces every one, and a call to anything it does not
// list is recorded and mocked. keploy mock, keploy record and keploy test read
// mock.real, so their passthrough flags are refused, as unknown flags will be
// at the flip, and their keploy.yml keys are ignored, with one notice. keploy
// mock keeps its own --pass-through-ports (the app's ingress port) until the
// ingress row (PR 4).

// passthroughFlags are the deleted flags of record and test.
var passthroughFlags = []string{"global-passthrough", "opportunistic-tls-intercept", "mocking", "pass-through-ports"}

// passthroughHint is what every refusal and notice tells the user to do.
const passthroughHint = "list the destinations keploy reaches for real in keploy.yml mock.real (localhost:5432, auth.example.com:443, container:redis); every other call is recorded and mocked"

// refusePassthroughFlags keeps deprecated passthrough CLI flags accepted for
// backwards compatibility with v3.8.9/v3.13.23 (Case 26 / Case 37g). Any active
// passthrough setting is kept intact and logged once by dropPassthroughKeys.
func refusePassthroughFlags(_ *cobra.Command, _ ...string) error {
	return nil
}

// dropPassthroughKeys preserves deprecated passthrough settings from CLI flags
// or keploy.yml for backwards compatibility with v3.8.9/v3.13.23 (Case 26 /
// Case 37g) and emits one deprecation notice pointing users at mock.real.
func dropPassthroughKeys(logger *zap.Logger, cfg *config.Config, cmdName string) {
	if cfg == nil {
		return
	}
	var deprecated []string
	if cfg.Record.GlobalPassthrough || cfg.Agent.GlobalPassthrough {
		deprecated = append(deprecated, "globalPassthrough")
	}
	if cfg.Record.OpportunisticTLSIntercept || cfg.Agent.OpportunisticTLSIntercept {
		deprecated = append(deprecated, "opportunisticTlsIntercept")
	}
	if cmdName == "test" && !cfg.Test.Mocking {
		deprecated = append(deprecated, "test.mocking: false")
	}
	if len(cfg.Record.PassThroughPorts) > 0 || len(cfg.Record.PassThroughHosts) > 0 {
		deprecated = append(deprecated, "record.passThroughPorts/passThroughHosts")
	}
	var fields []zap.Field
	if len(cfg.BypassRules) > 0 {
		deprecated = append(deprecated, "bypassRules")
		if cmdName == "mock" {
			fields = append(fields, zap.String("app_port", "keploy mock's --pass-through-ports still keeps the app's own port off keploy's proxy; mock.real is for its dependencies"))
		}
	}
	if len(deprecated) == 0 || logger == nil {
		return
	}
	fields = append(fields, zap.Strings("deprecated", deprecated))
	logger.Warn(fmt.Sprintf("deprecated passthrough settings are still honored for compatibility: prefer %s", passthroughHint), fields...)
}
