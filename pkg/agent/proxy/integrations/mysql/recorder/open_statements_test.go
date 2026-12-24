package recorder

import (
	"context"
	"fmt"
	"testing"
	"time"

	connphase "go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/wire/phase/conn"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.uber.org/zap"
)

// openStatementsOnOneConn is more open prepared statements than MySQL's
// default max_prepared_stmt_count (16,382): Connector/J with
// useServerPrepStmts=true, cachePrepStmts=true and prepStmtCacheSize=20000
// against a server with a raised limit, or TiDB, which has none.
const openStatementsOnOneConn = 20000

// TestRecordV2_TwentyThousandOpenStatementsAllRecorded: a connection that
// prepares 20,000 statements and closes none, then executes the first and
// the last, gets every exchange recorded, and both EXECUTEs carry the query
// they were prepared with. No statement the client has not closed may be
// forgotten: the EXECUTE of a forgotten one cannot be decoded and its
// exchange would be left out of the recording.
func TestRecordV2_TwentyThousandOpenStatementsAllRecorded(t *testing.T) {
	t.Parallel()
	h := newV2Harness(t)
	h.logger = zap.NewNop()
	h.sess.Logger = h.logger
	base := time.Date(2026, 12, 25, 1, 0, 0, 0, time.UTC)
	at := func(i int) time.Time { return base.Add(time.Duration(i) * time.Microsecond) }

	handshakeBuf := cannedHandshakeV10(t)
	greeting, err := connphase.DecodeHandshakeV10(context.Background(), zap.NewNop(), handshakeBuf[4:])
	if err != nil {
		t.Fatalf("decode handshake v10: %v", err)
	}
	okFirst := cannedOK(t, 1, greeting.CapabilityFlags)
	okLast := cannedOK(t, 1, greeting.CapabilityFlags)
	query := func(i int) string { return fmt.Sprintf("SELECT %d FROM t WHERE id = 1", i) }

	leftOut := &orphanSpans{}
	h.sess.Orphans = leftOut

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- recordV2NoPanic(t, ctx, h.logger, h.sess) }()

	go func() {
		n := 0
		h.pushDest(handshakeBuf, at(n))
		n++
		h.pushClient(cannedHandshakeResponse41(t, 1, false), at(n))
		n++
		h.pushDest(cannedOK(t, 2, greeting.CapabilityFlags), at(n))
		n++
		for i := 1; i <= openStatementsOnOneConn; i++ {
			h.pushClient(prepareCmd(0, query(i)), at(n))
			n++
			h.pushDest(prepareOkShort(1, uint32(i)), at(n))
			n++
		}
		h.pushClient(stmtExecuteCommand(0, 1), at(n))
		n++
		h.pushDest(okFirst, at(n))
		n++
		h.pushClient(stmtExecuteCommand(0, openStatementsOnOneConn), at(n))
		n++
		h.pushDest(okLast, at(n))
		h.closeStreams()
	}()

	var mocks []*models.Mock
	var recErr error
collect:
	for {
		select {
		case m := <-h.mocks:
			mocks = append(mocks, m)
		case recErr = <-done:
			break collect
		case <-ctx.Done():
			t.Fatalf("timed out after %d mocks", len(mocks))
		}
	}
	for len(h.mocks) > 0 {
		mocks = append(mocks, <-h.mocks)
	}
	if recErr != nil {
		t.Fatalf("RecordV2: %v", recErr)
	}
	var executes []*models.Mock
	for _, m := range mocks {
		if len(m.Spec.MySQLRequests) == 0 {
			continue
		}
		if _, ok := m.Spec.MySQLRequests[0].Message.(*mysql.StmtExecutePacket); ok {
			executes = append(executes, m)
		}
	}
	// The handshake, 20,000 PREPAREs and two EXECUTEs, none left out.
	if want := 1 + openStatementsOnOneConn + 2; len(mocks) != want || leftOut.count() != 0 {
		t.Fatalf("recorded %d mocks (%d EXECUTEs), %d exchange(s) left out; want %d mocks and none left out", len(mocks), len(executes), leftOut.count(), want)
	}
	if len(executes) != 2 {
		t.Fatalf("recorded %d EXECUTEs, want 2", len(executes))
	}
	for i, want := range []string{query(1), query(openStatementsOnOneConn)} {
		if got := executes[i].Spec.MySQLRequests[0].StoredQuery(); got != want {
			t.Fatalf("EXECUTE %d recorded with query %q, want %q", i+1, got, want)
		}
	}
}
