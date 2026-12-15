package recorder

import (
	"bytes"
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
	"go.keploy.io/server/v3/pkg/agent/proxy/supervisor"
	syncMock "go.keploy.io/server/v3/pkg/agent/proxy/syncMock"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

// TestE2E_MySQLHookMissResync_PooledConn drives the real V2 MySQL recorder
// against a live MySQL server (8.0 or 8.4) through a capture relay that
// forwards 100% of bytes to the client while dropping the body+tail of a
// single 6-column SELECT response from the server capture stream (simulating
// a kernel-skipped tcp_recvmsg hook call on a pooled connection).
//
// Gated on KEPLOY_E2E_MYSQL_ADDR and KEPLOY_E2E_MYSQL_PASSWORD so plain unit
// runs stay fast and offline.
func TestE2E_MySQLHookMissResync_PooledConn(t *testing.T) {
	addr := strings.TrimSpace(os.Getenv(e2eMySQLAddrEnv))
	if addr == "" {
		t.Skipf("%s is not set; skipping live MySQL resync integration test", e2eMySQLAddrEnv)
	}
	password := os.Getenv(e2eMySQLPasswordEnv)

	host, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		t.Fatalf("%s=%q: %v", e2eMySQLAddrEnv, addr, err)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		t.Fatalf("%s port=%q: %v", e2eMySQLAddrEnv, portStr, err)
	}

	const totalSelects = 50
	const dropSelectIndex = 5 // 1-based SELECT index whose response tail is dropped

	runCase := func(t *testing.T, withHookMiss bool) {
		t.Helper()
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("listen relay: %v", err)
		}
		defer func() { _ = ln.Close() }()

		core, logs := observer.New(zapcore.WarnLevel)
		logger := zap.New(core)
		h := newV2Harness(t)
		h.clientCh = make(chan fakeconn.Chunk, 512)
		h.destCh = make(chan fakeconn.Chunk, 512)
		h.sess.ClientStream = fakeconn.New(h.clientCh, nil, nil)
		h.sess.DestStream = fakeconn.New(h.destCh, nil, nil)
		h.logger = logger
		h.sess.Logger = logger
		h.sess.ClientConnID = "live-mysql-pool-1"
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

		var hookLossCounter atomic.Uint64
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		ctx = supervisor.WithHookLossBaseline(ctx, 0)
		ctx = supervisor.WithHookLossCount(ctx, hookLossCounter.Load)
		h.sess.Ctx = ctx

		recDone := make(chan error, 1)
		go func() {
			recDone <- recordV2NoPanic(t, ctx, logger, h.sess)
		}()

		var connSeq atomic.Uint32
		var selectsSeen atomic.Int32
		var dropArmed atomic.Bool
		var droppedOnce atomic.Bool
		var dropDone atomic.Bool
		var relayWG sync.WaitGroup

		relayErrCh := make(chan error, 1)
		relayWG.Add(1)
		go func() {
			defer relayWG.Done()
			cli, err := ln.Accept()
			if err != nil {
				relayErrCh <- err
				return
			}
			srv, err := net.DialTimeout("tcp", addr, 10*time.Second)
			if err != nil {
				_ = cli.Close()
				relayErrCh <- err
				return
			}
			defer func() {
				_ = cli.Close()
				_ = srv.Close()
				h.closeStreams()
			}()

			var copyWG sync.WaitGroup
			copyWG.Add(2)

			// Client -> Server
			go func() {
				defer copyWG.Done()
				buf := make([]byte, 32*1024)
				for {
					n, rerr := cli.Read(buf)
					if n > 0 {
						chunk := append([]byte(nil), buf[:n]...)
						if bytes.Contains(chunk, []byte("SELECT /*resync-")) {
							if selectsSeen.Add(1) == dropSelectIndex {
								dropArmed.Store(true)
							}
						}
						h.clientCh <- fakeconn.Chunk{
							Dir:     fakeconn.FromClient,
							ConnSeq: connSeq.Add(1),
							Bytes:   chunk,
							ReadAt:  time.Now(),
						}
						if _, werr := srv.Write(chunk); werr != nil {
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
					n, rerr := srv.Read(buf)
					if n > 0 {
						raw := append([]byte(nil), buf[:n]...)
						// Capture BEFORE forwarding to cli, matching kernel
						// eBPF tcp_recvmsg order: the client cannot read the
						// response and send the next query until after this
						// chunk has its ConnSeq assigned, preventing spurious
						// pipelined=true detection under fast MySQL replies.
						emit := true
						captured := raw
						if selectsSeen.Load() == dropSelectIndex {
							if dropArmed.Load() && !dropDone.Load() {
								// Keep only the 4-byte column-count header
								// [01 00 00 01] of SELECT #5's 6-column
								// response and drop its body+tail from capture,
								// matching a kernel-skipped tcp_recvmsg.
								if len(raw) >= 5 && bytes.Equal(raw[:5], []byte{0x01, 0x00, 0x00, 0x01, 0x06}) {
									captured = append([]byte(nil), raw[:4]...)
									droppedOnce.Store(true)
									dropDone.Store(true)
									if withHookMiss {
										hookLossCounter.Store(1)
									}
								}
							} else if dropDone.Load() {
								// Drop any further TCP segments of SELECT #5's
								// response until SELECT #6 is sent.
								emit = false
							}
						}
						if emit {
							h.destCh <- fakeconn.Chunk{
								Dir:     fakeconn.FromDest,
								ConnSeq: connSeq.Add(1),
								Bytes:   captured,
								ReadAt:  time.Now(),
							}
						}
						// Always forward intact bytes to the real MySQL client.
						if _, werr := cli.Write(raw); werr != nil {
							return
						}
					}
					if rerr != nil {
						if !errors.Is(rerr, io.EOF) {
							return
						}
						return
					}
				}
			}()

			copyWG.Wait()
			relayErrCh <- nil
		}()

		dsn := fmt.Sprintf("root:%s@tcp(%s)/?tls=false&interpolateParams=true&timeout=10s&readTimeout=10s", password, ln.Addr().String())
		db, err := sql.Open("mysql", dsn)
		if err != nil {
			t.Fatalf("sql.Open: %v", err)
		}
		db.SetMaxOpenConns(1)
		db.SetMaxIdleConns(1)

		var version string
		if err := db.QueryRowContext(ctx, "SELECT VERSION()").Scan(&version); err != nil {
			_ = db.Close()
			t.Fatalf("SELECT VERSION() failed: %v", err)
		}
		t.Logf("live MySQL server version=%s withHookMiss=%v", version, withHookMiss)

		for i := 1; i <= totalSelects; i++ {
			q := fmt.Sprintf("SELECT /*resync-%03d*/ %d AS c1, 'val-%03d' AS c2, 'a' AS c3, 'b' AS c4, 'c' AS c5, 'd' AS c6", i, i, i)
			var c1 int
			var c2, c3, c4, c5, c6 string
			if err := db.QueryRowContext(ctx, q).Scan(&c1, &c2, &c3, &c4, &c5, &c6); err != nil {
				_ = db.Close()
				t.Fatalf("query %d failed: %v", i, err)
			}
			wantC2 := fmt.Sprintf("val-%03d", i)
			if c1 != i || c2 != wantC2 {
				_ = db.Close()
				t.Fatalf("live query %d returned (%d, %q), want (%d, %q)", i, c1, c2, i, wantC2)
			}
		}
		if err := db.Close(); err != nil {
			t.Fatalf("db.Close: %v", err)
		}
		relayWG.Wait()
		if rerr := <-relayErrCh; rerr != nil {
			t.Fatalf("relay error: %v", rerr)
		}

		recErr := <-recDone
		close(mocksCh)
		var mocks []*models.Mock
		for m := range mocksCh {
			mocks = append(mocks, m)
		}

		recorded := make(map[int]string)
		wrong := 0
		for _, m := range mocks {
			if len(m.Spec.MySQLRequests) == 0 || len(m.Spec.MySQLResponses) == 0 {
				continue
			}
			qp, okQ := m.Spec.MySQLRequests[0].Message.(*mysql.QueryPacket)
			rs, okR := m.Spec.MySQLResponses[0].Message.(*mysql.TextResultSet)
			if !okQ || !okR || !strings.Contains(qp.Query, "/*resync-") {
				continue
			}
			var idx int
			if _, serr := fmt.Sscanf(qp.Query, "SELECT /*resync-%03d*/", &idx); serr != nil {
				continue
			}
			if len(rs.Rows) != 1 || len(rs.Rows[0].Values) < 2 {
				wrong++
				t.Errorf("query %d recorded unexpected row shape: %+v", idx, rs.Rows)
				continue
			}
			gotVal := fmt.Sprint(rs.Rows[0].Values[1].Value)
			wantVal := fmt.Sprintf("val-%03d", idx)
			if gotVal != wantVal {
				wrong++
				t.Errorf("WRONG MOCK for query %d: got c2=%q, want %q", idx, gotVal, wantVal)
			}
			recorded[idx] = gotVal
		}

		for _, entry := range logs.All() {
			t.Logf("WARN: %s | %v", entry.Message, entry.ContextMap())
		}
		t.Logf("LIVE MYSQL (%s) RESULT: withHookMiss=%v err=%v recordedSelects=%d/%d wrong=%d leftOut=%d stops=%d droppedOnce=%v",
			version, withHookMiss, recErr, len(recorded), totalSelects, wrong, leftOut.count(), stops.Load(), droppedOnce.Load())

		if !droppedOnce.Load() {
			t.Fatal("fixture bug: drop was never injected on SELECT #5")
		}
		if wrong != 0 {
			t.Fatalf("recorded %d wrong mocks, want 0", wrong)
		}
		if withHookMiss {
			if recErr != nil {
				t.Fatalf("RecordV2 failed with hook miss: %v", recErr)
			}
			if stops.Load() != 0 {
				t.Fatalf("stops=%d, want 0", stops.Load())
			}
			// SELECT #5 (tail dropped), #6 (over-read), #7 (walk-reanchor) left out;
			// all other 47 SELECTs must record cleanly with exact row values.
			if want := totalSelects - 3; len(recorded) != want {
				t.Fatalf("recorded %d/%d SELECTs, want %d", len(recorded), totalSelects, want)
			}
		} else {
			if !errors.Is(recErr, ErrFramingLost) {
				t.Fatalf("RecordV2 err = %v, want ErrFramingLost without hook miss", recErr)
			}
			if stops.Load() != 1 {
				t.Fatalf("stops=%d, want 1 without hook miss", stops.Load())
			}
			if len(recorded) != dropSelectIndex-1 {
				t.Fatalf("recorded %d SELECTs without hook miss, want %d", len(recorded), dropSelectIndex-1)
			}
		}
	}

	t.Run("with_hook_miss_resyncs", func(t *testing.T) {
		runCase(t, true)
	})
	t.Run("without_hook_miss_stops", func(t *testing.T) {
		runCase(t, false)
	})
}
