package learn

import (
	"encoding/base64"
	"encoding/binary"
	"strconv"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
)

// TestP2515_Fix1_ShortSubPartLiveViewAndDecoded runs positive and fail-closed
// counter-tests for subPartCountsAsEvidence + ServedLive 1-2 char sub-part
// suppression (doccano-postgres).
func TestP2515_Fix1_ShortSubPartLiveViewAndDecoded(t *testing.T) {
	base := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)
	run := func(rec, live string, raw []Raw) Learned {
		t.Helper()
		const path = "bind.$4"
		got := ClassifyFollowing(
			clockedDrifts(),
			[]string{path},
			Shape{Leaves: map[string]Leaf{path: {Path: path, Noise: path, Type: String, Value: live}}},
			Shape{Leaves: map[string]Leaf{path: {Path: path, Noise: path, Type: String, Value: rec}}},
			base.Add(20*time.Millisecond),
			nil,
			raw,
			nil,
			nil,
			nil,
		)
		if len(got) != 1 {
			t.Fatalf("got %d learned items (%+v), want 1", len(got), got)
		}
		return got[0]
	}

	makeServedLiveMock := func(name, recVal, liveVal string) Raw {
		recMk := &models.Mock{
			Name: name,
			Kind: models.PostgresV3,
			Spec: models.MockSpec{
				ReqTimestampMock: base,
				ResTimestampMock: base.Add(time.Millisecond),
				PostgresV3: &models.PostgresV3Spec{
					Type: models.PostgresV3TypeQuery,
					Query: &models.PostgresV3QuerySpec{
						SQLNormalized: "SELECT info FROM jobs",
						Response: &models.PostgresV3Response{
							Rows: []models.PostgresV3Cells{{{Value: recVal}}},
						},
					},
				},
			},
		}
		liveMk := &models.Mock{
			Name: name,
			Kind: models.PostgresV3,
			Spec: models.MockSpec{
				ReqTimestampMock: base,
				ResTimestampMock: base.Add(time.Millisecond),
				PostgresV3: &models.PostgresV3Spec{
					Type: models.PostgresV3TypeQuery,
					Query: &models.PostgresV3QuerySpec{
						SQLNormalized: "SELECT info FROM jobs",
						Response: &models.PostgresV3Response{
							Rows: []models.PostgresV3Cells{{{Value: liveVal}}},
						},
					},
				},
			},
		}
		return RawOf(recMk, true).ServedAs(1).ServedLive(RawOf(liveMk, true))
	}

	t.Run("2-char live sub-word in ServedLive mock does not falsely mark co-drift", func(t *testing.T) {
		// Models doccano-postgres: a multi-word random Celery JSON payload
		// whose live 2-char sub-word ("82") collides by chance with a
		// ServedLive mock's live response ("82") while the mock did NOT
		// co-drift on any >=3-char / >=11-bit word.
		recVal := `{"id":"aa11bb22-81-4c33-9d44-112233445566","root":"cc33dd44-1111-4e55-8f66-aabbccddeeff"}`
		liveVal := `{"id":"ff99ee88-82-4a77-8b88-665544332211","root":"11223344-2222-4b99-9c00-ffeeddccbbaa"}`
		raw := makeServedLiveMock("mock-live-1", "row-81-old", "row-82-new")
		got := run(recVal, liveVal, []Raw{raw})
		if got.Kind != KindNoise {
			t.Fatalf("2-char chance live sub-word in ServedLive: got %s (%q), want KindNoise", got.Kind, got.Why)
		}
	})

	t.Run("counter: 3-char >=11-bit live co-drift in ServedLive still refuses", func(t *testing.T) {
		recVal := `{"id":"aa11bb22-k9z-4c33-9d44-112233445566","root":"cc33dd44-1111-4e55-8f66-aabbccddeeff"}`
		liveVal := `{"id":"ff99ee88-m7q-4a77-8b88-665544332211","root":"11223344-2222-4b99-9c00-ffeeddccbbaa"}`
		raw := makeServedLiveMock("mock-live-2", "row-k9z-old", "row-m7q-new")
		got := run(recVal, liveVal, []Raw{raw})
		if got.Kind == KindNoise {
			t.Fatalf("3-char >=11-bit co-drifted word must NOT become KindNoise: got %+v", got)
		}
	})

	t.Run("counter: whole 2-char value in ServedLive still refuses", func(t *testing.T) {
		raw := makeServedLiveMock("mock-live-3", "old-81", "new-82")
		got := run("81", "82", []Raw{raw})
		if got.Kind == KindNoise {
			t.Fatalf("whole 2-char value matching ServedLive must NOT become KindNoise: got %+v", got)
		}
	})

	t.Run("counter: single-word drift conn-81 to conn-82 in ServedLive still refuses", func(t *testing.T) {
		raw := makeServedLiveMock("mock-live-4", "old-81", "new-82")
		got := run("conn-81", "conn-82", []Raw{raw})
		if got.Kind == KindNoise {
			t.Fatalf("single-word drift conn-81->conn-82 must NOT become KindNoise: got %+v", got)
		}
	})

	t.Run("subPartCountsAsEvidence enforces both rune length and 11-bit floor", func(t *testing.T) {
		for _, bad := range []string{"a", "9", "82", "7f", "Zz", "123"} {
			if subPartCountsAsEvidence(bad) {
				t.Errorf("subPartCountsAsEvidence(%q) = true, want false (bits=%.2f)", bad, wordBits(bad))
			}
		}
		for _, good := range []string{"abc", "1234", "a7f", "k9z"} {
			if !subPartCountsAsEvidence(good) {
				t.Errorf("subPartCountsAsEvidence(%q) = false, want true (bits=%.2f)", good, wordBits(good))
			}
		}
	})
}

