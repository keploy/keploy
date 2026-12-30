package generic_test

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/generic"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// TestGeneric_EpochTimestampReadsAndHandshakesInTest proves two behaviors
// inside an open test:
//  1. Moved 10- and 13-digit Unix epoch timestamps in reads (JSON number, JSON
//     string, and MS-TDS bigint) remain allowed on outside-unused,
//     outside-used, and own-used recordings while changed numeric IDs stay
//     refused.
//  2. Connection handshakes with per-process or per-session values (MS-TDS
//     PreLogin THREADID and Cassandra CQL STARTUP CLIENT_ID) remain allowed
//     inside a test against outside and own-used recordings.
func TestGeneric_EpochTimestampReadsAndHandshakesInTest(t *testing.T) {
	ctx := context.Background()
	recAt := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
	liveAt := recAt.Add(time.Hour)
	recSec := recAt.Unix()
	liveSec := liveAt.Unix()
	recMs := recAt.UnixMilli()
	liveMs := liveAt.UnixMilli()

	mkStr := func(name, req, resp string, at time.Time, lt models.Lifetime) *models.Mock {
		return &models.Mock{
			Version: models.GetVersion(),
			Name:    name,
			Kind:    models.GENERIC,
			Spec: models.MockSpec{
				ReqTimestampMock: at,
				ResTimestampMock: at.Add(time.Millisecond),
				GenericRequests: []models.Payload{{
					Origin:  models.FromClient,
					Message: []models.OutputBinary{{Type: models.String, Data: req}},
				}},
				GenericResponses: []models.Payload{{
					Origin:  models.FromServer,
					Message: []models.OutputBinary{{Type: models.String, Data: resp}},
				}},
			},
			TestModeInfo: models.TestModeInfo{
				IsFiltered: lt == models.LifetimePerTest,
				Lifetime:   lt,
			},
		}
	}

	mkBin := func(name string, req, resp []byte, at time.Time, lt models.Lifetime) *models.Mock {
		return &models.Mock{
			Version: models.GetVersion(),
			Name:    name,
			Kind:    models.GENERIC,
			Spec: models.MockSpec{
				ReqTimestampMock: at,
				ResTimestampMock: at.Add(time.Millisecond),
				GenericRequests: []models.Payload{{
					Origin:  models.FromClient,
					Message: []models.OutputBinary{{Type: "binary", Data: base64.StdEncoding.EncodeToString(req)}},
				}},
				GenericResponses: []models.Payload{{
					Origin:  models.FromServer,
					Message: []models.OutputBinary{{Type: "binary", Data: base64.StdEncoding.EncodeToString(resp)}},
				}},
			},
			TestModeInfo: models.TestModeInfo{
				IsFiltered: lt == models.LifetimePerTest,
				Lifetime:   lt,
			},
		}
	}

	setupInTest := func(t *testing.T, own, bg []*models.Mock) *proxy.MockManager {
		t.Helper()
		t.Setenv("KEPLOY_PROVEN", "1")
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		allRec := append(append([]*models.Mock(nil), own...), bg...)
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, m := range allRec {
				cp := m.DeepCopy()
				if !visit(cp.Name, func() (*models.Mock, error) { return cp, nil }) {
					break
				}
			}
			return nil
		})
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveAt, true })
		mm.SetMocksWithWindow(own, bg, models.BaseTime, recAt.Add(2*time.Hour))
		bgNames := make([]string, 0, len(bg))
		for _, m := range bg {
			bgNames = append(bgNames, m.Name)
		}
		if len(bgNames) > 0 {
			mm.ServeExactBackground(models.RecordedWithS12Routing, bgNames, nil)
		}
		mm.ServeExactTest("test-1", own)
		ks := dynamicval.NewKnownSet()
		ks.Freeze()
		mm.SetInboundOrigin(ks, false)
		return mm
	}

	mkTDSBigIntSelect := func(epoch int64) []byte {
		body := mkCand2RPCProcHeader(10) // sp_executesql
		body = append(body, mkCand2RPCNVarCharParam("SELECT TOP 1 id FROM jobs WHERE run_at <= @p1")...)
		body = append(body, mkCand2RPCNVarCharParam("@p1 bigint")...)
		body = append(body, 0x00, 0x00, 0x26, 0x08, 0x08) // unnamed, status=0, INTN(8), len=8
		body = binary.LittleEndian.AppendUint64(body, uint64(epoch))
		return mkCand2TDSMultiPacket(0x03, body, 4096)
	}

	mkTDSPreLogin := func(threadID uint32) []byte {
		// PreLogin (0x12) with VERSION (0x00), ENCRYPTION (0x01), THREADID (0x03), terminator (0xFF).
		const optHdrLen = 5*3 + 1 // 16 bytes
		var payload []byte
		// VERSION: offset 16, len 6
		payload = append(payload, 0x00, 0x00, optHdrLen, 0x00, 0x06)
		// ENCRYPTION: offset 22, len 1
		payload = append(payload, 0x01, 0x00, optHdrLen+6, 0x00, 0x01)
		// THREADID: offset 23, len 4
		payload = append(payload, 0x03, 0x00, optHdrLen+7, 0x00, 0x04)
		// TERMINATOR
		payload = append(payload, 0xFF)
		// VERSION bytes (6) + ENCRYPTION (1) + THREADID (4)
		payload = append(payload, 0x0f, 0x00, 0x07, 0xd0, 0x00, 0x00)
		payload = append(payload, 0x02) // ENCRYPT_NOT_SUP
		payload = binary.LittleEndian.AppendUint32(payload, threadID)
		hdr := make([]byte, 8)
		hdr[0] = 0x12
		hdr[1] = 0x01 // EOM
		binary.BigEndian.PutUint16(hdr[2:4], uint16(8+len(payload)))
		hdr[6] = 1
		return append(hdr, payload...)
	}

	mkCQLStartup := func(clientID string) []byte {
		// CQL v4 STARTUP (opcode 0x01) with string map {"CQL_VERSION":"3.0.0","CLIENT_ID":clientID}.
		appendCQLStr := func(dst []byte, s string) []byte {
			dst = binary.BigEndian.AppendUint16(dst, uint16(len(s)))
			return append(dst, s...)
		}
		var body []byte
		body = binary.BigEndian.AppendUint16(body, 2) // 2 entries
		body = appendCQLStr(body, "CQL_VERSION")
		body = appendCQLStr(body, "3.0.0")
		body = appendCQLStr(body, "CLIENT_ID")
		body = appendCQLStr(body, clientID)
		hdr := make([]byte, 9)
		hdr[0] = 0x04 // CQL v4 request
		hdr[4] = 0x01 // STARTUP
		binary.BigEndian.PutUint32(hdr[5:9], uint32(len(body)))
		return append(hdr, body...)
	}

	epochShapes := []struct {
		name    string
		isBin   bool
		recReq  []byte
		liveReq []byte
	}{
		{
			name:    "json_num_10digit_sec",
			recReq:  []byte(fmt.Sprintf(`{"op":"poll","since":%d}`, recSec)),
			liveReq: []byte(fmt.Sprintf(`{"op":"poll","since":%d}`, liveSec)),
		},
		{
			name:    "json_num_13digit_ms",
			recReq:  []byte(fmt.Sprintf(`{"op":"poll","since_ms":%d}`, recMs)),
			liveReq: []byte(fmt.Sprintf(`{"op":"poll","since_ms":%d}`, liveMs)),
		},
		{
			name:    "json_str_10digit_sec",
			recReq:  []byte(fmt.Sprintf(`{"op":"poll","since":"%d"}`, recSec)),
			liveReq: []byte(fmt.Sprintf(`{"op":"poll","since":"%d"}`, liveSec)),
		},
		{
			name:    "json_str_13digit_ms",
			recReq:  []byte(fmt.Sprintf(`{"op":"poll","since_ms":"%d"}`, recMs)),
			liveReq: []byte(fmt.Sprintf(`{"op":"poll","since_ms":"%d"}`, liveMs)),
		},
		{
			name:    "tds_bigint_10digit_sec",
			isBin:   true,
			recReq:  mkTDSBigIntSelect(recSec),
			liveReq: mkTDSBigIntSelect(liveSec),
		},
		{
			name:    "tds_bigint_13digit_ms",
			isBin:   true,
			recReq:  mkTDSBigIntSelect(recMs),
			liveReq: mkTDSBigIntSelect(liveMs),
		},
	}

	for _, tc := range epochShapes {
		t.Run("epoch_outside_unused_and_used_"+tc.name, func(t *testing.T) {
			var mBg *models.Mock
			if tc.isBin {
				mBg = mkBin("bg-ep-"+tc.name, tc.recReq, []byte("EP-OK"), recAt, models.LifetimeSession)
			} else {
				mBg = mkStr("bg-ep-"+tc.name, string(tc.recReq), `{"jobs":[]}`, recAt, models.LifetimeSession)
			}
			mm := setupInTest(t, nil, []*models.Mock{mBg})
			// Call 1: outside UNUSED recording with moved epoch MUST serve.
			if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{tc.liveReq}, mm); err != nil || !ok || len(resp) == 0 {
				t.Fatalf("%s outside unused moved epoch MUST serve: ok=%v resp=%+v err=%v", tc.name, ok, resp, err)
			}
			// Call 2: outside USED recording with moved epoch MUST serve.
			if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{tc.liveReq}, mm); err != nil || !ok || len(resp) == 0 {
				t.Fatalf("%s outside used moved epoch MUST serve: ok=%v resp=%+v err=%v", tc.name, ok, resp, err)
			}
		})

		t.Run("epoch_own_used_"+tc.name, func(t *testing.T) {
			var mOwn *models.Mock
			if tc.isBin {
				mOwn = mkBin("own-ep-"+tc.name, tc.recReq, []byte("OWN-EP-OK"), recAt, models.LifetimePerTest)
			} else {
				mOwn = mkStr("own-ep-"+tc.name, string(tc.recReq), `{"jobs":[]}`, recAt, models.LifetimePerTest)
			}
			mm := setupInTest(t, []*models.Mock{mOwn}, nil)
			// Call 1 spends own recording (exact).
			if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{tc.recReq}, mm); err != nil || !ok {
				t.Fatalf("%s own exact call 1 MUST serve: ok=%v err=%v", tc.name, ok, err)
			}
			// Call 2 against own USED recording with moved epoch MUST serve.
			if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{tc.liveReq}, mm); err != nil || !ok || len(resp) == 0 {
				t.Fatalf("%s own used moved epoch MUST serve: ok=%v resp=%+v err=%v", tc.name, ok, resp, err)
			}
		})
	}

	t.Run("control_changed_numeric_id_still_refused", func(t *testing.T) {
		mBg := mkStr("bg-numid", `{"op":"read","order_id":7384920192837465}`, `{"order":"A"}`, recAt, models.LifetimeSession)
		mm := setupInTest(t, nil, []*models.Mock{mBg})
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(`{"op":"read","order_id":9182736455647382}`)}, mm); err == nil && ok {
			t.Fatalf("outside read with changed 16-digit numeric ID MUST stay refused, got resp=%+v", resp)
		}
	})

	t.Run("handshake_tds_prelogin_changed_threadid_outside_and_own_used", func(t *testing.T) {
		recPL := mkTDSPreLogin(1001)
		livePL := mkTDSPreLogin(9876)
		mBg := mkBin("bg-tds-prelogin", recPL, []byte("PRELOGIN-ACK"), recAt, models.LifetimeSession)
		mmBg := setupInTest(t, nil, []*models.Mock{mBg})
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{livePL}, mmBg); err != nil || !ok || len(resp) == 0 {
			t.Fatalf("TDS PreLogin with changed THREADID against outside recording MUST serve: ok=%v resp=%+v err=%v", ok, resp, err)
		}

		mOwn := mkBin("own-tds-prelogin", recPL, []byte("PRELOGIN-OWN"), recAt, models.LifetimePerTest)
		mmOwn := setupInTest(t, []*models.Mock{mOwn}, nil)
		if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{recPL}, mmOwn); err != nil || !ok {
			t.Fatalf("TDS PreLogin exact call 1 MUST serve: ok=%v err=%v", ok, err)
		}
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{livePL}, mmOwn); err != nil || !ok || len(resp) == 0 {
			t.Fatalf("TDS PreLogin with changed THREADID against own-used recording MUST serve: ok=%v resp=%+v err=%v", ok, resp, err)
		}
	})

	t.Run("handshake_cql_startup_changed_client_id_outside_and_own_used", func(t *testing.T) {
		recST := mkCQLStartup("f47ac10b-58cc-4372-a567-0e02b2c3d479")
		liveST := mkCQLStartup("9b1deb4d-3b7d-4bad-9bdd-2b0d7b3dcb6d")
		mBg := mkBin("bg-cql-startup", recST, []byte("CQL-READY"), recAt, models.LifetimeSession)
		mmBg := setupInTest(t, nil, []*models.Mock{mBg})
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveST}, mmBg); err != nil || !ok || len(resp) == 0 {
			t.Fatalf("CQL STARTUP with changed CLIENT_ID against outside recording MUST serve: ok=%v resp=%+v err=%v", ok, resp, err)
		}

		mOwn := mkBin("own-cql-startup", recST, []byte("CQL-READY-OWN"), recAt, models.LifetimePerTest)
		mmOwn := setupInTest(t, []*models.Mock{mOwn}, nil)
		if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{recST}, mmOwn); err != nil || !ok {
			t.Fatalf("CQL STARTUP exact call 1 MUST serve: ok=%v err=%v", ok, err)
		}
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveST}, mmOwn); err != nil || !ok || len(resp) == 0 {
			t.Fatalf("CQL STARTUP with changed CLIENT_ID against own-used recording MUST serve: ok=%v resp=%+v err=%v", ok, resp, err)
		}
	})
}
