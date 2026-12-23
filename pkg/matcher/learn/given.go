package learn

import (
	"bytes"
	"compress/gzip"
	"compress/zlib"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"io"
	"math"
	"mime"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/variables"
)

// THE TEST CASE'S OWN REQUEST.
//
// A keploy test case's request is what the application was given before any
// call of the test, and an earlier place of the test as any call's is
// (Earlier.Given): a value the application took from it (an id it carries
// on, a part of a template value, the next of the slots it lists picked by
// the clock, which moves between record and record's full round as a read
// of the clock does) is no noise. The classifier reads the request, each
// part as recorded and as keploy test sent it, as it reads an exchange F
// served: a value that drifted with a part keploy test sent with a template
// value came from there (sources); a word of what changed that the request
// holds is a place it may have come from (unaccounted); and the echo reads
// its instants (instants.go). Nothing binds a variable at the request, so a
// value found there is refused (the HTTP adapter), never learned as noise;
// nor is anything read back from it (ReadBack): it writes no record. And a
// value whose recorded moment the request, as recorded, holds is refused
// where record's full round saw a value the request, as sent, holds by no
// rule that names the recorded one (requestHolds): a pick from it whose pick
// in F the request does not list (a slot after the last, none).
//
// The replay sends the request with the filter that opens the test case
// (models.MockFilterParams.TestRequest), and the agent gives it to the
// tracker (Tracker.Give). Where it could not be read (a keploy older than its
// agent sent none, or keploy reads no request of the test case's kind), the
// place says so (Earlier.Unread), and every value that changed is refused
// rather than learned as noise or an echo (ClassifyIn): whatever the request
// held, keploy cannot tell what of it the value took.

// givenPlace names a test case's request in a reason: "test case <name>".
func givenPlace(test string) string {
	if test == "" {
		return "the test case's request"
	}
	return "test case " + test
}

// GivenPlaceCase is the test case whose request givenPlace named place
// (a Place's Mock): ok is false for a place of another name (a mock's) and
// for the request of a test case keploy cannot name.
func GivenPlaceCase(place string) (testCase string, ok bool) {
	testCase, ok = strings.CutPrefix(place, "test case ")
	return testCase, ok && testCase != ""
}

// oneSlotEach is slots, places of test case requests that hold a moment,
// without each place another of them lies inside in the same request: the
// body read whole beside the leaf of its JSON that holds the moment
// (GivenRequest reads both) holds it only through that leaf, so the two are
// one slot, the leaf's. Two leaves, or two requests, are two slots still.
func oneSlotEach(slots []evPlace) []evPlace {
	return slices.DeleteFunc(slices.Clone(slots), func(p evPlace) bool {
		return slices.ContainsFunc(slots, func(q evPlace) bool { return q.mock == p.mock && strings.HasPrefix(q.path, p.path+".") })
	})
}

// oneSource is the one of slots (oneSlotEach's) a value is bound at where
// more than one shows its moment and keploy can tell which the application
// read, and what the value's line adds; slots as they are, and "", where it
// cannot (two sources). c's leaf is the changed field's whole text.
//
// (a) A slot whose whole text is the field's in both runs is its source: one
// that holds only the moment's word in another text does not compete (a
// suite renamed from "e2e-vh-<nanos>" to "e2e-vh-<nanos>-renamed", the name
// written the second's).
//
// (b) Slots that hold one and the same whole text in both runs are one value
// the client sent again (a name, a session cookie), its place the first
// sent: only where that text is more than the moment, or shows it finer than
// a second. A bare stamp of a second sent twice may be two reads of the
// clock in one second, and stays two sources; so do two different texts that
// each hold the word.
//
// Fail closed by construction: a replay binds the variable at the place's
// live value and compares the call that sends the word with it, so where the
// client sends the slots apart and the application read another, the call
// misses.
func oneSource(slots []evPlace, c changedInstant) ([]evPlace, string) {
	if len(slots) < 2 {
		return slots, ""
	}
	rec, live := c.leaf()
	src := slices.DeleteFunc(slices.Clone(slots), func(p evPlace) bool { return p.rec != rec || p.live != live })
	if len(src) == 1 {
		word := slices.DeleteFunc(slices.Clone(slots), func(p evPlace) bool { return p.name == src[0].name })
		return src, "; " + strings.Join(names(word), ", ") + " held only its word"
	}
	if len(src) == 0 {
		src = slots
	}
	first := earliest(src)
	for _, p := range src {
		if p.rec != first.rec || p.live != first.live || bareStamp(p.t.rec) || bareStamp(p.t.live) {
			return slots, ""
		}
	}
	again := slices.DeleteFunc(slices.Clone(src), func(p evPlace) bool { return p.name == first.name })
	return []evPlace{first}, "; sent again: " + strings.Join(names(again), ", ") + ", first sent at " + first.name
}

// bareStamp reports whether t's text is, whole, one instant of a second or a
// coarser unit, or could not be read.
func bareStamp(t *readerText) bool {
	text, ok := t.textNow()
	spans, read := t.spansOf()
	return !ok || !read || slices.ContainsFunc(spans, func(sp instant) bool {
		return sp.start == 0 && sp.end == len(text) && sp.res >= time.Second
	})
}

// unsentRequest is why a test case's request could not be read when the
// filter that opened it carried none.
const unsentRequest = "keploy test sent the agent no copy of the test case's request, as a keploy older than its agent does"

// unopenedRequest is why it could not be read when the test's window closed
// before the filter that opens it brought it (Tracker.Await): a call that
// came before the filter waits for it (Tracker.AwaitRequest), and reads this
// only where no such filter came.
const unopenedRequest = "the filter that opens the test case had not brought its request to the agent"

// strayRequest is why it could not be read when it came while no test was
// open (Tracker.Give): the test's begin never reached the agent.
const strayRequest = "the test case's request reached the agent while no test was open, so keploy could not tie it to the calls the test made"

