package generic

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"testing"
	"time"
	"unicode/utf16"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/models"
)

func mk0937TDSBatch(sql string) []byte {
	runes := utf16.Encode([]rune(sql))
	payload := make([]byte, 22+len(runes)*2)
	binary.LittleEndian.PutUint32(payload[0:4], 22)
	binary.LittleEndian.PutUint32(payload[4:8], 18)
	binary.LittleEndian.PutUint16(payload[8:10], 0x0002)
	binary.LittleEndian.PutUint32(payload[18:22], 1)
	for i, u := range runes {
		binary.LittleEndian.PutUint16(payload[22+i*2:24+i*2], u)
	}
	pkt := make([]byte, 8+len(payload))
	pkt[0] = 0x01 // SQL Batch
	pkt[1] = 0x01 // EOM
	binary.BigEndian.PutUint16(pkt[2:4], uint16(len(pkt)))
	copy(pkt[8:], payload)
	return pkt
}

func mk0937InternalBinMock(name string, req, resp []byte, ts time.Time) *models.Mock {
	return &models.Mock{
		Version: models.GetVersion(),
		Name:    name,
		Kind:    models.GENERIC,
		Spec: models.MockSpec{
			Metadata: map[string]string{
				"type": "config",
			},
			ReqTimestampMock: ts,
			ResTimestampMock: ts.Add(time.Millisecond),
			GenericRequests: []models.Payload{{
				Origin: models.FromClient,
				Message: []models.OutputBinary{{
					Type: "binary",
					Data: base64.StdEncoding.EncodeToString(req),
				}},
			}},
			GenericResponses: []models.Payload{{
				Origin: models.FromServer,
				Message: []models.OutputBinary{{
					Type: "binary",
					Data: base64.StdEncoding.EncodeToString(resp),
				}},
			}},
		},
		TestModeInfo: models.TestModeInfo{
			Lifetime:   models.LifetimeSession,
			IsFiltered: false,
		},
	}
}

// TestGeneric_DateOrder_RefusedBeforeDateNeverRankZero verifies that when a
// candidate is refused before reaching the date field (region='US' vs 'EU'),
// genericOutsideDateZoneRank returns unmatched (never rank 0), so an EU
// candidate whose date fits only via another timezone offset (rank 1) beats a
// US candidate carrying today's date across plain text, JSON, and SQL Server
// TDS payloads in both candidate orderings.
func TestGeneric_DateOrder_RefusedBeforeDateNeverRankZero(t *testing.T) {
	ctx := context.Background()
	// Recorded at 2026-12-24 00:30 UTC (2026-12-23 in UTC-1); live at
	// 2026-12-26 06:30 UTC (2026-12-26 in UTC-1). So "2026-12-23" -> "2026-12-26"
	// fits ONLY via another timezone offset (rank 1 = DateZoneRankOtherOffset).
	recAt := time.Date(2026, 12, 24, 0, 30, 0, 0, time.UTC)
	liveNow := time.Date(2026, 12, 26, 6, 30, 0, 0, time.UTC)
	baseOpts := dynamicval.Options{
		Now:     liveNow,
		AppZone: time.UTC,
	}

	type formatCase struct {
		name  string
		recEU []byte
		recUS []byte
		live  []byte
	}
	cases := []formatCase{
		{
			name:  "plain_text",
			recEU: []byte("FETCH region=EU day=2026-12-23\r\n"),
			recUS: []byte("FETCH region=US day=2026-12-24\r\n"),
			live:  []byte("FETCH region=EU day=2026-12-26\r\n"),
		},
		{
			name:  "json",
			recEU: []byte(`{"region":"EU","day":"2026-12-23"}` + "\n"),
			recUS: []byte(`{"region":"US","day":"2026-12-24"}` + "\n"),
			live:  []byte(`{"region":"EU","day":"2026-12-26"}` + "\n"),
		},
		{
			name:  "sql_server_tds",
			recEU: mk0937TDSBatch("SELECT amount FROM ledgers WHERE region = 'EU' AND day = '2026-12-23'"),
			recUS: mk0937TDSBatch("SELECT amount FROM ledgers WHERE region = 'US' AND day = '2026-12-24'"),
			live:  mk0937TDSBatch("SELECT amount FROM ledgers WHERE region = 'EU' AND day = '2026-12-26'"),
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			mEU := mk0937InternalBinMock("rec-eu", tc.recEU, []byte("ANS EU\n"), recAt)
			mUS := mk0937InternalBinMock("rec-us", tc.recUS, []byte("ANS US\n"), recAt.Add(time.Millisecond))

			rankEU := genericOutsideDateZoneRank(ctx, mEU, tc.live, baseOpts)
			rankUS := genericOutsideDateZoneRank(ctx, mUS, tc.live, baseOpts)
			if rankEU != dynamicval.DateZoneRankOtherOffset {
				t.Fatalf("%s: EU candidate got rank=%d, want DateZoneRankOtherOffset(%d)", tc.name, rankEU, dynamicval.DateZoneRankOtherOffset)
			}
			if rankUS != genericOutsideDateZoneRankUnmatched {
				t.Fatalf("%s: refused US candidate got rank=%d, want unmatched(%d)", tc.name, rankUS, genericOutsideDateZoneRankUnmatched)
			}

			dateRankFn := func(m *models.Mock) uint8 {
				return genericOutsideDateZoneRank(ctx, m, tc.live, baseOpts)
			}
			for _, order := range []string{"us_first", "eu_first"} {
				var cands []*models.Mock
				wantIdx := 0
				if order == "us_first" {
					cands = []*models.Mock{mUS, mEU}
					wantIdx = 1
				} else {
					cands = []*models.Mock{mEU, mUS}
					wantIdx = 0
				}
				got := findBinaryMatchFilteredWithHit(
					cands,
					[][]byte{tc.live},
					tc.live,
					0.4,
					func(*models.Mock) bool { return true },
					nil,
					nil,
					dateRankFn,
				)
				if got != wantIdx {
					t.Fatalf("%s (%s): picked idx=%d (%s), want idx=%d (rec-eu); rankEU=%d rankUS=%d",
						tc.name, order, got, cands[got].Name, wantIdx, rankEU, rankUS)
				}
			}
		})
	}
}
