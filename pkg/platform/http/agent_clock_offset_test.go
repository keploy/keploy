package http

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// TestAgentClockOffsetTracksRemoteAgentSkew verifies that AgentClient reads
// X-Keploy-Agent-Clock-Ns ("<recv_ns>,<send_ns>" or "<send_ns>"), cancels
// server-side handler duration via the NTP 4-timestamp formula, applies the
// same-host deadband (0 offset on localhost even with 40ms handler work),
// ignores high-RTT poison samples, and accurately tracks ±10s remote skew.
func TestAgentClockOffsetTracksRemoteAgentSkew(t *testing.T) {
	for _, tc := range []struct {
		name       string
		skew       time.Duration
		serverWork time.Duration
		sendHeader bool
		wantSynced bool
		wantZero   bool
	}{
		{name: "no header stays unsynced", sendHeader: false, wantSynced: false},
		{name: "localhost with 40ms server work cancels to zero", skew: 0, serverWork: 40 * time.Millisecond, sendHeader: true, wantSynced: true, wantZero: true},
		{name: "agent 10s ahead with 20ms server work", skew: 10 * time.Second, serverWork: 20 * time.Millisecond, sendHeader: true, wantSynced: true},
		{name: "agent 10s behind with 20ms server work", skew: -10 * time.Second, serverWork: 20 * time.Millisecond, sendHeader: true, wantSynced: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tc.sendHeader {
					recv := time.Now().Add(tc.skew)
					if tc.serverWork > 0 {
						time.Sleep(tc.serverWork)
					}
					send := time.Now().Add(tc.skew)
					w.Header().Set(models.AgentClockHeader, strconv.FormatInt(recv.UnixNano(), 10)+","+strconv.FormatInt(send.UnixNano(), 10))
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`{"isSuccess":true}`))
			}))
			defer srv.Close()

			cfg := config.New()
			cfg.Agent.AgentURI = srv.URL
			cli := New(zap.NewNop(), nil, cfg)

			if err := cli.UpdateMockParams(context.Background(), models.MockFilterParams{}); err != nil {
				t.Fatalf("UpdateMockParams: %v", err)
			}
			off, unc, synced := cli.AgentClockOffset()
			if synced != tc.wantSynced {
				t.Fatalf("synced = %v, want %v", synced, tc.wantSynced)
			}
			if !tc.wantSynced {
				return
			}
			if unc < 0 {
				t.Fatalf("uncertainty = %v, want >= 0", unc)
			}
			if tc.wantZero {
				absOff := off
				if absOff < 0 {
					absOff = -absOff
				}
				if absOff > unc+5*time.Millisecond || unc > 25*time.Millisecond {
					t.Fatalf("localhost AgentClockOffset() = (off=%v, unc=%v), want |off|<=unc+5ms and unc<=25ms (4-timestamp formula must cancel 40ms server work)", off, unc)
				}
				// Verify small non-zero offset is NOT rounded to 0, and uncertainty = bestRTT/2.
				now := time.Now()
				smallHdr := http.Header{models.AgentClockHeader: {
					strconv.FormatInt(now.Add(15*time.Millisecond).UnixNano(), 10) + "," +
						strconv.FormatInt(now.Add(15*time.Millisecond).UnixNano(), 10),
				}}
				cliSmall := New(zap.NewNop(), nil, cfg)
				cliSmall.noteAgentClock(smallHdr, now, now.Add(80*time.Millisecond))
				gotOff, gotUnc, gotSynced := cliSmall.AgentClockOffset()
				if !gotSynced || gotOff != -25*time.Millisecond || gotUnc != 40*time.Millisecond {
					t.Fatalf("80ms RTT sample: got (off=%v, unc=%v, synced=%v), want (-25ms, 40ms, true)", gotOff, gotUnc, gotSynced)
				}
				// High-RTT poisoned sample (even with >500ms step) must not corrupt calibrated offset.
				hdr := http.Header{models.AgentClockHeader: {strconv.FormatInt(now.Add(2*time.Second).UnixNano(), 10)}}
				cli.noteAgentClock(hdr, now, now.Add(1200*time.Millisecond))
				if off2, unc2, _ := cli.AgentClockOffset(); off2 != off || unc2 != unc {
					t.Fatalf("after 1200ms high-RTT sample with >500ms step: got (%v, %v), want (%v, %v)", off2, unc2, off, unc)
				}
				// Physically invalid sample (serverWork > totalRTT from a wall-clock step)
				// must be dropped rather than locking clockBestRTT to 0.
				badHdr := http.Header{models.AgentClockHeader: {
					strconv.FormatInt(now.Add(2*time.Second).UnixNano(), 10) + "," +
						strconv.FormatInt(now.Add(2*time.Second+50*time.Millisecond).UnixNano(), 10),
				}}
				cli.noteAgentClock(badHdr, now, now.Add(10*time.Millisecond))
				if off3, unc3, _ := cli.AgentClockOffset(); off3 != off || unc3 != unc {
					t.Fatalf("after invalid serverWork>totalRTT sample: got (%v, %v), want (%v, %v)", off3, unc3, off, unc)
				}
				return
			}
			delta := off - tc.skew
			if delta < 0 {
				delta = -delta
			}
			if delta > 50*time.Millisecond {
				t.Fatalf("AgentClockOffset() = %v, want within 50ms of %v (delta=%v)", off, tc.skew, delta)
			}
		})
	}
}

