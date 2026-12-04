package replayer

import (
	"strings"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/models"
)

const mysqlWindowGroupPrefix = "mysql:"

func init() {
	queryIndex.WindowGroup = mysqlQueryKeyToWindowGroup
	executeIndex.WindowGroup = mysqlExecuteKeyToWindowGroup
	integrations.RegisterWindowKeyExtractor(models.MySQL, mysqlWindowGroupKey)
}

// mysqlWindowGroupKey assigns evictable MySQL data-plane mocks (COM_QUERY or
// named COM_STMT_EXECUTE carrying its StoredQuery) to their exact whole-group
// lookup key so admitting/evicting never splits a repeated-query cohort.
// Prepared-statement lifecycle mocks (COM_STMT_PREPARE, COM_STMT_CLOSE,
// COM_STMT_RESET, COM_STMT_SEND_LONG_DATA), unnamed COM_STMT_EXECUTE mocks,
// handshakes/keepalives, and multi-key mocks stay pinned (ok=false).
func mysqlWindowGroupKey(m *models.Mock) (string, bool) {
	if m == nil || m.Kind != models.MySQL || len(m.Spec.MySQLRequests) == 0 {
		return "", false
	}
	if len(preparedKeys(m)) > 0 || len(unnamedExecKeys(m)) > 0 {
		return "", false
	}
	if hasConfigTag(m) {
		return "", false
	}
	for i := range m.Spec.MySQLRequests {
		h := m.Spec.MySQLRequests[i].Header
		if h == nil || (h.Type != comQuery && h.Type != comStmtExecute) {
			return "", false
		}
	}
	qKeys := queryKeys(m)
	eKeys := executeKeys(m)
	switch {
	case len(qKeys) == 1 && len(eKeys) == 0:
		return mysqlWindowGroupPrefix + qKeys[0], true
	case len(eKeys) == 1 && len(qKeys) == 0:
		return mysqlWindowGroupPrefix + eKeys[0], true
	default:
		return "", false
	}
}

func mysqlQueryKeyToWindowGroup(key string) (models.Kind, string, bool) {
	if !strings.HasPrefix(key, keyQuery) {
		return "", "", false
	}
	return models.MySQL, mysqlWindowGroupPrefix + key, true
}

func mysqlExecuteKeyToWindowGroup(key string) (models.Kind, string, bool) {
	if !strings.HasPrefix(key, keyExecute) {
		return "", "", false
	}
	return models.MySQL, mysqlWindowGroupPrefix + key, true
}
