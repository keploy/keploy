package generic

import (
	"fmt"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/fakeconn"
	"go.keploy.io/server/v3/pkg/models"
)

// TestGenericRecorder_NeverEmitsEmptyMock drives the v2 Generic recorder over
// long-lived request/response streams, client-only streams, and
// subscribe-then-push streams, verifying that no emitted Generic mock ever has
// an empty request or response payload list.
func TestGenericRecorder_NeverEmitsEmptyMock(t *testing.T) {
	t.Run("long-lived connection: first exchange session, the rest perTest, none empty", func(t *testing.T) {
		const n = 12
		r := startRecordingUnder(t, nil, false, false)
		for i := 0; i < n; i++ {
			at := time.Unix(int64(5000+10*i), 0)
			r.putAtRest(fakeconn.Chunk{Dir: fakeconn.FromClient, Bytes: []byte(fmt.Sprintf("REQ-%03d", i)), ReadAt: at})
			r.putAtRest(fakeconn.Chunk{Dir: fakeconn.FromDest, Bytes: []byte(fmt.Sprintf("RESP-%03d", i)), WrittenAt: at.Add(time.Second)})
		}
		run := r.end()
		if !run.returned {
			t.Fatal("the parser did not return once both streams ended")
		}
		if len(run.recorded) != n {
			t.Fatalf("recorded %d mocks, want %d", len(run.recorded), n)
		}
		for i, m := range run.recorded {
			if m.Kind != models.GENERIC {
				t.Fatalf("mock %d kind %q, want Generic", i, m.Kind)
			}
			if len(m.Spec.GenericRequests) == 0 || len(m.Spec.GenericResponses) == 0 {
				t.Fatalf("mock %d is empty (requests=%d responses=%d)",
					i, len(m.Spec.GenericRequests), len(m.Spec.GenericResponses))
			}
			if got := m.Spec.Metadata["type"]; got != "config" {
				t.Fatalf("mock %d type %q, want config", i, got)
			}
			want := models.MetadataLifetimePerTest
			if i == 0 {
				want = models.MetadataLifetimeSession
			}
			if got := m.Spec.Metadata[models.MetadataLifetimeKey]; got != want {
				t.Fatalf("mock %d lifetime %q, want %q", i, got, want)
			}
			if m.Spec.ReqTimestampMock.IsZero() {
				t.Fatalf("mock %d has no request timestamp", i)
			}
		}
	})

	t.Run("client writes, server never answers: no mock emitted", func(t *testing.T) {
		r := startRecordingUnder(t, nil, false, false)
		for i := 0; i < 5; i++ {
			r.putAtRest(fakeconn.Chunk{Dir: fakeconn.FromClient, Bytes: []byte(fmt.Sprintf("PING-%d", i)), ReadAt: time.Unix(int64(6000+i), 0)})
		}
		run := r.end()
		if !run.returned {
			t.Fatal("the parser did not return once both streams ended")
		}
		for i, m := range run.recorded {
			if len(m.Spec.GenericRequests) == 0 || len(m.Spec.GenericResponses) == 0 {
				t.Fatalf("mock %d is empty (requests=%d responses=%d)", i, len(m.Spec.GenericRequests), len(m.Spec.GenericResponses))
			}
		}
		if len(run.recorded) != 0 {
			t.Fatalf("recorded %d mocks for a connection with no answer, want 0", len(run.recorded))
		}
	})

	t.Run("server pushes after initial subscribe: no empty mock", func(t *testing.T) {
		r := startRecordingUnder(t, nil, false, false)
		r.putAtRest(fakeconn.Chunk{Dir: fakeconn.FromClient, Bytes: []byte("SUB"), ReadAt: time.Unix(7000, 0)})
		for i := 0; i < 5; i++ {
			r.putAtRest(fakeconn.Chunk{Dir: fakeconn.FromDest, Bytes: []byte(fmt.Sprintf("PUSH-%d", i)), WrittenAt: time.Unix(int64(7001+i), 0)})
		}
		run := r.end()
		if !run.returned {
			t.Fatal("the parser did not return once both streams ended")
		}
		for i, m := range run.recorded {
			if len(m.Spec.GenericRequests) == 0 || len(m.Spec.GenericResponses) == 0 {
				t.Fatalf("mock %d is empty (requests=%d responses=%d)", i, len(m.Spec.GenericRequests), len(m.Spec.GenericResponses))
			}
		}
	})
}

// TestRecordedAsState_GenericPerTestIsNotState verifies that RecordedAsState
// honors the Generic recorder's stated lifetime (session/connection => state,
// perTest => not state) even though Generic exchanges keep type="config", while
// DeriveLifetime continues to derive Generic config mocks as LifetimeSession.
func TestRecordedAsState_GenericPerTestIsNotState(t *testing.T) {
	mk := func(typ, stated string) *models.Mock {
		md := map[string]string{"destAddr": "10.0.0.9:19420"}
		if typ != "" {
			md["type"] = typ
		}
		if stated != "" {
			md[models.MetadataLifetimeKey] = stated
		}
		return &models.Mock{Kind: models.GENERIC, Spec: models.MockSpec{Metadata: md}}
	}

	pre := mk("config", models.MetadataLifetimeSession)
	conn := mk("config", models.MetadataLifetimeConnection)
	later := mk("config", models.MetadataLifetimePerTest)
	legacyConfig := mk("config", "")

	if !pre.RecordedAsState() {
		t.Errorf("Generic preamble (stated session) RecordedAsState = false, want true")
	}
	if !conn.RecordedAsState() {
		t.Errorf("Generic connection-scoped exchange RecordedAsState = false, want true")
	}
	if later.RecordedAsState() {
		t.Errorf("Generic per-test exchange (stated perTest) RecordedAsState = true, want false")
	}
	if !legacyConfig.RecordedAsState() {
		t.Errorf("legacy Generic config mock without stated lifetime RecordedAsState = false, want true")
	}

	// Serving behavior (DeriveLifetime) stays unchanged: Generic config mocks
	// continue to derive LifetimeSession when the proven switch is off.
	laterCopy := mk("config", models.MetadataLifetimePerTest)
	laterCopy.DeriveLifetime()
	if laterCopy.TestModeInfo.Lifetime != models.LifetimeSession {
		t.Errorf("Generic perTest config mock DeriveLifetime = %v, want LifetimeSession", laterCopy.TestModeInfo.Lifetime)
	}
}
