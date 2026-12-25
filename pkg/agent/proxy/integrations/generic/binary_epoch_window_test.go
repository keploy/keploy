package generic

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// TestBinaryEpochWindowFixedClockGuards verifies with a pinned clock
// (2026-12-24 23:00 UTC, recorded 2026-12-23 23:00 UTC) that 6-letter business
// words preceded by a 0x00 0x06 length prefix (whose uint64 falls inside the
// 400-day past microsecond band) are refused across both matchBinaryEpochSpans
// and dropPairedEpochPhantomRuns, and never hijack a two-recording pick.
func TestBinaryEpochWindowFixedClockGuards(t *testing.T) {
	fixedNow := time.Date(2026, 12, 24, 23, 0, 0, 0, time.UTC)
	fixedRec := fixedNow.Add(-24 * time.Hour)

	buildCassBound := func(streamID byte, word string, ts time.Time) []byte {
		cql := "SELECT id, total FROM shop.orders WHERE status = ?"
		var body []byte
		ql := uint32(len(cql))
		body = append(body, byte(ql>>24), byte(ql>>16), byte(ql>>8), byte(ql))
		body = append(body, cql...)
		body = append(body, 0x00, 0x01, 0x21, 0x00, 0x01)
		wl := uint32(len(word))
		body = append(body, byte(wl>>24), byte(wl>>16), byte(wl>>8), byte(wl))
		body = append(body, word...)
		var tsBuf [8]byte
		binary.BigEndian.PutUint64(tsBuf[:], uint64(ts.UnixMicro()))
		body = append(body, tsBuf[:]...)
		hdr := []byte{0x04, 0x00, 0x00, streamID, 0x07}
		bLen := uint32(len(body))
		hdr = append(hdr, byte(bLen>>24), byte(bLen>>16), byte(bLen>>8), byte(bLen))
		return append(hdr, body...)
	}

	ctx := context.Background()
	cases := []struct {
		name       string
		w1         string
		w2         string
		recStream  byte
		liveStream byte
		recAt      time.Time
	}{
		{"FAILED_vs_PAUSED_eq_stream", "FAILED", "PAUSED", 1, 1, fixedRec},
		{"FAILED_vs_PAUSED_diff_stream", "FAILED", "PAUSED", 1, 0, fixedRec},
		{"active_vs_banned_eq_stream", "active", "banned", 1, 1, fixedRec},
		{"active_vs_banned_diff_stream", "active", "banned", 1, 0, fixedRec},
		{"import_vs_impose_24h", "import", "impose", 1, 1, fixedRec},
		{"status_vs_static_1s", "status", "static", 1, 1, fixedNow.Add(-time.Second)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			recRaw := buildCassBound(tc.recStream, tc.w1, tc.recAt)
			liveRaw := buildCassBound(tc.liveStream, tc.w2, fixedNow)
			recPrep := prepareGenericPayload(recRaw, false)
			livePrep := prepareGenericPayload(liveRaw, true)
			opts := dynamicval.Options{
				Now:        fixedNow,
				RecordedAt: tc.recAt,
			}
			work := 0
			res := matchGenericDynamicPreparedWithArraysNoise(ctx, recPrep, livePrep, opts, nil, genericDynamicScopeKey{}, false, true, nil, &work)
			if res.matched {
				t.Fatalf("%s: 0x0006 + %q vs %q MUST refuse under fixed clock, got matched=%v unclear=%v", tc.name, tc.w1, tc.w2, res.matched, res.anyUnclear)
			}
		})
	}

	// Non-word printable ASCII 6-byte codes ("FAILED" vs "P12345", "EU-100" vs
	// "US-100", "P12345" vs "Q12345", "V1.0.0" vs "W1.0.0") and 4-byte unit-1
	// codes ("id_1" vs "jp_1") MUST be rejected by isBinaryEpochWindowValid and
	// MUST NEVER be accepted as AppMade by matchBinaryEpochSpans.
	for _, pair := range []struct {
		name string
		w1   string
		w2   string
	}{
		{"FAILED_vs_P12345", "FAILED", "P12345"},
		{"EU100_vs_US100", "EU-100", "US-100"},
		{"P12345_vs_Q12345", "P12345", "Q12345"},
		{"V100_vs_W100", "V1.0.0", "W1.0.0"},
	} {
		t.Run("not_appmade_epoch_"+pair.name, func(t *testing.T) {
			recWin := append([]byte{0x00, 0x06}, []byte(pair.w1)...)
			liveWin := append([]byte{0x00, 0x06}, []byte(pair.w2)...)
			opts := dynamicval.Options{Now: fixedNow, RecordedAt: fixedRec}
			if _, _, ok := isBinaryEpochWindowValid(recWin, liveWin, true, opts); ok {
				t.Fatalf("%s: 0x0006 + printable ASCII code MUST NOT validate as binary epoch window", pair.name)
			}
			recRaw := buildCassBound(1, pair.w1, fixedRec)
			liveRaw := buildCassBound(1, pair.w2, fixedNow)
			recPrep := prepareGenericPayload(recRaw, false)
			livePrep := prepareGenericPayload(liveRaw, true)
			work := 0
			res := matchGenericDynamicPreparedWithArraysNoise(ctx, recPrep, livePrep, opts, nil, genericDynamicScopeKey{}, false, true, nil, &work)
			if res.matched && !res.anyUnclear {
				t.Fatalf("%s: equal-stream 0x0006 + code MUST NOT silently serve as AppMade", pair.name)
			}
		})
	}
	t.Run("not_appmade_epoch_unit1_4byte_code", func(t *testing.T) {
		recWin := append([]byte{0x00, 0x00, 0x00, 0x00}, []byte("id_1")...)
		liveWin := append([]byte{0x00, 0x00, 0x00, 0x00}, []byte("jp_1")...)
		opts := dynamicval.Options{Now: fixedNow, RecordedAt: fixedRec}
		if _, _, ok := isBinaryEpochWindowValid(recWin, liveWin, true, opts); ok {
			t.Fatalf("0x00000000 + 4-byte ASCII code MUST NOT validate as binary epoch window")
		}
	})

	t.Run("two_recording_FAILED_and_PAUSED_picks_PAUSED", func(t *testing.T) {
		recFailed := buildCassBound(1, "FAILED", fixedRec)
		recPaused := buildCassBound(2, "PAUSED", fixedRec.Add(time.Second))
		livePaused := buildCassBound(0, "PAUSED", fixedNow)
		mFailed := &models.Mock{
			Name: "cass-failed",
			Kind: models.GENERIC,
			Spec: models.MockSpec{
				ReqTimestampMock: fixedRec,
				GenericRequests:  []models.Payload{{Origin: models.FromClient, Message: []models.OutputBinary{{Type: "binary", Data: base64.StdEncoding.EncodeToString(recFailed)}}}},
				GenericResponses: []models.Payload{{Origin: models.FromServer, Message: []models.OutputBinary{{Type: "binary", Data: base64.StdEncoding.EncodeToString([]byte("rows-failed"))}}}},
			},
		}
		mPaused := &models.Mock{
			Name: "cass-paused",
			Kind: models.GENERIC,
			Spec: models.MockSpec{
				ReqTimestampMock: fixedRec.Add(time.Second),
				GenericRequests:  []models.Payload{{Origin: models.FromClient, Message: []models.OutputBinary{{Type: "binary", Data: base64.StdEncoding.EncodeToString(recPaused)}}}},
				GenericResponses: []models.Payload{{Origin: models.FromServer, Message: []models.OutputBinary{{Type: "binary", Data: base64.StdEncoding.EncodeToString([]byte("rows-paused"))}}}},
			},
		}
		opts := dynamicval.Options{Now: fixedNow}
		out := findDynamicValMatchOutcomeInternal(ctx, []*models.Mock{mFailed, mPaused}, [][]byte{livePaused}, nil, opts, zap.NewNop(), false, true)
		if out.index != 1 {
			t.Fatalf("expected PAUSED recording (index 1), got index=%d", out.index)
		}
	})

	t.Run("two_recording_FAILED_and_P12345_picks_P12345", func(t *testing.T) {
		recFailed := buildCassBound(1, "FAILED", fixedRec)
		recCode := buildCassBound(2, "P12345", fixedRec.Add(time.Second))
		liveCode := buildCassBound(0, "P12345", fixedNow)
		mFailed := &models.Mock{
			Name: "cass-failed",
			Kind: models.GENERIC,
			Spec: models.MockSpec{
				ReqTimestampMock: fixedRec,
				GenericRequests:  []models.Payload{{Origin: models.FromClient, Message: []models.OutputBinary{{Type: "binary", Data: base64.StdEncoding.EncodeToString(recFailed)}}}},
				GenericResponses: []models.Payload{{Origin: models.FromServer, Message: []models.OutputBinary{{Type: "binary", Data: base64.StdEncoding.EncodeToString([]byte("rows-failed"))}}}},
			},
		}
		mCode := &models.Mock{
			Name: "cass-p12345",
			Kind: models.GENERIC,
			Spec: models.MockSpec{
				ReqTimestampMock: fixedRec.Add(time.Second),
				GenericRequests:  []models.Payload{{Origin: models.FromClient, Message: []models.OutputBinary{{Type: "binary", Data: base64.StdEncoding.EncodeToString(recCode)}}}},
				GenericResponses: []models.Payload{{Origin: models.FromServer, Message: []models.OutputBinary{{Type: "binary", Data: base64.StdEncoding.EncodeToString([]byte("rows-p12345"))}}}},
			},
		}
		opts := dynamicval.Options{Now: fixedNow}
		out := findDynamicValMatchOutcomeInternal(ctx, []*models.Mock{mFailed, mCode}, [][]byte{liveCode}, nil, opts, zap.NewNop(), true, true)
		if out.index != 1 {
			t.Fatalf("expected P12345 recording (index 1), got index=%d", out.index)
		}
	})

	t.Run("fixed_clock_near_ascii_timestamps_still_serve", func(t *testing.T) {
		// 2026-12-24 23:18:00 UTC has printable ASCII bytes in its 8-byte us
		// timestamp; within 2h of fixedNow/fixedRec it must still serve.
		recTS := time.Date(2026, 12, 23, 23, 18, 0, 0, time.UTC)
		liveTS := time.Date(2026, 12, 24, 23, 18, 0, 0, time.UTC)
		recRaw := buildCassBound(1, "PAUSED", recTS)
		liveRaw := buildCassBound(0, "PAUSED", liveTS)
		recPrep := prepareGenericPayload(recRaw, false)
		livePrep := prepareGenericPayload(liveRaw, true)
		opts := dynamicval.Options{Now: fixedNow, RecordedAt: fixedRec}
		work := 0
		res := matchGenericDynamicPreparedWithArraysNoise(ctx, recPrep, livePrep, opts, nil, genericDynamicScopeKey{}, false, true, nil, &work)
		if !res.matched {
			t.Fatalf("real paired driver timestamps within 2h of clock MUST serve")
		}
	})
}
