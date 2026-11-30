package starts

import (
	"sync"

	"go.keploy.io/server/v3/pkg/models"
)

// THE TIME ZONE OF THE PROCESS THAT MADE A RECORDED CALL.
//
// Each recorded connection notes the IANA time zone of the application process
// (or container) that opened it (Zone), read from the process itself
// (learn.ProcZones / containerkey.ConnZone), and forgets it once the
// connection's parsers finish (ForgetZone). A mock is stamped (StampZone) as
// its parser hands it over (SyncMockManager.AddMock) and again as it is
// streamed (Stamp), carrying the zone transiently on models.Origin.Timezone
// (never persisted to mock files). Connections whose process zone was
// unreadable or controlled by a JVM -Duser.timezone= property note nothing,
// leaving Origin.Timezone empty so `keploy mock record` fails closed.

// keptClosedZones bounds how many closed connections the registry keeps the
// time zone of, for mocks stamped after their connection closed.
const keptClosedZones = 4096

type zones struct {
	mu     sync.Mutex
	byConn map[string]string
	closed []string
}

// Zone notes that connection conn (the connection ID its mocks carry) came
// from a process running in the IANA time zone tz. An empty conn or tz notes
// nothing (leaving mocks from that connection with an unknown zone).
func (r *Registry) Zone(conn, tz string) {
	if conn == "" || tz == "" {
		return
	}
	z := &r.zone
	z.mu.Lock()
	defer z.mu.Unlock()
	if z.byConn == nil {
		z.byConn = map[string]string{}
	}
	_, known := z.byConn[conn]
	z.byConn[conn] = tz
	if known {
		for i, c := range z.closed {
			if c == conn {
				z.closed = append(z.closed[:i], z.closed[i+1:]...)
				break
			}
		}
	}
}

// ForgetZone closes connection conn: its time zone is kept for a mock stamped
// after, among the last keptClosedZones connections closed.
func (r *Registry) ForgetZone(conn string) {
	z := &r.zone
	z.mu.Lock()
	defer z.mu.Unlock()
	if _, ok := z.byConn[conn]; !ok {
		return
	}
	z.closed = append(z.closed, conn)
	if len(z.closed) > keptClosedZones {
		delete(z.byConn, z.closed[0])
		z.closed = z.closed[1:]
	}
}

// StampZone gives m, a recorded mock, the IANA time zone of the process that
// made its connection (models.Origin.Timezone), unless m already carries one.
// Origin is replaced whole, never mutated in place: ShallowCopy may share it.
func (r *Registry) StampZone(m *models.Mock) {
	if m == nil || (m.Origin != nil && m.Origin.Timezone != "") {
		return
	}
	id := m.ConnectionID
	if id == "" && m.Spec.Metadata != nil {
		id = m.Spec.Metadata["connID"]
	}
	if id == "" {
		return
	}
	z := &r.zone
	z.mu.Lock()
	tz := z.byConn[id]
	z.mu.Unlock()
	if tz == "" {
		return
	}
	var o models.Origin
	if m.Origin != nil {
		o = *m.Origin
	}
	o.Timezone = tz
	m.Origin = &o
}

func (r *Registry) resetZones() {
	z := &r.zone
	z.mu.Lock()
	defer z.mu.Unlock()
	z.byConn, z.closed = nil, nil
}
