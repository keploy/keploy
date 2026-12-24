package replay

import (
	"context"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/replayer"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/wire"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

// TestMySQLSendLongDataReplayVerdict verifies MUST #1 end-to-end through the
// real replay verdict (failTestsWithMissesForPlanWith):
//   - PDF in 1 chunk, PDF in 3 chunks, chunks cut at different sizes, and a
//     UTF-8 chunk split inside a multi-byte character are served by the MySQL
//     replayer with one notice and zero strict misses, so the replay verdict
//     stays PASSED (green).
//   - Plain-word UTF-8 content diff ("active" vs "deleted") is refused by the
//     matcher, and feeding that miss into failTestsWithMissesForPlanWith fails
//     the test (negative control proving the verdict path is wired live).
func TestMySQLSendLongDataReplayVerdict(t *testing.T) {
	recAt := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	winStart := recAt.Add(-time.Minute)
	winEnd := recAt.Add(time.Hour)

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
						Message: &mysql.StmtSendLongDataPacket{Status: 0x18, StatementID: 1, ParameterID: paramID, Data: data},
					},
				}},
				ReqTimestampMock: recAt,
			},
			TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest},
		}
	}
	liveSLD := func(paramID uint16, data []byte) mysql.Request {
		return mysql.Request{PacketBundle: mysql.PacketBundle{
			Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: uint32(len(data) + 7)}, Type: "COM_STMT_SEND_LONG_DATA"},
			Message: &mysql.StmtSendLongDataPacket{Status: 0x18, StatementID: 1, ParameterID: paramID, Data: data},
		}}
	}

	runCase := func(t *testing.T, testName string, recorded []*models.Mock, live [][]byte, paramID uint16) (models.TestStatus, int) {
		t.Helper()
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetMocksWithWindow(recorded, recorded, winStart, winEnd)
		mm.ServeExactTest(testName, recorded)

		core, logs := observer.New(zapcore.InfoLevel)
		logger := zap.New(core)
		var misses []models.UnmatchedCall
		consumed := map[string]models.MockState{}
		lookup := map[string]mockDisplayInfo{}
		ownNames := make([]string, 0, len(recorded))
		for _, m := range recorded {
			ownNames = append(ownNames, m.Name)
			lookup[m.Name] = mockDisplayInfo{
				kind:    models.MySQL,
				summary: "COM_STMT_SEND_LONG_DATA",
				callKey: "mysql:COM_STMT_SEND_LONG_DATA",
			}
		}
		for _, chunk := range live {
			_, ok, missText, err := replayer.MatchForTest(context.Background(), logger, liveSLD(paramID, chunk), mm, &wire.DecodeContext{})
			if err != nil {
				t.Fatalf("MatchForTest unexpected err: %v", err)
			}
			if !ok {
				misses = append(misses, models.UnmatchedCall{
					Protocol:      "MySQL",
					ActualSummary: "COM_STMT_SEND_LONG_DATA",
					ClosestMock:   recorded[0].Name,
					MatchPhase:    models.MatchPhaseStrict,
					FieldDiffs: []models.MockFieldDiff{
						{Path: "body.data", Kind: models.DiffKindValueChanged, Expected: string(recorded[0].Spec.MySQLRequests[0].Message.(*mysql.StmtSendLongDataPacket).Data), Actual: string(chunk)},
					},
					NextSteps: missText,
					Kind:      models.MissInTest,
				})
			}
		}
		for _, m := range recorded {
			if mm.MockSpent(m.Name) {
				consumed[m.Name] = models.MockState{Name: m.Name, Count: 1}
			}
		}

		plan := &exactPlan{
			byTest: map[string][]string{testName: ownNames},
		}
		results := []models.TestResult{{
			TestCaseID:     testName,
			Status:         models.TestStatusPassed,
			UnmatchedCalls: misses,
		}}
		failTestsWithMissesForPlanWith(plan, results, nil, consumed, lookup, true)
		return results[0].Status, logs.Len()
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

	t.Run("plain_word_text_diff_fails_verdict", func(t *testing.T) {
		rec := []*models.Mock{mkSLD("txt-active", 0, []byte("active"))}
		st, _ := runCase(t, "test-txt-diff", rec, [][]byte{[]byte("deleted")}, 0)
		if st != models.TestStatusFailed {
			t.Fatalf("plain-word active vs deleted verdict = %s, want FAILED", st)
		}
	})
}
