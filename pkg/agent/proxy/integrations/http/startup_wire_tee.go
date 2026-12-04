package http

import (
	"crypto/sha256"
	"encoding/hex"
	"hash"
	"net"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/models"
)

// startupWireDigestMinBytes omits SHA-256 digests for responses smaller than
// 1 KiB to avoid creating a confirmation oracle for short tokens, OTPs, or
// auth responses. Byte lengths are always logged.
const startupWireDigestMinBytes int64 = 1024

// startupWireTee wraps clientConn.Write for a single startup HTTP/1 response
// so the actual wire bytes delivered to the application (post correlation
// rendering, header rewriting, and Content-Encoding compression) are counted
// — and hashed when DEBUG wire digests are enabled — including partial writes
// before a client reset.
type startupWireTee struct {
	net.Conn
	tracker integrations.StartupServeTracker
	name    string
	kind    string
	phase   string
	h       hash.Hash
	written int64
	done    bool
}

// beginStartupWireTee tees the wire response for stub when db implements
// integrations.StartupServeTracker and stub is a startup serve observed in
// this staging epoch (SHA-256 wire hashing is gated by StartupWireDigestOpt so
// INFO-level runs and already-sealed DEBUG mocks skip hashing while still
// tracking byte count and write completion). When not tracked (non-startup
// mock or logging disabled), returns (nil, conn) with zero allocations.
// Callers must call finish(complete) once the write finishes or fails.
func beginStartupWireTee(db integrations.MockMemDb, conn net.Conn, stub *models.Mock) (*startupWireTee, net.Conn) {
	if db == nil || stub == nil || stub.Name == "" {
		return nil, conn
	}
	tracker, ok := db.(integrations.StartupServeTracker)
	if !ok {
		return nil, conn
	}
	phase, shouldLog := tracker.ClaimStartupWireLog(stub.Name)
	if !shouldLog {
		return nil, conn
	}
	kind := string(stub.Kind)
	if kind == "" {
		kind = string(models.HTTP)
	}
	wantDigest := true
	if opt, ok := db.(integrations.StartupWireDigestOpt); ok {
		wantDigest = opt.WantStartupWireDigest(stub.Name)
	}
	var h hash.Hash
	if wantDigest {
		h = sha256.New()
	}
	tee := &startupWireTee{
		Conn:    conn,
		tracker: tracker,
		name:    stub.Name,
		kind:    kind,
		phase:   phase,
		h:       h,
	}
	return tee, tee
}

func (t *startupWireTee) Write(p []byte) (int, error) {
	n, err := t.Conn.Write(p)
	if n > 0 {
		if t.h != nil {
			_, _ = t.h.Write(p[:n])
		}
		t.written += int64(n)
	}
	return n, err
}

func (t *startupWireTee) finish(complete bool) {
	if t == nil || t.done {
		return
	}
	t.done = true
	var digest string
	if t.h != nil && t.written >= startupWireDigestMinBytes {
		var sum [sha256.Size]byte
		t.h.Sum(sum[:0])
		digest = "sha256:" + hex.EncodeToString(sum[:])
	}
	t.tracker.LogStartupWireServed(t.name, t.kind, t.phase, t.written, digest, complete)
}
