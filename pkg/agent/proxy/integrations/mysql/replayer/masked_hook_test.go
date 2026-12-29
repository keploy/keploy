package replayer_test

import (
	"os"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mocknoise"
	"go.keploy.io/server/v3/pkg/models"
)

func init() {
	if os.Getenv("KEPLOY_MYSQL_MASKED_HOOK") != "1" {
		return
	}
	mocknoise.RegisterMaskedValueRemasker(func(_ *models.Mock, _, _, _ string) (string, bool) {
		return "", false
	})
	mocknoise.RegisterMaskedValueDetector(func(_ *models.Mock, _, _, _ string) (string, bool) {
		return "", false
	})
}
