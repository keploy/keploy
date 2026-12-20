package agent

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
)

// legacyMySQLMock is a MySQL data mock as an older recorder wrote it: tagged
// "mocks", with no stated lifetime. DeriveLifetime used to promote it to the
// session pool under the lax fallback, which is resident for the whole replay.
func legacyMySQLMock(name string, req time.Time, respBytes int) *models.Mock {
	return &models.Mock{
		Name: name,
		Kind: models.MySQL,
		Spec: models.MockSpec{
			Metadata:         map[string]string{"type": "mocks", "connID": "c1"},
			ReqTimestampMock: req,
			ResTimestampMock: req.Add(time.Millisecond),
			MySQLRequests: []mysql.Request{{PacketBundle: mysql.PacketBundle{
				Header:  &mysql.PacketInfo{Type: "COM_QUERY"},
				Message: &mysql.QueryPacket{Query: "SELECT v FROM t"},
			}}},
			MySQLResponses: []mysql.Response{{
				PacketBundle: mysql.PacketBundle{
					Header:  &mysql.PacketInfo{Type: "TextResultSet"},
					Message: &mysql.TextResultSet{},
				},
				Payload: strings.Repeat("r", respBytes),
			}},
		},
	}
}

// A legacy MySQL data mock is parked on the per-test disk store, not the
// resident session pool, so a long MySQL recording does not keep every result
// set in the agent's RAM (#4818). Its own test window still reads it back.
func TestLegacyMySQLDataMocksAreDiskBackedNotResident(t *testing.T) {
	base := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
	const n = 200

	filtered := make([]*models.Mock, 0, n)
	for i := 0; i < n; i++ {
		ts := base.Add(time.Duration(i) * time.Second)
		filtered = append(filtered, legacyMySQLMock(fmt.Sprintf("my-%03d", i), ts, 4096))
	}
	cfg := &models.Mock{
		Name: "my-handshake",
		Kind: models.MySQL,
		Spec: models.MockSpec{
			Metadata:         map[string]string{"type": "config", "connID": "c1"},
			ReqTimestampMock: base,
			ResTimestampMock: base.Add(time.Millisecond),
		},
	}

	a := strictAgent(true)
	header, dec := readHeaderAndDecoder(t, encodeStreamBody(t, filtered, []*models.Mock{cfg}))
	if err := a.StoreMocksStream(context.Background(), header, dec); err != nil {
		t.Fatalf("StoreMocksStream: %v", err)
	}
	st := loadStorage(t, a)

	if st.diskMocks == nil {
		t.Fatal("expected the per-test on-disk store")
	}
	if got := st.diskMocks.Len(); got != n {
		t.Fatalf("on-disk per-test mocks = %d, want %d", got, n)
	}
	if len(st.filtered) != 0 {
		t.Fatalf("legacy MySQL data mocks stayed resident: %v", sigs(st.filtered))
	}
	// The handshake is a session mock and keeps the unfiltered tier.
	if st.unfilteredDisk == nil || st.unfilteredDisk.Len() != 1 {
		t.Fatalf("unfiltered disk = %v, want the one handshake", st.unfilteredDisk)
	}

	// Only the window's mocks are read back, not the whole recording.
	lo, hi := base.Add(10*time.Second), base.Add(12*time.Second)
	got, err := st.diskMocks.LoadWindow(lo, hi)
	if err != nil {
		t.Fatalf("LoadWindow: %v", err)
	}
	if len(got) != 3 {
		t.Fatalf("LoadWindow(%v, %v) = %d mocks, want 3", lo, hi, len(got))
	}
	for i, m := range got {
		if want := fmt.Sprintf("my-%03d", 10+i); m.Name != want {
			t.Fatalf("window mock %d = %s, want %s", i, m.Name, want)
		}
		if len(m.Spec.MySQLResponses) != 1 {
			t.Fatalf("%s: result set not reconstructed: %d responses", m.Name, len(m.Spec.MySQLResponses))
		}
	}
}
