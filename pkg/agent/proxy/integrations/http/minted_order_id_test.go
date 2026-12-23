package http

import (
	"strconv"
	"strings"
	"testing"

	"go.keploy.io/server/v3/pkg/models"
)

func createOrder(id, item string) string {
	body := `{"id":"` + id + `","item":"` + item + `"}`
	return "POST /orders HTTP/1.1\r\nHost: orders.local\r\nContent-Type: application/json\r\nContent-Length: " + strconv.Itoa(len(body)) + "\r\n\r\n" + body
}

func getOrder(id string) string {
	return "GET /orders/" + id + " HTTP/1.1\r\nHost: orders.local\r\n\r\n"
}

// A test that mints its own order id each run: it POSTs /orders with a new
// id, then GETs /orders/<that id>. The recording has the run that made it:
// POST /orders for a pen and for a book, each with the id minted then, and
// GET /orders/<the book's id>. On replay every id is new, so no recording is
// any of these calls' own. With the proven switch off each call is still
// served a recording, and each says it was another call's: the GET is
// reported answered with the recording of GET /orders/<recorded id>
// (models.AnswerOtherID, at url.path.1), and each POST with the closest of the
// two POST recordings (models.AnswerClosestBody, at body.id). None of them is
// the call's own answer, so mock replay neither says the run missed nothing
// nor counts it as proven. Under the switch none of the calls is served
// another call's recording, and each is reported a miss.
func TestATestMintedIDIsNeverAnsweredAsTheCallsOwn(t *testing.T) {
	const (
		recPen  = "ord-41d6a0c2e95b7f13"
		recBook = "ord-8ab071aa4d5a130a"
		newPen  = "ord-5c9e2b7d1f04a368"
		newBook = "ord-dcce109751713323"
	)
	recordings := func(t *testing.T, h *HTTP) *mockMemDb {
		return &mockMemDb{mocks: []*models.Mock{
			recordedAs(t, h, "mock-create-pen", 1, createOrder(recPen, "pen"), jsonAnswer(201, `{"id":"`+recPen+`","item":"pen"}`), nil),
			recordedAs(t, h, "mock-create-book", 2, createOrder(recBook, "book"), jsonAnswer(201, `{"id":"`+recBook+`","item":"book"}`), nil),
			recordedAs(t, h, "mock-get-book", 3, getOrder(recBook), jsonAnswer(200, `{"id":"`+recBook+`","item":"book"}`), nil),
		}, updateUnFilteredReturn: true}
	}
	t.Run("on", func(t *testing.T) {
		h := newHTTP()
		db := recordings(t, h)
		// POST /orders for "pen" has a unique recording whose only diff is a
		// freshly minted ord-<16-hex> ID not shared across other recordings ->
		// matched and echoed with live newPen (never recPen).
		penGot := serveReported(t, h, db, createOrder(newPen, "pen"))
		if penGot.status != 201 || !strings.Contains(penGot.body, newPen) || strings.Contains(penGot.body, recPen) || strings.Contains(penGot.body, recBook) {
			t.Errorf("POST /orders (pen) expected 201 echoing %q without leaking recorded IDs, got %d %q", newPen, penGot.status, penGot.body)
		}
		// Known-value guard: recBook appears across 2 distinct recorded mocks
		// (POST + GET), so without a variable binding it stays strictly refused
		// and never serves another call's recording.
		for _, raw := range []string{createOrder(newBook, "book"), getOrder(newBook)} {
			call, _, _ := strings.Cut(raw, " HTTP/1.1")
			got := serveReported(t, h, db, raw)
			if strings.Contains(got.body, recBook) || strings.Contains(got.body, recPen) {
				t.Errorf("%s was served another call's recording under the switch: %d %q", call, got.status, got.body)
			}
			for _, r := range got.answers() {
				t.Errorf("%s was reported answered (%q with %q) under the switch", call, r.Answer, r.ClosestMock)
			}
			if len(got.reports) == 0 {
				t.Errorf("%s got %d %q and no report, want it reported a miss", call, got.status, got.body)
			}
		}
	})
}
