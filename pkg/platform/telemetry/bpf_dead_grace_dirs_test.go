//go:build linux

package telemetry

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/bpfsafety"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func TestSendTelemetrySurfacesDeadGraceDirCount(t *testing.T) {
	t.Run("nonzero_sets_meta", func(t *testing.T) {
		gotEv := make(chan models.TeleEvent, 1)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var ev models.TeleEvent
			if err := json.NewDecoder(r.Body).Decode(&ev); err != nil {
				t.Errorf("decode TeleEvent: %v", err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			select {
			case gotEv <- ev:
			default:
			}
			w.WriteHeader(http.StatusOK)
		}))
		t.Cleanup(srv.Close)

		origURL := teleURL
		teleURL = srv.URL + "/analytics"
		t.Cleanup(func() { teleURL = origURL })

		bpfsafety.SetDeadGraceDirCountForTest(t, 19)
		tel := NewTelemetry(zap.NewNop(), Options{Enabled: true, Version: "3.7.43", InstallationID: "inst-grace"})
		t.Cleanup(tel.Shutdown)
		tel.SendTelemetry("TestEvent")

		select {
		case ev := <-gotEv:
			got, ok := ev.Meta["bpf_dead_grace_dirs"].(float64)
			if !ok || int(got) != 19 {
				t.Fatalf("event.Meta[bpf_dead_grace_dirs] = %v (ok=%v), want 19", ev.Meta["bpf_dead_grace_dirs"], ok)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for telemetry event")
		}
	})

	t.Run("zero_omits_meta", func(t *testing.T) {
		gotEv := make(chan models.TeleEvent, 1)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var ev models.TeleEvent
			if err := json.NewDecoder(r.Body).Decode(&ev); err != nil {
				t.Errorf("decode TeleEvent: %v", err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			select {
			case gotEv <- ev:
			default:
			}
			w.WriteHeader(http.StatusOK)
		}))
		t.Cleanup(srv.Close)

		origURL := teleURL
		teleURL = srv.URL + "/analytics"
		t.Cleanup(func() { teleURL = origURL })

		bpfsafety.SetDeadGraceDirCountForTest(t, 0)
		tel := NewTelemetry(zap.NewNop(), Options{Enabled: true, Version: "3.7.43", InstallationID: "inst-grace"})
		t.Cleanup(tel.Shutdown)
		tel.SendTelemetry("TestEvent")

		select {
		case ev := <-gotEv:
			if v, exists := ev.Meta["bpf_dead_grace_dirs"]; exists {
				t.Fatalf("event.Meta[bpf_dead_grace_dirs] = %v when count is 0, want omitted", v)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for telemetry event")
		}
	})
}
