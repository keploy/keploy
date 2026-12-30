package generic_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf16"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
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

	t.Run("NewReplayToken_InsertThenSelect_MaskedAndClear_And_ForeignRefused", func(t *testing.T) {
		mkBatch := func(sql string) []byte {
			u := utf16.Encode([]rune(sql))
			body := make([]byte, 4+len(u)*2)
			binary.LittleEndian.PutUint32(body[:4], 4)
			for i, c := range u {
				binary.LittleEndian.PutUint16(body[4+i*2:], c)
			}
			pkt := make([]byte, 8+len(body))
			pkt[0] = 0x01
			pkt[1] = 0x01
			binary.BigEndian.PutUint16(pkt[2:4], uint16(len(pkt)))
			copy(pkt[8:], body)
			return pkt
		}
		mkRPCProc := func(procName string, procID uint16, handle int32, paramName, val string) []byte {
			encU := func(s string) []byte {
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
			if procName != "" {
				nb := encU(procName)
				p = binary.LittleEndian.AppendUint16(p, uint16(len(nb)/2))
				p = append(p, nb...)
			} else {
				p = append(p, 0xff, 0xff)
				p = binary.LittleEndian.AppendUint16(p, procID)
			}
			p = append(p, 0x00, 0x00)
			if handle != 0 {
				p = append(p, 0x00, 0x00, 0x26, 0x04, 0x04)
				p = binary.LittleEndian.AppendUint32(p, uint32(handle))
			}
			pnb := encU(paramName)
			p = append(p, byte(len(pnb)/2))
			p = append(p, pnb...)
			p = append(p, 0x00, 0xe7, 0x00, 0x04, 0x09, 0x04, 0xd0, 0x00, 0x34)
			vb := encU(val)
			p = binary.LittleEndian.AppendUint16(p, uint16(len(vb)))
			p = append(p, vb...)
			pkt := make([]byte, 8+len(p))
			pkt[0] = 0x03
			pkt[1] = 0x01
			binary.BigEndian.PutUint16(pkt[2:4], uint16(len(pkt)))
			copy(pkt[8:], p)
			return pkt
		}

		const (
			tokRecA    = "K7gNU3sdo-OL0wNhqoVWhr3g6s1xYv72ol_pe_RecA1"
			tokRecANrm = "R9xAB1cde-MN2pPqrsTUvw4h7t2yZw83pm_qf_NrmA1"
			tokRecB    = "M8hOV4tep-PM1xOirpWXis4h7t2yZw83pm_qf_RecB2"
			tokRecBNrm = "S0yBC2def-NO3qQrstUVwx5i8u3zAx94qn_rg_NrmB2"
			tokNewLive = "Z9qWX5ufq-QN2yPjsqXYjt5i8u3zAx94qn_rg_NewL3"
			tokNewNrm  = "T1zCD3efg-OP4rRstuVWxy6j9v4aBy05ro_sh_NewN3"
		)
		insSQL := "INSERT INTO refresh_tokens(token, user_id) VALUES(@p1, @p2)"
		selSQL := "SELECT user_id, expires_at FROM refresh_tokens WHERE token=@p1"

		recInsRPCMasked := testBuildTDSRPCHookQuery(insSQL, tokRecANrm, "user-1")
		recSelRPCMasked := testBuildTDSRPCHookQuery(selSQL, tokRecANrm, "")
		recSelRPCForeignMasked := testBuildTDSRPCHookQuery(selSQL, tokRecBNrm, "")
		recInsRPCClear := testBuildTDSRPCHookQuery(insSQL, tokRecA, "user-1")
		recSelRPCClear := testBuildTDSRPCHookQuery(selSQL, tokRecA, "")
		recSelRPCForeignClear := testBuildTDSRPCHookQuery(selSQL, tokRecB, "")

		liveInsRPCNew := testBuildTDSRPCHookQuery(insSQL, tokNewLive, "user-1")
		hookInsRPCNew := testBuildTDSRPCHookQuery(insSQL, tokNewNrm, "user-1")
		liveSelRPCNew := testBuildTDSRPCHookQuery(selSQL, tokNewLive, "")
		hookSelRPCNew := testBuildTDSRPCHookQuery(selSQL, tokNewNrm, "")
		liveSelRPCForeign := testBuildTDSRPCHookQuery(selSQL, tokRecB, "")
		hookSelRPCForeign := testBuildTDSRPCHookQuery(selSQL, tokRecBNrm, "")

		recInsBatMasked := mkBatch("INSERT INTO refresh_tokens(token, user_id) VALUES('" + tokRecANrm + "', 'user-1')")
		recSelBatMasked := mkBatch("SELECT user_id, expires_at FROM refresh_tokens WHERE token='" + tokRecANrm + "'")
		recSelBatForeignMasked := mkBatch("SELECT user_id, expires_at FROM refresh_tokens WHERE token='" + tokRecBNrm + "'")
		recInsBatClear := mkBatch("INSERT INTO refresh_tokens(token, user_id) VALUES('" + tokRecA + "', 'user-1')")
		recSelBatClear := mkBatch("SELECT user_id, expires_at FROM refresh_tokens WHERE token='" + tokRecA + "'")
		recSelBatForeignClear := mkBatch("SELECT user_id, expires_at FROM refresh_tokens WHERE token='" + tokRecB + "'")

		liveInsBatNew := mkBatch("INSERT INTO refresh_tokens(token, user_id) VALUES('" + tokNewLive + "', 'user-1')")
		hookInsBatNew := mkBatch("INSERT INTO refresh_tokens(token, user_id) VALUES('" + tokNewNrm + "', 'user-1')")
		liveSelBatNew := mkBatch("SELECT user_id, expires_at FROM refresh_tokens WHERE token='" + tokNewLive + "'")
		hookSelBatNew := mkBatch("SELECT user_id, expires_at FROM refresh_tokens WHERE token='" + tokNewNrm + "'")
		liveSelBatForeign := mkBatch("SELECT user_id, expires_at FROM refresh_tokens WHERE token='" + tokRecB + "'")
		hookSelBatForeign := mkBatch("SELECT user_id, expires_at FROM refresh_tokens WHERE token='" + tokRecBNrm + "'")

		// Stored-procedure & sp_execute RPCs with TDS pooled-reset bit 0x08 on live call.
		recProcA := mkRPCProc("dbo.record_heartbeat", 0, 0, "@api_key", tokRecANrm)
		recProcB := mkRPCProc("dbo.record_heartbeat", 0, 0, "@api_key", tokRecBNrm)
		liveProcAReset := mkRPCProc("dbo.record_heartbeat", 0, 0, "@api_key", tokRecA)
		liveProcAReset[1] |= 0x08
		hookProcAReset := append([]byte(nil), recProcA...)
		hookProcAReset[1] |= 0x08
		liveProcB := mkRPCProc("dbo.record_heartbeat", 0, 0, "@api_key", tokRecB)

		recSpExecA := mkRPCProc("", 12, 1, "@p1", tokRecANrm)
		recSpExecB := mkRPCProc("", 12, 1, "@p1", tokRecBNrm)
		liveSpExecAReset := mkRPCProc("", 12, 1, "@p1", tokRecA)
		liveSpExecAReset[1] |= 0x08
		hookSpExecAReset := append([]byte(nil), recSpExecA...)
		hookSpExecAReset[1] |= 0x08
		liveSpExecB := mkRPCProc("", 12, 1, "@p1", tokRecB)

		pairs := [][2][]byte{
			{liveInsRPCNew, hookInsRPCNew},
			{liveSelRPCNew, hookSelRPCNew},
			{liveSelRPCForeign, hookSelRPCForeign},
			{liveInsBatNew, hookInsBatNew},
			{liveSelBatNew, hookSelBatNew},
			{liveSelBatForeign, hookSelBatForeign},
			{liveProcAReset, hookProcAReset},
			{liveProcB, recProcB},
			{liveSpExecAReset, hookSpExecAReset},
			{liveSpExecB, recSpExecB},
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

		runNewToken := func(name string, masked bool, recIns, recSel, recForeignSel, liveIns, liveSel, liveForeignSel []byte) {
			t.Helper()
			var noiseA, noiseB []string
			if masked {
				noiseA = []string{"^" + regexp.QuoteMeta(tokRecANrm) + "$"}
				noiseB = []string{"^" + regexp.QuoteMeta(tokRecBNrm) + "$"}
			}
			mIns := mkBin(name+"-ins", recIns, "INS_OK", noiseA, models.LifetimePerTest, models.MetadataLifetimePerTest, recAt)
			mSel := mkBin(name+"-sel", recSel, "SEL_OK", noiseA, models.LifetimePerTest, models.MetadataLifetimePerTest, recAt.Add(time.Second))
			mForeign := mkBin(name+"-foreign", recForeignSel, "SEL_FOREIGN_T2", noiseB, models.LifetimePerTest, models.MetadataLifetimePerTest, recAt.Add(20*time.Second))
			allRec := []*models.Mock{mIns, mSel, mForeign}
			mm := proxy.NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mm.Close)
			mm.SetExactMatching(true)
			mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
			mm.SeedRecordedWindows([]models.TestWindow{
				{TestCase: "T1", Start: recAt.Add(-time.Second), End: recAt.Add(10 * time.Second)},
				{TestCase: "T2", Start: recAt.Add(15 * time.Second), End: recAt.Add(25 * time.Second)},
			})
			mm.SetColdCacheOwners(map[string]string{mIns.Name: "T1", mSel.Name: "T1", mForeign.Name: "T2"}, []string{"T1", "T2"}, nil, false)
			mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
				for _, m := range allRec {
					cp := m.DeepCopy()
					if !visit(cp.Name, func() (*models.Mock, error) { return cp, nil }) {
						break
					}
				}
				return nil
			})
			mm.SetMocksWithWindow([]*models.Mock{mIns, mSel}, nil, models.BaseTime, recAt.Add(time.Hour))
			mm.ServeExactTest("T1", []*models.Mock{mIns, mSel})

			// 1. Foreign token belonging to T2 MUST be refused (must never steal T1's mSel).
			if okF, respF, _ := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveForeignSel}, mm); okF {
				t.Fatalf("%s foreign token SELECT must refuse, got %+v", name, respF)
			}
			// 2. INSERT with brand-new replay-created token MUST serve.
			okI, respI, errI := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveIns}, mm)
			if errI != nil || !okI || len(respI) == 0 || respI[0].Message[0].Data != "INS_OK" {
				t.Fatalf("%s INSERT new token: want INS_OK, got ok=%v resp=%+v err=%v", name, okI, respI, errI)
			}
			// 3. SELECT with that same brand-new token MUST serve (never refused by hook).
			okS, respS, errS := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveSel}, mm)
			if errS != nil || !okS || len(respS) == 0 || respS[0].Message[0].Data != "SEL_OK" {
				t.Fatalf("%s SELECT new token: want SEL_OK, got ok=%v resp=%+v err=%v", name, okS, respS, errS)
			}
		}

		runNewToken("rpc-masked", true, recInsRPCMasked, recSelRPCMasked, recSelRPCForeignMasked, liveInsRPCNew, liveSelRPCNew, liveSelRPCForeign)
		runNewToken("rpc-clear", false, recInsRPCClear, recSelRPCClear, recSelRPCForeignClear, liveInsRPCNew, liveSelRPCNew, liveSelRPCForeign)
		runNewToken("batch-masked", true, recInsBatMasked, recSelBatMasked, recSelBatForeignMasked, liveInsBatNew, liveSelBatNew, liveSelBatForeign)
		runNewToken("batch-clear", false, recInsBatClear, recSelBatClear, recSelBatForeignClear, liveInsBatNew, liveSelBatNew, liveSelBatForeign)

		// Stored-procedure & sp_execute A, A, B with TDS pooled-reset 0x08 status bit.
		for _, tc := range []struct {
			name         string
			recA, recB   []byte
			liveA, liveB []byte
		}{
			{"stored-proc-reset-aab", recProcA, recProcB, liveProcAReset, liveProcB},
			{"sp-execute-reset-aab", recSpExecA, recSpExecB, liveSpExecAReset, liveSpExecB},
		} {
			mA := mkBin(tc.name+"-a", tc.recA, "ID_USER_A", []string{"^" + regexp.QuoteMeta(tokRecANrm) + "$"}, models.LifetimeSession, models.MetadataLifetimeSession, recAt)
			mB := mkBin(tc.name+"-b", tc.recB, "ID_USER_B", []string{"^" + regexp.QuoteMeta(tokRecBNrm) + "$"}, models.LifetimeSession, models.MetadataLifetimeSession, recAt.Add(time.Second))
			mm := proxy.NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mm.Close)
			mm.SetExactMatching(true)
			mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
			mm.SeedRecordedWindows([]models.TestWindow{
				{TestCase: "T0", Start: recAt.Add(-2 * time.Minute), End: recAt.Add(-time.Minute)},
				{TestCase: "T1", Start: recAt.Add(5 * time.Minute), End: recAt.Add(6 * time.Minute)},
			})
			mm.SetMocksWithWindow(nil, []*models.Mock{mA, mB}, models.BaseTime, recAt.Add(time.Hour))
			mm.ServeExactBackground(models.RecordedWithS12Routing, []string{mA.Name, mB.Name}, nil)
			mm.ServeExactTest("T0", nil)
			mm.ServeExactPool("gap-1", []string{mA.Name, mB.Name})
			for i, step := range []struct {
				req  []byte
				want string
			}{
				{tc.liveA, "ID_USER_A"},
				{tc.liveA, "ID_USER_A"},
				{tc.liveB, "ID_USER_B"},
			} {
				ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{step.req}, mm)
				if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != step.want {
					t.Fatalf("%s call %d: want %q, got ok=%v resp=%+v err=%v", tc.name, i, step.want, ok, resp, err)
				}
			}
		}
	})

	t.Run("JSONInTDS_DiskPauses_And_Login7_O1_And_OversizedIsolation", func(t *testing.T) {
		encU16 := func(s string) []byte {
			u := utf16.Encode([]rune(s))
			b := make([]byte, len(u)*2)
			for i, v := range u {
				binary.LittleEndian.PutUint16(b[i*2:], v)
			}
			return b
		}
		wrapTDS := func(pktType, status byte, body []byte) []byte {
			pkt := make([]byte, 8+len(body))
			pkt[0] = pktType
			pkt[1] = status
			binary.BigEndian.PutUint16(pkt[2:4], uint16(len(pkt)))
			copy(pkt[8:], body)
			return pkt
		}
		mkNV := func(name, val string) []byte {
			nb := encU16(name)
			vb := encU16(val)
			var p []byte
			p = append(p, byte(len(nb)/2))
			p = append(p, nb...)
			p = append(p, 0x00, 0xe7)
			p = binary.LittleEndian.AppendUint16(p, 8000)
			p = append(p, 0x09, 0x04, 0xd0, 0x00, 0x34)
			p = binary.LittleEndian.AppendUint16(p, uint16(len(vb)))
			p = append(p, vb...)
			return p
		}
		const sqlOpenJSON = "SELECT o.value FROM own o JOIN OPENJSON(@p1, '$.filters') WITH (field NVARCHAR(32), value NVARCHAR(64)) f ON o.id = f.value AND f.field = N'customer_id' WHERE '2026-12-29' = @p2"
		mkOpenJSONRPC := func(reqID, email, custID string) []byte {
			j := fmt.Sprintf(`{"request_id":%q,"email":%q,"filters":[{"field":"customer_id","value":%q},{"field":"status","value":"open"}]}`, reqID, email, custID)
			var body []byte
			body = binary.LittleEndian.AppendUint32(body, 22)
			body = binary.LittleEndian.AppendUint32(body, 18)
			body = binary.LittleEndian.AppendUint16(body, 0x0002)
			body = append(body, make([]byte, 12)...)
			body = append(body, 0xff, 0xff, 0x0a, 0x00, 0x00, 0x00) // sp_executesql
			body = append(body, mkNV("", sqlOpenJSON)...)
			body = append(body, mkNV("", "@p1 nvarchar(max),@p2 nvarchar(32)")...)
			body = append(body, mkNV("@p1", j)...)
			body = append(body, mkNV("@p2", "2026-12-29")...)
			return wrapTDS(0x03, 0x01, body)
		}
		mkBigRPC := func(val string) []byte {
			var body []byte
			body = binary.LittleEndian.AppendUint32(body, 22)
			body = binary.LittleEndian.AppendUint32(body, 18)
			body = binary.LittleEndian.AppendUint16(body, 0x0002)
			body = append(body, make([]byte, 12)...)
			pb := encU16("dbo.big")
			body = binary.LittleEndian.AppendUint16(body, uint16(len(pb)/2))
			body = append(body, pb...)
			body = append(body, 0x00, 0x00)
			body = append(body, mkNV("@p1", val)...)
			return wrapTDS(0x03, 0x01, body)
		}
		mkLogin7 := func(user, pw, dbName string) []byte {
			uUTF16 := encU16(user)
			pwUTF16 := encU16(pw)
			for i := range pwUTF16 {
				b := pwUTF16[i]
				pwUTF16[i] = ((b << 4) | (b >> 4)) ^ 0xA5
			}
			dbUTF16 := encU16(dbName)
			const fixedLen = 94
			buf := make([]byte, fixedLen)
			binary.LittleEndian.PutUint32(buf[4:8], 0x74000004)
			binary.LittleEndian.PutUint32(buf[8:12], 4096)
			off := uint16(fixedLen)
			put := func(offPos int, data []byte) {
				binary.LittleEndian.PutUint16(buf[offPos:offPos+2], off)
				binary.LittleEndian.PutUint16(buf[offPos+2:offPos+4], uint16(len(data)/2))
				buf = append(buf, data...)
				off += uint16(len(data))
			}
			put(40, uUTF16)
			put(44, pwUTF16)
			put(68, dbUTF16)
			binary.LittleEndian.PutUint32(buf[0:4], uint32(len(buf)))
			return wrapTDS(0x10, 0x01, buf)
		}

		recBase := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
		liveNow := recBase.Add(2 * time.Hour)

		// Build 40 masked OPENJSON rows across 4 pauses: pauses 1..2 (resident in RAM)
		// and pauses 3..4 (disk-only via RecordedAll), plus 1 PII-masked Login7.
		var resident []*models.Mock
		var allDisk []*models.Mock
		hookMap := make(map[string][]byte)
		owners := make(map[string]string)

		recLogin := mkBin("login7-0", mkLogin7("sa", "fake9999999999", "appdb"), "LOGIN_OK",
			[]string{"^fake9999999999$"}, models.LifetimeSession, models.MetadataLifetimeSession, recBase.Add(-2*time.Minute))
		recLogin.Spec.Metadata[models.PIIMetadataKey] = "hmac-sha256:login"
		recLogin.Spec.Metadata[models.PIIFieldsMetadataKey] = "password: generic.password"
		resident = append(resident, recLogin)
		allDisk = append(allDisk, recLogin)
		owners[recLogin.Name] = ""

		const nRecs = 40
		for i := 0; i < nRecs; i++ {
			custUUID := fmt.Sprintf("11111111-1111-4111-8111-%012d", i+1)
			recReqID := fmt.Sprintf("22222222-2222-4222-8222-%012d", i+1)
			liveReqID := fmt.Sprintf("33333333-3333-4333-8333-%012d", i+1)
			realEmail := fmt.Sprintf("user%04d@shop-mail.com", i+1)
			fakeEmail := fmt.Sprintf("mask%04d@shop-mail.tst", i+1)
			pauseOff := time.Duration(i/10) * 10 * time.Minute
			ts := recBase.Add(pauseOff + time.Duration(i%10)*time.Second)

			recRaw := mkOpenJSONRPC(recReqID, fakeEmail, custUUID)
			liveRaw := mkOpenJSONRPC(liveReqID, realEmail, custUUID)
			hookRaw := mkOpenJSONRPC(liveReqID, fakeEmail, custUUID)
			hookMap[string(liveRaw)] = hookRaw

			m := mkBin(fmt.Sprintf("cust-%02d", i+1), recRaw, "own-"+custUUID,
				[]string{"^" + regexp.QuoteMeta(fakeEmail) + "$"},
				models.LifetimeSession, models.MetadataLifetimeSession, ts)
			m.Spec.Metadata[models.PIIMetadataKey] = "hmac-sha256:email"
			m.Spec.Metadata[models.PIIFieldsMetadataKey] = "email: p1.email"
			allDisk = append(allDisk, m)
			owners[m.Name] = ""
			if i < 20 {
				resident = append(resident, m)
			}
		}

		// Foreign email on cust-25 (disk pause 3): must refuse.
		foreignLive := mkOpenJSONRPC("44444444-4444-4444-8444-000000000025", "user0001@shop-mail.com", "11111111-1111-4111-8111-000000000025")
		foreignHook := mkOpenJSONRPC("44444444-4444-4444-8444-000000000025", "mask0001@shop-mail.tst", "11111111-1111-4111-8111-000000000025")
		hookMap[string(foreignLive)] = foreignHook

		// Never-recorded customer UUID: must refuse in O(1).
		neverLive := mkOpenJSONRPC("55555555-5555-4555-8555-000000000099", "nobody@shop-mail.com", "99999999-9999-4999-8999-000000000099")
		neverHook := mkOpenJSONRPC("55555555-5555-4555-8555-000000000099", "mask9999@shop-mail.tst", "99999999-9999-4999-8999-000000000099")
		hookMap[string(neverLive)] = neverHook

		t.Cleanup(func() { generic.SetPayloadHook(nil) })
		generic.SetPayloadHook(func(_ models.Kind, msg models.OutputBinary) (models.OutputBinary, bool) {
			raw, err := base64.StdEncoding.DecodeString(msg.Data)
			if err != nil {
				return models.OutputBinary{}, false
			}
			if h, ok := hookMap[string(raw)]; ok {
				return models.OutputBinary{Type: "binary", Data: base64.StdEncoding.EncodeToString(h)}, true
			}
			return models.OutputBinary{}, false
		})

		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		mm.SeedRecordedWindows([]models.TestWindow{
			{TestCase: "T0", Start: recBase.Add(-5 * time.Minute), End: recBase.Add(-4 * time.Minute)},
			{TestCase: "T1", Start: recBase.Add(5 * time.Minute), End: recBase.Add(6 * time.Minute)},
			{TestCase: "T2", Start: recBase.Add(15 * time.Minute), End: recBase.Add(16 * time.Minute)},
			{TestCase: "T3", Start: recBase.Add(25 * time.Minute), End: recBase.Add(26 * time.Minute)},
		})
		mm.SetColdCacheOwners(owners, []string{"T0", "T1", "T2", "T3"}, nil, false)
		byName := make(map[string]*models.Mock, len(allDisk))
		for _, m := range allDisk {
			byName[m.Name] = m
		}
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, m := range allDisk {
				cp := m.DeepCopy()
				if !visit(cp.Name, func() (*models.Mock, error) { return cp, nil }) {
					break
				}
			}
			return nil
		})
		mm.SetRecordedByName(func(name string) (*models.Mock, error) {
			if m, ok := byName[name]; ok {
				return m.DeepCopy(), nil
			}
			return nil, nil
		})
		mm.SetMocksWithWindow(nil, resident, models.BaseTime, recBase.Add(2*time.Hour))
		resNames := make([]string, len(resident))
		for i, m := range resident {
			resNames[i] = m.Name
		}
		mm.ServeExactBackground(models.RecordedWithS12Routing, resNames, nil)
		mm.ServeExactTest("T0", nil)
		mm.ServeExactPool("gap-1", resNames)

		// 1. All 30 customers (including disk-only pauses 2 & 3!) MUST answer in gap.
		for i := 0; i < nRecs; i++ {
			custUUID := fmt.Sprintf("11111111-1111-4111-8111-%012d", i+1)
			liveReqID := fmt.Sprintf("33333333-3333-4333-8333-%012d", i+1)
			realEmail := fmt.Sprintf("user%04d@shop-mail.com", i+1)
			liveRaw := mkOpenJSONRPC(liveReqID, realEmail, custUUID)
			ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveRaw}, mm)
			want := "own-" + custUUID
			if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != want {
				t.Fatalf("gap cust-%02d: want %s, got ok=%v resp=%+v err=%v", i+1, want, ok, resp, err)
			}
		}
		// 2. Foreign email on same customer MUST refuse (0 wrong rows).
		if ok, resp, _ := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{foreignLive}, mm); ok {
			t.Fatalf("gap foreign email must refuse, got %+v", resp)
		}
		// 3. Never-recorded customer MUST refuse.
		if ok, resp, _ := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{neverLive}, mm); ok {
			t.Fatalf("gap never-recorded must refuse, got %+v", resp)
		}
		// 4. Concurrent PII-masked TDS Login7 (0x10) must serve in gap & open test, wrong user refused.
		liveLoginOK := mkLogin7("sa", "Made-Up-Pw-2026", "appdb")
		liveLoginWrongUser := mkLogin7("otheruser", "Made-Up-Pw-2026", "appdb")
		var wg sync.WaitGroup
		errCh := make(chan error, 32)
		for g := 0; g < 32; g++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveLoginOK}, mm)
				if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "LOGIN_OK" {
					errCh <- fmt.Errorf("gap login7: ok=%v resp=%+v err=%v", ok, resp, err)
				}
			}()
		}
		wg.Wait()
		close(errCh)
		for e := range errCh {
			t.Fatal(e)
		}
		if ok, resp, _ := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveLoginWrongUser}, mm); ok {
			t.Fatalf("gap login7 wrong user must refuse, got %+v", resp)
		}

		// 5. Open test: all 30 customers (incl. disk pauses 2..3) + concurrent Login7 MUST answer, foreign refused.
		mm.ServeExactTest("T1", nil)
		for i := 0; i < nRecs; i++ {
			custUUID := fmt.Sprintf("11111111-1111-4111-8111-%012d", i+1)
			liveReqID := fmt.Sprintf("33333333-3333-4333-8333-%012d", i+1)
			realEmail := fmt.Sprintf("user%04d@shop-mail.com", i+1)
			liveRaw := mkOpenJSONRPC(liveReqID, realEmail, custUUID)
			ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveRaw}, mm)
			want := "own-" + custUUID
			if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != want {
				t.Fatalf("open cust-%02d: want %s, got ok=%v resp=%+v err=%v", i+1, want, ok, resp, err)
			}
		}
		if ok, resp, _ := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{foreignLive}, mm); ok {
			t.Fatalf("open foreign email must refuse, got %+v", resp)
		}
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveLoginOK}, mm); err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "LOGIN_OK" {
			t.Fatalf("open login7: want LOGIN_OK, got ok=%v resp=%+v err=%v", ok, resp, err)
		}

		// 6. Oversized recording (>2048 JSON leaves) leaves only itself out and
		// never poisons TDS hook lookup for normal sibling recordings.
		var bigBuf strings.Builder
		bigBuf.WriteString("{")
		for k := 0; k < 2100; k++ {
			if k > 0 {
				bigBuf.WriteByte(',')
			}
			fmt.Fprintf(&bigBuf, `"k%04d":"val-%06d"`, k, k)
		}
		bigBuf.WriteString("}")
		mOver := mkBin("oversized-0", mkBigRPC(bigBuf.String()), "BIG_OK",
			nil, models.LifetimePerTest, models.MetadataLifetimePerTest, recBase.Add(40*time.Minute))
		mSibA := mkBin("sib-a", testBuildTDSRPCHookQuery("SELECT 1 WHERE k=@p1", "tok-sib-aaaa", "2026-12-29"), "SIB_A",
			[]string{"^tok-sib-aaaa$"}, models.LifetimePerTest, models.MetadataLifetimePerTest, recBase.Add(41*time.Minute))
		mSibB := mkBin("sib-b", testBuildTDSRPCHookQuery("SELECT 1 WHERE k=@p1", "tok-sib-bbbb", "2026-12-29"), "SIB_B",
			[]string{"^tok-sib-bbbb$"}, models.LifetimePerTest, models.MetadataLifetimePerTest, recBase.Add(42*time.Minute))
		liveSibB := testBuildTDSRPCHookQuery("SELECT 1 WHERE k=@p1", "raw-sib-bbbb", "2026-12-29")
		hookMap[string(liveSibB)] = testBuildTDSRPCHookQuery("SELECT 1 WHERE k=@p1", "tok-sib-bbbb", "2026-12-29")
		mmOver := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mmOver.Close)
		mmOver.SetExactMatching(true)
		mmOver.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		mmOver.SeedRecordedWindows([]models.TestWindow{
			{TestCase: "TA", Start: recBase.Add(39 * time.Minute), End: recBase.Add(41*time.Minute + 30*time.Second)},
			{TestCase: "TB", Start: recBase.Add(41*time.Minute + 40*time.Second), End: recBase.Add(43 * time.Minute)},
		})
		mmOver.SetColdCacheOwners(map[string]string{mOver.Name: "TA", mSibA.Name: "TA", mSibB.Name: "TB"}, []string{"TA", "TB"}, nil, false)
		mmOver.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, m := range []*models.Mock{mOver, mSibA, mSibB} {
				cp := m.DeepCopy()
				if !visit(cp.Name, func() (*models.Mock, error) { return cp, nil }) {
					break
				}
			}
			return nil
		})
		mmOver.SetMocksWithWindow([]*models.Mock{mSibA}, nil, models.BaseTime, recBase.Add(2*time.Hour))
		mmOver.ServeExactTest("TA", []*models.Mock{mSibA})
		if ok, resp, _ := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveSibB}, mmOver); ok {
			t.Fatalf("oversized sibling must not poison hook refusal of TB token, got %+v", resp)
		}
	})

	t.Run("PreloginAndLogin7_200ConcurrentConnections_O1", func(t *testing.T) {
		encU16 := func(s string) []byte {
			out := make([]byte, len(s)*2)
			for i := 0; i < len(s); i++ {
				out[i*2] = s[i]
			}
			return out
		}
		mkLogin7Burst := func(user, pw, host string, pid uint32) []byte {
			hostUTF16 := encU16(host)
			uUTF16 := encU16(user)
			pwUTF16 := encU16(pw)
			for i := range pwUTF16 {
				b := pwUTF16[i]
				pwUTF16[i] = ((b << 4) | (b >> 4)) ^ 0xA5
			}
			dbUTF16 := encU16("appdb")
			const fixedLen = 94
			buf := make([]byte, fixedLen)
			binary.LittleEndian.PutUint32(buf[4:8], 0x74000004)
			binary.LittleEndian.PutUint32(buf[8:12], 4096)
			binary.LittleEndian.PutUint32(buf[16:20], pid)
			off := uint16(fixedLen)
			put := func(offPos int, data []byte) {
				binary.LittleEndian.PutUint16(buf[offPos:offPos+2], off)
				binary.LittleEndian.PutUint16(buf[offPos+2:offPos+4], uint16(len(data)/2))
				buf = append(buf, data...)
				off += uint16(len(data))
			}
			put(36, hostUTF16)
			put(40, uUTF16)
			put(44, pwUTF16)
			put(68, dbUTF16)
			binary.LittleEndian.PutUint32(buf[0:4], uint32(len(buf)))
			pkt := make([]byte, 8+len(buf))
			pkt[0] = 0x10
			pkt[1] = 0x01
			binary.BigEndian.PutUint16(pkt[2:4], uint16(len(pkt)))
			copy(pkt[8:], buf)
			return pkt
		}
		mkPrelogin := func(threadID uint32) []byte {
			// MS-TDS PreLogin (0x12): VERSION (0x00), ENCRYPTION (0x01), THREADID (0x03), TERM (0xFF).
			payload := make([]byte, 0, 32)
			payload = append(payload, 0x00, 0x00, 0x10, 0x00, 0x06) // VERSION @16 len 6
			payload = append(payload, 0x01, 0x00, 0x16, 0x00, 0x01) // ENCRYPTION @22 len 1
			payload = append(payload, 0x03, 0x00, 0x17, 0x00, 0x04) // THREADID @23 len 4
			payload = append(payload, 0xff)                         // TERMINATOR @15
			payload = append(payload, 0x0f, 0x00, 0x00, 0x00, 0x00, 0x00)
			payload = append(payload, 0x02) // ENCRYPT_NOT_SUP
			payload = binary.BigEndian.AppendUint32(payload, threadID)
			pkt := make([]byte, 8+len(payload))
			pkt[0] = 0x12
			pkt[1] = 0x01
			binary.BigEndian.PutUint16(pkt[2:4], uint16(len(pkt)))
			copy(pkt[8:], payload)
			return pkt
		}

		recBase := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
		liveNow := recBase.Add(15 * time.Minute)
		recPre := mkPrelogin(1001)
		recLogin := mkLogin7Burst("sa", "fake-pw-999", "rec-host", 1001)
		mPre := mkBin("pre-0", recPre, "PRE_OK", nil, models.LifetimeSession, models.MetadataLifetimeSession, recBase.Add(1*time.Second))
		mLogin := mkBin("login-0", recLogin, "LOGIN_OK", []string{"^fake-pw-999$"}, models.LifetimeSession, models.MetadataLifetimeSession, recBase.Add(2*time.Second))
		mLogin.Spec.Metadata["keployPII"] = "true"
		mLogin.Spec.Metadata["keployPIIFields"] = "password: tds.password"

		pool := make([]*models.Mock, 0, 602)
		pool = append(pool, mPre, mLogin)
		for i := 0; i < 600; i++ {
			fakeEmail := fmt.Sprintf("fake%04d@example.invalid", i)
			q := testBuildTDSRPCHookQuery("SELECT id FROM dbo.orders WHERE email=@p1 AND day=@p2", fakeEmail, "2026-12-29")
			m := mkBin(fmt.Sprintf("masked-q-%d", i), q, fmt.Sprintf("row-%d", i),
				[]string{"^" + regexp.QuoteMeta(fakeEmail) + "$"}, models.LifetimeSession, models.MetadataLifetimeSession,
				recBase.Add(time.Duration(10+i)*time.Millisecond))
			m.Spec.Metadata["keployPII"] = "true"
			m.Spec.Metadata["keployPIIFields"] = "email: tds.param.@p1"
			pool = append(pool, m)
		}

		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		mm.SeedRecordedWindows([]models.TestWindow{
			{TestCase: "T1", Start: recBase.Add(5 * time.Minute), End: recBase.Add(6 * time.Minute)},
		})
		mm.SetMocksWithWindow(nil, pool, models.BaseTime, recBase.Add(2*time.Hour))
		poolNames := make([]string, len(pool))
		for i, m := range pool {
			poolNames[i] = m.Name
		}
		mm.ServeExactBackground(models.RecordedWithS12Routing, poolNames, nil)

		runBurst := func(label string) {
			var wg sync.WaitGroup
			errCh := make(chan error, 128)
			for g := 0; g < 64; g++ {
				g := g
				wg.Add(1)
				go func() {
					defer wg.Done()
					pre := mkPrelogin(uint32(50000 + g))
					if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{pre}, mm); err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "PRE_OK" {
						errCh <- fmt.Errorf("%s prelogin g=%d: ok=%v resp=%+v err=%v", label, g, ok, resp, err)
						return
					}
					login := mkLogin7Burst("sa", "real-live-pw", "live-host", uint32(50000+g))
					if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{login}, mm); err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "LOGIN_OK" {
						errCh <- fmt.Errorf("%s login7 g=%d: ok=%v resp=%+v err=%v", label, g, ok, resp, err)
						return
					}
				}()
			}
			wg.Wait()
			close(errCh)
			for e := range errCh {
				t.Fatal(e)
			}
		}

		// Both gap (between tests) and open test must serve all 64 concurrent
		// changed-THREADID PreLogin + PII-masked Login7 handshakes cleanly.
		runBurst("gap")
		mm.ServeExactTest("T1", nil)
		runBurst("open")
	})

	t.Run("One3kMail_AllMaskedEmail_RAMAndDisk_200Concurrent", func(t *testing.T) {
		const nRecs = 400
		const nRAM = 200
		recBase := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
		liveNow := recBase.Add(2 * time.Hour)

		hookMap := make(map[string][]byte, nRecs+4)
		var ramPool []*models.Mock
		var allDisk []*models.Mock
		owners := make(map[string]string, nRecs)
		for i := 0; i < nRecs; i++ {
			realEmail := fmt.Sprintf("real-cust-%04d@shop.example", i+1)
			fakeEmail := fmt.Sprintf("fake-cust-%04d@mask.invalid", i+1)
			recRaw := testBuildTDSRPCHookQuery("SELECT o.id FROM dbo.mail_orders o WHERE o.email = @p1", fakeEmail, "2026-12-29")
			liveRaw := testBuildTDSRPCHookQuery("SELECT o.id FROM dbo.mail_orders o WHERE o.email = @p1", realEmail, "2026-12-29")
			hookMap[string(liveRaw)] = recRaw
			pauseIdx := i / 100
			ts := recBase.Add(time.Duration(pauseIdx*10)*time.Minute + time.Duration(i%100)*time.Millisecond)
			m := mkBin(fmt.Sprintf("mail-%04d", i+1), recRaw, fmt.Sprintf("mail-row-%04d", i+1),
				[]string{"^" + regexp.QuoteMeta(fakeEmail) + "$"}, models.LifetimeSession, models.MetadataLifetimeSession, ts)
			m.Spec.Metadata["keployPII"] = "true"
			m.Spec.Metadata["keployPIIFields"] = "email: tds.param.@p1"
			allDisk = append(allDisk, m)
			owners[m.Name] = ""
			if i < nRAM {
				ramPool = append(ramPool, m)
			}
		}
		foreignLive := testBuildTDSRPCHookQuery("SELECT o.id FROM dbo.mail_orders o WHERE o.email = @p1", "nobody@shop.example", "2026-12-29")
		hookMap[string(foreignLive)] = testBuildTDSRPCHookQuery("SELECT o.id FROM dbo.mail_orders o WHERE o.email = @p1", "fake-nobody@mask.invalid", "2026-12-29")

		var hookMu sync.RWMutex
		generic.SetPayloadHook(func(_ models.Kind, msg models.OutputBinary) (models.OutputBinary, bool) {
			raw, err := base64.StdEncoding.DecodeString(msg.Data)
			if err != nil {
				return models.OutputBinary{}, false
			}
			hookMu.RLock()
			out, ok := hookMap[string(raw)]
			hookMu.RUnlock()
			if !ok {
				return models.OutputBinary{}, false
			}
			return models.OutputBinary{Type: "binary", Data: base64.StdEncoding.EncodeToString(out)}, true
		})
		t.Cleanup(func() { generic.SetPayloadHook(nil) })

		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		mm.SeedRecordedWindows([]models.TestWindow{
			{TestCase: "T0", Start: recBase.Add(-5 * time.Minute), End: recBase.Add(-4 * time.Minute)},
			{TestCase: "T1", Start: recBase.Add(5 * time.Minute), End: recBase.Add(6 * time.Minute)},
			{TestCase: "T2", Start: recBase.Add(15 * time.Minute), End: recBase.Add(16 * time.Minute)},
			{TestCase: "T3", Start: recBase.Add(25 * time.Minute), End: recBase.Add(26 * time.Minute)},
		})
		mm.SetColdCacheOwners(owners, []string{"T0", "T1", "T2", "T3"}, nil, false)
		byName := make(map[string]*models.Mock, len(allDisk))
		for _, m := range allDisk {
			byName[m.Name] = m
		}
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, m := range allDisk {
				cp := m.DeepCopy()
				if !visit(cp.Name, func() (*models.Mock, error) { return cp, nil }) {
					break
				}
			}
			return nil
		})
		mm.SetRecordedByName(func(name string) (*models.Mock, error) {
			if m, ok := byName[name]; ok {
				return m.DeepCopy(), nil
			}
			return nil, nil
		})
		mm.SetMocksWithWindow(nil, ramPool, models.BaseTime, recBase.Add(3*time.Hour))
		ramNames := make([]string, len(ramPool))
		for i, m := range ramPool {
			ramNames[i] = m.Name
		}
		mm.ServeExactBackground(models.RecordedWithS12Routing, ramNames, nil)
		mm.ServeExactTest("T0", nil)
		mm.ServeExactPool("gap-1", ramNames)

		verify200 := func(label string) {
			var wg sync.WaitGroup
			errCh := make(chan error, 200)
			for c := 0; c < 200; c++ {
				c := c
				wg.Add(1)
				go func() {
					defer wg.Done()
					// Cover both RAM (0..99) and disk-only (200..299) recordings.
					idx := c
					if c >= 100 {
						idx = 200 + (c - 100)
					}
					realEmail := fmt.Sprintf("real-cust-%04d@shop.example", idx+1)
					liveRaw := testBuildTDSRPCHookQuery("SELECT o.id FROM dbo.mail_orders o WHERE o.email = @p1", realEmail, "2026-12-29")
					ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveRaw}, mm)
					want := fmt.Sprintf("mail-row-%04d", idx+1)
					if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != want {
						errCh <- fmt.Errorf("%s caller=%d idx=%d: want %s got ok=%v resp=%+v err=%v", label, c, idx+1, want, ok, resp, err)
					}
				}()
			}
			wg.Wait()
			close(errCh)
			for e := range errCh {
				t.Fatal(e)
			}
			if ok, resp, _ := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{foreignLive}, mm); ok {
				t.Fatalf("%s foreign unrecorded email must refuse, got %+v", label, resp)
			}
		}

		verify200("gap")
		mm.ServeExactTest("T1", nil)
		verify200("open")
	})

	t.Run("HeldScopeElsewhere_AllMaskedEmail_200Concurrent_O1", func(t *testing.T) {
		// Regression for the 50.4s pause race: when 200 concurrent callers run
		// on a heldScope whose StagingEpoch/StagingGenerationByKind return
		// ElsewhereGeneration while RecordedSetGen still matches MockManager's
		// kept generation, whole-set ShapeBucketIndex MUST reuse rootDb's
		// cached index in O(1) instead of falling back to per-caller scans.
		generic.SetPayloadHook(nil)
		t.Cleanup(func() { generic.SetPayloadHook(nil) })

		recBase := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
		const nMocks = 300
		pool := make([]*models.Mock, 0, nMocks)
		poolNames := make([]string, 0, nMocks)
		for i := 0; i < nMocks; i++ {
			maskedEmail := fmt.Sprintf("mask-%04d@pii.example", i+1)
			raw := testBuildTDSRPCHookQuery("SELECT o.id FROM dbo.mail_orders o WHERE o.email = @p1", maskedEmail, "")
			m := &models.Mock{
				Version: models.GetVersion(),
				Name:    fmt.Sprintf("pii-mail-%04d", i+1),
				Kind:    models.GENERIC,
				Noise:   []string{"^" + maskedEmail + "$"},
				Spec: models.MockSpec{
					ReqTimestampMock: recBase.Add(time.Duration(i+1) * time.Second),
					GenericRequests: []models.Payload{{
						Origin:  models.FromClient,
						Message: []models.OutputBinary{{Type: "binary", Data: base64.StdEncoding.EncodeToString(raw)}},
					}},
					GenericResponses: []models.Payload{{
						Origin:  models.FromServer,
						Message: []models.OutputBinary{{Type: "utf-8", Data: fmt.Sprintf("row-%04d", i+1)}},
					}},
				},
			}
			m.TestModeInfo.IsFiltered = false
			pool = append(pool, m)
			poolNames = append(poolNames, m.Name)
		}
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return recBase.Add(2 * time.Hour), true })
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, m := range pool {
				cp := m.DeepCopy()
				if !visit(cp.Name, func() (*models.Mock, error) { return cp, nil }) {
					break
				}
			}
			return nil
		})
		mm.SetMocksWithWindow(nil, pool, models.BaseTime, recBase.Add(3*time.Hour))
		mm.ServeExactBackground(models.RecordedWithS12Routing, poolNames, nil)
		mm.ServeExactTest("T0", nil)
		mm.ServeExactPool("gap-1", poolNames)

		elsewhereDB := &testElsewhereHeldScopeDB{MockManager: mm}
		start := time.Now()
		var wg sync.WaitGroup
		errCh := make(chan error, 200)
		for c := 0; c < 200; c++ {
			c := c
			wg.Add(1)
			go func() {
				defer wg.Done()
				liveRaw := testBuildTDSRPCHookQuery("SELECT o.id FROM dbo.mail_orders o WHERE o.email = @p1", fmt.Sprintf("live-unrec-%04d@pii.example", c), "")
				ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveRaw}, elsewhereDB)
				if err != nil {
					errCh <- fmt.Errorf("caller=%d err=%v", c, err)
					return
				}
				if ok {
					errCh <- fmt.Errorf("caller=%d: all-masked unrecorded email must refuse, got %+v", c, resp)
				}
			}()
		}
		wg.Wait()
		close(errCh)
		for e := range errCh {
			t.Fatal(e)
		}
		if elapsed := time.Since(start); elapsed > 10*time.Second {
			t.Fatalf("elsewhere heldScope 200c all-masked refusal took %v (>10s), regressed to O(N) walk", elapsed)
		}
	})
}

type testElsewhereHeldScopeDB struct {
	*proxy.MockManager
}

func (d *testElsewhereHeldScopeDB) RootMockMemDb() integrations.MockMemDb {
	return d.MockManager
}

func (d *testElsewhereHeldScopeDB) StagingEpoch() uint64 {
	return integrations.ElsewhereGeneration
}

func (d *testElsewhereHeldScopeDB) StagingGeneration() uint64 {
	return integrations.ElsewhereGeneration
}

func (d *testElsewhereHeldScopeDB) StagingGenerationByKind(models.Kind) uint64 {
	return integrations.ElsewhereGeneration
}

func (d *testElsewhereHeldScopeDB) OutsidePoolRevision(models.Kind) uint64 {
	return integrations.ElsewhereGeneration
}
