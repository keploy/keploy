package proxy

import (
	"net"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/supervisor"
	syncMock "go.keploy.io/server/v3/pkg/agent/proxy/syncMock"
	"go.keploy.io/server/v3/pkg/models"
)

type stubRemoteConn struct {
	net.Conn
	remote net.Addr
}

func (c stubRemoteConn) RemoteAddr() net.Addr { return c.remote }

func TestConnIsUnconditionalPassThroughSkipAndSessionGuard(t *testing.T) {
	dst := stubRemoteConn{remote: &net.TCPAddr{IP: net.IPv4(10, 0, 0, 9), Port: 4317}}

	if connIsUnconditionalPassThroughSkip(models.OutgoingOptions{}, dst) {
		t.Fatal("empty PassThroughPorts should not match")
	}
	if connIsUnconditionalPassThroughSkip(models.OutgoingOptions{
		PassThroughPorts: []models.PassThroughRule{
			{Port: 4317, Path: "/v1/traces", Mode: models.PassThroughSkip},
		},
	}, dst) {
		t.Fatal("path-restricted rule must not match unconditionally at connection open")
	}
	if connIsUnconditionalPassThroughSkip(models.OutgoingOptions{
		PassThroughPorts: []models.PassThroughRule{
			{Port: 4317, Mode: models.PassThroughRecordOne},
		},
	}, dst) {
		t.Fatal("recordOne rule must not match as unconditional PassThroughSkip")
	}
	if !connIsUnconditionalPassThroughSkip(models.OutgoingOptions{
		PassThroughPorts: []models.PassThroughRule{
			{Port: 4317, Mode: models.PassThroughSkip},
		},
	}, dst) {
		t.Fatal("unconditional port PassThroughSkip rule should match")
	}

	// Verify Session.PassThroughOnly suppresses orphan windows until a
	// recordable call is observed, and resumes suppression once one is seen.
	spans := &syncMock.Spans{}
	sess := &supervisor.Session{Orphans: spans}
	sess.NotePassThroughSkipped()
	if !sess.PassThroughOnly() {
		t.Fatal("PassThroughOnly() = false after NotePassThroughSkipped, want true")
	}
	t0 := time.Unix(2_000_060_000, 0)
	end := sess.OpenOrphanWindow(t0)
	end()
	sess.RecordOrphanWindow(t0, t0.Add(time.Second))
	sess.RecordStopCutWindow(t0, t0.Add(time.Second))
	if over, _ := spans.Overlaps(t0.Add(-time.Second), t0.Add(2*time.Second)); over {
		t.Fatal("PassThroughOnly session recorded an orphan window")
	}

	sess.NoteRecordableCall()
	if sess.PassThroughOnly() {
		t.Fatal("PassThroughOnly() = true after NoteRecordableCall, want false")
	}
	sess.RecordOrphanWindow(t0, t0.Add(time.Second))
	if over, _ := spans.Overlaps(t0.Add(-time.Second), t0.Add(2*time.Second)); !over {
		t.Fatal("session with recordable call failed to record orphan window")
	}
}
