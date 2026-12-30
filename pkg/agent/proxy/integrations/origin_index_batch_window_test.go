package integrations

import (
	"fmt"
	"math/rand"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
)

func buildParityMocks(n int) ([]*models.Mock, []string, []string) {
	baseAt := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	rng := rand.New(rand.NewSource(20261227))
	mocks := make([]*models.Mock, n)
	names := make([]string, n)
	tokens := make([]string, 0, n*3)

	for i := 0; i < n; i++ {
		id := 2000000 + i
		nm := fmt.Sprintf("mock-%04d", i)
		if n > 80 && i == 75 {
			nm = "mock-0010" // duplicate name must be skipped identically
		}
		rt := fmt.Sprintf("reqtok-%06d-%04x", i, rng.Intn(0xffff))
		at := fmt.Sprintf("anstok-%06d-%04x", i, rng.Intn(0xffff))
		shared := fmt.Sprintf("shared-%03d", i%17)
		tokens = append(tokens, rt, at, shared)

		if i%5 == 0 {
			mocks[i] = &models.Mock{
				Version: models.GetVersion(),
				Name:    nm,
				Kind:    models.HTTP,
				Spec: models.MockSpec{
					ReqTimestampMock: baseAt.Add(time.Duration(i) * time.Millisecond),
					ResTimestampMock: baseAt.Add(time.Duration(i)*time.Millisecond + 100*time.Microsecond),
					HTTPReq: &models.HTTPReq{
						Method: "POST",
						URL:    fmt.Sprintf("http://svc.local/items/%d?tok=%s", id, rt),
						Body:   fmt.Sprintf(`{"shared":"%s","req":"%s"}`, shared, rt),
					},
					HTTPResp: &models.HTTPResp{
						StatusCode: 200,
						Body:       fmt.Sprintf(`{"id":%d,"ans":"%s","shared":"%s"}`, id, at, shared),
					},
				},
			}
		} else {
			reqSec := fmt.Sprintf(`{ SectionSingle msg: {"find":"own","filter":{"_id":{"$numberInt":"%d"}},"limit":{"$numberLong":"1"},"singleBatch":true,"token":"%s","shared":"%s","$db":"shop"} }`, id, rt, shared)
			respSec := fmt.Sprintf(`{ SectionSingle msg: {"cursor":{"firstBatch":[{"_id":{"$numberInt":"%d"},"value":"own-%d","ans":"%s","shared":"%s"}],"id":{"$numberLong":"0"},"ns":"shop.own"},"ok":{"$numberDouble":"1.0"}} }`, id, id, at, shared)
			mocks[i] = &models.Mock{
				Version: models.GetVersion(),
				Name:    nm,
				Kind:    models.Mongo,
				Spec: models.MockSpec{
					ReqTimestampMock: baseAt.Add(time.Duration(i) * time.Millisecond),
					ResTimestampMock: baseAt.Add(time.Duration(i)*time.Millisecond + 100*time.Microsecond),
					MongoRequests: []models.MongoRequest{
						{Message: &models.MongoOpMessage{Sections: []string{reqSec}}},
					},
					MongoResponses: []models.MongoResponse{
						{Message: &models.MongoOpMessage{Sections: []string{respSec}}},
					},
				},
			}
		}
		names[i] = nm
	}
	return mocks, names, tokens
}