// GivenRequest is req, a keploy test case's own request as the filter that
// opened it carries it (models.TestRequest), as an earlier place of the test
// (Earlier.Given), read as the HTTP adapter reads an exchange F served: each
// part a leaf, recorded and as sent; its URL as its path's segments and its
// query's values (url.path.<i>, url.query.<key>), never its scheme, host or
// port, where the application is reached; a JSON body's leaves (or an
// application/x-www-form-urlencoded body's body.<key> leaves) too, ahead of
// the body whole, so a reason names the leaf, and a JSON body's object keys
// (KeysLeaf); the text a body kept as the base64 of its bytes holds
// (binaryText), beside the base64; the names of its query
// parameters, headers and form fields (request{names}); and none of what
// addresses or frames it (a Host, an :authority or a :scheme header, a
// Content-Length, a Content-Type, a header keploy adds). A nil req (a keploy
// older than its agent sent none), one keploy test could not read
// (TestRequest.Unread), and one whose body its Content-Type does not declare
// text (textMedia: a protobuf, an image; or bytes that are no text,
// binaryUnread) are a place that could not be read (Earlier.Unread), with no
// leaves: whether a declared body is text is read from what the request
// declares, never from the look of its bytes. A body that declares no media
// type (no Content-Type) is read as text where its bytes are text
// (plainText), its leaves marked so (Seen.Undeclared): a word of what
// changed glued in it to the bytes around it is refused, as keploy cannot
// tell printable framing bytes from words; one whose bytes are not text is
// a place that could not be read (undeclaredUnread).
func GivenRequest(req *models.TestRequest) Earlier {
	if req == nil {
		return Earlier{Mock: givenPlace(""), Given: true, Unread: unsentRequest}
	}
	e := Earlier{Mock: givenPlace(req.Test), Given: true, Unread: req.Unread}
	if req.Unread != "" {
		if strings.Contains(req.Unread, "still encoded") && len(req.Parts) > 0 {
			e.unreadBinary = parseBinaryRequestBody(req.Parts)
		}
		return e
	}
	recMedia, sentMedia := requestMedia(req.Parts)
	recNames, sentNames := map[string]bool{}, map[string]bool{}
	name := func(n, recorded, sent string) {
		// A part one side alone holds is "" on the other.
		if recorded != "" || sent == "" {
			recNames[n] = true
		}
		if sent != "" || recorded == "" {
			sentNames[n] = true
		}
	}
	for _, part := range req.Parts {
		if !givenPart(part.Name) {
			continue
		}
		if part.Name == "body" || part.Name == "binary" {
			// A body its Content-Type declares no text in (a protobuf
			// sent as application/x-protobuf, recorded as its bytes' text
			// or their base64) holds the application's words beside the
			// bytes that frame them (a field's tag and length), which may
			// be printable and glued to a word: keploy cannot tell one
			// from the other, so it cannot read the request. Each side is
			// read by what it declares: the recorded one first.
			why := bodyUnread(part.Name, part.Recorded, recMedia)
			if why == "" {
				why = bodyUnread(part.Name, part.Sent, sentMedia)
			}
			if why != "" {
				return Earlier{Mock: e.Mock, Given: true, Unread: why, unreadBinary: parseBinaryRequestBody(req.Parts)}
			}
		}
		from := len(e.Seen)
		var bodyWhy string
		switch {
		case part.Name == "url":
			if leaves, rn, sn, ok := urlSeen(part.Recorded, part.Sent); ok {
				e.Seen = append(e.Seen, leaves...)
				for _, n := range rn {
					recNames[n] = true
				}
				for _, n := range sn {
					sentNames[n] = true
				}
				continue
			}
		case part.Name == "body":
			if !variables.IsJSONDoc(part.Recorded) && variables.IsFormMediaType(recMedia) {
				// A recording of the exact form media type that carries no
				// RawFormBody was decoded whole at capture by an older keploy
				// (or lost its marker on the way): its keys still bind where
				// they parse, as before the marker, since most such bodies
				// held no escape the decode could change. Where the decode
				// did change them, the re-record hint is named on the body
				// whole instead of a conflict: where its keys are not those
				// the request as sent holds (formSeen), or it no longer
				// parses.
				legacy := recMedia == "application/x-www-form-urlencoded" && !req.RawFormBody && part.Recorded != ""
				if leaves, rn, sn, ok := formSeen(part.Recorded, recMedia, part.Sent, sentMedia, legacy); ok {
					e.Seen = append(e.Seen, leaves...)
					for _, n := range rn {
						recNames[n] = true
					}
					for _, n := range sn {
						sentNames[n] = true
					}
					if legacy {
						bodyWhy = legacyFormHint
					}
				} else if legacy {
					bodyWhy = legacyFormHint
				} else {
					bodyWhy = formParseWhy(part.Recorded, part.Sent)
				}
			} else {
				e.Seen = append(e.Seen, jsonSeen(part.Recorded, part.Sent)...)
			}
		case part.Name == "binary":
			// A body of a text media type keploy keeps as the base64 of
			// its bytes (models.HTTPReq.Binary): read as the text its bytes
			// are, as a part of its own beside the base64 as it stands.
			// Bytes that are no text whatever the request declares are
			// one keploy cannot read.
			r, rok := binaryText(part.Recorded)
			l, lok := binaryText(part.Sent)
			if !rok || !lok {
				return Earlier{Mock: e.Mock, Given: true, Unread: binaryUnread, unreadBinary: parseBinaryRequestBody(req.Parts)}
			}
			if r != "" || l != "" {
				e.Seen = append(e.Seen, Seen{Side: Request, Leaf: Leaf{Path: "binary{text}", Noise: "binary{text}", Type: String, Value: r}, Live: l})
			}
		}
		e.Seen = append(e.Seen, Seen{Side: Request, Leaf: Leaf{Path: part.Name, Noise: part.Name, Type: String, Value: part.Recorded, UnnamedWhy: bodyWhy}, Live: part.Sent})
		if undeclaredBody(part, recMedia, sentMedia) {
			// Read as text by its bytes: a word glued to the bytes around
			// it is refused too (Seen.Undeclared). Not the base64 a binary
			// part keeps, whose letters frame no words.
			for k := from; k < len(e.Seen); k++ {
				if e.Seen[k].Leaf.Path != "binary" {
					e.Seen[k].Undeclared = true
				}
			}
		}
		if n, ok := paramName(part.Name); ok {
			name(n, part.Recorded, part.Sent)
		}
	}
	if len(recNames)+len(sentNames) > 0 {
		e.Seen = append(e.Seen, Seen{Side: Request, Leaf: Leaf{Path: "request{names}", Type: Keys, Value: sortedSet(recNames), Unnamed: true}, Live: sortedSet(sentNames)})
	}
	return e
}

