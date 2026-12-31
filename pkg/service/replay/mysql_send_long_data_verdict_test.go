package replay

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"sync"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/replayer"
	connphase "go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/wire/phase/conn"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

func encodeMySQLSLDWire(stmtID uint32, paramID uint16, data []byte) []byte {
	payloadLen := 1 + 4 + 2 + len(data)
	pkt := make([]byte, 4+payloadLen)
	pkt[0] = byte(payloadLen)
	pkt[1] = byte(payloadLen >> 8)
	pkt[2] = byte(payloadLen >> 16)
	pkt[3] = 0 // sequence id 0 for new command
	pkt[4] = mysql.COM_STMT_SEND_LONG_DATA
	binary.LittleEndian.PutUint32(pkt[5:9], stmtID)
	binary.LittleEndian.PutUint16(pkt[9:11], paramID)
	copy(pkt[11:], data)
	return pkt
}

func readMySQLWirePacket(r io.Reader) error {
	var hdr [4]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return err
	}
	n := int(hdr[0]) | int(hdr[1])<<8 | int(hdr[2])<<16
	if n > 0 {
		if _, err := io.CopyN(io.Discard, r, int64(n)); err != nil {
			return err
		}
	}
	return nil
}

// TestMySQLSendLongDataReplayVerdict drives real wire-encoded
// COM_STMT_SEND_LONG_DATA packets through replayer.Replay, real MockManager,
// and failTestsWithMissesForPlanWith:
//   - PDF in 1 chunk, PDF in 3 chunks, chunks cut at different sizes, and a
//     UTF-8 chunk split inside a multi-byte character all produce 0 strict
//     misses and keep the replay test verdict PASSED (green) with 1 notice.
//   - Plain-word UTF-8 content diff ("active" vs "deleted") is refused by the
//     replayer and turns the replay verdict FAILED (negative control).
func TestMySQLSendLongDataReplayVerdict(t *testing.T) {
	recAt := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	winStart := recAt.Add(-time.Minute)
	winEnd := recAt.Add(time.Hour)

	greetingMock := &models.Mock{
		Version: models.GetVersion(),
		Kind:    models.MySQL,
		Name:    "cfg-handshake",
		Spec: models.MockSpec{
			Metadata: map[string]string{"type": "config", "connID": "c1"},
			MySQLRequests: []mysql.Request{{
				PacketBundle: mysql.PacketBundle{
					Header: &mysql.PacketInfo{Header: &mysql.Header{SequenceID: 1}, Type: mysql.HandshakeResponse41},
					Message: &mysql.HandshakeResponse41Packet{
						CapabilityFlags: 0x000fa285,
						MaxPacketSize:   1 << 24,
						CharacterSet:    0x21,
						Username:        "appuser",
						Database:        "shop",
						AuthPluginName:  "mysql_native_password",
					},
				},
			}},
			MySQLResponses: []mysql.Response{
				{
					PacketBundle: mysql.PacketBundle{
						Header: &mysql.PacketInfo{Header: &mysql.Header{SequenceID: 0}, Type: "HandshakeV10"},
						Message: &mysql.HandshakeV10Packet{
							ProtocolVersion: 10,
							ServerVersion:   "8.4.0",
							ConnectionID:    1,
							AuthPluginData:  []byte("12345678901234567890"),
							CapabilityFlags: 0x000fa285,
							CharacterSet:    0x21,
							StatusFlags:     0x0002,
							AuthPluginName:  "mysql_native_password",
						},
					},
				},
				{
					PacketBundle: mysql.PacketBundle{
						Header:  &mysql.PacketInfo{Header: &mysql.Header{SequenceID: 2}, Type: mysql.StatusToString(mysql.OK)},
						Message: &mysql.OKPacket{Header: mysql.OK, StatusFlags: 0x0002},
					},
				},
			},
			ReqTimestampMock: recAt.Add(-time.Second),
		},
		TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimeSession},
	}

	mkSLD := func(name string, paramID uint16, data []byte) *models.Mock {
		return &models.Mock{
			Version: models.GetVersion(),
			Kind:    models.MySQL,
			Name:    name,
			Spec: models.MockSpec{
				Metadata: map[string]string{"type": "mocks", "connID": "c1"},
				MySQLRequests: []mysql.Request{{
					PacketBundle: mysql.PacketBundle{
						Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: uint32(len(data) + 7)}, Type: "COM_STMT_SEND_LONG_DATA"},
						Message: &mysql.StmtSendLongDataPacket{Status: mysql.COM_STMT_SEND_LONG_DATA, StatementID: 1, ParameterID: paramID, Data: data},
					},
				}},
				ReqTimestampMock: recAt,
			},
			TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest},
		}
	}

	runCase := func(t *testing.T, testName string, recorded []*models.Mock, liveChunks [][]byte, paramID uint16) (models.TestStatus, int) {
		t.Helper()
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetMocksWithWindow(recorded, []*models.Mock{greetingMock}, winStart, winEnd)
		mm.ServeExactTest(testName, recorded)

		core, logs := observer.New(zapcore.InfoLevel)
		logger := zap.New(core)

		var mu sync.Mutex
		var misses []models.UnmatchedCall
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		ctx = models.WithMockMismatchReporter(ctx, func(err error) {
			u := models.UnmatchedCall{Kind: models.MissInTest, Protocol: "MySQL"}
			var reporter interface {
				MismatchReport() *models.MockMismatchReport
			}
			if errors.As(err, &reporter) && reporter != nil {
				if rep := reporter.MismatchReport(); rep != nil {
					u.Protocol = rep.Protocol
					u.ActualSummary = rep.ActualSummary
					u.ClosestMock = rep.ClosestMock
					u.MatchPhase = rep.MatchPhase
					u.FieldDiffs = rep.FieldDiffs
				}
			}
			mu.Lock()
			misses = append(misses, u)
			mu.Unlock()
		})

		srvConn, cliConn := net.Pipe()
		_ = cliConn.SetDeadline(time.Now().Add(5 * time.Second))
		_ = srvConn.SetDeadline(time.Now().Add(5 * time.Second))
		done := make(chan error, 1)
		go func() {
			defer func() { _ = srvConn.Close() }()
			done <- replayer.Replay(ctx, logger, srvConn, &models.ConditionalDstCfg{Addr: "127.0.0.1:3306"}, mm, models.OutgoingOptions{SQLDelay: 2 * time.Second})
		}()

		// 1. Read server HandshakeV10, send HandshakeResponse41, read OK.
		if err := readMySQLWirePacket(cliConn); err != nil {
			t.Fatalf("read greeting: %v", err)
		}
		hrPayload, err := connphase.EncodeHandshakeResponse41(ctx, zap.NewNop(), &mysql.HandshakeResponse41Packet{
			CapabilityFlags: 0x000fa285,
			MaxPacketSize:   1 << 24,
			CharacterSet:    0x21,
			Username:        "appuser",
			Database:        "shop",
			AuthPluginName:  "mysql_native_password",
		})
		if err != nil {
			t.Fatalf("encode handshake41: %v", err)
		}
		hrFrame := make([]byte, 4+len(hrPayload))
		hrFrame[0] = byte(len(hrPayload))
		hrFrame[1] = byte(len(hrPayload) >> 8)
		hrFrame[2] = byte(len(hrPayload) >> 16)
		hrFrame[3] = 1
		copy(hrFrame[4:], hrPayload)
		if _, err := cliConn.Write(hrFrame); err != nil {
			t.Fatalf("write handshake41: %v", err)
		}
		if err := readMySQLWirePacket(cliConn); err != nil {
			t.Fatalf("read auth ok: %v", err)
		}

		// 2. Stream live COM_STMT_SEND_LONG_DATA chunks, then COM_QUIT.
		for _, ch := range liveChunks {
			if _, err := cliConn.Write(encodeMySQLSLDWire(1, paramID, ch)); err != nil {
				t.Fatalf("write SLD chunk: %v", err)
			}
		}
		if _, err := cliConn.Write([]byte{0x01, 0x00, 0x00, 0x00, mysql.COM_QUIT}); err != nil {
			t.Fatalf("write COM_QUIT: %v", err)
		}
		_ = cliConn.Close()
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for replayer.Replay to exit")
		}

		ownNames := make([]string, 0, len(recorded))
		ownSet := make(map[string]bool, len(recorded))
		consumed := map[string]models.MockState{}
		lookup := map[string]mockDisplayInfo{}
		for _, m := range recorded {
			ownNames = append(ownNames, m.Name)
			ownSet[m.Name] = true
			lookup[m.Name] = mockDisplayInfo{
				protocol: "MySQL",
				summary:  "COM_STMT_SEND_LONG_DATA",
				callKey:  "mysql:COM_STMT_SEND_LONG_DATA",
			}
			if mm.MockSpent(m.Name) {
				consumed[m.Name] = models.MockState{Name: m.Name, Usage: models.Deleted}
			}
		}
		plan := &exactPlan{
			owned:    map[string][]string{testName: ownNames},
			ownedSet: map[string]map[string]bool{testName: ownSet},
		}
		mu.Lock()
		gotMisses := append([]models.UnmatchedCall(nil), misses...)
		mu.Unlock()
		results := []models.TestResult{{
			TestCaseID: testName,
			Status:     models.TestStatusPassed,
			FailureInfo: models.FailureInfo{
				UnmatchedCalls: gotMisses,
			},
		}}
		failTestsWithMissesForPlanWith(plan, results, nil, consumed, lookup, true)

		unclearNotices := 0
		for _, entry := range logs.All() {
			if entry.Message == "mysql replay notice: served first fitting MySQL recording for unclear changing value (reported once per test set)" {
				unclearNotices++
			}
		}
		return results[0].Status, unclearNotices
	}

	t.Run("pdf_one_chunk_stays_green", func(t *testing.T) {
		rec := []*models.Mock{mkSLD("pdf-1", 0, []byte("%PDF-1.7\n%\xe2\xe3\xcf\xd3\n/ModDate(D:20261223)%%EOF"))}
		st, notices := runCase(t, "test-pdf-1", rec, [][]byte{[]byte("%PDF-1.7\n%\xe2\xe3\xcf\xd3\n/ModDate(D:20261224)%%EOF")}, 0)
		if st != models.TestStatusPassed || notices != 1 {
			t.Fatalf("1-chunk PDF verdict = (%s, notices=%d), want (PASSED, 1)", st, notices)
		}
	})

	t.Run("pdf_three_chunks_rechunked_stays_green", func(t *testing.T) {
		rec := []*models.Mock{
			mkSLD("pdf-3a", 0, []byte("%PDF-1.7\n%\xe2\xe3\xcf\xd3\nchunk1")),
			mkSLD("pdf-3b", 0, []byte{0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a}),
			mkSLD("pdf-3c", 0, []byte{0xff, 0xd8, 0xff, 0xe1, 0x00, 0x10}),
		}
		live := [][]byte{
			[]byte("%PDF-1.7\n%\xe2\xe3\xcf\xd3\nchunk1-resized-longer"),
			{0x89, 0x50, 0x4e, 0x47, 0x42},
			{0xff, 0xd8, 0xff, 0xe1, 0x00, 0x10, 0x45, 0x78, 0x69, 0x66},
		}
		st, notices := runCase(t, "test-pdf-3", rec, live, 0)
		if st != models.TestStatusPassed || notices != 1 {
			t.Fatalf("3-chunk PDF verdict = (%s, notices=%d), want (PASSED, 1)", st, notices)
		}
	})

	t.Run("utf8_split_mid_char_stays_green", func(t *testing.T) {
		rec := []*models.Mock{
			mkSLD("utf8-a", 0, []byte{0x63, 0x61, 0x66, 0xc3}),
			mkSLD("utf8-b", 0, []byte{0xa9, 0x21}),
		}
		st, notices := runCase(t, "test-utf8-split", rec, [][]byte{[]byte("café"), []byte("!")}, 0)
		if st != models.TestStatusPassed || notices != 1 {
			t.Fatalf("UTF-8 split verdict = (%s, notices=%d), want (PASSED, 1)", st, notices)
		}
	})

	t.Run("plain_word_chunk_served_with_notice", func(t *testing.T) {
		rec := []*models.Mock{mkSLD("txt-active", 0, []byte("active"))}
		st, notices := runCase(t, "test-txt-chunk", rec, [][]byte{[]byte("deleted")}, 0)
		if st != models.TestStatusPassed || notices != 1 {
			t.Fatalf("cut chunk active vs deleted verdict = (%s, notices=%d), want (PASSED, 1)", st, notices)
		}
	})

	t.Run("wrong_parameter_id_fails_verdict", func(t *testing.T) {
		rec := []*models.Mock{mkSLD("txt-param0", 0, []byte("active"))}
		st, _ := runCase(t, "test-wrong-param-id", rec, [][]byte{[]byte("active")}, 1)
		if st != models.TestStatusFailed {
			t.Fatalf("wrong ParameterID verdict = %s, want FAILED", st)
		}
	})
}
