package replay

import (
	// Register built-in protocol ConcurrentKeys (HTTP, MySQL) so both OSS CLI
	// replays and library callers (e.g. enterprise replayengine.Build) always
	// have concurrent-share keying available.
	_ "go.keploy.io/server/v3/pkg/agent/proxy/integrations/http"
	_ "go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql"
)