// binaryText is the text the bytes b64 (standard base64, padded or not)
// hold, and ok, where every byte is a part of a printable character or of
// white space (valid UTF-8); "" and ok for none. Not ok where b64 is no
// base64, or a byte is neither. It decodes a body its request declares text
// (textMedia), and refuses one that is not: it never tells text from bytes
// that frame words by bytes of their own (a protobuf's tags and lengths may
// all be printable, "BA" before "s17"), which only the declared media type
// does.
func binaryText(b64 string) (string, bool) {
	s, ok := decodeBase64(b64)
	if !ok {
		return "", false
	}
	b := []byte(s)
	for i := 0; i < len(b); {
		r, n := utf8.DecodeRune(b[i:])
		if r == utf8.RuneError && n <= 1 || !unicode.IsPrint(r) && !unicode.IsSpace(r) {
			return "", false
		}
		i += n
	}
	return string(b), true
}

// decodeBase64 is the bytes b64 (standard base64, padded or not) holds, and
// ok; not ok where b64 is no base64.
func decodeBase64(b64 string) (string, bool) {
	b, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		if b, err = base64.RawStdEncoding.DecodeString(b64); err != nil {
			return "", false
		}
	}
	return string(b), true
}

// requestMedia is the Content-Type a test case's request declares, recorded
// and as sent (its header part), "" where it declares none.
func requestMedia(parts []models.TestRequestPart) (recorded, sent string) {
	for _, p := range parts {
		if h, ok := strings.CutPrefix(p.Name, "header."); ok && strings.EqualFold(h, "content-type") {
			return p.Recorded, p.Sent
		}
	}
	return "", ""
}

// textMedia reports whether a body declared as ct (a Content-Type) is text by
// its media type: text/*, and of application/* JSON, XML (and their +json
// and +xml types), a URL-encoded form, GraphQL, JavaScript, NDJSON and YAML.
// Any other (application/x-protobuf, application/grpc, application/octet-
// stream, multipart/*, image/*), one that does not parse, and none ("")
// are not.
func textMedia(ct string) bool {
	mt, _, err := mime.ParseMediaType(ct)
	if err != nil {
		return false
	}
	typ, sub, _ := strings.Cut(mt, "/")
	switch {
	case typ == "text":
		return true
	case typ != "application":
		return false
	case strings.HasSuffix(sub, "+json"), strings.HasSuffix(sub, "+xml"):
		return true
	}
	switch sub {
	case "json", "xml", "x-www-form-urlencoded", "graphql", "javascript", "x-ndjson", "yaml", "x-yaml":
		return true
	}
	return false
}

// formSeen are the leaves of a raw wire application/x-www-form-urlencoded test
// request body, recorded and as sent, by key (Leaf.Path is always "body." + k
// so oneSlotEach and placeLeafPath round-trip; formatJSONPath quotes '#', '"'
// or '|' when formatting the variable place as body["<key>"]), with the
// parameter names on each side; ok is false for an empty, JSON, or unparseable
// recorded or non-empty sent body. A key that repeats on either side, is
// empty, had no '=' in the recorded pair, holds '.', '[' or ']', or decodes to
// invalid UTF-8 (in key or value) is marked Unnamed so it stays visible as an
// earlier text while never naming a single-value variable place. ok is false
// too for a legacy recording (one of the exact media type with no
// RawFormBody) whose keys are not those of the non-empty form body as sent:
// the decode at capture split or joined them.
func formSeen(recorded, recMedia, sent, sentMedia string, legacy bool) (leaves []Seen, recNames, sentNames []string, ok bool) {
	rf, rok := variables.ParseFormBody(recorded, recMedia)
	if !rok {
		return nil, nil, nil, false
	}
	var lf url.Values
	if sent != "" && variables.IsFormMediaType(sentMedia) {
		var lok bool
		lf, lok = variables.ParseFormBody(sent, sentMedia)
		if !lok && !variables.IsJSONDoc(sent) {
			return nil, nil, nil, false
		}
	}
	if legacy && lf != nil && !sameFormKeys(rf, lf) {
		// A legacy recording (decoded whole at capture) whose keys are not
		// the keys of the body as sent: the decode split or joined them,
		// out of an escaped '&' or '=', so no key of it is a place to bind
		// at. GivenRequest names the re-record hint on the body whole.
		return nil, nil, nil, false
	}
	hasEq := map[string]bool{}
	for _, pair := range strings.Split(recorded, "&") {
		if rawK, _, found := strings.Cut(pair, "="); found {
			if dk, err := url.QueryUnescape(rawK); err == nil {
				hasEq[dk] = true
			}
		}
	}
	join := func(vs []string) string {
		if len(vs) == 0 {
			return ""
		}
		if len(vs) == 1 {
			return vs[0]
		}
		cp := append([]string(nil), vs...)
		sort.Strings(cp)
		return strings.Join(cp, ", ")
	}
	keys := make([]string, 0, len(rf))
	for k := range rf {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		rvs := rf[k]
		lvs := lf[k]
		recVal, liveVal := join(rvs), join(lvs)
		p := "body." + k
		var unnamedWhy string
		switch {
		case k == "":
			unnamedWhy = "form key is empty"
		case !hasEq[k]:
			unnamedWhy = "form pair has no '='"
		case len(rvs) != 1 || len(lvs) > 1:
			unnamedWhy = "form key repeats"
		case strings.ContainsAny(k, ".[]"):
			unnamedWhy = "form key holds '.', '[' or ']'"
		case !utf8.ValidString(k) || !utf8.ValidString(recVal) || !utf8.ValidString(liveVal):
			unnamedWhy = "form field decodes to invalid UTF-8"
		}
		unnamed := unnamedWhy != ""
		leaves = append(leaves, Seen{Side: Request, Leaf: Leaf{Path: p, Noise: p, Type: String, Value: recVal, Unnamed: unnamed, UnnamedWhy: unnamedWhy}, Live: liveVal})
		recNames = append(recNames, k)
	}
	for k := range lf {
		sentNames = append(sentNames, k)
	}
	return leaves, recNames, sentNames, true
}

// sameFormKeys reports whether a and b hold the same set of keys.
func sameFormKeys(a, b url.Values) bool {
	if len(a) != len(b) {
		return false
	}
	for k := range a {
		if _, ok := b[k]; !ok {
			return false
		}
	}
	return true
}

