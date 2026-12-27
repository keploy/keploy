package generic

import (
	"context"
	"encoding/binary"
	"fmt"
	"strings"
	"testing"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/util"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// wireRequest is a binary request (a non-ASCII prefix, then text) asking the
// price of item: what the recorder base64-encodes as a "binary" payload.
func wireRequest(item string) []byte {
	b := []byte{0xfe, 0xff, 0x00, 0x01}
	b = append(b, "PRICE item="+item+";"...)
	for i := 0; i < 32; i++ {
		b = append(b, fmt.Sprintf("field%02d=value%02d;", i, i)...)
	}
	return b
}

// longWireRequest is wireRequest with 400 fields: long enough that a one-byte
// change leaves it more than 0.99 like the original, so a row with it pins
// byte-exactness, not a similarity bar.
func longWireRequest(item string) []byte {
	b := []byte{0xfe, 0xff, 0x00, 0x01}
	b = append(b, "PRICE item="+item+";"...)
	for i := 0; i < 400; i++ {
		b = append(b, fmt.Sprintf("field%03d=value%03d;", i, i)...)
	}
	return b
}

// priceMock is a recording of req, answered with answer; filtered, a per-test
// mock of the switch-off pool, else a session one.
func priceMock(name string, req []byte, answer string, filtered bool) *models.Mock {
	m := &models.Mock{Name: name, Kind: models.GENERIC}
	m.TestModeInfo.IsFiltered = filtered
	m.Spec.GenericRequests = []models.Payload{{Message: []models.OutputBinary{{Type: "binary", Data: util.EncodeBase64(req)}}}}
	m.Spec.GenericResponses = []models.Payload{{Message: []models.OutputBinary{{Type: models.String, Data: answer}}}}
	return m
}

// servedStore is a store of mocks that offers no exact serving; it notes
// the name of each mock it is asked to consume.
type servedStore struct {
	integrations.MockMemDb
	mocks    []*models.Mock
	consumed *[]string
}

func (s servedStore) GetSessionMocks() ([]*models.Mock, error) { return s.mocks, nil }

func (s servedStore) UpdateUnFilteredMock(old, _ *models.Mock) bool {
	*s.consumed = append(*s.consumed, old.Name)
	return true
}

func (servedStore) WindowSnapshot() models.WindowSnapshot { return models.WindowSnapshot{} }

// switchedStore is a servedStore that serves exactly while *on.
type switchedStore struct {
	servedStore
	on *bool
}

func (s switchedStore) ExactServing() bool { return *s.on }

// consumingSwitchedStore behaves like switchedStore while actually consuming
// filtered mocks and rotating unfiltered mocks to the tail on update.
type consumingSwitchedStore struct {
	integrations.MockMemDb
	mocks    []*models.Mock
	consumed *[]string
	on       *bool
}

func (*consumingSwitchedStore) WindowSnapshot() models.WindowSnapshot {
	return models.WindowSnapshot{}
}

func (s *consumingSwitchedStore) ExactServing() bool { return *s.on }

func (s *consumingSwitchedStore) GetSessionMocks() ([]*models.Mock, error) {
	out := make([]*models.Mock, len(s.mocks))
	copy(out, s.mocks)
	return out, nil
}

func (s *consumingSwitchedStore) UpdateUnFilteredMock(old, updated *models.Mock) bool {
	*s.consumed = append(*s.consumed, old.Name)
	for i, m := range s.mocks {
		if m == old {
			if m.TestModeInfo.IsFiltered {
				s.mocks = append(s.mocks[:i], s.mocks[i+1:]...)
			} else {
				cp := *updated
				s.mocks = append(append(s.mocks[:i], s.mocks[i+1:]...), &cp)
			}
			return true
		}
	}
	return false
}

// Under exact serving (the proven switch) a Generic recording answers only
// the exchange it recorded, byte for byte: a request that changed is a miss,
// with nothing consumed, though it is as like the recording as the per-test
// (0.9) and session (0.4) similarities serve. keploy's own Linux repro: a
// binary Price("pens") was served Price("book")'s recording, and its test
// passed. Without exact serving, and while the switch is off, the closest
// recording still answers, as before; exact serving is read at each request.
func TestUnderExactServingOnlyAnIdenticalExchangeIsServed(t *testing.T) {
	book, pens := wireRequest("book"), wireRequest("pens")
	if sim := fuzzyCheck(book, pens); sim <= 0.9 {
		t.Fatalf("the changed request is %.2f like the recording; the row needs one the per-test similarity serves", sim)
	}
	ctx, logger := context.Background(), zap.NewNop()
	for _, filtered := range []bool{true, false} {
		name := fmt.Sprintf("filtered=%v", filtered)
		mocks := func() []*models.Mock { return []*models.Mock{priceMock("mock-book", book, "1250", filtered)} }
		on := true
		var consumed []string
		exact := switchedStore{servedStore{mocks: mocks(), consumed: &consumed}, &on}

		ok, resp, err := fuzzyMatch(ctx, logger, [][]byte{book}, exact)
		if err != nil || !ok || len(resp) != 1 || resp[0].Message[0].Data != "1250" {
			t.Fatalf("%s: the recorded request under exact serving: ok %v, %v, %v; want its answer", name, ok, resp, err)
		}
		if len(consumed) != 1 || consumed[0] != "mock-book" {
			t.Fatalf("%s: consumed %v serving the recorded request, want mock-book", name, consumed)
		}

		consumed = nil
		ok, resp, err = fuzzyMatch(ctx, logger, [][]byte{pens}, exact)
		if err != nil || ok || resp != nil {
			t.Fatalf("%s: a changed request was served under exact serving: ok %v, %v, %v", name, ok, resp, err)
		}
		if len(consumed) != 0 {
			t.Fatalf("%s: a miss consumed %v", name, consumed)
		}

		// Switch off: no such capability, or exact serving not on.
		on = false
		for what, db := range map[string]integrations.MockMemDb{
			"no exact serving":  servedStore{mocks: mocks(), consumed: &consumed},
			"exact serving off": exact,
		} {
			consumed = nil
			ok, resp, err = fuzzyMatch(ctx, logger, [][]byte{pens}, db)
			if err != nil || !ok || len(resp) != 1 || resp[0].Message[0].Data != "1250" || len(consumed) != 1 {
				t.Fatalf("%s, %s: the changed request: ok %v, %v, %v, consumed %v; want the closest recording, as before", name, what, ok, resp, err, consumed)
			}
		}

		// Exact serving begun between two requests on one store.
		on = true
		consumed = nil
		if ok, _, _ = fuzzyMatch(ctx, logger, [][]byte{pens}, exact); ok || len(consumed) != 0 {
			t.Fatalf("%s: exact serving begun after the store was first read: served %v, consumed %v", name, ok, consumed)
		}
	}
}

// Under exact serving a one-byte change ("book" -> "booK") is a miss, with
// nothing consumed: the recording answers its own exchange only, not one
// near enough. Without exact serving the closest recording answers it.
// Note (Point 6 / G2): "book" -> "cook" is a 1-byte mutation (Jaccard > 0.99)
// whose plain-word change dynamicval classifies as VerdictDifferent (refused).
func TestUnderExactServingAOneByteChangeIsAMiss(t *testing.T) {
	book, cook := longWireRequest("book"), longWireRequest("cook")
	if sim := fuzzyCheck(book, cook); sim <= 0.99 {
		t.Fatalf("the changed request is %.4f like the recording; the row needs one above 0.99", sim)
	}
	ctx, logger := context.Background(), zap.NewNop()
	for _, filtered := range []bool{true, false} {
		for _, on := range []bool{true, false} {
			var consumed []string
			db := switchedStore{servedStore{mocks: []*models.Mock{priceMock("mock-book", book, "1250", filtered)}, consumed: &consumed}, &on}
			ok, resp, err := fuzzyMatch(ctx, logger, [][]byte{cook}, db)
			if err != nil {
				t.Fatalf("filtered=%v exact=%v: %v", filtered, on, err)
			}
			if on && (ok || len(consumed) != 0) {
				t.Fatalf("filtered=%v: a one-byte change was served under exact serving: %v, consumed %v", filtered, resp, consumed)
			}
			if !on && (!ok || len(resp) != 1 || resp[0].Message[0].Data != "1250" || len(consumed) != 1) {
				t.Fatalf("filtered=%v, switch off: ok %v, %v, consumed %v; want the closest recording, as before", filtered, ok, resp, consumed)
			}
		}
	}
	// Nor is it the answered exchange again: an extra call is an identical one.
	if n := extraCall([][]byte{cook}, answered{mocks: []*models.Mock{priceMock("mock-book", book, "1250", false)}}); n != 0 {
		t.Fatalf("a one-byte change of the answered exchange is an extra call recorded %d times", n)
	}
}

type exactMatchingOnlyStore struct {
	servedStore
	on bool
}

func (s exactMatchingOnlyStore) ExactMatchingArmed() bool { return s.on }

// TestUnderExactMatchingWithoutExactViewAOneByteChangeIsAMiss verifies that
// arming exact matching via ExactMatchingReader (without ExactServing / an
// exact view, as in keploy mock replay) refuses a 1-byte change across both
// filtered and unfiltered tiers (with lax negative control), serves the
// identical exchange, reports exact-matching wording in buildGenericMismatchReport,
// and arms exact byte specs in newPrefixTrackerFromDb.
func TestUnderExactMatchingWithoutExactViewAOneByteChangeIsAMiss(t *testing.T) {
	book, cook := longWireRequest("book"), longWireRequest("cook")
	ctx, logger := context.Background(), zap.NewNop()
	for _, filtered := range []bool{true, false} {
		for _, on := range []bool{false, true} {
			var consumed []string
			db := exactMatchingOnlyStore{
				servedStore: servedStore{mocks: []*models.Mock{priceMock("mock-book", book, "1250", filtered)}, consumed: &consumed},
				on:          on,
			}
			if integrations.ExactServing(db) {
				t.Fatal("exactMatchingOnlyStore must report ExactServing == false")
			}
			if integrations.ExactMatching(db) != on {
				t.Fatalf("ExactMatching = %v; want %v", integrations.ExactMatching(db), on)
			}
			ok, resp, err := fuzzyMatch(ctx, logger, [][]byte{cook}, db)
			if err != nil {
				t.Fatalf("filtered=%v on=%v: %v", filtered, on, err)
			}
			if on {
				if ok || len(consumed) != 0 {
					t.Fatalf("filtered=%v on=true: 1-byte mutation must be refused, got ok=%v resp=%v consumed=%v", filtered, ok, resp, consumed)
				}
				if ok, resp, err = fuzzyMatch(ctx, logger, [][]byte{book}, db); err != nil || !ok || len(resp) != 1 || resp[0].Message[0].Data != "1250" || len(consumed) != 1 {
					t.Fatalf("filtered=%v on=true: identical request must be served, got ok=%v resp=%v consumed=%v err=%v", filtered, ok, resp, consumed, err)
				}
				r := buildGenericMismatchReport(ctx, [][]byte{cook}, db, nil)
				if !strings.Contains(r.Diff, "exact serving answers only an identical exchange") {
					t.Fatalf("filtered=%v on=true: mismatch report diff %q lacks exact-matching wording", filtered, r.Diff)
				}
			} else {
				if !ok || len(resp) != 1 || resp[0].Message[0].Data != "1250" || len(consumed) != 1 {
					t.Fatalf("filtered=%v on=false negative control: 1-byte mutation must serve leniently, got ok=%v resp=%v consumed=%v", filtered, ok, resp, consumed)
				}
			}
		}
	}

	// Non-vacuous check for newPrefixTrackerFromDb (framing.go): a multi-message
	// payload (len(p.Message) == 2) produces 1 spec when exact=false and 0 specs
	// when exact=true.
	multiMsg := priceMock("mock-multi", book, "1250", false)
	multiMsg.Spec.GenericRequests[0].Message = append(multiMsg.Spec.GenericRequests[0].Message, models.OutputBinary{
		Type: models.String,
		Data: "extra",
	})
	for _, on := range []bool{false, true} {
		db := exactMatchingOnlyStore{
			servedStore: servedStore{mocks: []*models.Mock{multiMsg}},
			on:          on,
		}
		pt := newPrefixTrackerFromDb(db)
		want := 1
		if on {
			want = 0
		}
		if len(pt.specs) != want {
			t.Fatalf("newPrefixTrackerFromDb(on=%v) built %d specs; want %d", on, len(pt.specs), want)
		}
	}
}

// Under exact serving the miss of a changed exchange tells how close the
// closest recording is without the similarities that no longer serve.
func TestAnExactServingMissSaysOnlyAnIdenticalExchangeAnswers(t *testing.T) {
	on := true
	var consumed []string
	store := switchedStore{servedStore{mocks: []*models.Mock{priceMock("mock-book", wireRequest("book"), "1250", false)}, consumed: &consumed}, &on}
	r := missReport(t, store, string(wireRequest("pens")))
	if r.ClosestMock != "mock-book" || r.MatchPhase != models.MatchPhaseExhausted {
		t.Fatalf("closest %q, phase %q; want mock-book, %q", r.ClosestMock, r.MatchPhase, models.MatchPhaseExhausted)
	}
	if !strings.Contains(r.Diff, "exact serving answers only an identical exchange") || strings.Contains(r.Diff, "thresholds") {
		t.Fatalf("diff %q: want the exact-serving rule, not the similarity thresholds", r.Diff)
	}
	if len(consumed) != 0 {
		t.Fatalf("the miss consumed %v", consumed)
	}
}

// An exchange merely like one the open test answered is a changed exchange,
// not one exchange more than recorded: under exact serving the pool answers
// only an identical one, so the extra-call check matches as it does.
func TestAnExchangeLikeAnAnsweredOneIsNotAnExtraCall(t *testing.T) {
	book, pens := wireRequest("book"), wireRequest("pens")
	db := answered{mocks: []*models.Mock{priceMock("mock-book", book, "1250", false)}}
	if n := extraCall([][]byte{book}, db); n != 1 {
		t.Fatalf("the answered exchange again: %d, want an extra call recorded once", n)
	}
	if n := extraCall([][]byte{pens}, db); n != 0 {
		t.Fatalf("a changed exchange, %.2f like the answered one, is an extra call recorded %d times", fuzzyCheck(book, pens), n)
	}
}

// redactedToken is what enterprise's obfuscator writes for a Generic request
// buffer that is a token and nothing else (here recordedToken): the buffer
// redacted whole, and the redaction listed in the mock's Noise as ^...$.
const (
	recordedToken = "ghp_aB3dE5fG7hJ9kL1mN3pQ5rS7tU9vW1xY3zA5"
	redactedToken = "lse_6754647392hwnlvgduizUSSJRYLUFX581872"
)

// tokenMock is a recording of reqs, the buffer at tokenAt the redacted
// token, answered with answer; filtered, a per-test mock of the switch-off
// pool, else a session one.
func tokenMock(name string, filtered bool, answer string, tokenAt int, reqs ...string) *models.Mock {
	m := exchange(name, reqs...)
	m.Spec.GenericRequests[tokenAt].Message[0].Data = redactedToken
	m.Noise = []string{"^" + redactedToken + "$"}
	m.TestModeInfo.IsFiltered = filtered
	m.Spec.GenericResponses = []models.Payload{{Message: []models.OutputBinary{{Type: models.String, Data: answer}}}}
	return m
}

// Under exact matching a recorded request buffer the obfuscator redacted
// (listed in mock.Noise) is served when every non-masked piece matches byte
// for byte, the live masked piece has the same byte length and character-class/
// separator shape, AND exactly one recording fits.
// A different-length or different-shape value ("DELETE ALL ROWS"), a 1-byte
// change in another piece, or two ambiguous recordings differing only in the
// masked piece are still refused.
func TestUnderExactServingARedactedBufferIsNoExcuse(t *testing.T) {
	ctx, logger := context.Background(), zap.NewNop()
	changed := recordedToken[:len(recordedToken)-1] + "B"
	for _, filtered := range []bool{true, false} {
		// 1. Different-length / different-shape command is still refused under exact matching.
		on := true
		var consumed []string
		db := switchedStore{servedStore{mocks: []*models.Mock{tokenMock("mock-token", filtered, "OK-USER-42", 0, "")}, consumed: &consumed}, &on}
		ok, resp, err := fuzzyMatch(ctx, logger, [][]byte{[]byte("DELETE ALL ROWS")}, db)
		if err != nil || ok || resp != nil || len(consumed) != 0 {
			t.Errorf("filtered=%v wrong-shape command: served under exact: ok %v, %v, %v, consumed %v; want miss", filtered, ok, resp, err, consumed)
		}
		// Switch off: the redacted buffer is skipped, as before.
		on = false
		ok, resp, err = fuzzyMatch(ctx, logger, [][]byte{[]byte("DELETE ALL ROWS")}, db)
		if err != nil || !ok || len(resp) != 1 || resp[0].Message[0].Data != "OK-USER-42" || len(consumed) != 1 {
			t.Errorf("filtered=%v wrong-shape switch off: ok %v, %v, %v, consumed %v; want recording", filtered, ok, resp, err, consumed)
		}

		// 2. Same recorded token (exact length & shape, unique recording) IS served under exact matching.
		on = true
		consumed = nil
		db2 := switchedStore{servedStore{mocks: []*models.Mock{tokenMock("mock-token", filtered, "OK-USER-42", 1, "HELLO v1", "", "GET balance")}, consumed: &consumed}, &on}
		ok, resp, err = fuzzyMatch(ctx, logger, [][]byte{[]byte("HELLO v1"), []byte(recordedToken), []byte("GET balance")}, db2)
		if err != nil || !ok || len(resp) != 1 || resp[0].Message[0].Data != "OK-USER-42" || len(consumed) != 1 {
			t.Errorf("filtered=%v same token under exact: ok %v, %v, %v, consumed %v; want OK-USER-42", filtered, ok, resp, err, consumed)
		}

		// 3. One changed byte in a non-masked piece is STILL refused under exact matching.
		consumed = nil
		ok, resp, err = fuzzyMatch(ctx, logger, [][]byte{[]byte("HELLO v2"), []byte(recordedToken), []byte("GET balance")}, db2)
		if err != nil || ok || resp != nil || len(consumed) != 0 {
			t.Errorf("filtered=%v non-masked piece changed: ok %v, %v, %v, consumed %v; want miss", filtered, ok, resp, err, consumed)
		}

		// 4. Two recordings differing ONLY in the masked piece are look-alikes ->
		// served in recorded order (first unused wins), and for per-test writes
		// a third call misses once both are consumed.
		consumed = nil
		mA := tokenMock("mock-token-a", filtered, "OK-USER-A", 1, "HELLO v1", "", "GET balance")
		mB := tokenMock("mock-token-b", filtered, "OK-USER-B", 1, "HELLO v1", "", "GET balance")
		mB.Spec.GenericRequests[1].Message[0].Data = "xyz_9988776655abcdefghijABCDEFGHIJ123456"
		mB.Noise = []string{"^xyz_9988776655abcdefghijABCDEFGHIJ123456$"}
		dbLook := &consumingSwitchedStore{mocks: []*models.Mock{mA, mB}, consumed: &consumed, on: &on}
		ok, resp, err = fuzzyMatch(ctx, logger, [][]byte{[]byte("HELLO v1"), []byte(recordedToken), []byte("GET balance")}, dbLook)
		if err != nil || !ok || len(resp) != 1 || resp[0].Message[0].Data != "OK-USER-A" {
			t.Errorf("filtered=%v masked look-alike call 1: ok %v, %v, %v; want OK-USER-A", filtered, ok, resp, err)
		}
		ok, resp, err = fuzzyMatch(ctx, logger, [][]byte{[]byte("HELLO v1"), []byte(changed), []byte("GET balance")}, dbLook)
		if err != nil || !ok || len(resp) != 1 || resp[0].Message[0].Data != "OK-USER-B" {
			t.Errorf("filtered=%v masked look-alike call 2: ok %v, %v, %v; want OK-USER-B", filtered, ok, resp, err)
		}
		if filtered {
			ok, resp, err = fuzzyMatch(ctx, logger, [][]byte{[]byte("HELLO v1"), []byte(changed), []byte("GET balance")}, dbLook)
			if err != nil || ok || resp != nil {
				t.Errorf("filtered=%v masked look-alike call 3 (exhausted): ok %v, %v, %v; want miss", filtered, ok, resp, err)
			}
		}
	}
	// The other buffers of a redacted exchange still decide: with the switch
	// off, a changed hello does not match exactly through the token.
	mk := []*models.Mock{tokenMock("mock-token", true, "OK-USER-42", 1, "HELLO v1", "", "GET balance")}
	if idx := findExactMatch(mk, [][]byte{[]byte("HELLO v2"), []byte(changed), []byte("GET balance")}, false); idx != -1 {
		t.Fatalf("switch off: a changed hello matched exactly through the redacted token: %d", idx)
	}
}

// Under exact matching an exchange whose non-masked piece or masked-piece
// length/shape differs is not an extra call; an identical-shape masked
// exchange matching the unique answered recording is counted once.
func TestAChangedRedactedBufferIsNotAnExtraCall(t *testing.T) {
	db := answered{mocks: []*models.Mock{tokenMock("mock-token", false, "OK-USER-42", 1, "HELLO v1", "", "GET balance")}}
	if n := extraCall([][]byte{[]byte("HELLO v2"), []byte(recordedToken), []byte("GET balance")}, db); n != 0 {
		t.Fatalf("an exchange with changed non-masked piece is an extra call recorded %d times", n)
	}
	// Point 16 (Point 6): a masked token of different length still matches the
	// answered masked recording (only non-masked diffs or multi-word commands miss).
	if n := extraCall([][]byte{[]byte("HELLO v1"), []byte("SHORT_TOKEN"), []byte("GET balance")}, db); n != 1 {
		t.Fatalf("an exchange with different-length masked token is an extra call recorded %d times, want 1", n)
	}
	if n := extraCall([][]byte{[]byte("HELLO v1"), []byte(redactedToken), []byte("GET balance")}, db); n != 1 {
		t.Fatalf("the answered exchange's own bytes again: %d, want an extra call recorded once", n)
	}
}

// Under exact serving a recorded request buffer is compared with the live
// one as bytes: a text payload's data, a binary payload's base64 decoded
// (encodePayload). Its stored text is never compared with the live buffer's
// own encoding, so two different byte strings, one the other's base64, are
// different requests. Before, a recorded binary frame answered a live text
// buffer that was its base64 (a client that starts to base64-wrap what it
// sent raw), and a recorded text buffer that is valid base64 answered the
// live bytes it decodes to (one that stops): the test passed on the recorded
// answer. A payload of an unknown type, or binary data that is not base64,
// holds no bytes keploy can compare, and differs. Without exact serving each
// is served, as before.
func TestUnderExactServingBytesAreComparedNotTheirEncoding(t *testing.T) {
	ctx, logger := context.Background(), zap.NewNop()
	frame := []byte{0x00, 0x00, 0x00, 0x0c, 0x82, 0xa4, 'i', 't', 'e', 'm', 0xa4, 'b', 'o', 'o', 'k', 0x01}
	b64 := []byte(util.EncodeBase64(frame))
	typed := func(typ, data string) models.Payload {
		return models.Payload{Message: []models.OutputBinary{{Type: typ, Data: data}}}
	}
	rows := []struct {
		name string
		rec  models.Payload
		live []byte
	}{
		{"recorded binary frame, live sends its base64 text", encodePayload(frame, models.FromClient), b64},
		{"recorded base64 text, live sends the frame it decodes to", encodePayload(b64, models.FromClient), frame},
		{"recorded text PING, live sends 3c 83 46, whose base64 is PING", encodePayload([]byte("PING"), models.FromClient), []byte{0x3c, 0x83, 0x46}},
		{"recorded binary 3c 83 46, live sends the text PING", encodePayload([]byte{0x3c, 0x83, 0x46}, models.FromClient), []byte("PING")},
		{"recorded with an unknown type, live sends its data", typed("hex", "PING"), []byte("PING")},
		{"recorded binary that is not base64, live sends its data", typed(binaryPayload, "PING!"), []byte("PING!")},
	}
	if rows[3].rec.Message[0].Type != binaryPayload || rows[3].rec.Message[0].Data != "PING" || rows[1].rec.Message[0].Type != models.String {
		t.Fatalf("the recorder's encoding moved: %+v, %+v", rows[3].rec, rows[1].rec)
	}
	for _, filtered := range []bool{true, false} {
		for _, row := range rows {
			name := fmt.Sprintf("filtered=%v, %s", filtered, row.name)
			m := &models.Mock{Name: "mock-x", Kind: models.GENERIC}
			m.Spec.GenericRequests = []models.Payload{row.rec}
			m.Spec.GenericResponses = []models.Payload{{Message: []models.OutputBinary{{Type: models.String, Data: "OK"}}}}
			m.TestModeInfo.IsFiltered = filtered
			on := true
			var consumed []string
			db := switchedStore{servedStore{mocks: []*models.Mock{m}, consumed: &consumed}, &on}
			ok, resp, err := fuzzyMatch(ctx, logger, [][]byte{row.live}, db)
			if err != nil || ok || resp != nil || len(consumed) != 0 {
				t.Errorf("%s: served under exact serving: ok %v, %v, %v, consumed %v; want a miss", name, ok, resp, err, consumed)
			}
			if n := extraCall([][]byte{row.live}, answered{mocks: []*models.Mock{m}}); n != 0 {
				t.Errorf("%s: an extra call recorded %d times, want none", name, n)
			}
			// Switch off: served, as before.
			on = false
			ok, resp, err = fuzzyMatch(ctx, logger, [][]byte{row.live}, db)
			if err != nil || !ok || len(resp) != 1 || resp[0].Message[0].Data != "OK" || len(consumed) != 1 {
				t.Errorf("%s, switch off: ok %v, %v, %v, consumed %v; want the recording, as before", name, ok, resp, err, consumed)
			}
		}
	}
	// Nor through the pieces the recording holds: a recording whose first
	// piece has an unknown type is cut as if it were base64 (recordedPieceLen),
	// and the live piece cut there is still no bytes keploy can compare.
	cut := &models.Mock{Name: "mock-x", Kind: models.GENERIC}
	cut.Spec.GenericRequests = []models.Payload{typed("hex", "PING"), typed(models.String, "X")}
	live := [][]byte{{0x3c, 0x83, 0x46, 'X'}}
	if got := findExactMatch([]*models.Mock{cut}, live, true); got != -1 {
		t.Errorf("an unknown type cut like the recording: findExactMatch = %d under exact serving, want -1", got)
	}
	if got := findExactMatch([]*models.Mock{cut}, live, false); got != 0 {
		t.Errorf("an unknown type cut like the recording, switch off: findExactMatch = %d, want 0, as before", got)
	}
	// Nor by the bytes binary data that is not base64 decodes to before it
	// fails: "PING!" decodes as far as 3c 83 46, and a live 3c 83 46 differs.
	bad := &models.Mock{Name: "mock-x", Kind: models.GENERIC}
	bad.Spec.GenericRequests = []models.Payload{typed(binaryPayload, "PING!")}
	prefix := [][]byte{{0x3c, 0x83, 0x46}}
	if got := findExactMatch([]*models.Mock{bad}, prefix, true); got != -1 {
		t.Errorf("binary PING!, live 3c 83 46: findExactMatch = %d under exact serving, want -1", got)
	}
	if got := findExactMatch([]*models.Mock{bad}, prefix, false); got != -1 {
		t.Errorf("binary PING!, live 3c 83 46, switch off: findExactMatch = %d, want -1, as before", got)
	}
	// The recorded bytes themselves are served under exact serving, whichever
	// way they were stored, read whole or in other pieces.
	for _, req := range [][]byte{frame, b64, []byte("PING"), {0x3c, 0x83, 0x46}} {
		m := &models.Mock{Name: "mock-x", Kind: models.GENERIC}
		m.Spec.GenericRequests = []models.Payload{encodePayload(req, models.FromClient)}
		for _, reads := range [][][]byte{{req}, {req[:1], req[1:]}} {
			if got := findExactMatch([]*models.Mock{m}, reads, true); got != 0 {
				t.Errorf("%q recorded as %s, read in %d pieces: findExactMatch = %d under exact serving, want 0", req, m.Spec.GenericRequests[0].Message[0].Type, len(reads), got)
			}
		}
		if n := extraCall([][]byte{req}, answered{mocks: []*models.Mock{m}}); n != 1 {
			t.Errorf("%q: the answered exchange again is an extra call recorded %d times, want once", req, n)
		}
	}
}

// Under exact serving every piece of an exchange is compared as bytes, not
// only its first: a two-piece exchange whose second piece is the other's
// encoding (recorded binary 3c 83 46, live the text PING that is its base64,
// or the reverse) is another request, in both pools, and is no extra call.
// The recorded bytes are still served. Without exact serving each is served,
// as before. (Read in one piece, such an exchange is never cut like the
// recording: a buffer and its base64 differ in length.)
func TestUnderExactServingEveryPieceIsComparedAsBytes(t *testing.T) {
	ctx, logger := context.Background(), zap.NewNop()
	for _, c := range []struct {
		name string
		rec  [][]byte
		live [][]byte
	}{
		{"2nd piece recorded binary 3c 83 46, live sends the text PING", [][]byte{[]byte("HELLO"), {0x3c, 0x83, 0x46}}, [][]byte{[]byte("HELLO"), []byte("PING")}},
		{"2nd piece recorded text PING, live sends 3c 83 46", [][]byte{[]byte("HELLO"), []byte("PING")}, [][]byte{[]byte("HELLO"), {0x3c, 0x83, 0x46}}},
	} {
		for _, filtered := range []bool{true, false} {
			name := fmt.Sprintf("filtered=%v, %s", filtered, c.name)
			m := &models.Mock{Name: "mock-x", Kind: models.GENERIC}
			for _, p := range c.rec {
				m.Spec.GenericRequests = append(m.Spec.GenericRequests, encodePayload(p, models.FromClient))
			}
			m.Spec.GenericResponses = []models.Payload{{Message: []models.OutputBinary{{Type: models.String, Data: "OK"}}}}
			m.TestModeInfo.IsFiltered = filtered
			on := true
			var consumed []string
			db := switchedStore{servedStore{mocks: []*models.Mock{m}, consumed: &consumed}, &on}
			ok, resp, err := fuzzyMatch(ctx, logger, c.live, db)
			if err != nil || ok || resp != nil || len(consumed) != 0 {
				t.Errorf("%s: served under exact serving: ok %v, %v, %v, consumed %v; want a miss", name, ok, resp, err, consumed)
			}
			if n := extraCall(c.live, answered{mocks: []*models.Mock{m}}); n != 0 {
				t.Errorf("%s: an extra call recorded %d times, want none", name, n)
			}
			if got := findExactMatch([]*models.Mock{m}, c.live, true); got != -1 {
				t.Errorf("%s: findExactMatch = %d under exact serving, want -1", name, got)
			}
			if got := findExactMatch([]*models.Mock{m}, c.live, false); got != 0 {
				t.Errorf("%s, switch off: findExactMatch = %d, want 0, as before", name, got)
			}
			consumed = nil
			if ok, _, err := fuzzyMatch(ctx, logger, c.rec, db); err != nil || !ok || len(consumed) != 1 {
				t.Errorf("%s: the recorded bytes under exact serving: ok %v, %v, consumed %v; want served", name, ok, err, consumed)
			}
		}
	}
}

// Under exact serving a recorded request piece that holds more than one
// message, or none, differs from every live piece: encodePayload writes
// exactly one, and comparing only the first would answer a live piece that
// sent part of what was recorded. Before, a recorded piece holding "PI" then
// "NG" (a hand-edited or imported mock) answered a live "PI", and missed a
// live "PING". Without exact serving it is compared as before, by its first
// message only.
func TestUnderExactServingARecordedPieceOfSeveralMessagesDiffers(t *testing.T) {
	ctx, logger := context.Background(), zap.NewNop()
	text := func(data ...string) models.Payload {
		p := models.Payload{Message: []models.OutputBinary{}}
		for _, d := range data {
			p.Message = append(p.Message, models.OutputBinary{Type: models.String, Data: d})
		}
		return p
	}
	for _, live := range []string{"PI", "PING", "NG"} {
		for _, filtered := range []bool{true, false} {
			name := fmt.Sprintf("filtered=%v, recorded [PI, NG], live %q", filtered, live)
			m := &models.Mock{Name: "mock-x", Kind: models.GENERIC}
			m.Spec.GenericRequests = []models.Payload{text("PI", "NG")}
			m.Spec.GenericResponses = []models.Payload{{Message: []models.OutputBinary{{Type: models.String, Data: "OK"}}}}
			m.TestModeInfo.IsFiltered = filtered
			on := true
			var consumed []string
			db := switchedStore{servedStore{mocks: []*models.Mock{m}, consumed: &consumed}, &on}
			reqs := [][]byte{[]byte(live)}
			ok, resp, err := fuzzyMatch(ctx, logger, reqs, db)
			if err != nil || ok || resp != nil || len(consumed) != 0 {
				t.Errorf("%s: served under exact serving: ok %v, %v, %v, consumed %v; want a miss", name, ok, resp, err, consumed)
			}
			if n := extraCall(reqs, answered{mocks: []*models.Mock{m}}); n != 0 {
				t.Errorf("%s: an extra call recorded %d times, want none", name, n)
			}
			// Switch off: the first message alone is compared, as before.
			want := -1
			if live == "PI" {
				want = 0
			}
			if got := findExactMatch([]*models.Mock{m}, reqs, false); got != want {
				t.Errorf("%s, switch off: findExactMatch = %d, want %d, as before", name, got, want)
			}
		}
	}
	// Nor through the pieces the recording holds: a two-piece recording whose
	// second piece holds two messages is cut at its first's length, and the
	// live piece cut there still differs.
	m := &models.Mock{Name: "mock-x", Kind: models.GENERIC}
	m.Spec.GenericRequests = []models.Payload{text("HELLO"), text("PI", "NG")}
	for _, reqs := range [][][]byte{{[]byte("HELLO"), []byte("PI")}, {[]byte("HELLOPI")}} {
		if got := findExactMatch([]*models.Mock{m}, reqs, true); got != -1 {
			t.Errorf("recorded [HELLO, [PI, NG]], live %q: findExactMatch = %d under exact serving, want -1", reqs, got)
		}
		if got := findExactMatch([]*models.Mock{m}, reqs, false); got != 0 {
			t.Errorf("recorded [HELLO, [PI, NG]], live %q, switch off: findExactMatch = %d, want 0, as before", reqs, got)
		}
	}
	// A recorded piece that holds no message differs under exact serving,
	// and the compare does not index into it.
	m.Spec.GenericRequests = []models.Payload{text()}
	if got := findExactMatch([]*models.Mock{m}, [][]byte{[]byte("PI")}, true); got != -1 {
		t.Errorf("a recorded piece with no message: findExactMatch = %d under exact serving, want -1", got)
	}
}

func TestTDSReadUnboundUUID_UsesDedicatedRefusalReason(t *testing.T) {
	mkBatch := func(sql string) []byte {
		payload := encodeASCIIUTF16LE(sql)
		pkt := make([]byte, 8+len(payload))
		pkt[0] = 0x01 // SQL Batch
		pkt[1] = 0x01 // EOM
		binary.BigEndian.PutUint16(pkt[2:4], uint16(len(pkt)))
		copy(pkt[8:], payload)
		return pkt
	}
	rec := mkBatch("SELECT id FROM customers WHERE id = 'f47ac10b-58cc-4372-a567-0e02b2c3d479'")
	live := mkBatch("SELECT id FROM customers WHERE id = '9b1deb4d-3b7d-4bad-9bdd-2b0d7b3dcb6d'")
	v := judgeGenericPair(context.Background(), rec, live, dynamicval.Options{})
	if !v.isRefused() || v.reason != reasonTDSReadUnboundID {
		t.Fatalf("unbound TDS SELECT UUID verdict = %+v, want refused with reason %q", v, reasonTDSReadUnboundID)
	}
}
