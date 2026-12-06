package recorder

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	_ "github.com/go-sql-driver/mysql"
	"go.keploy.io/server/v3/pkg/agent/proxy/fakeconn"
	syncMock "go.keploy.io/server/v3/pkg/agent/proxy/syncMock"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

const (
	e2eWholeDropAddrEnv     = "KEPLOY_E2E_MYSQL_ADDR"
	e2eWholeDropPasswordEnv = "KEPLOY_E2E_MYSQL_PASSWORD"
)

// TestE2E_MySQLWholeResponseDrop_PooledConn runs the V2 MySQL recorder against
// a live MySQL server (8.0 or 8.4) through a transparent capture relay that
// forwards 100% of bytes to the client while dropping a single whole server
// response (such as an 11-byte OK for SET autocommit=0 or COMMIT, or a whole
// SELECT result set) from the server capture stream. It asserts zero wrong
// mocks on every drop mode and full recording on the zero-loss baseline.
//
// Gated on KEPLOY_E2E_MYSQL_ADDR and KEPLOY_E2E_MYSQL_PASSWORD so offline unit
// runs stay fast.
func TestE2E_MySQLWholeResponseDrop_PooledConn(t *testing.T) {
	addr := strings.TrimSpace(os.Getenv(e2eWholeDropAddrEnv))
	if addr == "" {
		t.Skipf("%s is not set; skipping live MySQL whole-response drop integration test", e2eWholeDropAddrEnv)
	}
	password := os.Getenv(e2eWholeDropPasswordEnv)

	host, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		t.Fatalf("%s=%q: %v", e2eWholeDropAddrEnv, addr, err)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		t.Fatalf("%s port=%q: %v", e2eWholeDropAddrEnv, portStr, err)
	}

	type dropMode struct {
		name      string
		pureQuery bool
		dropCmd   string // substring of command whose entire response is dropped; "" = baseline
	}
	for _, tc := range []dropMode{
		{name: "baseline-zero-loss", pureQuery: false, dropCmd: ""},
		{name: "drop-SET-autocommit-0-OK", pureQuery: false, dropCmd: "SET autocommit=0"},
		{name: "drop-COMMIT-OK", pureQuery: false, dropCmd: "COMMIT"},
		{name: "drop-SELECT-in-pure-SELECT-stream", pureQuery: true, dropCmd: "SELECT 3 AS val"},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatalf("listen relay: %v", err)
			}
			defer func() { _ = ln.Close() }()

			core, _ := observer.New(zapcore.WarnLevel)
			logger := zap.New(core)
			h := newV2Harness(t)
			h.clientCh = make(chan fakeconn.Chunk, 1024)
			h.destCh = make(chan fakeconn.Chunk, 1024)
			h.sess.ClientStream = fakeconn.New(h.clientCh, nil, nil)
			h.sess.DestStream = fakeconn.New(h.destCh, nil, nil)
			h.logger = logger
			h.sess.Logger = logger
			h.sess.ClientConnID = "live-mysql-wholedrop-" + tc.name
			h.sess.Opts = models.OutgoingOptions{
				DstCfg: &models.ConditionalDstCfg{
					Addr: host + ":" + portStr,
					Port: uint(port),
				},
			}
			mocksCh := make(chan *models.Mock, 1<<12)
			h.sess.Mocks = mocksCh
			leftOut := &orphanSpans{}
			h.sess.Orphans = leftOut
			mgr := syncMock.New(nil)
			h.sess.Mgr = mgr
			var stops atomic.Int64
			h.sess.OnStop = func(time.Time) { stops.Add(1) }

			recDone := make(chan error, 1)
			go func() {
				recDone <- recordV2NoPanic(t, context.Background(), logger, h.sess)
			}()

			var seq atomic.Uint64
			var dropNextResp atomic.Bool
			var droppedOnce atomic.Bool
			var relayWG sync.WaitGroup
			relayWG.Add(1)
			go func() {
				defer relayWG.Done()
				cliConn, err := ln.Accept()
				if err != nil {
					return
				}
				defer func() { _ = cliConn.Close() }()
				srvConn, err := net.DialTimeout("tcp", addr, 10*time.Second)
				if err != nil {
					t.Errorf("dial live mysql %s: %v", addr, err)
					return
				}
				defer func() { _ = srvConn.Close() }()

				var copyWG sync.WaitGroup
				copyWG.Add(2)
				// Client -> Server
				go func() {
					defer copyWG.Done()
					buf := make([]byte, 32*1024)
					for {
						n, rerr := cliConn.Read(buf)
						if n > 0 {
							cp := append([]byte(nil), buf[:n]...)
							if tc.dropCmd != "" && !droppedOnce.Load() && strings.Contains(string(cp), tc.dropCmd) {
								if droppedOnce.CompareAndSwap(false, true) {
									dropNextResp.Store(true)
								}
							}
							now := time.Now()
							h.clientCh <- fakeconn.Chunk{
								Dir:       fakeconn.FromClient,
								ConnSeq:   fakeconn.ConnSeqOf(seq.Add(1)),
								Bytes:     cp,
								ReadAt:    now,
								WrittenAt: now,
							}
							if _, werr := srvConn.Write(cp); werr != nil {
								return
							}
						}
						if rerr != nil {
							return
						}
					}
				}()
				// Server -> Client
				go func() {
					defer copyWG.Done()
					buf := make([]byte, 32*1024)
					for {
						n, rerr := srvConn.Read(buf)
						if n > 0 {
							cp := append([]byte(nil), buf[:n]...)
							// Always forward 100% of bytes to the real client.
							if _, werr := cliConn.Write(cp); werr != nil {
								return
							}
							if dropNextResp.CompareAndSwap(true, false) {
								// Simulate a whole single-recv response dropped by capture.
								continue
							}
							now := time.Now()
							h.destCh <- fakeconn.Chunk{
								Dir:       fakeconn.FromDest,
								ConnSeq:   fakeconn.ConnSeqOf(seq.Add(1)),
								Bytes:     cp,
								ReadAt:    now,
								WrittenAt: now,
							}
						}
						if rerr != nil {
							return
						}
					}
				}()
				copyWG.Wait()
				h.closeStreams()
			}()

			dsn := fmt.Sprintf("root:%s@tcp(%s)/?interpolateParams=true&parseTime=true", password, ln.Addr().String())
			db, err := sql.Open("mysql", dsn)
			if err != nil {
				t.Fatalf("sql.Open: %v", err)
			}
			db.SetMaxOpenConns(1)
			db.SetMaxIdleConns(1)

			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()

			conn, err := db.Conn(ctx)
			if err != nil {
				t.Fatalf("db.Conn: %v", err)
			}
			if tc.pureQuery {
				for i := 1; i <= 10; i++ {
					var got int
					if err := conn.QueryRowContext(ctx, fmt.Sprintf("SELECT %d AS val", i)).Scan(&got); err != nil {
						t.Fatalf("SELECT %d: %v", i, err)
					}
					if got != i {
						t.Fatalf("SELECT %d returned %d", i, got)
					}
				}
			} else {
				// Run 3 transactions on the same pooled connection using explicit
				// SET autocommit=0 / SELECT / COMMIT / SET autocommit=1 so both
				// single-recv 11-byte OK drops match real driver traffic.
				for txIdx := 1; txIdx <= 3; txIdx++ {
					if _, err := conn.ExecContext(ctx, "SET autocommit=0"); err != nil {
						t.Fatalf("tx %d SET autocommit=0: %v", txIdx, err)
					}
					for q := 1; q <= 3; q++ {
						want := txIdx*100 + q
						var got int
						if err := conn.QueryRowContext(ctx, fmt.Sprintf("SELECT %d AS val", want)).Scan(&got); err != nil {
							t.Fatalf("tx %d SELECT %d: %v", txIdx, want, err)
						}
						if got != want {
							t.Fatalf("tx %d SELECT %d returned %d", txIdx, want, got)
						}
					}
					if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
						t.Fatalf("tx %d COMMIT: %v", txIdx, err)
					}
					if _, err := conn.ExecContext(ctx, "SET autocommit=1"); err != nil {
						t.Fatalf("tx %d SET autocommit=1: %v", txIdx, err)
					}
				}
			}
			_ = conn.Close()
			_ = db.Close()
			relayWG.Wait()

			recErr := <-recDone
			var mocks []*models.Mock
			for {
				select {
				case m := <-mocksCh:
					mocks = append(mocks, m)
				default:
					goto doneMocks
				}
			}
		doneMocks:
			var wrong []string
			for _, m := range mocks {
				if m.Name == "config" || len(m.Spec.MySQLRequests) == 0 || len(m.Spec.MySQLResponses) == 0 {
					continue
				}
				qp, ok := m.Spec.MySQLRequests[0].Message.(*mysql.QueryPacket)
				if !ok {
					continue
				}
				switch {
				case strings.HasPrefix(qp.Query, "SET ") || qp.Query == "COMMIT":
					if _, isOK := m.Spec.MySQLResponses[0].Message.(*mysql.OKPacket); !isOK {
						wrong = append(wrong, fmt.Sprintf("%q recorded %T instead of OKPacket", qp.Query, m.Spec.MySQLResponses[0].Message))
					}
				case strings.HasPrefix(qp.Query, "SELECT "):
					var want int
					if _, err := fmt.Sscanf(qp.Query, "SELECT %d AS val", &want); err == nil {
						rs, isRS := m.Spec.MySQLResponses[0].Message.(*mysql.TextResultSet)
						if !isRS || len(rs.Rows) != 1 || len(rs.Rows[0].Values) != 1 {
							wrong = append(wrong, fmt.Sprintf("%q recorded non-1-row reply %T", qp.Query, m.Spec.MySQLResponses[0].Message))
						} else if got := fmt.Sprint(rs.Rows[0].Values[0].Value); got != strconv.Itoa(want) {
							wrong = append(wrong, fmt.Sprintf("%q recorded %q, want %d", qp.Query, got, want))
						}
					}
				}
			}
			t.Logf("LIVE RESULT case=%s dropped=%v err=%v queryMocks=%d wrong=%d leftOut=%d stops=%d",
				tc.name, droppedOnce.Load(), recErr, queryMocks(mocks), len(wrong), leftOut.count(), stops.Load())
			if len(wrong) > 0 {
				t.Fatalf("recorded %d wrong mock(s); first: %s", len(wrong), wrong[0])
			}
			if tc.dropCmd == "" {
				if recErr != nil && !errors.Is(recErr, io.EOF) {
					t.Fatalf("baseline RecordV2 err = %v, want nil", recErr)
				}
				if stops.Load() != 0 {
					t.Fatalf("baseline stops = %d, want 0", stops.Load())
				}
				if queryMocks(mocks) < 15 {
					t.Fatalf("baseline queryMocks = %d, want >= 15", queryMocks(mocks))
				}
				return
			}
			if !droppedOnce.Load() {
				t.Fatalf("fixture did not observe %q to drop", tc.dropCmd)
			}
			if !errors.Is(recErr, ErrFramingLost) {
				t.Fatalf("drop %s RecordV2 err = %v, want ErrFramingLost", tc.name, recErr)
			}
			if stops.Load() != 1 {
				t.Fatalf("drop %s stops = %d, want 1", tc.name, stops.Load())
			}
		})
	}
}