const legacyFormHint = "recorded form body was likely decoded by an older keploy at capture; re-record to capture raw bytes"

// formParseWhy explains why a non-empty, non-JSON application/x-www-form-urlencoded
// body failed url.ParseQuery so callers can surface why individual form keys
// could not be bound. Legacy exact-CT recordings (lacking RawFormBody) are
// identified directly in GivenRequest via legacyFormHint without probing parse
// failure. When the recorded body parses cleanly but the live sent body fails,
// it reports the live parse error.
func formParseWhy(recBody, sentBody string) string {
	classify := func(err error) string {
		msg := err.Error()
		switch {
		case strings.Contains(msg, "semicolon"):
			return "form body could not be parsed: invalid semicolon separator"
		case strings.Contains(msg, "invalid URL escape"):
			return "form body could not be parsed: invalid percent-escape"
		case strings.Contains(msg, "exceeded"):
			return "form body could not be parsed: exceeds Go URL query parameter limit"
		default:
			return "form body could not be parsed: " + msg
		}
	}
	if recBody == "" {
		return ""
	}
	_, err := url.ParseQuery(recBody)
	if err == nil {
		if sentBody != "" {
			if _, serr := url.ParseQuery(sentBody); serr != nil {
				return "live " + classify(serr)
			}
		}
		return ""
	}
	return classify(err)
}

// bodyUnread is why one side of a test case's request body (part: "body",
// its text, or "binary", the base64 of its bytes) could not be read, "" where
// it can, or where that side holds none. Declared as media, it is read where
// media is a text media type (textMedia); declaring none (no Content-Type),
// where its bytes are text (plainText), a binary part's once decoded.
func bodyUnread(part, value, media string) string {
	switch {
	case value == "":
		return ""
	case media != "":
		if textMedia(media) {
			return ""
		}
		return mediaUnread(media)
	}
	text := value
	if part == "binary" {
		b, ok := decodeBase64(value)
		if !ok {
			return binaryUnread
		}
		text = b
	}
	if plainText(text) {
		return ""
	}
	return undeclaredUnread
}

// undeclaredBody reports whether part is a body ("body", or "binary" once
// decoded) that one of its sides, holding one, reads as text by its bytes
// (plainText): that side declares no media type (no Content-Type).
func undeclaredBody(part models.TestRequestPart, recMedia, sentMedia string) bool {
	if part.Name != "body" && part.Name != "binary" {
		return false
	}
	return part.Recorded != "" && recMedia == "" || part.Sent != "" && sentMedia == ""
}

// plainText reports whether s, a body that declares no media type, is text
// by its bytes: valid UTF-8 that holds no NUL and no other control
// character but a tab, a line feed and a carriage return. A body that
// declares a media type is read by it (textMedia), never so.
func plainText(s string) bool {
	if !utf8.ValidString(s) {
		return false
	}
	for _, r := range s {
		if r != '\t' && r != '\n' && r != '\r' && unicode.IsControl(r) {
			return false
		}
	}
	return true
}

// mediaUnread is why a test case's request could not be read when its body
// is declared as ct, no text media type (textMedia).
func mediaUnread(ct string) string {
	return "its body is declared " + strconv.Quote(ct) + ", no text media type, and keploy cannot tell the words the application was given from the bytes that frame them"
}

// undeclaredUnread is why a test case's request could not be read when its
// body declares no media type (no Content-Type) and its bytes are no text
// (plainText).
const undeclaredUnread = "its body declares no media type (no Content-Type) and its bytes are no text (no UTF-8, or a NUL or another control byte), and keploy cannot tell the words the application was given from the bytes that frame them"

// binaryUnread is why a test case's request could not be read when its body
// is bytes that are no text (binaryText).
const binaryUnread = "its body is bytes that are no text, kept as their base64, and keploy cannot tell the words the application was given from the bytes that frame them"

// binaryObjectIDHeldWhy is why a drifted ObjectID is refused when it appears
// in the test case's binary request body (as 24-hex ASCII, 12 raw bytes, or
// base64 of those 12 bytes) or in its readable non-body parts.
const binaryObjectIDHeldWhy = "its binary request holds the ObjectID (as 24-hex, 12 raw bytes, or base64), so the client may have supplied it"

// maxDecodedBinaryBody bounds Content-Encoding decompression of a binary test
// request body so a malicious/corrupt stream cannot exhaust memory; bodies
// exceeding this cap fail closed (nil binaryRequestBody).
const maxDecodedBinaryBody = 32 << 20

// binaryRequestBody holds the decoded recorded and sent bytes of a binary test
// request body (after decoding any declared Content-Encoding) alongside its
// non-body request parts (URL, headers, form parts). It is populated ONLY when
// both sides are complete and decodable; missing, truncated, corrupt, or
// unknown-encoding bodies leave unreadBinary nil (fail closed).
type binaryRequestBody struct {
	rec, live               []byte
	nonBodyRec, nonBodyLive [][]byte
}

func requestHeaderPart(parts []models.TestRequestPart, name string) (recorded, sent string) {
	for _, p := range parts {
		if h, ok := strings.CutPrefix(p.Name, "header."); ok && strings.EqualFold(h, name) {
			return p.Recorded, p.Sent
		}
	}
	return "", ""
}