// TestP2515_Fix2A_SiblingAnchoredTTLFromTestBegin verifies that a server-test
// typed Instant forward TTL (e.g. Parse Server _Session.expiresAt = now + 365d)
// computed before a narrow call window is learned when the same call carries a
// sibling typed Instant plain clock read (_created_at) since TestFrom, while
// standalone early offsets, drifted TTLs, static future dates, and look-backs
// remain strictly refused.
func TestP2515_Fix2A_SiblingAnchoredTTLFromTestBegin(t *testing.T) {
	ms := time.Millisecond
	year := 365 * 24 * time.Hour
	rBase := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)
	fBase := rBase.Add(102600 * ms)

	const (
		crtPath = "body.cmd.documents.0._created_at.$date.$numberLong"
		expPath = "body.cmd.documents.0.expiresAt.$date.$numberLong"
	)

	makeCall := func(w *Window, withSibling bool, recCrt, liveCrt, recExp, liveExp time.Time) Input {
		recLeaves := map[string]Leaf{
			expPath: InstantLeaf(expPath, expPath, recExp, ms),
		}
		liveLeaves := map[string]Leaf{
			expPath: InstantLeaf(expPath, expPath, liveExp, ms),
		}
		drift := []string{expPath}
		if withSibling {
			recLeaves[crtPath] = InstantLeaf(crtPath, crtPath, recCrt, ms)
			liveLeaves[crtPath] = InstantLeaf(crtPath, crtPath, liveCrt, ms)
			drift = []string{crtPath, expPath}
		}
		dc := clockedDrifts()
		dc.clientTests = false
		return Input{
			Drifts:   dc,
			Drift:    drift,
			Rec:      Shape{Leaves: recLeaves},
			Live:     Shape{Leaves: liveLeaves},
			At:       w.Rec.To,
			Arrived:  w.Rec.To,
			Window:   w,
			Test:     "test-1",
			Mock:     "mock-25",
			TimeForm: false,
			Caps:     Caps{BindAtWord: true, AnswerAtWord: true, FViewStated: true},
		}
	}

	findDecision := func(t *testing.T, ds []Decision, path string) Decision {
		t.Helper()
		for _, d := range ds {
			if d.At.Place.String() == path || strings.Contains(d.Line, " "+path+": ") {
				return d
			}
		}
		t.Fatalf("decision for %s not found in %+v", path, ds)
		return Decision{}
	}

	// Narrow call window starts AFTER the handler computed _created_at and expiresAt.
	w := (&Window{
		Rec: Span{From: rBase.Add(40 * ms), To: rBase.Add(44 * ms), TestFrom: rBase},
		F:   Span{From: fBase.Add(15 * ms), To: fBase.Add(19 * ms), TestFrom: fBase},
	}).ComparesOffsets()

	t.Run("positive: _created_at + expiresAt=now+365d computed before narrow window learns and replays", func(t *testing.T) {
		recRead := rBase.Add(10 * ms)
		liveRead := fBase.Add(5 * ms)
		// Model Parse Server computing expiresAt 2ms before _created_at.
		in := makeCall(w, true, recRead.Add(2*ms), liveRead.Add(1*ms), recRead.Add(year), liveRead.Add(year))
		ds := Decide(in)
		dExp := findDecision(t, ds, expPath)
		if dExp.Outcome != OutcomeClock || dExp.Clock == nil || dExp.Clock.Min <= 0 {
			t.Fatalf("expiresAt: got outcome=%v refusal=%+v clock=%+v, want OutcomeClock with forward offset", dExp.Outcome, dExp.Refusal, dExp.Clock)
		}
		// Replay check via CheckClockReadForm with TestFrom set must pass for valid now+365d
		// and reject a drifted TTL (now+364d) or dropped TTL (now).
		repBase := rBase.Add(5 * time.Hour)
		repSpan := Span{From: repBase.Add(30 * ms), To: repBase.Add(35 * ms), TestFrom: repBase}
		if ok, why := CheckClockReadForm(expPath, *dExp.Clock, InstantLeaf(expPath, expPath, repBase.Add(8*ms).Add(year), ms), repSpan, true, false); !ok {
			t.Fatalf("replay CheckClockReadForm refused valid now+365d: %s", why)
		}
		if ok, _ := CheckClockReadForm(expPath, *dExp.Clock, InstantLeaf(expPath, expPath, repBase.Add(8*ms).Add(364*24*time.Hour), ms), repSpan, true, false); ok {
			t.Fatalf("replay CheckClockReadForm wrongly passed drifted 364d TTL")
		}
		if ok, _ := CheckClockReadForm(expPath, *dExp.Clock, InstantLeaf(expPath, expPath, repBase.Add(8*ms), ms), repSpan, true, false); ok {
			t.Fatalf("replay CheckClockReadForm wrongly passed dropped TTL (plain now)")
		}
	})

	t.Run("positive: overlapping 4ms-early fine narrow window ([8759h59m59.992s..996s]) learns with sibling", func(t *testing.T) {
		wFine := (&Window{
			Rec: Span{From: rBase.Add(24 * ms), To: rBase.Add(28 * ms), TestFrom: rBase},
			F:   Span{From: fBase.Add(24 * ms), To: fBase.Add(28 * ms), TestFrom: fBase},
		}).ComparesOffsets()
		recRead := rBase.Add(20 * ms)
		liveRead := fBase.Add(20 * ms)
		in := makeCall(wFine, true, recRead, liveRead, recRead.Add(year), liveRead.Add(year))
		dExp := findDecision(t, Decide(in), expPath)
		if dExp.Outcome != OutcomeClock || dExp.Clock == nil || dExp.Clock.Min <= 0 {
			t.Fatalf("overlapping fine narrow window with sibling: got outcome=%v refusal=%+v, want OutcomeClock", dExp.Outcome, dExp.Refusal)
		}
	})

	t.Run("counter: standalone expiresAt without sibling plain clock read stays refused", func(t *testing.T) {
		recRead := rBase.Add(10 * ms)
		liveRead := fBase.Add(5 * ms)
		in := makeCall(w, false, time.Time{}, time.Time{}, recRead.Add(year), liveRead.Add(year))
		dExp := findDecision(t, Decide(in), expPath)
		if dExp.Outcome != OutcomeRefused {
			t.Fatalf("standalone expiresAt without sibling: got %+v, want OutcomeRefused", dExp)
		}
	})

	t.Run("counter: drifted TTL (365d -> 364d) stays refused even with sibling", func(t *testing.T) {
		recRead := rBase.Add(10 * ms)
		liveRead := fBase.Add(5 * ms)
		in := makeCall(w, true, recRead, liveRead, recRead.Add(year), liveRead.Add(364*24*time.Hour))
		dExp := findDecision(t, Decide(in), expPath)
		if dExp.Outcome != OutcomeRefused {
			t.Fatalf("drifted TTL: got %+v, want OutcomeRefused", dExp)
		}
	})

	t.Run("counter: static future date stays refused even with sibling", func(t *testing.T) {
		recRead := rBase.Add(10 * ms)
		liveRead := fBase.Add(5 * ms)
		staticFuture := time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)
		in := makeCall(w, true, recRead, liveRead, staticFuture, staticFuture.Add(5*time.Second))
		dExp := findDecision(t, Decide(in), expPath)
		if dExp.Outcome != OutcomeRefused {
			t.Fatalf("static future date: got %+v, want OutcomeRefused", dExp)
		}
	})

	t.Run("counter: look-back (now - 30m) stays refused even with sibling", func(t *testing.T) {
		recRead := rBase.Add(10 * ms)
		liveRead := fBase.Add(5 * ms)
		in := makeCall(w, true, recRead, liveRead, recRead.Add(-30*time.Minute), liveRead.Add(-30*time.Minute))
		dExp := findDecision(t, Decide(in), expPath)
		if dExp.Outcome != OutcomeRefused {
			t.Fatalf("look-back: got %+v, want OutcomeRefused", dExp)
		}
	})
}

