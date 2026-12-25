package models

import (
	"testing"

	"go.keploy.io/server/v3/pkg/models/mysql"
)

// A legacy MySQL data mock (no stated lifetime, tagged "mocks") must not be
// promoted to the session pool by the lax kind fallback: session mocks are
// resident for the whole replay, so a long MySQL recording would keep every
// result set in the agent's RAM (#4818). Per-test, it is parked on the agent's
// disk store and loaded only for its own test window.
//
// Reuse is kept where it is safe: a command whose answer does not depend on
// the test (COM_PING, ...), a prepared statement's lifecycle, and mocks the
// recorder tagged config/connection. An untagged mock keeps the older
// fallback, which predates the tag convention.
func TestLegacyMySQLDataMocksArePerTestUnderLax(t *testing.T) {
	prev := laxKindFallbackDisabledCache
	laxKindFallbackDisabledCache = false
	t.Cleanup(func() { laxKindFallbackDisabledCache = prev })

	mysqlMock := func(tag, command, connID string) *Mock {
		md := map[string]string{}
		if tag != "" {
			md["type"] = tag
		}
		if connID != "" {
			md["connID"] = connID
		}
		return &Mock{Kind: MySQL, Spec: MockSpec{
			Metadata:      md,
			MySQLRequests: []mysql.Request{{PacketBundle: mysql.PacketBundle{Header: &mysql.PacketInfo{Type: command}}}},
		}}
	}

	for _, tc := range []struct {
		name string
		mock *Mock
		want Lifetime
	}{
		{"a tagged COM_QUERY", mysqlMock("mocks", "COM_QUERY", "c1"), LifetimePerTest},
		{"a tagged COM_STMT_EXECUTE", mysqlMock("mocks", "COM_STMT_EXECUTE", "c1"), LifetimePerTest},
		{"a tagged COM_INIT_DB, which changes the connection", mysqlMock("mocks", "COM_INIT_DB", "c1"), LifetimePerTest},
		{"an input-independent COM_PING", mysqlMock("mocks", "COM_PING", "c1"), LifetimeSession},
		{"an input-independent COM_STATISTICS", mysqlMock("mocks", "COM_STATISTICS", "c1"), LifetimeSession},
		{"a prepared statement's lifecycle", mysqlMock("mocks", "COM_STMT_PREPARE", "c1"), LifetimeConnection},
		{"a config-tagged handshake", mysqlMock("config", "HandshakeResponse41", "c1"), LifetimeSession},
		// Untagged mocks keep the older fallback: a recording from before the
		// tag convention is not told apart by kind alone.
		{"an untagged COM_QUERY", mysqlMock("", "COM_QUERY", "c1"), LifetimeSession},
		// Another kind's lax fallback is unchanged here.
		{"a tagged HTTP exchange", &Mock{Kind: HTTP, Spec: MockSpec{Metadata: map[string]string{"type": string(HTTPClient)}}}, LifetimeSession},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.mock.DeriveLifetime()
			if got := tc.mock.TestModeInfo.Lifetime; got != tc.want {
				t.Fatalf("Lifetime = %v, want %v", got, tc.want)
			}
		})
	}
}