func parseDeclaredContentLength(v string) (int, bool, bool) {
	v = strings.TrimSpace(v)
	if v == "" {
		return 0, false, true
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 0 {
		return 0, true, false
	}
	return n, true, true
}

func decodeContentEncoding(raw []byte, encHeader string) ([]byte, bool) {
	encHeader = strings.TrimSpace(encHeader)
	if encHeader == "" {
		return raw, true
	}
	parts := strings.Split(encHeader, ",")
	cur := raw
	// Per RFC 9110, multiple Content-Encodings are applied in listed order, so
	// decoding runs in reverse order.
	for i := len(parts) - 1; i >= 0; i-- {
		enc := strings.ToLower(strings.TrimSpace(parts[i]))
		switch enc {
		case "", "identity":
			continue
		case "gzip", "x-gzip":
			gr, err := gzip.NewReader(bytes.NewReader(cur))
			if err != nil {
				return nil, false
			}
			out, err := io.ReadAll(io.LimitReader(gr, maxDecodedBinaryBody+1))
			cerr := gr.Close()
			if err != nil || cerr != nil || len(out) > maxDecodedBinaryBody {
				return nil, false
			}
			cur = out
		case "deflate":
			zr, err := zlib.NewReader(bytes.NewReader(cur))
			if err != nil {
				return nil, false
			}
			out, err := io.ReadAll(io.LimitReader(zr, maxDecodedBinaryBody+1))
			cerr := zr.Close()
			if err != nil || cerr != nil || len(out) > maxDecodedBinaryBody {
				return nil, false
			}
			cur = out
		default:
			return nil, false
		}
	}
	return cur, true
}

func parseBinaryRequestBody(parts []models.TestRequestPart) *binaryRequestBody {
	recEnc, sentEnc := requestHeaderPart(parts, "content-encoding")
	recCLStr, sentCLStr := requestHeaderPart(parts, "content-length")
	recCL, hasRecCL, recCLOK := parseDeclaredContentLength(recCLStr)
	sentCL, hasSentCL, sentCLOK := parseDeclaredContentLength(sentCLStr)
	if !recCLOK || !sentCLOK {
		return nil
	}

	var recRaw, sentRaw []byte
	var hasRecBody, hasSentBody bool
	var nonBodyRec, nonBodyLive [][]byte
	for _, p := range parts {
		switch p.Name {
		case "body":
			if p.Recorded != "" {
				recRaw = []byte(p.Recorded)
				hasRecBody = true
			}
			if p.Sent != "" {
				sentRaw = []byte(p.Sent)
				hasSentBody = true
			}
		case "binary":
			if p.Recorded != "" {
				s, ok := decodeBase64(p.Recorded)
				if !ok {
					return nil
				}
				recRaw = []byte(s)
				hasRecBody = true
			}
			if p.Sent != "" {
				s, ok := decodeBase64(p.Sent)
				if !ok {
					return nil
				}
				sentRaw = []byte(s)
				hasSentBody = true
			}
		default:
			if !givenPart(p.Name) {
				continue
			}
			if p.Recorded != "" {
				nonBodyRec = append(nonBodyRec, []byte(p.Recorded))
			}
			if p.Sent != "" {
				nonBodyLive = append(nonBodyLive, []byte(p.Sent))
			}
		}
	}
	if !hasRecBody && !hasSentBody {
		return nil
	}
	if hasRecCL && len(recRaw) != recCL {
		return nil
	}
	if hasSentCL && len(sentRaw) != sentCL {
		return nil
	}
	// If one side declares a non-zero body and the other is unexpectedly empty
	// with a non-identity encoding or missing bytes, fail closed when Content-Length
	// doesn't confirm an intentionally empty body.
	if hasRecBody && !hasSentBody && !hasSentCL {
		return nil
	}
	if hasSentBody && !hasRecBody && !hasRecCL {
		return nil
	}
	var decRec, decSent []byte
	var ok bool
	if len(recRaw) > 0 {
		decRec, ok = decodeContentEncoding(recRaw, recEnc)
		if !ok {
			return nil
		}
	}
	if len(sentRaw) > 0 {
		decSent, ok = decodeContentEncoding(sentRaw, sentEnc)
		if !ok {
			return nil
		}
	}
	return &binaryRequestBody{
		rec:         decRec,
		live:        decSent,
		nonBodyRec:  nonBodyRec,
		nonBodyLive: nonBodyLive,
	}
}

func parseHexObjectID(s string) ([12]byte, bool) {
	var raw [12]byte
	if len(s) != 24 {
		return raw, false
	}
	for i := 0; i < 24; i++ {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') && (c < 'A' || c > 'F') {
			return raw, false
		}
	}
	if _, err := hex.Decode(raw[:], []byte(s)); err != nil {
		return raw, false
	}
	return raw, true
}

// containsFoldASCII reports whether hay contains needle (which must be
// lowercased ASCII hex) matching ASCII letters case-insensitively.
func containsFoldASCII(hay, needle []byte) bool {
	n := len(needle)
	if n == 0 || len(hay) < n {
		return false
	}
	limit := len(hay) - n
	for i := 0; i <= limit; i++ {
		match := true
		for j := 0; j < n; j++ {
			c := hay[i+j]
			if c >= 'A' && c <= 'Z' {
				c += 'a' - 'A'
			}
			if c != needle[j] {
				match = false
				break
			}
		}
		if match {
			return true
		}
	}
	return false
}

func bytesHoldObjectID(hay []byte, raw [12]byte) bool {
	if len(hay) < 12 {
		return false
	}
	if bytes.Contains(hay, raw[:]) {
		return true
	}
	if len(hay) >= 16 {
		b64Std := base64.StdEncoding.EncodeToString(raw[:])
		if bytes.Contains(hay, []byte(b64Std)) {
			return true
		}
		b64URL := base64.URLEncoding.EncodeToString(raw[:])
		if b64URL != b64Std && bytes.Contains(hay, []byte(b64URL)) {
			return true
		}
	}
	if len(hay) >= 24 {
		hexLower := make([]byte, 24)
		hex.Encode(hexLower, raw[:])
		if containsFoldASCII(hay, hexLower) {
			return true
		}
	}
	return false
}

func (b *binaryRequestBody) holdsObjectID(raw [12]byte) bool {
	if b == nil {
		return true
	}
	if bytesHoldObjectID(b.rec, raw) || bytesHoldObjectID(b.live, raw) {
		return true
	}
	for _, p := range b.nonBodyRec {
		if bytesHoldObjectID(p, raw) {
			return true
		}
	}
	for _, p := range b.nonBodyLive {
		if bytesHoldObjectID(p, raw) {
			return true
		}
	}
	return false
}

// holdsObjectIDLeaf reports whether (r, l) is a 24-hex ObjectID pair and
// either the recorded or live ObjectID appears in the binary request body or
// readable non-body parts.
func (b *binaryRequestBody) holdsObjectIDLeaf(r, l Leaf) bool {
	if r.Type == Instant || l.Type == Instant {
		return false
	}
	recID, rok := parseHexObjectID(r.Value)
	liveID, lok := parseHexObjectID(l.Value)
	if !rok || !lok {
		return false
	}
	return b.holdsObjectID(recID) || b.holdsObjectID(liveID)
}