// TestP2515_Fix2B_BinaryRequestBodyInstantClockRead verifies that an incoming
// binary request body (e.g. Parse Server file upload application/octet-stream)
// allows a verified typed Instant clock read (GridFS uploadDate) ONLY when the
// instant is held by the call/test window AND absent from the binary body and
// non-body request parts; embedded BE/LE/ASCII instants and out-of-window
// instants fail closed.
func TestP2515_Fix2B_BinaryRequestBodyInstantClockRead(t *testing.T) {
	ms := time.Millisecond
	rBase := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)
	fBase := rBase.Add(60 * time.Second)
	recT := rBase.Add(10 * ms)
	liveT := fBase.Add(10 * ms)

	w := (&Window{
		Rec: Span{From: rBase, To: rBase.Add(30 * ms), TestFrom: rBase},
		F:   Span{From: fBase, To: fBase.Add(30 * ms), TestFrom: fBase},
	}).ComparesOffsets()

	const path = "body.cmd.documents.0.uploadDate.$date.$numberLong"

	makeBinaryEarlier := func(recBody, liveBody []byte, extraHeader string) Earlier {
		parts := []models.TestRequestPart{
			{Name: "header.Content-Type", Recorded: "application/octet-stream", Sent: "application/octet-stream"},
			{Name: "binary", Recorded: base64.StdEncoding.EncodeToString(recBody), Sent: base64.StdEncoding.EncodeToString(liveBody)},
		}
		if extraHeader != "" {
			parts = append(parts, models.TestRequestPart{Name: "header.X-Upload-Time", Recorded: extraHeader, Sent: extraHeader})
		}
		return GivenRequest(&models.TestRequest{Test: "test-upload", Parts: parts})
	}

	run := func(earlier Earlier, rec, live time.Time) Decision {
		dc := clockedDrifts()
		dc.clientTests = false
		in := Input{
			Drifts:  dc,
			Drift:   []string{path},
			Rec:     Shape{Leaves: map[string]Leaf{path: InstantLeaf(path, path, rec, ms)}},
			Live:    Shape{Leaves: map[string]Leaf{path: InstantLeaf(path, path, live, ms)}},
			At:      w.Rec.To,
			Arrived: w.Rec.To,
			Earlier: []Earlier{earlier},
			Window:  w,
			Test:    "test-upload",
			Mock:    "mock-102",
			Caps:    Caps{BindAtWord: true, AnswerAtWord: true, FViewStated: true},
		}
		ds := Decide(in)
		if len(ds) != 1 {
			t.Fatalf("got %d decisions (%+v), want 1", len(ds), ds)
		}
		return ds[0]
	}

	t.Run("positive: GridFS uploadDate clock read passes when absent from binary body", func(t *testing.T) {
		body := []byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a, 0x00, 0x01, 0x02, 0x03}
		d := run(makeBinaryEarlier(body, body, ""), recT, liveT)
		if d.Outcome != OutcomeClock || d.Clock == nil {
			t.Fatalf("binary upload with clean uploadDate clock read: got outcome=%v refusal=%+v, want OutcomeClock", d.Outcome, d.Refusal)
		}
	})

	t.Run("counter: binary body containing 8-byte LE epoch ms of instant refuses fail-closed", func(t *testing.T) {
		var recB, liveB [16]byte
		binary.LittleEndian.PutUint64(recB[4:12], uint64(recT.UnixMilli()))
		binary.LittleEndian.PutUint64(liveB[4:12], uint64(liveT.UnixMilli()))
		d := run(makeBinaryEarlier(recB[:], liveB[:], ""), recT, liveT)
		if d.Outcome != OutcomeRefused || d.Refusal == nil || d.Refusal.Kind != RefusalUnread {
			t.Fatalf("embedded LE int64 ms: got %+v, want RefusalUnread", d)
		}
	})

	t.Run("counter: binary body containing 4-byte BE uint32 epoch sec refuses fail-closed", func(t *testing.T) {
		var recB, liveB [12]byte
		binary.BigEndian.PutUint32(recB[2:6], uint32(recT.Unix()))
		binary.BigEndian.PutUint32(liveB[2:6], uint32(liveT.Unix()))
		d := run(makeBinaryEarlier(recB[:], liveB[:], ""), recT, liveT)
		if d.Outcome != OutcomeRefused || d.Refusal == nil || d.Refusal.Kind != RefusalUnread {
			t.Fatalf("embedded BE uint32 sec: got %+v, want RefusalUnread", d)
		}
	})

	t.Run("counter: non-body header containing ASCII epoch sec refuses fail-closed", func(t *testing.T) {
		body := []byte("opaque-binary-file-contents")
		d := run(makeBinaryEarlier(body, body, strconv.FormatInt(recT.Unix(), 10)), recT, liveT)
		if d.Outcome != OutcomeRefused || d.Refusal == nil || d.Refusal.Kind != RefusalUnread {
			t.Fatalf("header ASCII epoch sec: got %+v, want RefusalUnread", d)
		}
	})

	t.Run("counter: out-of-window instant on binary body refuses fail-closed", func(t *testing.T) {
		body := []byte("opaque-binary-file-contents")
		d := run(makeBinaryEarlier(body, body, ""), rBase.Add(-5*time.Hour), fBase.Add(-2*time.Hour))
		if d.Outcome != OutcomeRefused || d.Refusal == nil || d.Refusal.Kind != RefusalUnread {
			t.Fatalf("out-of-window instant on binary body: got %+v, want RefusalUnread", d)
		}
	})
}