func assertOriginSnapEqual(t *testing.T, label string, seq, par *OriginIndexSnapshot, probeTokens []string) {
	t.Helper()
	if seq.Incomplete() != par.Incomplete() {
		t.Fatalf("%s: Incomplete mismatch: seq=%v par=%v", label, seq.Incomplete(), par.Incomplete())
	}
	if seq.PhraseCutReason() != par.PhraseCutReason() {
		t.Fatalf("%s: PhraseCutReason mismatch: seq=%q par=%q", label, seq.PhraseCutReason(), par.PhraseCutReason())
	}
	ksSeq := seq.KnownSet()
	ksPar := par.KnownSet()
	if (ksSeq == nil) != (ksPar == nil) {
		t.Fatalf("%s: KnownSet nil mismatch: seq=%v par=%v", label, ksSeq == nil, ksPar == nil)
	}
	if ksSeq == nil {
		return
	}
	if ksSeq.Len() != ksPar.Len() {
		t.Fatalf("%s: KnownSet.Len mismatch: seq=%d par=%d", label, ksSeq.Len(), ksPar.Len())
	}
	if ksSeq.PhraseLen() != ksPar.PhraseLen() {
		t.Fatalf("%s: KnownSet.PhraseLen mismatch: seq=%d par=%d", label, ksSeq.PhraseLen(), ksPar.PhraseLen())
	}
	for _, tok := range probeTokens {
		if ksSeq.InRecordedSet(tok) != ksPar.InRecordedSet(tok) {
			t.Fatalf("%s: token %q InRecordedSet mismatch: seq=%v par=%v", label, tok, ksSeq.InRecordedSet(tok), ksPar.InRecordedSet(tok))
		}
		if ksSeq.FromOutside(tok) != ksPar.FromOutside(tok) {
			t.Fatalf("%s: token %q FromOutside mismatch: seq=%v par=%v", label, tok, ksSeq.FromOutside(tok), ksPar.FromOutside(tok))
		}
		if ksSeq.HasOutsideWordOrPhrase(tok) != ksPar.HasOutsideWordOrPhrase(tok) {
			t.Fatalf("%s: token %q HasOutsideWordOrPhrase mismatch: seq=%v par=%v", label, tok, ksSeq.HasOutsideWordOrPhrase(tok), ksPar.HasOutsideWordOrPhrase(tok))
		}
		if ksSeq.HasRecordedPhrase(tok) != ksPar.HasRecordedPhrase(tok) {
			t.Fatalf("%s: token %q HasRecordedPhrase mismatch: seq=%v par=%v", label, tok, ksSeq.HasRecordedPhrase(tok), ksPar.HasRecordedPhrase(tok))
		}
	}
}

// TestOriginIndexBuilder_AddBatch_WindowParityWithAddMock verifies that
// windowed parallel AddBatch produces identical OriginIndexSnapshot answers
// (Len, PhraseLen, Incomplete, InRecordedSet, FromOutside, FromRequest) to
// sequential AddMock across MongoDB and HTTP mocks, including duplicates,
// partial remainder windows, and mid-window build budget trips.
func TestOriginIndexBuilder_AddBatch_WindowParityWithAddMock(t *testing.T) {
	t.Run("full_snapshot_parity_multi_batch_and_remainders", func(t *testing.T) {
		mocks, names, tokens := buildParityMocks(229) // odd remainder across 64-item windows

		bSeq := NewOriginIndexBuilder()
		for i, m := range mocks {
			bSeq.AddMock(m, names[i])
		}
		snapSeq := bSeq.Freeze()

		bPar := NewOriginIndexBuilder()
		bPar.AddBatch(mocks[:113], names[:113])
		bPar.AddBatch(mocks[113:], names[113:])
		snapPar := bPar.Freeze()

		assertOriginSnapEqual(t, "full_229", snapSeq, snapPar, tokens)
		if snapPar.Incomplete() {
			t.Fatalf("expected complete snapshot for 229 mocks")
		}
	})

	t.Run("mid_window_budget_trip_parity", func(t *testing.T) {
		// Lower the per-builder byte budget so AddBatch trips mid-window
		// (inside the first 64-item parallel window) and verify sequential
		// AddMock and windowed AddBatch produce identical Incomplete snapshots.
		mocks, names, tokens := buildParityMocks(180)

		bSeq := NewOriginIndexBuilderWithLimit(16 * 1024)
		for i, m := range mocks {
			bSeq.AddMock(m, names[i])
		}
		snapSeq := bSeq.Freeze()

		bPar := NewOriginIndexBuilderWithLimit(16 * 1024)
		bPar.AddBatch(mocks, names)
		snapPar := bPar.Freeze()

		if !snapSeq.Incomplete() || !snapPar.Incomplete() {
			t.Fatalf("expected budget trip to mark both snapshots Incomplete: seq=%v par=%v", snapSeq.Incomplete(), snapPar.Incomplete())
		}
		assertOriginSnapEqual(t, "mid_window_budget", snapSeq, snapPar, tokens)
	})
}