// bytesHoldInstant reports whether hay holds t in common binary or ASCII
// encodings (4-byte BE/LE uint32 epoch seconds, 8-byte BE/LE int64 epoch
// seconds/milliseconds/microseconds/nanoseconds, ASCII epoch seconds or
// milliseconds, or UTC ISO-8601 date-time prefixes).
func bytesHoldInstant(hay []byte, t time.Time) bool {
	if len(hay) < 4 {
		return false
	}
	sec := t.Unix()
	if sec >= 0 && sec <= math.MaxUint32 {
		var b4 [4]byte
		binary.BigEndian.PutUint32(b4[:], uint32(sec))
		if bytes.Contains(hay, b4[:]) {
			return true
		}
		binary.LittleEndian.PutUint32(b4[:], uint32(sec))
		if bytes.Contains(hay, b4[:]) {
			return true
		}
	}
	if len(hay) >= 8 {
		var b8 [8]byte
		for _, v := range [4]int64{sec, t.UnixMilli(), t.UnixMicro(), t.UnixNano()} {
			binary.BigEndian.PutUint64(b8[:], uint64(v))
			if bytes.Contains(hay, b8[:]) {
				return true
			}
			binary.LittleEndian.PutUint64(b8[:], uint64(v))
			if bytes.Contains(hay, b8[:]) {
				return true
			}
		}
	}
	if len(hay) >= 10 {
		if bytes.Contains(hay, []byte(strconv.FormatInt(sec, 10))) {
			return true
		}
		if len(hay) >= 13 && bytes.Contains(hay, []byte(strconv.FormatInt(t.UnixMilli(), 10))) {
			return true
		}
		if len(hay) >= 19 {
			utc := t.UTC()
			if bytes.Contains(hay, []byte(utc.Format("2006-01-02T15:04:05"))) ||
				bytes.Contains(hay, []byte(utc.Format("2006-01-02 15:04:05"))) {
				return true
			}
		}
	}
	return false
}

func (b *binaryRequestBody) holdsInstant(t time.Time) bool {
	if b == nil {
		return true
	}
	if bytesHoldInstant(b.rec, t) || bytesHoldInstant(b.live, t) {
		return true
	}
	for _, p := range b.nonBodyRec {
		if bytesHoldInstant(p, t) {
			return true
		}
	}
	for _, p := range b.nonBodyLive {
		if bytesHoldInstant(p, t) {
			return true
		}
	}
	return false
}

// blocksLeaf reports whether the binary request body must refuse the drift
// from r to l: fail closed when b is nil, for any non-ObjectID/non-clock-read
// leaf, when either the recorded or live ObjectID is present in the decoded
// binary request body or readable non-body parts, or when a typed Instant is
// not a verified clock read in w (or w.fromTestBegin()) or appears in any
// binary or non-body request bytes.
func (b *binaryRequestBody) blocksLeaf(r, l Leaf, w *Window, zone *time.Location) bool {
	if b == nil {
		return true
	}
	if r.Type == Instant || l.Type == Instant {
		if r.Type != Instant || l.Type != Instant || w == nil {
			return true
		}
		rt, okR := readTyped(r)
		lt, okL := readTyped(l)
		iw, _ := readTypedPair(r, l)
		if !okR || !okL || rt.names == namesTimeOfDay || lt.names == namesTimeOfDay || iw == nil || iw.Rec == nil || iw.Live == nil {
			return true
		}
		clockRead := w.holdsRead(*iw.Rec, *iw.Live, zone)
		if !clockRead {
			if wb := w.fromTestBegin(); wb != nil && wb.holdsRead(*iw.Rec, *iw.Live, zone) {
				clockRead = true
			}
		}
		if !clockRead {
			return true
		}
		return b.holdsInstant(rt.at) || b.holdsInstant(lt.at)
	}
	recID, rok := parseHexObjectID(r.Value)
	liveID, lok := parseHexObjectID(l.Value)
	if !rok || !lok {
		return true
	}
	return b.holdsObjectID(recID) || b.holdsObjectID(liveID)
}

// givenPart reports whether a part of a test case's request is one the
// application is given: none that addresses or frames the request (a Host,
// an :authority or a :scheme header, a Content-Length, a Content-Type) or
// that keploy adds to it (a header named keploy...), as the HTTP adapter
// reads no such header of an exchange.
func givenPart(part string) bool {
	h, ok := strings.CutPrefix(part, "header.")
	if !ok {
		return true
	}
	switch h = strings.ToLower(h); h {
	case "host", ":authority", ":scheme", "content-length", "content-type":
		return false
	}
	return !strings.HasPrefix(h, "keploy")
}

// urlSeen are the leaves of a test case's URL, recorded and as sent: its
// path's segments (url.path.<i>) and its query's values (url.query.<key>, a
// repeated key's values sorted and joined), with the names of its query
// parameters on each side; ok is false for a URL that does not parse, read
// whole then.
func urlSeen(recorded, sent string) (leaves []Seen, recNames, sentNames []string, ok bool) {
	ru, err := url.Parse(recorded)
	if err != nil {
		return nil, nil, nil, false
	}
	lu, lerr := url.Parse(sent)
	segs := func(u *url.URL) []string {
		var out []string
		for _, seg := range strings.Split(strings.TrimPrefix(u.EscapedPath(), "/"), "/") {
			if v, err := url.PathUnescape(seg); err == nil {
				seg = v
			}
			out = append(out, seg)
		}
		return out
	}
	query := func(u *url.URL) map[string]string {
		out := map[string]string{}
		for k, vs := range u.Query() {
			vs = append([]string(nil), vs...)
			sort.Strings(vs)
			out[k] = strings.Join(vs, ", ")
		}
		return out
	}
	rs, rq := segs(ru), query(ru)
	var ls []string
	lq := map[string]string{}
	if lerr == nil {
		ls, lq = segs(lu), query(lu)
	}
	for i, seg := range rs {
		live := ""
		if i < len(ls) {
			live = ls[i]
		}
		p := "url.path." + strconv.Itoa(i)
		leaves = append(leaves, Seen{Side: Request, Leaf: Leaf{Path: p, Noise: p, Type: String, Value: seg}, Live: live})
	}
	keys := make([]string, 0, len(rq))
	for k := range rq {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		p := "url.query." + k
		leaves = append(leaves, Seen{Side: Request, Leaf: Leaf{Path: p, Noise: p, Type: String, Value: rq[k], Unnamed: strings.ContainsAny(k, ".[]")}, Live: lq[k]})
		recNames = append(recNames, k)
	}
	for k := range lq {
		sentNames = append(sentNames, k)
	}
	return leaves, recNames, sentNames, true
}

