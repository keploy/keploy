package generic

import (
	"encoding/base64"
	"math"
	"strings"
	"testing"

	"go.keploy.io/server/v3/pkg/models"
)

func TestExactJaccardWithPrecomputedLive_BitForBitParity(t *testing.T) {
	liveCases := [][]byte{
		[]byte("hi"),
		[]byte("SELECT id, name FROM dbo.items WHERE id = 8900193"),
		[]byte("SELECT id, total, note FROM dbo.orders WHERE order_id = 8900193 AND status = 'open'"),
		[]byte(strings.Repeat("abcdefghij0123456789", 200)),
	}
	recPayloads := [][]models.Payload{
		{{Origin: models.FromClient, Message: []models.OutputBinary{{Type: "base64", Data: base64.StdEncoding.EncodeToString([]byte("x"))}}}},
		{{Origin: models.FromClient, Message: []models.OutputBinary{{Type: models.String, Data: "SELECT id, name FROM dbo.items WHERE id = 10001"}}}},
		{{Origin: models.FromClient, Message: []models.OutputBinary{{Type: "base64", Data: base64.StdEncoding.EncodeToString([]byte("SELECT id, total, note FROM dbo.orders WHERE order_id = 10001 AND status = 'open'"))}}}},
		// Wrapped base64 with CRLF newlines (must match base64.NewDecoder parity).
		{{Origin: models.FromClient, Message: []models.OutputBinary{{Type: "base64", Data: base64.StdEncoding.EncodeToString([]byte("SELECT id, total ")) + "\r\n"}}}},
		// Invalid base64 (must be non-comparable in both paths).
		{{Origin: models.FromClient, Message: []models.OutputBinary{{Type: "base64", Data: "!!!not-valid-base64!!!"}}}},
		// Multi-payload recording (must fall back cleanly to typedPiecesStream).
		{
			{Origin: models.FromClient, Message: []models.OutputBinary{{Type: models.String, Data: strings.Repeat("abcdefghij", 100)}}},
			{Origin: models.FromClient, Message: []models.OutputBinary{{Type: models.String, Data: strings.Repeat("0123456789", 100)}}},
		},
	}
	scratch := make([]byte, streamScratchSize)
	for li, live := range liveCases {
		liveStream := chunksByteStream([][]byte{live})
		k, liveSet, ok := precomputeLiveShingles(len(live), liveStream)
		if !ok {
			t.Fatalf("live[%d] unexpectedly exceeded partition target", li)
		}
		var rcBuf []uint64
		for ri, payloads := range recPayloads {
			for _, minSim := range []float64{0, 0.25, 0.5, 0.85, 0.99} {
				recLen, recStream, comp := typedPiecesStream(payloads, scratch)
				recBytes, smallComp, handled := typedPiecesSingleSmall(payloads, scratch)
				if handled && smallComp != comp {
					t.Fatalf("rec[%d]: smallComp=%v != comp=%v", ri, smallComp, comp)
				}
				if !comp {
					continue
				}
				want := exactJaccardStreams(recLen, recStream, len(live), liveStream, minSim)
				var gotStream, gotFast float64
				gotStream, rcBuf = exactJaccardWithPrecomputedLive(k, recLen, recStream, len(live), liveStream, liveSet, minSim, rcBuf)
				if want > minSim || gotStream > minSim {
					if math.Abs(want-gotStream) > 1e-12 {
						t.Fatalf("stream live[%d] vs rec[%d] minSim=%.2f: got %.17g, want %.17g", li, ri, minSim, gotStream, want)
					}
				}
				if handled {
					gotFast, rcBuf = exactJaccardWithPrecomputedLiveBytes(k, recBytes, liveSet, minSim, rcBuf)
					if want > minSim || gotFast > minSim {
						if math.Abs(want-gotFast) > 1e-12 {
							t.Fatalf("fast live[%d] vs rec[%d] minSim=%.2f: got %.17g, want %.17g", li, ri, minSim, gotFast, want)
						}
					}
				}
			}
		}
	}
}
