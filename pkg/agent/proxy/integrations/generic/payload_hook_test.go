package generic_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"regexp"
	"testing"
	"time"
	"unicode/utf16"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/generic"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func testBuildTDSRPCHookQuery(sqlText, val, ts string) []byte {
	encUTF16LE := func(s string) []byte {
		u := utf16.Encode([]rune(s))
		b := make([]byte, len(u)*2)
		for i, v := range u {
			binary.LittleEndian.PutUint16(b[i*2:], v)
		}
		return b
	}
	var p []byte
	p = binary.LittleEndian.AppendUint32(p, 22)
	p = binary.LittleEndian.AppendUint32(p, 18)
	p = binary.LittleEndian.AppendUint16(p, 0x0002)
	p = append(p, make([]byte, 12)...)
	p = append(p, 0xff, 0xff, 0x0a, 0x00, 0x00, 0x00)
	addNV := func(name, v string) {
		nb := encUTF16LE(name)
		p = append(p, byte(len(nb)/2))
		p = append(p, nb...)
		p = append(p, 0x00, 0xe7, 0x00, 0x04, 0x09, 0x04, 0xd0, 0x00, 0x34)
		vb := encUTF16LE(v)
		p = binary.LittleEndian.AppendUint16(p, uint16(len(vb)))
		p = append(p, vb...)
	}
	addNV("", sqlText)
	if ts != "" {
		addNV("", "@p1 nvarchar(64), @p2 nvarchar(64)")
		addNV("@p1", val)
		addNV("@p2", ts)
	} else {
		addNV("", "@p1 nvarchar(64)")
		addNV("@p1", val)
	}
	pkt := make([]byte, 8+len(p))
	pkt[0] = 0x03
	pkt[1] = 0x01
	binary.BigEndian.PutUint16(pkt[2:4], uint16(len(pkt)))
	pkt[6] = 0x01
	copy(pkt[8:], p)
	return pkt
}

