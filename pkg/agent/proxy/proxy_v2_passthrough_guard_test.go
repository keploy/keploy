package proxy

import (
	"net"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/fakeconn"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/supervisor"
	syncMock "go.keploy.io/server/v3/pkg/agent/proxy/syncMock"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

type stubRemoteConn struct {
	net.Conn
	remote net.Addr
}

func (c stubRemoteConn) RemoteAddr() net.Addr { return c.remote }

type stubReadStream struct {
	through int64
}

func (s *stubReadStream) ReadThrough() int64 { return s.through }

func TestConnIsUnconditionalPassThroughSkipAndSessionGuard(t *testing.T) {
	dst := stubRemoteConn{remote: &net.TCPAddr{IP: net.IPv4(10, 0, 0, 9), Port: 4317}}

	if connIsUnconditionalPassThroughSkip(models.OutgoingOptions{}, dst, integrations.HTTP) {
		t.Fatal("empty PassThroughPorts should not match")
	}
	if connIsUnconditionalPassThroughSkip(models.OutgoingOptions{
		PassThroughPorts: []models.PassThroughRule{
			{Port: 4317, Path: "/v1/traces", Mode: models.PassThroughSkip},
		},
	}, dst, integrations.HTTP) {
		t.Fatal("path-restricted rule must not match unconditionally at connection open")
	}
	if connIsUnconditionalPassThroughSkip(models.OutgoingOptions{
		PassThroughPorts: []models.PassThroughRule{
			{Port: 4317, Mode: models.PassThroughRecordOne},
		},
	}, dst, integrations.HTTP) {
		t.Fatal("recordOne rule must not match as unconditional PassThroughSkip")
	}
	// Narrower non-skip override disables unconditional whole-connection skip.
	if connIsUnconditionalPassThroughSkip(models.OutgoingOptions{
		PassThroughPorts: []models.PassThroughRule{
			{Port: 4317, Mode: models.PassThroughSkip},
			{Port: 4317, Path: "/api", Mode: models.PassThroughOff},
		},
	}, dst, integrations.HTTP) {
		t.Fatal("port skip rule paired with narrower off override must not match as unconditional")
	}
	// Host override in PassThroughHosts, host override in PassThroughPorts with
	// ip:port DstCfg.Addr, and path-only off override must all disable
	// unconditional whole-connection skip.
	dst443 := stubRemoteConn{remote: &net.TCPAddr{IP: net.IPv4(10, 0, 0, 5), Port: 443}}
	if connIsUnconditionalPassThroughSkip(models.OutgoingOptions{
		DstCfg: &models.ConditionalDstCfg{Addr: "10.0.0.5:443", Port: 443},
		PassThroughPorts: []models.PassThroughRule{
			{Port: 443, Mode: models.PassThroughSkip},
		},
		PassThroughHosts: []models.PassThroughRule{
			{Host: "api.openai.com", Mode: models.PassThroughOff},
		},
	}, dst443, integrations.HTTP) {
		t.Fatal("port skip paired with PassThroughHosts off rule must not match as unconditional")
	}
	dst8080 := stubRemoteConn{remote: &net.TCPAddr{IP: net.IPv4(10, 0, 0, 5), Port: 8080}}
	if connIsUnconditionalPassThroughSkip(models.OutgoingOptions{
		DstCfg: &models.ConditionalDstCfg{Addr: "10.0.0.5:8080", Port: 8080},
		PassThroughPorts: []models.PassThroughRule{
			{Port: 8080, Mode: models.PassThroughSkip},
			{Port: 8080, Host: "orders.internal", Mode: models.PassThroughOff},
		},
	}, dst8080, integrations.HTTP) {
		t.Fatal("port skip paired with host off override (with ip:port DstCfg.Addr) must not match as unconditional")
	}
	if connIsUnconditionalPassThroughSkip(models.OutgoingOptions{
		DstCfg: &models.ConditionalDstCfg{Addr: "10.0.0.5:8080", Port: 8080},
		PassThroughPorts: []models.PassThroughRule{
			{Path: "/api", Mode: models.PassThroughOff},
			{Port: 8080, Mode: models.PassThroughSkip},
		},
	}, dst8080, integrations.HTTP) {
		t.Fatal("path-only off rule paired with port skip must not match as unconditional")
	}
	// Wildcard (*) host pattern in either list and host-scoped skip rules must
	// also disable unconditional whole-connection skip.
	if connIsUnconditionalPassThroughSkip(models.OutgoingOptions{
		DstCfg: &models.ConditionalDstCfg{Addr: "10.0.0.5:443", Port: 443},
		PassThroughPorts: []models.PassThroughRule{
			{Port: 443, Mode: models.PassThroughSkip},
		},
		PassThroughHosts: []models.PassThroughRule{
			{Host: "*.openai.com", Mode: models.PassThroughOff},
		},
	}, dst443, integrations.HTTP) {
		t.Fatal("wildcard host pattern in PassThroughHosts must disable unconditional port skip")
	}
	if connIsUnconditionalPassThroughSkip(models.OutgoingOptions{
		DstCfg: &models.ConditionalDstCfg{Addr: "10.0.0.5:8080", Port: 8080},
		PassThroughPorts: []models.PassThroughRule{
			{Port: 8080, Mode: models.PassThroughSkip},
			{Port: 8080, Host: "*.orders.internal", Mode: models.PassThroughOff},
		},
	}, dst8080, integrations.HTTP) {
		t.Fatal("wildcard host pattern in PassThroughPorts must disable unconditional port skip")
	}
	if connIsUnconditionalPassThroughSkip(models.OutgoingOptions{
		DstCfg: &models.ConditionalDstCfg{Addr: "otel.local:443", Port: 443},
		PassThroughPorts: []models.PassThroughRule{
			{Port: 443, Host: "otel.local", Mode: models.PassThroughSkip},
		},
	}, dst443, integrations.HTTP) {
		t.Fatal("host-scoped skip rule must not enable unconditional whole-connection skip")
	}
	// A pure built-in disable marker ({id, off}) does not disable an explicit
	// unconditional port skip rule.
	if !connIsUnconditionalPassThroughSkip(models.OutgoingOptions{
		DstCfg: &models.ConditionalDstCfg{Addr: "10.0.0.9:4317", Port: 4317},
		PassThroughPorts: []models.PassThroughRule{
			{ID: "builtin-otel-http", Mode: models.PassThroughOff},
			{Port: 4317, Mode: models.PassThroughSkip},
		},
	}, dst, integrations.HTTP) {
		t.Fatal("pure built-in disable marker should not disable unconditional port skip")
	}
	// Non-HTTP parsers do not honour PassThroughPorts and must never be muted.
	for _, pt := range []integrations.IntegrationType{integrations.POSTGRES_V3, integrations.MYSQL, integrations.MONGO_V2} {
		if connIsUnconditionalPassThroughSkip(models.OutgoingOptions{
			PassThroughPorts: []models.PassThroughRule{
				{Port: 4317, Mode: models.PassThroughSkip},
			},
		}, dst, pt) {
			t.Fatalf("non-HTTP parser %q must not match PassThroughPorts", pt)
		}
	}
	for _, pt := range []integrations.IntegrationType{integrations.HTTP, integrations.HTTP2, integrations.GRPC} {
		if !connIsUnconditionalPassThroughSkip(models.OutgoingOptions{
			PassThroughPorts: []models.PassThroughRule{
				{Port: 4317, Mode: models.PassThroughSkip},
			},
		}, dst, pt) {
			t.Fatalf("unconditional port PassThroughSkip rule should match for %q", pt)
		}
	}

	// Whole-connection skip suppresses orphan windows for the connection's life.
	spans := &syncMock.Spans{}
	sess := &supervisor.Session{Orphans: spans}
	sess.NoteWholeConnPassThroughSkip()
	if !sess.WholeConnPassThroughSkip() {
		t.Fatal("WholeConnPassThroughSkip() = false, want true")
	}
	t0 := time.Unix(2_000_060_000, 0)
	end := sess.OpenOrphanWindow(t0)
	end()
	sess.RecordOrphanWindow(t0, t0.Add(time.Second))
	sess.RecordStopCutWindow(t0, t0.Add(time.Second))
	if over, _ := spans.Overlaps(t0.Add(-time.Second), t0.Add(2*time.Second)); over {
		t.Fatal("WholeConnPassThroughSkip session recorded an orphan window")
	}

	// Per-request skipped call uses StopFromNextBytes on retirement: zero span
	// during the hung skipped call, but a later real call on the same pooled
	// connection opens an orphan window, and unread client chunks still record
	// an orphan window.
	t.Run("skipped_call_retire_uses_StopFromNextBytes_and_covers_later_real_call", func(t *testing.T) {
		poolSpans := &syncMock.Spans{}
		poolSess := &supervisor.Session{Orphans: poolSpans}
		poolSess.NoteCurrentCallSkipped()
		if poolSess.WholeConnPassThroughSkip() {
			t.Fatal("per-request skip must not set WholeConnPassThroughSkip")
		}
		if !poolSess.StoppedOnSkippedCall() {
			t.Fatal("StoppedOnSkippedCall() = false after NoteCurrentCallSkipped")
		}

		unrec := syncMock.NewUnrecordedConn(poolSess.OpenOrphanWindow, 50*time.Millisecond, 10*time.Millisecond)
		defer unrec.End()
		reads := newParserReads(unrec, poolSess.RecordOrphanWindow, func() bool { return false }, 50*time.Millisecond, zap.NewNop())
		reads.stopOnSkipped = poolSess.StoppedOnSkippedCall
		rs := &stubReadStream{through: 100}
		reads.follow(rs, func(fakeconn.Direction) int64 { return 100 })

		retireAt := time.Now().Add(-10 * time.Second)
		reads.stop(retireAt)
		reads.parserReturned(nil)
		// The hung skipped call itself must not open a span at retireAt.
		if over, _ := poolSpans.Overlaps(retireAt.Add(-time.Second), retireAt.Add(500*time.Millisecond)); over {
			t.Fatal("retiring on a hung skipped call opened an orphan window during the skipped call")
		}

		// Later, a real call arrives on the retired pooled connection: must open a span.
		laterAt := retireAt.Add(5 * time.Second)
		reads.carried(fakeconn.FromClient, laterAt, false, 200)
		unrec.End()
		if over, _ := poolSpans.Overlaps(laterAt.Add(-100*time.Millisecond), laterAt.Add(100*time.Millisecond)); !over {
			t.Fatal("later real call on retired pooled connection was not covered by an orphan window")
		}
	})

	t.Run("unread_client_chunk_after_skipped_call_still_records_orphan_window", func(t *testing.T) {
		cutSpans := &syncMock.Spans{}
		cutSess := &supervisor.Session{Orphans: cutSpans}
		cutSess.NoteCurrentCallSkipped()

		unrec := syncMock.NewUnrecordedConn(cutSess.OpenOrphanWindow, 50*time.Millisecond, 10*time.Millisecond)
		defer unrec.End()
		reads := newParserReads(unrec, cutSess.RecordOrphanWindow, func() bool { return false }, 50*time.Millisecond, zap.NewNop())
		reads.stopOnSkipped = cutSess.StoppedOnSkippedCall
		rs := &stubReadStream{through: 50}
		reads.follow(rs, func(fakeconn.Direction) int64 { return 150 })

		t1 := time.Unix(2_000_062_000, 0)
		// An unread client chunk (through=150 > read=50) was teed before retirement.
		reads.carried(fakeconn.FromClient, t1, true, 150)
		reads.stop(t1.Add(time.Second))
		reads.parserReturned(nil)
		if over, _ := cutSpans.Overlaps(t1.Add(-10*time.Millisecond), t1.Add(10*time.Millisecond)); !over {
			t.Fatal("unread client chunk after skipped call was not covered by an orphan window")
		}
	})
}
