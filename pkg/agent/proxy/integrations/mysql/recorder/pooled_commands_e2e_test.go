package recorder

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"strconv"
	"sync"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
)

// TestE2E_MySQLTLSGreeting_PooledConnsRecordEveryCommand records healthy
// connections to a REAL MySQL server (see greeting_e2e_test.go), each busy with 40
// queries, and requires every query with its own row, and no recording stopped. Over
// TLS, where a TLS hook's stream has no numbers and the relay's has one a chunk,
// half the pool was open before the recording began. In plain, where the capture
// numbers what it reads by the count of the server's bytes, the count has to hold
// through the server's own handshake.
func TestE2E_MySQLTLSGreeting_PooledConnsRecordEveryCommand(t *testing.T) {
	addr, password := os.Getenv(e2eMySQLAddrEnv), os.Getenv(e2eMySQLPasswordEnv)
	if addr == "" {
		t.Skipf("%s is not set; this end-to-end test needs a real MySQL 8 server", e2eMySQLAddrEnv)
	}
	const conns, queries = 6, 40
	for _, tc := range []struct {
		name  string
		how   numbering
		plain bool
	}{
		{"TLS, no numbers", unordered, false},
		{"TLS, numbered one by one", oneByOne, false},
		{"plain, numbered by the server's bytes", byBytes, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			relay := startE2ERelay(t, addr, 3306)
			relay.as(tc.how, tc.plain)
			dsn := fmt.Sprintf("root:%s@tcp(%s)/?timeout=5s&readTimeout=30s", password, relay.addr)
			before := 0
			if !tc.plain {
				dsn, before = dsn+"&tls=skip-verify", conns/2
			}
			app, err := sql.Open("mysql", dsn)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = app.Close() }()
			app.SetMaxIdleConns(conns)
			var pool []*sql.Conn
			grow := func(n int) {
				for len(pool) < n {
					c, err := app.Conn(ctx)
					if err != nil {
						t.Fatalf("connection %d: %v", len(pool), err)
					}
					pool = append(pool, c)
				}
			}
			grow(before)
			rec := relay.startRecording(models.NewTLSHandshakeStore(), addr, 3306, "e2e/app/"+tc.name)
			grow(conns)

			var wg sync.WaitGroup
			for i, c := range pool {
				wg.Go(func() {
					for q := range queries {
						want := fmt.Sprintf("c%d-q%d", i, q)
						var got string
						if err := c.QueryRowContext(ctx, "SELECT '"+want+"' AS v").Scan(&got); err != nil || got != want {
							t.Errorf("connection %d, query %d = %q, %v", i, q, got, err)
							return
						}
					}
				})
			}
			wg.Wait()

			// recorded is how often each query was recorded with its own row.
			recorded := func() map[string]int {
				own := map[string]int{}
				rec.mu.Lock()
				defer rec.mu.Unlock()
				for _, l := range rec.legs {
					l.mu.Lock()
					for _, m := range l.got {
						if !e2eIsQuery(m) {
							continue
						}
						query := m.Spec.MySQLRequests[0].Message.(*mysql.QueryPacket).Query
						row := ""
						if rs, ok := m.Spec.MySQLResponses[0].Message.(*mysql.TextResultSet); ok && len(rs.Rows) == 1 {
							row = fmt.Sprint(rs.Rows[0].Values[0].Value)
						}
						if query != "SELECT '"+row+"' AS v" {
							t.Errorf("%s was recorded with the row %q", query, row)
						}
						own[row]++
					}
					l.mu.Unlock()
				}
				return own
			}
			for deadline := time.Now().Add(45 * time.Second); len(recorded()) < conns*queries && time.Now().Before(deadline) && !t.Failed(); {
				time.Sleep(20 * time.Millisecond)
			}
			rec.stop(t)
			for _, c := range pool {
				_ = c.Close()
			}
			got := recorded()
			for i := range conns {
				for q := range queries {
					if n := got["c"+strconv.Itoa(i)+"-q"+strconv.Itoa(q)]; n != 1 {
						t.Errorf("connection %d's query %d was recorded %d time(s), want once", i, q, n)
					}
				}
			}
			t.Logf("%d of %d queries recorded, each with its own row, from %d connections", len(got), conns*queries, len(rec.legs))
		})
	}
}