func TestGeneric_PayloadHook_ColdCacheAndParams(t *testing.T) {
	ctx := context.Background()
	recAt := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	liveNow := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)

	mkBin := func(name string, req []byte, resp string, noise []string, lt models.Lifetime, metaLT string, at time.Time) *models.Mock {
		meta := map[string]string{}
		if metaLT != "" {
			meta[models.MetadataLifetimeKey] = metaLT
		}
		return &models.Mock{
			Version: models.GetVersion(),
			Kind:    models.GENERIC,
			Name:    name,
			Noise:   noise,
			Spec: models.MockSpec{
				Metadata:         meta,
				ReqTimestampMock: at,
				ResTimestampMock: at.Add(time.Millisecond),
				GenericRequests:  []models.Payload{{Origin: models.FromClient, Message: []models.OutputBinary{{Type: "binary", Data: base64.StdEncoding.EncodeToString(req)}}}},
				GenericResponses: []models.Payload{{Origin: models.FromServer, Message: []models.OutputBinary{{Type: models.String, Data: resp}}}},
			},
			TestModeInfo: models.TestModeInfo{
				IsFiltered: lt == models.LifetimePerTest,
				Lifetime:   lt,
			},
		}
	}

	const (
		pwLive  = "PoolLoginPass99!"
		pwNorm  = "X9kLm2PqRs7TvWxZ"
		pwOther = "OtherLoginPass0!"
		valA    = "tok_userAValue1234567890abcdefghijklmnop"
		valANrm = "tok_normAValue1234567890abcdefghijklmnop"
		valB    = "tok_userBValue9876543210zyxwvutsrqponmlk"
		valBNrm = "tok_normBValue9876543210zyxwvutsrqponmlk"
		tsRec   = "2026-12-25T10:00:00Z"
		tsLive  = "2026-12-26T10:00:00Z"
	)

	t.Run("ColdCache_Login7_T1ToT2", func(t *testing.T) {
		recLogin := mkTDSLogin7PacketForTest(1234, "host-rec", "app_a", pwNorm, "orders-svc", "sql01", "appdb")
		liveSame := mkTDSLogin7PacketForTest(5678, "host-live-long", "app_a", pwLive, "orders-svc", "sql01", "appdb")
		liveWrongPw := mkTDSLogin7PacketForTest(5679, "host-live-long", "app_a", pwOther, "orders-svc", "sql01", "appdb")
		liveDiffUser := mkTDSLogin7PacketForTest(5680, "host-live-long", "app_b", pwLive, "orders-svc", "sql01", "appdb")

		mT1 := mkBin("t1-login7", recLogin, "TDS_LOGIN_OK",
			[]string{"^" + regexp.QuoteMeta(pwNorm) + "$"},
			models.LifetimePerTest, models.MetadataLifetimePerTest, recAt)
		mT2Own := mkBin("t2-own", []byte("PING\r\n"), "PONG\r\n", nil, models.LifetimePerTest, models.MetadataLifetimePerTest, recAt.Add(time.Second))

		setupMM := func() *proxy.MockManager {
			all := []*models.Mock{mT1, mT2Own}
			mm := proxy.NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mm.Close)
			mm.SetExactMatching(true)
			mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
			mm.SetColdCacheOwners(map[string]string{mT1.Name: "T1", mT2Own.Name: "T2"}, []string{"T1", "T2"}, nil, false)
			mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
				for _, m := range all {
					cp := m.DeepCopy()
					if !visit(cp.Name, func() (*models.Mock, error) { return cp, nil }) {
						break
					}
				}
				return nil
			})
			mm.SetMocksWithWindow(nil, all, models.BaseTime, recAt.Add(time.Hour))
			mm.ServeExactTest("T2", []*models.Mock{mT2Own})
			return mm
		}

		t.Cleanup(func() { generic.SetPayloadHook(nil) })
		generic.SetPayloadHook(func(_ models.Kind, msg models.OutputBinary) (models.OutputBinary, bool) {
			raw, err := base64.StdEncoding.DecodeString(msg.Data)
			if err != nil {
				return models.OutputBinary{}, false
			}
			if bytes.Equal(raw, liveSame) {
				out := mkTDSLogin7PacketForTest(5678, "host-live-long", "app_a", pwNorm, "orders-svc", "sql01", "appdb")
				return models.OutputBinary{Type: "binary", Data: base64.StdEncoding.EncodeToString(out)}, true
			}
			if bytes.Equal(raw, liveWrongPw) {
				out := mkTDSLogin7PacketForTest(5679, "host-live-long", "app_a", "Z0zZz0ZzZz0ZzZz0", "orders-svc", "sql01", "appdb")
				return models.OutputBinary{Type: "binary", Data: base64.StdEncoding.EncodeToString(out)}, true
			}
			return models.OutputBinary{}, false
		})
		mm := setupMM()
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveSame}, mm); err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "TDS_LOGIN_OK" {
			t.Fatalf("hooked Login7 T1->T2 must serve: ok=%v resp=%+v err=%v", ok, resp, err)
		}
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveWrongPw}, mm); err == nil && ok {
			t.Fatalf("different credential T1->T2 must refuse, got %+v", resp)
		}
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveDiffUser}, mm); err == nil && ok {
			t.Fatalf("different user T1->T2 must refuse, got %+v", resp)
		}

		generic.SetPayloadHook(nil)
		mmNoHook := setupMM()
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveSame}, mmNoHook); err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "TDS_LOGIN_OK" {
			t.Fatalf("password-only noise Login7 T1->T2 must serve: ok=%v resp=%+v err=%v", ok, resp, err)
		}
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveDiffUser}, mmNoHook); err == nil && ok {
			t.Fatalf("different user Login7 T1->T2 must refuse, got %+v", resp)
		}
	})

	t.Run("ParamMatch_AAB_And_BFirst", func(t *testing.T) {
		const (
			selSQL   = "SELECT user_id FROM sessions WHERE token=@p1"
			selTSSQL = "SELECT user_id FROM sessions WHERE token=@p1 AND seen_at=@p2"
			updSQL   = "UPDATE sessions SET hits = hits + 1 WHERE token=@p1"
		)
		recSelA := testBuildTDSRPCHookQuery(selSQL, valANrm, "")
		recSelB := testBuildTDSRPCHookQuery(selSQL, valBNrm, "")
		liveSelA := testBuildTDSRPCHookQuery(selSQL, valA, "")
		liveSelB := testBuildTDSRPCHookQuery(selSQL, valB, "")

		recTSA := testBuildTDSRPCHookQuery(selTSSQL, valANrm, tsRec)
		recTSB := testBuildTDSRPCHookQuery(selTSSQL, valBNrm, tsRec)
		liveTSA := testBuildTDSRPCHookQuery(selTSSQL, valA, tsLive)
		liveTSB := testBuildTDSRPCHookQuery(selTSSQL, valB, tsLive)
		hookLiveTSA := testBuildTDSRPCHookQuery(selTSSQL, valANrm, tsLive)
		hookLiveTSB := testBuildTDSRPCHookQuery(selTSSQL, valBNrm, tsLive)

		recUpdA := testBuildTDSRPCHookQuery(updSQL, valANrm, "")
		recUpdB := testBuildTDSRPCHookQuery(updSQL, valBNrm, "")
		liveUpdA := testBuildTDSRPCHookQuery(updSQL, valA, "")
		liveUpdB := testBuildTDSRPCHookQuery(updSQL, valB, "")

		t.Cleanup(func() { generic.SetPayloadHook(nil) })
		generic.SetPayloadHook(func(_ models.Kind, msg models.OutputBinary) (models.OutputBinary, bool) {
			raw, err := base64.StdEncoding.DecodeString(msg.Data)
			if err != nil {
				return models.OutputBinary{}, false
			}
			for _, pair := range [][2][]byte{
				{liveSelA, recSelA}, {liveSelB, recSelB},
				{liveTSA, hookLiveTSA}, {liveTSB, hookLiveTSB},
				{liveUpdA, recUpdA}, {liveUpdB, recUpdB},
			} {
				if bytes.Equal(raw, pair[0]) {
					return models.OutputBinary{Type: "binary", Data: base64.StdEncoding.EncodeToString(pair[1])}, true
				}
			}
			return models.OutputBinary{}, false
		})

		runTest := func(name string, recA, recB []byte, calls [][]byte, want []string, gap bool) {
			t.Helper()
			lt, metaLT := models.LifetimePerTest, models.MetadataLifetimePerTest
			if gap {
				lt, metaLT = models.LifetimeSession, models.MetadataLifetimeSession
			}
			mA := mkBin(name+"-a", recA, "ROW_USER_A", []string{"^" + regexp.QuoteMeta(valANrm) + "$"}, lt, metaLT, recAt)
			mB := mkBin(name+"-b", recB, "ROW_USER_B", []string{"^" + regexp.QuoteMeta(valBNrm) + "$"}, lt, metaLT, recAt.Add(time.Second))
			mm := proxy.NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mm.Close)
			mm.SetExactMatching(true)
			mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
			if gap {
				mm.SetMocksWithWindow(nil, []*models.Mock{mA, mB}, models.BaseTime, recAt.Add(time.Hour))
				mm.ServeExactPool("gap-0", []string{mA.Name, mB.Name})
			} else {
				mm.SetMocksWithWindow([]*models.Mock{mA, mB}, nil, models.BaseTime, recAt.Add(time.Hour))
				mm.ServeExactTest("T1", []*models.Mock{mA, mB})
			}
			for i, call := range calls {
				ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{call}, mm)
				if want[i] == "" {
					if err == nil && ok {
						t.Fatalf("%s call %d: expected refusal, got %+v", name, i, resp)
					}
					continue
				}
				if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != want[i] {
					t.Fatalf("%s call %d: want %q, got ok=%v resp=%+v err=%v", name, i, want[i], ok, resp, err)
				}
			}
		}

		runTest("sel-bfirst", recSelA, recSelB, [][]byte{liveSelB, liveSelA}, []string{"ROW_USER_B", "ROW_USER_A"}, false)
		runTest("sel-aab", recSelA, recSelB, [][]byte{liveSelA, liveSelA, liveSelB}, []string{"ROW_USER_A", "ROW_USER_A", "ROW_USER_B"}, false)
		runTest("sel-ts-bfirst", recTSA, recTSB, [][]byte{liveTSB, liveTSA}, []string{"ROW_USER_B", "ROW_USER_A"}, false)
		runTest("sel-ts-aab", recTSA, recTSB, [][]byte{liveTSA, liveTSA, liveTSB}, []string{"ROW_USER_A", "ROW_USER_A", "ROW_USER_B"}, false)
		runTest("upd-aab", recUpdA, recUpdB, [][]byte{liveUpdA, liveUpdA, liveUpdB}, []string{"ROW_USER_A", "", "ROW_USER_B"}, false)
		runTest("upd-bfirst", recUpdA, recUpdB, [][]byte{liveUpdB, liveUpdA}, []string{"ROW_USER_B", "ROW_USER_A"}, false)
		livePlain := testBuildTDSRPCHookQuery(selSQL, "plain-value-not-transformed-000000000000", "")
		runTest("sel-declined-unclear", recSelA, recSelB, [][]byte{livePlain}, []string{"ROW_USER_A"}, false)
		runTest("gap-bfirst", recSelA, recSelB, [][]byte{liveSelB, liveSelA}, []string{"ROW_USER_B", "ROW_USER_A"}, true)
		runTest("gap-upd-aab", recUpdA, recUpdB, [][]byte{liveUpdA, liveUpdA, liveUpdB}, []string{"ROW_USER_A", "ROW_USER_A", "ROW_USER_B"}, true)
	})

	t.Run("PIIAndSecret_AAB_ShortSecret_And_InsertNewToken", func(t *testing.T) {
		updSQL := "UPDATE sessions SET hits=hits+1 WHERE token=@p1"
		insSQL := "INSERT INTO sessions(token) VALUES(@p1)"
		pinSQL := "SELECT id FROM users WHERE pin=@p1"

		recUpdA := testBuildTDSRPCHookQuery(updSQL, valANrm, "")
		recUpdB := testBuildTDSRPCHookQuery(updSQL, valBNrm, "")
		liveUpdA := testBuildTDSRPCHookQuery(updSQL, valA, "")
		liveUpdB := testBuildTDSRPCHookQuery(updSQL, valB, "")

		recInsA := testBuildTDSRPCHookQuery(insSQL, valANrm, "")
		liveInsNew := testBuildTDSRPCHookQuery(insSQL, valB, "")

		recPin := testBuildTDSRPCHookQuery(pinSQL, "9876", "")
		livePin := testBuildTDSRPCHookQuery(pinSQL, "1234", "")

		recWeakLogin := mkTDSLogin7PacketForTest(1234, "host-rec", "app_a", "xxxx", "orders-svc", "sql01", "appdb")
		liveWeakLogin := mkTDSLogin7PacketForTest(5678, "host-live", "app_a", "test", "orders-svc", "sql01", "appdb")
		liveOpenDiffPw := mkTDSLogin7PacketForTest(5679, "host-live", "app_a", pwOther, "orders-svc", "sql01", "appdb")
		recStrongLogin := mkTDSLogin7PacketForTest(1234, "host-rec", "app_a", pwNorm, "orders-svc", "sql01", "appdb")

		t.Cleanup(func() { generic.SetPayloadHook(nil) })
		generic.SetPayloadHook(func(_ models.Kind, msg models.OutputBinary) (models.OutputBinary, bool) {
			raw, err := base64.StdEncoding.DecodeString(msg.Data)
			if err != nil {
				return models.OutputBinary{}, false
			}
			switch {
			case bytes.Equal(raw, liveUpdA):
				return models.OutputBinary{Type: "binary", Data: base64.StdEncoding.EncodeToString(recUpdA)}, true
			case bytes.Equal(raw, liveUpdB):
				return models.OutputBinary{Type: "binary", Data: base64.StdEncoding.EncodeToString(recUpdB)}, true
			case bytes.Equal(raw, liveInsNew):
				return models.OutputBinary{Type: "binary", Data: base64.StdEncoding.EncodeToString(testBuildTDSRPCHookQuery(insSQL, valBNrm, ""))}, true
			case bytes.Equal(raw, liveOpenDiffPw):
				out := mkTDSLogin7PacketForTest(5679, "host-live", "app_a", "Z0zZz0ZzZz0ZzZz0", "orders-svc", "sql01", "appdb")
				return models.OutputBinary{Type: "binary", Data: base64.StdEncoding.EncodeToString(out)}, true
			}
			// Short secrets ("1234", "test") are declined by live hook (returns false).
			return models.OutputBinary{}, false
		})

		// Both PII stamp (bare or unrelated email: generic) AND secret redaction active ->
		// A, A, B must refuse 2nd A and serve B.
		mA := mkBin("pii-sec-a", recUpdA, "ROW_A", []string{"^" + regexp.QuoteMeta(valANrm) + "$"}, models.LifetimePerTest, models.MetadataLifetimePerTest, recAt)
		mA.Spec.Metadata["keployPII"] = "v1:aaaaaaaaaaaaaaaaaaaaaaaa"
		mA.Spec.Metadata["keployPIIFields"] = "email: generic"
		mB := mkBin("pii-sec-b", recUpdB, "ROW_B", []string{"^" + regexp.QuoteMeta(valBNrm) + "$"}, models.LifetimePerTest, models.MetadataLifetimePerTest, recAt.Add(time.Second))
		mB.Spec.Metadata["keployPII"] = "v1:bbbbbbbbbbbbbbbbbbbbbbbb"
		mB.Spec.Metadata["keployPIIFields"] = "email: generic"
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		mm.SetMocksWithWindow([]*models.Mock{mA, mB}, nil, models.BaseTime, recAt.Add(time.Hour))
		mm.ServeExactTest("T1", []*models.Mock{mA, mB})
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveUpdA}, mm); err != nil || !ok || resp[0].Message[0].Data != "ROW_A" {
			t.Fatalf("PII+secret 1st A failed: ok=%v resp=%+v err=%v", ok, resp, err)
		}
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveUpdA}, mm); err == nil && ok {
			t.Fatalf("PII+secret 2nd A must refuse (must not steal B), got %+v", resp)
		}
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveUpdB}, mm); err != nil || !ok || resp[0].Message[0].Data != "ROW_B" {
			t.Fatalf("PII+secret B failed: ok=%v resp=%+v err=%v", ok, resp, err)
		}

		// Hook-declined short secret ("1234") treated as unclear -> serves instead of refusing.
		mPin := mkBin("pin-1", recPin, "PIN_OK", []string{"^9876$"}, models.LifetimePerTest, models.MetadataLifetimePerTest, recAt)
		mmPin := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mmPin.Close)
		mmPin.SetExactMatching(true)
		mmPin.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		mmPin.SetMocksWithWindow([]*models.Mock{mPin}, nil, models.BaseTime, recAt.Add(time.Hour))
		mmPin.ServeExactTest("T1", []*models.Mock{mPin})
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{livePin}, mmPin); err != nil || !ok || resp[0].Message[0].Data != "PIN_OK" {
			t.Fatalf("short secret pin=1234 declined by hook must serve as unclear: ok=%v resp=%+v err=%v", ok, resp, err)
		}

		// Weak Login7 password declined by hook still crosses T1 -> T2 via cold cache.
		mWeak := mkBin("t1-weak-login", recWeakLogin, "WEAK_LOGIN_OK", []string{"^xxxx$"}, models.LifetimePerTest, models.MetadataLifetimePerTest, recAt)
		mT2 := mkBin("t2-own", []byte("PING\r\n"), "PONG\r\n", nil, models.LifetimePerTest, models.MetadataLifetimePerTest, recAt.Add(time.Second))
		mmWeak := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mmWeak.Close)
		mmWeak.SetExactMatching(true)
		mmWeak.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		mmWeak.SetColdCacheOwners(map[string]string{mWeak.Name: "T1", mT2.Name: "T2"}, []string{"T1", "T2"}, nil, false)
		mmWeak.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, m := range []*models.Mock{mWeak, mT2} {
				cp := m.DeepCopy()
				if !visit(cp.Name, func() (*models.Mock, error) { return cp, nil }) {
					break
				}
			}
			return nil
		})
		mmWeak.SetMocksWithWindow(nil, []*models.Mock{mWeak, mT2}, models.BaseTime, recAt.Add(time.Hour))
		mmWeak.ServeExactTest("T2", []*models.Mock{mT2})
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveWeakLogin}, mmWeak); err != nil || !ok || resp[0].Message[0].Data != "WEAK_LOGIN_OK" {
			t.Fatalf("weak Login7 T1->T2 must serve when hook declines: ok=%v resp=%+v err=%v", ok, resp, err)
		}

		// INSERT (both RPC and SQL Batch) with newly generated token at replay is not hard-refused.
		mIns := mkBin("ins-tok", recInsA, "INS_OK", []string{"^" + regexp.QuoteMeta(valANrm) + "$"}, models.LifetimePerTest, models.MetadataLifetimePerTest, recAt)
		mmIns := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mmIns.Close)
		mmIns.SetExactMatching(true)
		mmIns.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		mmIns.SetMocksWithWindow([]*models.Mock{mIns}, nil, models.BaseTime, recAt.Add(time.Hour))
		mmIns.ServeExactTest("T1", []*models.Mock{mIns})
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveInsNew}, mmIns); err != nil || !ok || resp[0].Message[0].Data != "INS_OK" {
			t.Fatalf("RPC INSERT with fresh token must serve via value judge: ok=%v resp=%+v err=%v", ok, resp, err)
		}
		mkBatch := func(sqlText string) []byte {
			u := utf16.Encode([]rune(sqlText))
			body := make([]byte, len(u)*2)
			for i, v := range u {
				binary.LittleEndian.PutUint16(body[i*2:], v)
			}
			pkt := make([]byte, 8+len(body))
			pkt[0] = 0x01
			pkt[1] = 0x01
			binary.BigEndian.PutUint16(pkt[2:4], uint16(len(pkt)))
			pkt[6] = 0x01
			copy(pkt[8:], body)
			return pkt
		}
		recBatchIns := mkBatch("INSERT INTO sessions(token) VALUES('" + valANrm + "')")
		liveBatchIns := mkBatch("INSERT INTO sessions(token) VALUES('" + valB + "')")
		hookBatchIns := mkBatch("INSERT INTO sessions(token) VALUES('" + valBNrm + "')")
		prevHook := func(_ models.Kind, msg models.OutputBinary) (models.OutputBinary, bool) {
			raw, err := base64.StdEncoding.DecodeString(msg.Data)
			if err != nil {
				return models.OutputBinary{}, false
			}
			switch {
			case bytes.Equal(raw, liveBatchIns):
				return models.OutputBinary{Type: "binary", Data: base64.StdEncoding.EncodeToString(hookBatchIns)}, true
			case bytes.Equal(raw, liveOpenDiffPw):
				out := mkTDSLogin7PacketForTest(5679, "host-live", "app_a", "Z0zZz0ZzZz0ZzZz0", "orders-svc", "sql01", "appdb")
				return models.OutputBinary{Type: "binary", Data: base64.StdEncoding.EncodeToString(out)}, true
			}
			return models.OutputBinary{}, false
		}
		generic.SetPayloadHook(prevHook)
		mBatchIns := mkBin("batch-ins-tok", recBatchIns, "BATCH_INS_OK", []string{"^" + regexp.QuoteMeta(valANrm) + "$"}, models.LifetimePerTest, models.MetadataLifetimePerTest, recAt)
		mmBatchIns := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mmBatchIns.Close)
		mmBatchIns.SetExactMatching(true)
		mmBatchIns.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		mmBatchIns.SetMocksWithWindow([]*models.Mock{mBatchIns}, nil, models.BaseTime, recAt.Add(time.Hour))
		mmBatchIns.ServeExactTest("T1", []*models.Mock{mBatchIns})
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveBatchIns}, mmBatchIns); err != nil || !ok || resp[0].Message[0].Data != "BATCH_INS_OK" {
			t.Fatalf("SQL Batch INSERT with fresh token must serve via value judge: ok=%v resp=%+v err=%v", ok, resp, err)
		}

		// Open-test Login7 with another password (e.g. CI password) is not hard-refused
		// (both as an own test recording and as a background/session startup recording).
		mOpenLogin := mkBin("open-login", recStrongLogin, "OPEN_LOGIN_OK", []string{"^" + regexp.QuoteMeta(pwNorm) + "$"}, models.LifetimePerTest, models.MetadataLifetimePerTest, recAt)
		mmOpen := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mmOpen.Close)
		mmOpen.SetExactMatching(true)
		mmOpen.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		mmOpen.SetMocksWithWindow([]*models.Mock{mOpenLogin}, nil, models.BaseTime, recAt.Add(time.Hour))
		mmOpen.ServeExactTest("T1", []*models.Mock{mOpenLogin})
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveOpenDiffPw}, mmOpen); err != nil || !ok || resp[0].Message[0].Data != "OPEN_LOGIN_OK" {
			t.Fatalf("open-test Login7 with CI password must not hard-refuse: ok=%v resp=%+v err=%v", ok, resp, err)
		}

		mBgLogin := mkBin("bg-login", recStrongLogin, "BG_LOGIN_OK", []string{"^" + regexp.QuoteMeta(pwNorm) + "$"}, models.LifetimeSession, models.MetadataLifetimeSession, recAt.Add(-time.Hour))
		mmBg := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mmBg.Close)
		mmBg.SetExactMatching(true)
		mmBg.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		mmBg.SetMocksWithWindow(nil, []*models.Mock{mBgLogin}, recAt, recAt.Add(time.Hour))
		mmBg.ServeExactBackground(models.RecordedWithS12Routing, []string{mBgLogin.Name}, nil)
		mmBg.ServeExactTest("T1", nil)
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveOpenDiffPw}, mmBg); err != nil || !ok || resp[0].Message[0].Data != "BG_LOGIN_OK" {
			t.Fatalf("background Login7 with CI password must not hard-refuse: ok=%v resp=%+v err=%v", ok, resp, err)
		}
	})

	t.Run("UnmaskedLogin7_DiffHost_And_PIIOnly_WithActiveHook", func(t *testing.T) {
		recClearLogin := mkTDSLogin7PacketForTest(1001, "host-rec", "app_a", pwLive, "orders-svc", "sql01", "appdb")
		liveDiffHost := mkTDSLogin7PacketForTest(2002, "host-live-diff", "app_a", pwLive, "orders-svc", "sql01", "appdb")
		hookedDiffHost := mkTDSLogin7PacketForTest(2002, "host-live-diff", "app_a", pwNorm, "orders-svc", "sql01", "appdb")

		selSQL := "SELECT id FROM users WHERE token=@p1"
		const piiFake = "tok_piiFake9999999999999999999999999999"
		recPIISel := testBuildTDSRPCHookQuery(selSQL, piiFake, "")
		livePIISel := testBuildTDSRPCHookQuery(selSQL, valA, "")
		hookPIISel := testBuildTDSRPCHookQuery(selSQL, valANrm, "")

		t.Cleanup(func() { generic.SetPayloadHook(nil) })
		generic.SetPayloadHook(func(_ models.Kind, msg models.OutputBinary) (models.OutputBinary, bool) {
			raw, err := base64.StdEncoding.DecodeString(msg.Data)
			if err != nil {
				return models.OutputBinary{}, false
			}
			if bytes.Equal(raw, liveDiffHost) {
				return models.OutputBinary{Type: "binary", Data: base64.StdEncoding.EncodeToString(hookedDiffHost)}, true
			}
			if bytes.Equal(raw, livePIISel) {
				return models.OutputBinary{Type: "binary", Data: base64.StdEncoding.EncodeToString(hookPIISel)}, true
			}
			return models.OutputBinary{}, false
		})

		mClear := mkBin("unmasked-login7", recClearLogin, "LOGIN_CLEAR_OK", nil, models.LifetimeSession, models.MetadataLifetimeSession, recAt)
		mmClear := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mmClear.Close)
		mmClear.SetExactMatching(true)
		mmClear.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		mmClear.SetMocksWithWindow(nil, []*models.Mock{mClear}, models.BaseTime, recAt.Add(time.Hour))
		mmClear.ServeExactPool("gap-clear", []string{mClear.Name})
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveDiffHost}, mmClear); err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "LOGIN_CLEAR_OK" {
			t.Fatalf("unmasked Login7 with different HostName must serve while hook is active: ok=%v resp=%+v err=%v", ok, resp, err)
		}

		for _, piiFields := range []string{"token: tds.rpc.token", "token: generic.response.token"} {
			mPII := mkBin("pii-only-sel", recPIISel, "ROW_PII_OK", []string{"^" + regexp.QuoteMeta(piiFake) + "$"}, models.LifetimePerTest, models.MetadataLifetimePerTest, recAt)
			mPII.Spec.Metadata["keployPII"] = "1"
			mPII.Spec.Metadata["keployPIIFields"] = piiFields
			mmPII := proxy.NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mmPII.Close)
			mmPII.SetExactMatching(true)
			mmPII.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
			mmPII.SetMocksWithWindow([]*models.Mock{mPII}, nil, models.BaseTime, recAt.Add(time.Hour))
			mmPII.ServeExactTest("T1", []*models.Mock{mPII})
			if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{livePIISel}, mmPII); err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "ROW_PII_OK" {
				t.Fatalf("PII-only masked query (%s) must not be refused by active hook: ok=%v resp=%+v err=%v", piiFields, ok, resp, err)
			}
		}
	})

	t.Run("Gap_And_AppStart_InsertOutput_ExecSpExecuteSQL_StoredProc_And_LargePool", func(t *testing.T) {
		encUTF16LE := func(s string) []byte {
			u := utf16.Encode([]rune(s))
			b := make([]byte, len(u)*2)
			for i, v := range u {
				binary.LittleEndian.PutUint16(b[i*2:], v)
			}
			return b
		}
		mkBatch := func(sqlText string) []byte {
			body := encUTF16LE(sqlText)
			pkt := make([]byte, 8+len(body))
			pkt[0] = 0x01
			pkt[1] = 0x01
			binary.BigEndian.PutUint16(pkt[2:4], uint16(len(pkt)))
			pkt[6] = 0x01
			copy(pkt[8:], body)
			return pkt
		}
		mkRPCProc := func(procName string, procID uint16, handle int32, paramName, val string) []byte {
			var p []byte
			p = binary.LittleEndian.AppendUint32(p, 22)
			p = binary.LittleEndian.AppendUint32(p, 18)
			p = binary.LittleEndian.AppendUint16(p, 0x0002)
			p = append(p, make([]byte, 12)...)
			if procName != "" {
				nb := encUTF16LE(procName)
				p = binary.LittleEndian.AppendUint16(p, uint16(len(nb)/2))
				p = append(p, nb...)
				p = append(p, 0x00, 0x00)
			} else {
				p = append(p, 0xff, 0xff)
				p = binary.LittleEndian.AppendUint16(p, procID)
				p = append(p, 0x00, 0x00)
				// INT handle parameter for sp_execute.
				p = append(p, 0x00, 0x00, 0x26, 0x04, 0x04)
				p = binary.LittleEndian.AppendUint32(p, uint32(handle))
			}
			pnb := encUTF16LE(paramName)
			p = append(p, byte(len(pnb)/2))
			p = append(p, pnb...)
			p = append(p, 0x00, 0xe7, 0x00, 0x04, 0x09, 0x04, 0xd0, 0x00, 0x34)
			vb := encUTF16LE(val)
			p = binary.LittleEndian.AppendUint16(p, uint16(len(vb)))
			p = append(p, vb...)
			pkt := make([]byte, 8+len(p))
			pkt[0] = 0x03
			pkt[1] = 0x01
			binary.BigEndian.PutUint16(pkt[2:4], uint16(len(pkt)))
			pkt[6] = 0x01
			copy(pkt[8:], p)
			return pkt
		}

		const insOutSQL = "INSERT INTO heartbeats(api_key) OUTPUT INSERTED.id VALUES(@p1)"
		recInsRPCA := testBuildTDSRPCHookQuery(insOutSQL, valANrm, "")
		recInsRPCB := testBuildTDSRPCHookQuery(insOutSQL, valBNrm, "")
		liveInsRPCA := testBuildTDSRPCHookQuery(insOutSQL, valA, "")
		liveInsRPCB := testBuildTDSRPCHookQuery(insOutSQL, valB, "")
		liveInsRPCNew := testBuildTDSRPCHookQuery(insOutSQL, "tok_brandNewValue00000000000000000000000", "")
		hookInsRPCNew := testBuildTDSRPCHookQuery(insOutSQL, "tok_brandNewNorm000000000000000000000000", "")

		recInsBatA := mkBatch("INSERT INTO heartbeats(api_key) OUTPUT INSERTED.id VALUES('" + valANrm + "')")
		recInsBatB := mkBatch("INSERT INTO heartbeats(api_key) OUTPUT INSERTED.id VALUES('" + valBNrm + "')")
		liveInsBatA := mkBatch("INSERT INTO heartbeats(api_key) OUTPUT INSERTED.id VALUES('" + valA + "')")
		liveInsBatB := mkBatch("INSERT INTO heartbeats(api_key) OUTPUT INSERTED.id VALUES('" + valB + "')")

		recExecUpdA := mkBatch("EXEC sp_executesql N'UPDATE sessions SET hits=hits+1 WHERE token=@p1', N'@p1 nvarchar(64)', @p1='" + valANrm + "'")
		recExecUpdB := mkBatch("EXEC sp_executesql N'UPDATE sessions SET hits=hits+1 WHERE token=@p1', N'@p1 nvarchar(64)', @p1='" + valBNrm + "'")
		liveExecUpdA := mkBatch("EXEC sp_executesql N'UPDATE sessions SET hits=hits+1 WHERE token=@p1', N'@p1 nvarchar(64)', @p1='" + valA + "'")
		liveExecUpdB := mkBatch("EXEC sp_executesql N'UPDATE sessions SET hits=hits+1 WHERE token=@p1', N'@p1 nvarchar(64)', @p1='" + valB + "'")

		recProcA := mkRPCProc("dbo.record_heartbeat", 0, 0, "@api_key", valANrm)
		recProcB := mkRPCProc("dbo.record_heartbeat", 0, 0, "@api_key", valBNrm)
		liveProcA := mkRPCProc("dbo.record_heartbeat", 0, 0, "@api_key", valA)
		liveProcB := mkRPCProc("dbo.record_heartbeat", 0, 0, "@api_key", valB)

		recSpExecA := mkRPCProc("", 12, 1, "@p1", valANrm)
		recSpExecB := mkRPCProc("", 12, 1, "@p1", valBNrm)
		liveSpExecA := mkRPCProc("", 12, 1, "@p1", valA)
		liveSpExecB := mkRPCProc("", 12, 1, "@p1", valB)

		pairs := [][2][]byte{
			{liveInsRPCA, recInsRPCA}, {liveInsRPCB, recInsRPCB}, {liveInsRPCNew, hookInsRPCNew},
			{liveInsBatA, recInsBatA}, {liveInsBatB, recInsBatB},
			{liveExecUpdA, recExecUpdA}, {liveExecUpdB, recExecUpdB},
			{liveProcA, recProcA}, {liveProcB, recProcB},
			{liveSpExecA, recSpExecA}, {liveSpExecB, recSpExecB},
		}
		t.Cleanup(func() { generic.SetPayloadHook(nil) })
		generic.SetPayloadHook(func(_ models.Kind, msg models.OutputBinary) (models.OutputBinary, bool) {
			raw, err := base64.StdEncoding.DecodeString(msg.Data)
			if err != nil {
				return models.OutputBinary{}, false
			}
			for _, pr := range pairs {
				if bytes.Equal(raw, pr[0]) {
					return models.OutputBinary{Type: "binary", Data: base64.StdEncoding.EncodeToString(pr[1])}, true
				}
			}
			return models.OutputBinary{}, false
		})

		runPool := func(name string, mode string, recA, recB []byte, calls [][]byte, want []string, extraCount int) {
			t.Helper()
			lt, metaLT := models.LifetimeSession, models.MetadataLifetimeSession
			if mode == "open" {
				lt, metaLT = models.LifetimePerTest, models.MetadataLifetimePerTest
			}
			mA := mkBin(name+"-a", recA, "ID_USER_A", []string{"^" + regexp.QuoteMeta(valANrm) + "$"}, lt, metaLT, recAt)
			mB := mkBin(name+"-b", recB, "ID_USER_B", []string{"^" + regexp.QuoteMeta(valBNrm) + "$"}, lt, metaLT, recAt.Add(time.Second))
			mocks := []*models.Mock{mA, mB}
			for i := 0; i < extraCount; i++ {
				pad := mkBin(name+"-pad-"+string(rune('a'+i)), testBuildTDSRPCHookQuery("SELECT pad FROM other WHERE k=@p1", "pad_val_00000000000000000000", ""), "PAD", []string{"^pad_val_00000000000000000000$"}, lt, metaLT, recAt.Add(time.Duration(i+2)*time.Second))
				mocks = append(mocks, pad)
			}
			names := make([]string, len(mocks))
			for i, m := range mocks {
				names[i] = m.Name
			}
			mm := proxy.NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mm.Close)
			mm.SetExactMatching(true)
			mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
			switch mode {
			case "open":
				mm.SetMocksWithWindow(mocks, nil, models.BaseTime, recAt.Add(time.Hour))
				mm.ServeExactTest("T1", mocks)
			case "gap":
				// Genuine post-test Gap 1 (BeforeFirstTest() == false): T1 ended before recAt, T2 starts after.
				mm.SeedRecordedWindows([]models.TestWindow{
					{TestCase: "T0", Start: recAt.Add(-2 * time.Minute), End: recAt.Add(-time.Minute)},
					{TestCase: "T1", Start: recAt.Add(5 * time.Minute), End: recAt.Add(6 * time.Minute)},
				})
				mm.SetMocksWithWindow(nil, mocks, models.BaseTime, recAt.Add(time.Hour))
				mm.ServeExactBackground(models.RecordedWithS12Routing, names, nil)
				mm.ServeExactTest("T0", nil)
				mm.ServeExactPool("gap-1", names)
			case "appstart":
				mm.SetMocksWithWindow(nil, mocks, recAt.Add(time.Minute), recAt.Add(time.Hour))
				mm.ServeExactBackground(models.RecordedWithS12Routing, names, nil)
			}
			for i, call := range calls {
				ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{call}, mm)
				if want[i] == "" {
					if err == nil && ok {
						t.Fatalf("%s call %d: expected refusal (must not steal B), got %+v", name, i, resp)
					}
					continue
				}
				if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != want[i] {
					t.Fatalf("%s call %d: want %q, got ok=%v resp=%+v err=%v", name, i, want[i], ok, resp, err)
				}
			}
		}

		// Masked INSERT ... OUTPUT A, A, B between tests (gap) & app-start for both RPC and SQL Batch:
		// 2nd A repeats A (never steals B) and B gets B.
		runPool("ins-rpc-gap-aab", "gap", recInsRPCA, recInsRPCB, [][]byte{liveInsRPCA, liveInsRPCA, liveInsRPCB}, []string{"ID_USER_A", "ID_USER_A", "ID_USER_B"}, 0)
		runPool("ins-bat-gap-aab", "gap", recInsBatA, recInsBatB, [][]byte{liveInsBatA, liveInsBatA, liveInsBatB}, []string{"ID_USER_A", "ID_USER_A", "ID_USER_B"}, 0)
		runPool("ins-rpc-appstart-aab", "appstart", recInsRPCA, recInsRPCB, [][]byte{liveInsRPCA, liveInsRPCA, liveInsRPCB}, []string{"ID_USER_A", "ID_USER_A", "ID_USER_B"}, 0)
		runPool("ins-bat-appstart-aab", "appstart", recInsBatA, recInsBatB, [][]byte{liveInsBatA, liveInsBatA, liveInsBatB}, []string{"ID_USER_A", "ID_USER_A", "ID_USER_B"}, 0)
		// Truly new unrecorded INSERT token still served in gap.
		runPool("ins-rpc-gap-newtok", "gap", recInsRPCA, recInsRPCB, [][]byte{liveInsRPCNew}, []string{"ID_USER_A"}, 0)

		// Batch EXEC sp_executesql N'UPDATE ... WHERE token=@p1' A, A, B in open test & gap.
		runPool("exec-sp-upd-open-aab", "open", recExecUpdA, recExecUpdB, [][]byte{liveExecUpdA, liveExecUpdA, liveExecUpdB}, []string{"ID_USER_A", "", "ID_USER_B"}, 0)
		runPool("exec-sp-upd-gap-aab", "gap", recExecUpdA, recExecUpdB, [][]byte{liveExecUpdA, liveExecUpdA, liveExecUpdB}, []string{"ID_USER_A", "ID_USER_A", "ID_USER_B"}, 0)

		// Stored procedure & sp_execute A, A, B and B, A between tests (second-look).
		runPool("stored-proc-gap-aab", "gap", recProcA, recProcB, [][]byte{liveProcA, liveProcA, liveProcB}, []string{"ID_USER_A", "ID_USER_A", "ID_USER_B"}, 0)
		runPool("stored-proc-gap-ba", "gap", recProcA, recProcB, [][]byte{liveProcB, liveProcA}, []string{"ID_USER_B", "ID_USER_A"}, 0)
		runPool("sp-execute-gap-aab", "gap", recSpExecA, recSpExecB, [][]byte{liveSpExecA, liveSpExecA, liveSpExecB}, []string{"ID_USER_A", "ID_USER_A", "ID_USER_B"}, 0)
		runPool("sp-execute-gap-ba", "gap", recSpExecA, recSpExecB, [][]byte{liveSpExecB, liveSpExecA}, []string{"ID_USER_B", "ID_USER_A"}, 0)

		// Large >=20-recording masked pool parity with small pool.
		runPool("large-ins-rpc-gap-20", "gap", recInsRPCA, recInsRPCB, [][]byte{liveInsRPCA, liveInsRPCA, liveInsRPCB}, []string{"ID_USER_A", "ID_USER_A", "ID_USER_B"}, 18)
		runPool("large-exec-upd-gap-20", "gap", recExecUpdA, recExecUpdB, [][]byte{liveExecUpdA, liveExecUpdA, liveExecUpdB}, []string{"ID_USER_A", "ID_USER_A", "ID_USER_B"}, 18)
		runPool("large-ins-bat-gap-20", "gap", recInsBatA, recInsBatB, [][]byte{liveInsBatA, liveInsBatA, liveInsBatB}, []string{"ID_USER_A", "ID_USER_A", "ID_USER_B"}, 18)
	})

	t.Run("TDSMarkedBlockedMemo_ResetStatusDoesNotPoison", func(t *testing.T) {
		t.Cleanup(func() { generic.SetPayloadHook(nil) })
		generic.SetPayloadHook(nil)

		recTS := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
		liveDay := recTS.Add(24 * time.Hour)
		sqlQ := "SELECT id, name FROM accounts WHERE acct_id=@p1 AND day=@p2"

		req42 := testBuildTDSRPCHookQuery(sqlQ, "42", "2026-12-28")
		req44 := testBuildTDSRPCHookQuery(sqlQ, "44", "2026-12-28")
		live44Today := testBuildTDSRPCHookQuery(sqlQ, "44", "2026-12-29")
		req44Reset := append([]byte(nil), live44Today...)
		req44Reset[1] |= 0x08 // TDS RESETCONNECTION status bit: genericExactOutsideBytesMatch==true, bytes.Equal==false

		m42 := mkBin("tds-42-marked", req42, "MARKED_42", []string{"^42$"}, models.LifetimeSession, models.MetadataLifetimeSession, recTS.Add(1*time.Second))
		m44T2 := mkBin("tds-44-other-test", req44, "OTHER_TEST_44", nil, models.LifetimePerTest, models.MetadataLifetimePerTest, recTS.Add(25*time.Second))
		// Earlier marked candidate differing only by 0x08 reset bit (owned by T2 so refused in T1)
		// must not poison tdsMarkedBlocked to false for later marked candidate m42.
		mReset := mkBin("tds-44-reset-marked", req44Reset, "RESET_44", []string{"^44$"}, models.LifetimePerTest, models.MetadataLifetimePerTest, recTS.Add(26*time.Second))
		mOwnT1 := mkBin("t1-own", testBuildTDSRPCHookQuery("SELECT 1 WHERE k=@p1", "own1", ""), "OWN_T1", nil, models.LifetimePerTest, models.MetadataLifetimePerTest, recTS.Add(12*time.Second))

		allRec := []*models.Mock{m42, mOwnT1, m44T2, mReset}
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveDay, true })
		mm.SeedRecordedWindows([]models.TestWindow{
			{TestCase: "T1", Start: recTS.Add(10 * time.Second), End: recTS.Add(20 * time.Second)},
			{TestCase: "T2", Start: recTS.Add(22 * time.Second), End: recTS.Add(30 * time.Second)},
		})
		mm.SetColdCacheOwners(map[string]string{mOwnT1.Name: "T1", m44T2.Name: "T2", mReset.Name: "T2"}, []string{"T1", "T2"}, nil, false)
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, m := range allRec {
				cp := m.DeepCopy()
				if !visit(cp.Name, func() (*models.Mock, error) { return cp, nil }) {
					break
				}
			}
			return nil
		})
		mm.SetMocksWithWindow([]*models.Mock{mOwnT1}, []*models.Mock{m42}, models.BaseTime, recTS.Add(time.Hour))
		mm.ServeExactBackground(models.RecordedWithS12Routing, []string{m42.Name}, nil)
		mm.ServeExactTest("T1", []*models.Mock{mOwnT1})

		if ok, resp, _ := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{live44Today}, mm); ok {
			t.Fatalf("open test T1 must refuse T2's unmarked id=44 (must not steal marked m42), got %+v", resp)
		}
	})
}