func TestAgentClockOffsetSameHostBootIDZeroOffsetAndUncertainty(t *testing.T) {
	cfg := config.New()
	now := time.Now()

	t.Run("matching_boot_id_yields_zero_offset_and_zero_uncertainty", func(t *testing.T) {
		cli := New(zap.NewNop(), nil, cfg)
		cli.localBootID = func() string { return "boot-uuid-host-a" }
		hdr := http.Header{
			models.AgentBootIDHeader: {"boot-uuid-host-a"},
			models.AgentClockHeader: {
				strconv.FormatInt(now.Add(15*time.Millisecond).UnixNano(), 10) + "," +
					strconv.FormatInt(now.Add(15*time.Millisecond).UnixNano(), 10),
			},
		}
		cli.noteAgentClock(hdr, now, now.Add(80*time.Millisecond))
		off, unc, synced := cli.AgentClockOffset()
		if !synced || off != 0 || unc != 0 {
			t.Fatalf("same-host boot ID: got (off=%v, unc=%v, synced=%v), want (0, 0, true)", off, unc, synced)
		}
	})

	t.Run("different_boot_id_keeps_measured_offset_and_uncertainty", func(t *testing.T) {
		cli := New(zap.NewNop(), nil, cfg)
		cli.localBootID = func() string { return "boot-uuid-host-a" }
		hdr := http.Header{
			models.AgentBootIDHeader: {"boot-uuid-host-b"},
			models.AgentClockHeader: {
				strconv.FormatInt(now.Add(15*time.Millisecond).UnixNano(), 10) + "," +
					strconv.FormatInt(now.Add(15*time.Millisecond).UnixNano(), 10),
			},
		}
		cli.noteAgentClock(hdr, now, now.Add(80*time.Millisecond))
		off, unc, synced := cli.AgentClockOffset()
		if !synced || off != -25*time.Millisecond || unc != 40*time.Millisecond {
			t.Fatalf("different-host boot ID: got (off=%v, unc=%v, synced=%v), want (-25ms, 40ms, true)", off, unc, synced)
		}
	})

	t.Run("switching_from_same_host_to_different_host_recalibrates", func(t *testing.T) {
		cli := New(zap.NewNop(), nil, cfg)
		cli.localBootID = func() string { return "boot-uuid-host-a" }
		cli.noteAgentClock(http.Header{models.AgentBootIDHeader: {"boot-uuid-host-a"}}, now, now.Add(2*time.Millisecond))
		if off, unc, synced := cli.AgentClockOffset(); !synced || off != 0 || unc != 0 {
			t.Fatalf("initial same-host: got (%v, %v, %v), want (0, 0, true)", off, unc, synced)
		}
		remoteHdr := http.Header{
			models.AgentBootIDHeader: {"boot-uuid-host-b"},
			models.AgentClockHeader: {
				strconv.FormatInt(now.Add(15*time.Millisecond).UnixNano(), 10) + "," +
					strconv.FormatInt(now.Add(15*time.Millisecond).UnixNano(), 10),
			},
		}
		cli.noteAgentClock(remoteHdr, now, now.Add(80*time.Millisecond))
		off, unc, synced := cli.AgentClockOffset()
		if !synced || off != -25*time.Millisecond || unc != 40*time.Millisecond {
			t.Fatalf("after switch to remote host: got (%v, %v, %v), want (-25ms, 40ms, true)", off, unc, synced)
		}
	})
}