// sortedSet is set's members, sorted, one per line.
func sortedSet(set map[string]bool) string {
	out := make([]string, 0, len(set))
	for k := range set {
		out = append(out, k)
	}
	sort.Strings(out)
	return strings.Join(out, "\n")
}

// paramName is the name of the header or form field a test case's request
// part names ("header.<name>", "form.<key>", a repeated key's later parts
// "form.<key>#2"), and ok, false for any other part.
func paramName(part string) (string, bool) {
	if n, ok := strings.CutPrefix(part, "header."); ok {
		return n, true
	}
	if n, ok := strings.CutPrefix(part, "form."); ok {
		if i := strings.LastIndexByte(n, '#'); i >= 0 {
			n = n[:i]
		}
		return n, true
	}
	return "", false
}

// jsonSeen are the leaves of a JSON body, recorded and as sent, by path, and
// its object keys (KeysLeaf) after them; none for a body that is not JSON.
func jsonSeen(recorded, sent string) []Seen {
	rv, ok := DecodeJSON([]byte(recorded))
	if !ok {
		return nil
	}
	rec := map[string]Leaf{}
	JSONLeaves("body", rv, rec)
	live := map[string]Leaf{}
	lv, liveOK := DecodeJSON([]byte(sent))
	if liveOK {
		JSONLeaves("body", lv, live)
	}
	paths := make([]string, 0, len(rec))
	for p := range rec {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	out := make([]Seen, 0, len(paths)+1)
	for _, p := range paths {
		out = append(out, Seen{Side: Request, Leaf: rec[p], Live: live[p].Value})
	}
	if k, ok := KeysLeaf("body", rv); ok {
		var lk Leaf
		if liveOK {
			lk, _ = KeysLeaf("body", lv)
		}
		out = append(out, Seen{Side: Request, Leaf: k, Live: lk.Value})
	}
	return out
}

// requestUnread is why every value that changed is refused, never learned
// as noise or an echo, where a place earlier than the call could not be read
// (an Unread place among served): the running test case's own request
// (Given, unreadRequestWhy), or the places of the run's past its bound
// (Tracker.keepRun, whose reason it is). "" where each was read, and where
// none is among served (a call outside a test, a test keploy mock opened, a
// set whose run kept every place).
func requestUnread(served []Earlier) string {
	for _, e := range served {
		switch {
		case e.Unread == "":
		case e.Given:
			return unreadRequestWhy(e.Unread)
		default:
			return e.Unread
		}
	}
	return ""
}

// unreadRequestWhy is why a drifted value is refused where the test case's
// request could not be read (why), and how to correct it: where keploy test
// sent none (a keploy older than its agent), run the two of one version, so
// that keploy test sends it; else, a field the application makes anew every
// run may be declared noise.
func unreadRequestWhy(why string) string {
	fix := "If the field is a value the application makes anew every run (a time it reads from its own clock, a random id), declare it noise in keploy.yml, and keploy stops comparing it"
	if why == unsentRequest {
		fix = "Run keploy record with the keploy agent of its own version, which hands the agent each test case's request"
	}
	return "keploy could not read the test case's own request (" + why + "), what the application was given before any call of the test: the value may have come from there (a part of it, or a pick from it by the application's clock), and keploy cannot tell. " + fix
}

// requestHolds names where the test case's own request (Earlier.Given), as
// recorded, holds one of lost, the moments a drifted value was recorded with
// and lost, by a rule (cuts) by which the request as keploy test sent it
// names none of live, the moments F saw in it: "test case <name> at
// <part>", with sent, whether keploy test sent that part as recorded; "" where
// none does. The value may be a pick from the request by the application's
// clock whose pick in F the request does not list (a slot after the last,
// none), which no echo finds; or one from a part a template value changed,
// which the learn step cannot follow. An instant that names a lost moment by
// one rule and a moment F saw by another (one truncated, one rounded) does
// not explain F's: the application cuts by one rule.
func (dc *DriftCache) requestHolds(lost, live []moment, served []Earlier) (where string, asRecorded bool) {
	mock, path, asRecorded := dc.requestHoldsPlace(lost, live, served)
	if mock == "" {
		return "", false
	}
	return mock + " at " + path, asRecorded
}

// requestHoldsPlace is requestHolds returning the mock/test-case name and leaf
// path separately so callers formatting a place do not have to split on " at ".
func (dc *DriftCache) requestHoldsPlace(lost, live []moment, served []Earlier) (mock, path string, asRecorded bool) {
	if len(lost) == 0 {
		return "", "", false
	}
	for _, e := range served {
		if !e.Given {
			continue
		}
		// The rules by which the request, as sent, names a moment F saw.
		var sent heldMoments
		for _, s := range e.Seen {
			dc.heldIn(&sent, s.Live, dc.rawExtra(s.Live))
		}
		explained := map[cutRule]bool{}
		for _, h := range sent.list {
			for _, m := range live {
				cuts(h, m, func(c cutRule) bool {
					explained[c] = true
					return false
				})
			}
		}
		for _, s := range e.Seen {
			var held heldMoments
			dc.heldIn(&held, s.Leaf.Value, dc.rawExtra(s.Leaf.Value))
			for _, h := range held.list {
				for _, m := range lost {
					if cuts(h, m, func(c cutRule) bool { return !explained[c] }) {
						return e.Mock, s.Leaf.Path, s.Live == s.Leaf.Value
					}
				}
			}
		}
	}
	return "", "", false
}

// requestHoldsWhy is why a drifted value is refused whose recorded moment
// stands at where, in the test case's own request as recorded
// (requestHolds), which keploy test sent as recorded, or with template
// values in it (asRecorded false).
func requestHoldsWhy(where string, asRecorded bool) string {
	sent := "which keploy test sent as recorded"
	if !asRecorded {
		sent = "which keploy test sent with template values in it"
	}
	return "the moment it was recorded with stands in " + where + ", " + sent + ", while record's full round saw another value, which the request as sent holds by no rule that gives the recorded one: it may be a pick from the test case's request, by the application's clock, and keploy cannot tell it is a read of the clock. If the field is a time the application reads from its own clock, declare it noise in keploy.yml, and keploy stops comparing it"
}

// KEPLOY MOCK'S CLIENT TESTS.
//
// keploy mock is the mocking framework of client tests (a Playwright test, a
// CLI test, any harness): the harness gives the application its inputs, and
// no test case's request reaches keploy, so the learn step has no request
// place (Earlier.Given) there, and that is no failure to read one. What the
// harness gave the application may still change between the recording and
// record's full round (a slot it picks a minute on, a date it writes anew),
// and a value the application took from it moves then as a read of the
// clock may, by about F's lead, or with no source keploy sees. So in a
// client test (DriftCache.ClientTests) the lead shows no read of the
// application's clock (clockIn, instantClock), and a value with an instant
// that changed, in any declared layout, is learned as noise or an echo only
// where each such instant lies, in both runs, within its call's window on the
// application's clock, as the agent's clock hooks report that clock
// (Window.holdsRead): the recorded instant after the recording's previous
// call, or the test's recorded begin, and no later than the call, and F's
// after the previous call F served, or the test's begin, and no later than
// the call's arrival; a wall clock of no zone read in UTC or the
// application's own zone only. That is a read of the application's clock
// for that call; anything else is refused, and the reason says to have the
// test supply the value the same in every run where it supplies it
// (clientTestWhy). A value with no instant is read as in any test: no word
// of what changed may stand at an earlier place. A value that only reads as
// an instant of a declared layout (an id of thirteen digits reads as epoch
// milliseconds) is refused so too where it changed: a false red, which
// fails closed, never noise. A call with no window (no clock hooks; a call
// neither an earlier recorded call nor the test's recorded begin precedes)
// learns no changed instant as noise, and the reason says keploy saw no
// read of the application's clock for it. Nor does the lead give a variable
// a client test binds clock evidence (DriftCache.ClockReads).

// holdsRead reports whether rec and live, an instant a value was recorded
// with and the one F saw in its place, are each a read of its run's clock
// within w (nil: neither is), at its own resolution: as it names its
// instant; or, for a wall clock of no zone on both sides, as the wall clock
// of zone in both runs (wallIn), the zone the application writes one in
// beside UTC (Tracker.SetAppZone; nil: UTC alone). No other zone: a wall
// clock any zone reads as the clock's reading is as likely a value the test
// harness gave the application (the clock's reading plus two hours) as a
// read of it, and keploy cannot tell them apart, so it is refused whether
// its text names a zone or not. A time of day names no day and lies in no
// span.
func (w *Window) holdsRead(rec, live moment, zone *time.Location) bool {
	if w == nil || rec.key.day || live.key.day {
		return false
	}
	in := func(r, l time.Time) bool { return w.Rec.holds(r, rec.res) && w.F.holds(l, live.res) }
	if in(time.Unix(0, rec.key.at).UTC(), time.Unix(0, live.key.at).UTC()) {
		return true
	}
	if rec.zoned || live.zoned || zone == nil {
		return false
	}
	return in(wallIn(rec.key.at, zone), wallIn(live.key.at, zone))
}

// wallIn is the instant a wall clock of no zone names in zone, at its
// reading in UTC (a moment's key): its date and time there, as zone's rules
// give them at that date (summer time too). A wall clock zone's clocks
// skipped (Santiago's midnight on the day summer time starts) names the
// instant as far past the skip as it is past the last wall clock before
// it, as Java's ZonedDateTime and JavaScript's Date read it: a date of no
// zone is that day's first instant, never the day before's 23:00, which
// Go's time.Date gives in a zone behind UTC.
func wallIn(at int64, zone *time.Location) time.Time {
	w := time.Unix(0, at).UTC()
	t := time.Date(w.Year(), w.Month(), w.Day(), w.Hour(), w.Minute(), w.Second(), w.Nanosecond(), zone)
	if models.WallNanos(t, zone) == at {
		return t
	}
	// Skipped: read at the offset in force before the skip, the lesser of
	// the two it lies between (the clocks move ahead over a skip). Go's t
	// lies before the skip (a zone behind UTC) or past it, and a day
	// earlier the earlier offset is in force: no zone moves its clocks
	// twice within a day.
	_, o := t.Zone()
	if _, x := t.Add(-26 * time.Hour).Zone(); x < o {
		o = x
	}
	return w.Add(-time.Duration(o) * time.Second).In(zone)
}

// clientTestUnread says why a drifted value v of a client test, read in its
// call's window w, is no noise and no echo: an instant of it that changed
// (v.instants) is no read of the application's clock within w (holdsRead,
// in the cache's zone); "" where every one is, or none changed.
func (dc *DriftCache) clientTestUnread(v *valueDrift, w *Window) string {
	for _, p := range v.instants {
		if w.holdsRead(p.rec, p.live, dc.zone) {
			continue
		}
		part := ""
		for _, sp := range instantSpans(v.rec) {
			if sp.keyed && sp.key == p.rec.key {
				part = v.rec[sp.start:sp.end]
				break
			}
		}
		return clientTestWhy(partOf(v.rec, part), w != nil)
	}
	return ""
}

// clientTestWhy is why a drifted value of a client test is refused (read
// after "<field> changed, and "): no read of the application's clock keploy
// saw matched its instant, or, where its call had no window (windowed
// false), keploy saw no clock of the application's for the call at all
// (part names where the instant stands in the value; "" for a leaf its
// protocol types as one instant, the value whole); why that refuses it; and
// how to correct it.
func clientTestWhy(part string, windowed bool) string {
	which := ""
	if part != "" {
		which = " (an instant, " + part + ")"
	}
	what := "no clock read by the app matched it" + which
	seen := ""
	if !windowed {
		what = "keploy saw no read of the app's clock for its call" + which
		seen = ", and saw none for this call: keploy's clock hooks did not report the application's clock, or no earlier call and no begin of the test bounds the read"
	}
	return what + ": keploy mock's test harness gives the application its inputs, which keploy does not see, so keploy learns a changed instant as noise only where it lies, in the recording and in record's full round, within its call's window on the application's clock as keploy's clock hooks report it" + seen + ". If your test supplies this value, " + clientGiveWhy + "; if the application reads it from its own clock, declare it noise in keploy.yml, and keploy stops comparing it"
}
