package learn

import (
	"encoding/json"
	"iter"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf16"
	"unicode/utf8"

	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.keploy.io/server/v3/pkg/variables"
)

// Side is the half of an exchange a value is in.
type Side string

// The two sides.
const (
	Request  Side = "request"
	Response Side = "response"
)

// Seen is one value of an exchange F served earlier in the test: the leaf
// the recording holds there, the value F saw there (the live request's, or
// the answer keploy served, with its variables' values), and the leaf's
// variable place ("" when no variable place names it: VarPlace).
type Seen struct {
	Side  Side
	Leaf  Leaf
	Live  string
	Place string
	// Written: the request stores the value at Place (a body it creates or
	// updates a record with), rather than only naming or comparing with it
	// (ReadBack).
	Written bool
	// Record names the record a Written place stores its value in, as the
	// adapter names it (its collection, and the identity the record has in
	// this run); "" when the adapter names none. A read of that record links
	// its answer to this write (ReadBack): the adapter states the link, keploy
	// never guesses it from the value.
	Record string
	// Name is the variable the learn step put at Place (bound or used
	// there), "" for none (Named).
	Name string
	// SubLeaf is true when the learn step placed a sub-leaf variable address
	// (a decode/token step or word, e.g. "url.query.prefix|urltoken.1") at
	// Place (Named). A later call carrying the same leaf whole must not bind
	// a whole-leaf variable on top of that sub-leaf address (which would
	// overlap at replay), and instead resolves to the earlier whole source.
	SubLeaf bool
	// Used is true when the learn step placed any variable Use (whole or
	// sub-leaf) at Place (Named). A later call using Place via UseSteps must
	// not add a second Bind on top of Place's existing Use (which would
	// overlap at replay), and instead resolves to the earlier bind source.
	Used bool
	// Stamp: the leaf is its answer's own clock stamp by its protocol (an
	// HTTP answer's Date header within the span keploy stamped the exchange
	// in: AnswerStamp, instants.go rule 3), which no value came from. Its
	// words are searched for nothing; the echo reads it as it stands.
	Stamp bool
	// Clock: the learn step learned the leaf, a request's, as a plain read
	// of the application's clock (a zero offset, models.ClockOffset.Plain,
	// as MockSpec.Clocks holds it: Named). A later test's call that carries
	// its value but does not hold it as its own read of the clock is
	// refused, never followed (classifyRead, clockSourceWhy).
	Clock bool
	// Undeclared: the leaf is a test case's request body, or a leaf of it,
	// one side of which declares no media type (no Content-Type) and is
	// read as text by its bytes (plainText, GivenRequest); both sides are
	// then searched so, the declared one too. Bytes that frame its
	// words (a protobuf's tag and length) may be printable and glued to a
	// word ("BAs17"), and keploy cannot tell them from the words: a word of
	// what changed found in it glued to the bytes around it is refused
	// (unaccounted), as one found there as a word is, never learned as
	// noise. A body that declares a text media type is read by its words.
	Undeclared bool
	// Offset is the read of the application's clock the learn step learned
	// the leaf, a request's, as, with its offset and the cut it was learned
	// at (MockSpec.Clocks' entry, its Why left out: Named), a plain read
	// too, which Clock marks; nil where it learned none. A later test's call
	// whose own window holds its value plus that same offset at a coarser
	// cut is a second read of one time to live, not that call's value
	// carried (the order's step 5). A pointer after the flags: every leaf
	// the run keeps costs 8 bytes more, and one learned as a read the
	// models.ClockOffset it points to as well (runPlaceBytes).
	Offset *models.ClockOffset
}

// Earlier is an HTTP mock the learn step served earlier in the same test,
// leaf by leaf: a variable found there has a place a runtime can bind it at.
type Earlier struct {
	Mock string
	// At is when the mock's request was recorded. One recorded after the
	// call gave the recorded application nothing before the call: it is read
	// as a recording made after the call is, which only what F served there
	// counts for, never by its leaves (leafedAfterCall); one recorded at the
	// call's own instant is read both ways (leafedAtCall, classifyGiven).
	At time.Time
	// Own: the mock is one of the test's own, not the pool's. Only a test's
	// own mocks carry its variables.
	Own bool
	// Run: served while no test was open (Tracker.Served), or the request
	// leaves of an earlier test's own call that carried a value the run
	// made, those alone (Tracker's ranCalls; StartUp false): a variable bound
	// at it is the run's, which every later test uses (Tracker.RunName).
	Run bool
	// StartUp: served before the set's first test began (Tracker.Served),
	// so the call it is an earlier place of was made then too: no test was
	// running, and a reason names the place as earlier in the recording,
	// never earlier in the test. Only the wording reads it.
	StartUp bool
	// Given: the place is no mock but the running keploy test case's own
	// request (GivenRequest, Tracker.Give), each part as recorded (Leaf) and
	// as keploy test sent it (Live): what the application was given before
	// any call of the test (given.go). It is read as any earlier place is: a
	// value that drifted with a part sent with a template value, a word of
	// what changed it holds, and its instants the echo reads (a pick by the
	// application's clock, the next of the slots it lists). Nothing binds a
	// variable there, and nothing is read back from it.
	Given bool
	// Unread, of a Given place, says why the test case's request could not
	// be read (none was sent with the test case, or keploy cannot read its
	// kind); of a Run place, that the run keeps no more of the set's tests'
	// places, past its bound (Tracker.keepRun), the reason itself. It has
	// no Seen, and every value that changed is refused (ClassifyIn,
	// requestUnread), never learned as noise or an echo, and names no late
	// call (lateServes): of a client test's request that keeps its words
	// (unreadWords), every value whose change they may hold.
	Unread string
	// Gave, of a Given place, says it is a value the running test gave keploy
	// (POST /agent/scope/given; TestGiven) rather than its test case's
	// request: one Seen, at the given's variable name (Leaf.Path), as
	// recorded and as the test gave it in record's full round (Live). Only
	// the rule that finds a value whole or as a part of its text reads it
	// (withoutGave): never a moment it names, so a read of the application's
	// own clock learns as it does with no given.
	Gave bool
	// incoming, of a Given place, says it is a client test's request
	// (Tracker.Incoming) rather than a keploy test case's: it reached the
	// application at arrivedRec in its recording and at arrivedLive (a real
	// instant) in record's full round, and a call reads it only where it
	// came before the call in both (arrivedBefore).
	incoming                bool
	arrivedRec, arrivedLive time.Time
	// unreadWords, of an incoming place keploy could not read (Unread), are
	// the words of its request (Tracker.IncomingWords, which keeps them for
	// no other place: keepWordsLocked; nil: none read): a
	// value whose change they cannot hold (RequestWords.mayHold) reads
	// the place as no source of it, not as unread (requestUnreadOf).
	unreadWords *RequestWords
	// unreadBinary, of a test case's request whose body is binary (GivenRequest),
	// holds the decoded recorded and live body bytes (after decoding declared
	// Content-Encoding) plus non-body parts when complete and decodable. Used
	// ONLY to check whether a drifted 24-hex ObjectID was given by the client
	// (as 24-hex ASCII, 12 raw bytes, or base64 of those 12 bytes). Every
	// non-ObjectID change and every missing/truncated/undecodable body still
	// fails closed as Unread.
	unreadBinary *binaryRequestBody
	// coming, of an incoming place whose body was still coming as the place
	// was read (Tracker.IncomingComing; Unread is then ComingUnread), is what
	// keploy read of the request as it arrived and the words of its body
	// that passed since: a call's learn step reads the place through it
	// (arrivedBefore).
	coming *comingRequest
	Seen   []Seen
	// noTime: the exchange's recorded time keploy cannot read (At was the
	// zero time), read as one made at the call's own instant
	// (timedEarlier), and named so.
	noTime bool
	// Payload is the exchange's recording as a payload is read (RawOf), its
	// answer read back, where the adapter that served it leaf by leaf gives
	// it (the zero Raw where it does not): the answer's fields name the same
	// places as another recording's of its kind, which the offset rule reads
	// (offsetFrom). Its answer's recorded time and its connection position
	// (Raw.SentOn) are the exchange's, which the order the recording gave the
	// application its earlier answers in reads (recordedOrder). Nothing else
	// reads it: the leaves are the exchange's.
	Payload Raw
	// AsRecorded: the adapter that served the exchange says F served it as
	// recorded: the application sent its request as recorded, every part of
	// it, and F gave it the recorded answer, every part of it (no variable,
	// template value or clock stamp of F's own), as Raw.ServedAsRecorded
	// says it. Every Seen then holds its leaf's recorded value
	// (servedAsRecorded). false says nothing: what F gave the application
	// there is read from Seen alone, and a later call reads the recording as
	// one whose view no adapter stated (Raw.viewUnstated).
	AsRecorded bool
	// View, where the adapter that served the exchange knows F's view of it
	// whole and it may be another than the recording (the application sent
	// another request; F gave it the recorded answer), gives that view: the
	// recording as F's application sent its request and F answered it
	// (Tracker.ServedMockLive, read where a later call's rule reads it), and
	// ViewKey names it among the recording's views by the answer F gave
	// there, never by the request. Read only where AsRecorded
	// is not borne out (servedAsRecorded): the view a later call of the set
	// reads the recording with (Order.ServedView). nil says nothing.
	View    func() (*models.Mock, error)
	ViewKey string
	// told, of an exchange its adapter did not say F served as recorded
	// (AsRecorded), is what the read's statements say of the serves of its
	// recording (InServeOrder), which an adapter may tell after the serve
	// (Tracker.ServedMockAsRecorded, Tracker.ServedMockLive: Mongo's does
	// once the answer is encoded): what the exchange is read with as a
	// recording F gave the application before the call (lateOf), as any
	// recording F served is read (Order.ServedView). nil says nothing.
	told *toldOf
	// beforeTest: the read's order shows F gave the application the
	// exchange's recording only before the call's test began, every serve
	// of it in an order keploy can tell, none in the call's own test
	// (InServeOrder: the mark Order.ServedView gives a Raw of it,
	// Raw.ServedBeforeTheTest). The run's start-up exchange (Run, StartUp)
	// a later test's call reads bears it; one a call made at the start-up
	// reads does not: no test of the call's had begun. Only the copy rule
	// reads it (outsideTest).
	beforeTest bool
}

// outsideTest reports whether F gave the application e only before the
// call's test began: the place an earlier test's call left the run
// (ofEarlierTest), or an exchange the read's order shows F served only
// before the test (beforeTest). The copy rule reads a word of it as one of
// a recording of another test (follows.excusedSeen, olderTook), never as
// one the order alone lets go.
func (e Earlier) outsideTest() bool { return e.ofEarlierTest() || e.beforeTest }

// toldOf is a read's Order and the recording of an exchange (Earlier.told):
// Order.ServedView of that recording.
type toldOf struct {
	order Order
	mock  *models.Mock
}

// ofEarlierTest: e is a place an earlier test of the set left the run
// (ranCalls): the request leaves of its call that drifted, and nothing else.
// It has no answer, payload or view to read, which is no fault of keploy's.
func (e Earlier) ofEarlierTest() bool { return e.Run && !e.StartUp }

// alwaysEarlier: e is earlier than every call of the test it is read for,
// whatever its recorded time says: the test case's own request (Given), or a
// place an earlier test left the run (ofEarlierTest), which ended before this
// test began. Its time splits no reading (leafedAfterCall, leafedAtCall),
// nor does one keploy cannot read, the call's own instant (timedEarlier).
func (e Earlier) alwaysEarlier() bool { return e.Given || e.ofEarlierTest() }

// servedAsRecorded reports whether e's adapter said F served it as recorded
// (AsRecorded) and every leaf it saw bears it out: a Seen whose live value
// is not its recorded one says the adapter was wrong, and nothing is read as
// served as recorded (fail closed). The test case's own request (Given) is
// no serve.
func (e Earlier) servedAsRecorded() bool {
	if !e.AsRecorded || e.Given {
		return false
	}
	for _, s := range e.Seen {
		if s.Live != s.Leaf.Value {
			return false
		}
	}
	return true
}

// Raw is any other mock of the test's recording, of any kind: served earlier
// in the test (Served), or recorded before the request L classifies (At), or
// at its own instant (earlierThan).
// Its text (Text) is its recorded request and answer, the payload only, as
// one text: a value found there flowed from that mock, at a place no leaf
// names.
//
// A Raw is read from its mock only (RawOf, ReadRaw, and their DriftCache
// forms), or made from another Raw (WithServed): its fields are its own, so
// its text and its answer's clock reads (AnswerClock) are read together from
// the mock and travel together, and no copy keeps the one and drops the
// other. A Raw that was not read from its mock (the zero Raw, or ReadRaw's
// of an answer it could not read back) is refused wherever it is handed to
// the classifier (ClassifyIn): what it held cannot be told, and nothing is
// learned on the strength of its absence.
type Raw struct {
	// mock is Mock, at At and served Served.
	mock   string
	at     time.Time
	served bool
	// answered is when the mock's answer was recorded (RawOf: its
	// ResTimestampMock), the zero time where keploy cannot read it; conn and
	// pos are where the recording carried its request (SentOn): "" and 0
	// where its adapter does not say. recordedOrder tells by them the order
	// the recording gave the application its earlier answers in.
	answered time.Time
	conn     string
	pos      uint64
	// first and last are the first and the last of F's serves of the mock,
	// in one order across the set's start-up, its tests and the gaps
	// between them (ServedIn: 1 the first serve; learn.Order.Of), 0 where
	// it was not served or that order is not known: the offset rule
	// (offsetFrom) tells by them whether F gave the application two
	// recordings both runs gave it in the order the recording did.
	first, last int
	// olderTest: F gave the application the mock only in an older test of
	// the set than the call's (ServedInAnOlderTest; Order.ServedView marks
	// it by the serves' numbers), never at the start-up, between tests or in
	// the call's own test. An instant whole its answer holds is then set
	// aside as a value's source where F's view, stated, shows the value
	// moved apart from it, as an instant the application sent is
	// (appearedIn, follows.refute); one F gave the application anywhere else
	// stays its source whatever F gave there. The copy rule reads it too
	// (follows.outsideTest, olderTook), as beforeTest.
	olderTest bool
	// test and prev, of a Raw marked olderTest: the number in the set of
	// the one older test F made every serve of it in (Order.testOf; 0 where
	// they were made in more than one), and whether that test is the one
	// F ran just before the call's (Order.previous). A late call's reason
	// names such a serve that gave the application the value the call
	// carries now (lateServes).
	test int
	prev bool
	// beforeTest: F gave the application the mock only before the call's
	// test began (ServedBeforeTheTest; Order.ServedView marks it by the
	// serves' numbers): at the set's start-up, between tests, or in an older
	// test, every serve in an order keploy can tell, none in the call's own
	// test. The rule for a start-up's same-second read (classifyRead,
	// ofSentBefore) reads it, and the copy rule (follows.outsideTest), which
	// reads a word of the payload as one of a recording of another test.
	beforeTest bool
	// servedAfter: every serve of the mock's the read saw was made after the
	// call reached keploy, or in a request whose answer had not started to
	// go out by then (Order.ArrivedAt, ServedView), so F had not given it
	// the application before the call. The rule a recording F had not
	// served before the call reads it (follows.notServed), and so does
	// viewUnstated: no view stated of it leaves nothing untold before the
	// call. Every other rule reads the mock as served, with F's view of it
	// as of the arrival (asOfArrival): no view F stated of it changed
	// (ServedLive, ServedChanged), whether stated before the call's read or
	// after it, as F had given the application none of its answer by then;
	// a serve told as recorded stays so.
	servedAfter bool
	// call is the call the mock answers, as one recording of it stands in
	// for another (callOf): only an answer to the same call is given in
	// another's place (the offset rule, offsetFrom).
	call string
	// elsewhere: a recording F gave the application before the call that
	// is no earlier place of the call's own test (OfAnotherTest): another
	// recorded test's, or one F served in an earlier test than the
	// previous one. Only the offset rule (offsetPlacesOf), the word rule
	// (givenWhy) and the echo of what F gave there (echoedElsewhere) read
	// it, never a variable's search or the call's own echo, so that a call
	// of one test binds no value of another's, while a value built on what
	// F gave there by an offset, or copied from its answer word for word or
	// as a moment, is refused, naming it.
	elsewhere bool
	// late: an earlier place of the call's own test recorded at the call's
	// own instant, read here as one made at or after the call
	// (givenAtCall): a reason naming it says it is read both ways
	// (givenWhose), never that it is no place of the call's own test.
	late bool
	// noTime: the recording's recorded time keploy cannot read, read as one
	// made at the call's own instant (timedEarlier): a reason naming it says
	// so (atNote, givenWhose).
	noTime bool
	// rRead: the text was read from the mock (RawOf). It, rText, rClock,
	// rFields and rStamps are the payload of a Raw read when it was made;
	// a lazy Raw (DriftCache.LazyRawOf) has src instead and holds none of
	// them. Every rule reads them through payload() (or isRead), never
	// directly, so that a lazy Raw reads its recording only where a rule
	// does.
	rRead bool
	// src, of a lazy Raw, is where its payload is read when a rule first
	// reads it (rawSource): its recording, loaded by its loader into the
	// set's bounded store of payloads (bodyStore). nil for a Raw read
	// when made.
	src *rawSource
	// startUp: the mock is a connection's recorded start-up (isStartUp).
	// A word it carries in a field a swap of start-ups can change
	// (swapHolds: its backend pid, its secret key, a field another
	// start-up recorded otherwise) never varies: a drifted value one of
	// whose recorded words stands there is refused, never learned as
	// varying or bound there (appearedIn, startUpWhy).
	startUp bool
	// asRecorded: F served r unchanged (ServedAsRecorded), so what F sent
	// and gave the application there is r's recorded text: what the rule a
	// copy follows its source reads of what F gave at r (follows.go).
	asRecorded bool
	// live is, of a recording F served changed, what F's application sent
	// there and F answered it, read as RawOf reads a mock (ServedLive): the
	// value F gave the application at each field of the payload, by the
	// field's path. nil where F gave no such view (not served, served
	// unchanged, or an adapter that does not say), and keploy then reads that
	// F gave nothing there (fail closed); where F served r and no adapter said
	// what it gave there (viewUnstated), a word a value holds now that may
	// stand there is refused too (unaccounted).
	live *Raw
	// unseen: F served r changed in ways keploy keeps no one view of
	// (ServedChanged), or with a view it could not read (ServedLive); views
	// are the views its serves gave the application, read as live is, none
	// where one of them could not be read. A word a
	// value holds now that may stand in what F gave the application there is
	// refused (unaccounted).
	unseen bool
	views  []*Raw
	// unread, of a Raw that was not read, says why where the place it stands
	// for says more than rawUnread can (Earlier.lateOf: payloadUnread).
	unread string
	// ordered: r holds no text, only where its recording stands in the
	// orders the rules read (orderOf: the payload of an earlier test's call
	// the run keeps, ranCalls): its mock, when its request and its answer
	// were recorded, where its request was carried, and F's serves of it as
	// numbered when the call's test ended (Order.orderOf). No rule reads a
	// word of it.
	ordered bool
	// rText is Text; rClock is AnswerClock.
	rText string
	// id is the recording's identity (MockID) where text is all of its
	// payload, as RawOf read it; "" otherwise. What is read of text alone
	// is kept by it for the set (setDerived).
	id     string
	rClock []time.Time
	// fields are where each scalar and key of text stands in it, and the
	// field of the mock's spec it is (rawField): what a reason names where a
	// value is found.
	rFields []rawField
	// stamps are the fields of text that are its answer's own clock stamp
	// by its protocol (instants.go, rule 3: an HTTP answer's Date header
	// within the span keploy stamped the exchange in): no value came from
	// one, and only the echo reads them.
	rStamps []rawField
	// moves are, of what F served at the leaves of an exchange's answer
	// (servedAnswer), the leaves F served with another value than recorded
	// (a template value), each where the exchange's payload holds it
	// (servedMove): the offset rule reads them as places F gave the
	// application, keyed as the payload's own are (movePlaces), never as
	// places the recording gave it.
	moves []servedMove
	// roles are, of a recording of the same call as the one classified
	// (Sibling), the roles its learn step learned at its places, by the
	// call's leaf path; nil for any other.
	roles map[string]SiblingRole
}

// Mock is the name of r's mock.
func (r Raw) Mock() string { return r.mock }

// recordedAt is when r's request was recorded, the zero time where keploy
// cannot read it (noTime: at then stands for the call's own instant).
func (r Raw) recordedAt() time.Time {
	if r.noTime {
		return time.Time{}
	}
	return r.at
}

// recordedAt is when e's request was recorded, the zero time where keploy
// cannot read it (noTime: At then stands for the call's own instant).
func (e Earlier) recordedAt() time.Time {
	if e.noTime {
		return time.Time{}
	}
	return e.At
}

// atNote is what a reason naming r, an earlier place of a call recorded at
// at, says of when r was recorded: that keploy cannot read it (noTimeNote),
// or that it was the call's own instant (atCallNote); "" otherwise.
func (r Raw) atNote(at time.Time) string {
	switch {
	case r.noTime:
		return noTimeNote
	case r.at.Equal(at):
		return atCallNote
	}
	return ""
}

// earlierThan reports whether r is an earlier place of a call recorded at
// at: served earlier in the test, or recorded before the call or at its own
// instant. A recording made at that instant (a fixture's whole second) may
// have been made before the call, so it is read as one, the fail-closed
// side: a value it holds is refused or bound, never learned as noise by
// default, whether F served it before the call or not. The caller hands the
// paired recording as no Raw, and a recording made at the call's own instant
// as one, served or not, as it hands one made a moment before the call: one
// F served there is no place F gave the application alone (GivenEarlier),
// whose word rule reads only what F served.
func (r Raw) earlierThan(at time.Time) bool {
	return r.served || !r.at.After(at)
}

// At is when r's mock's request was recorded.
func (r Raw) At() time.Time { return r.at }

// Served reports whether F gave the application r's mock before the call:
// served earlier in the test, or before it in the running set (ServedAs).
func (r Raw) Served() bool { return r.served }

// Read reports whether r was read from its mock (RawOf): a Raw that was not
// holds no text, and the classifier refuses it.
func (r Raw) Read() bool { return r.isRead() }

// rawField is one scalar or key of a Raw's text: [start, end) of it in the
// text, and its field of the mock's spec, by the spec's JSON names
// ("Res.header.Date", "MongoResponses[0].Message.Sections[1]"); a key's is
// its own (key: the field's name, not its value).
type rawField struct {
	start, end int
	path       string
	key        bool
	// conn: of a connection's recorded start-up, a field that is the
	// connection's own, whatever the server: its backend pid or secret key
	// (BackendKeyData; RawOf, connFields).
	conn bool
}

// Text is r's recorded request and answer, the payload only, as one text.
func (r Raw) Text() string { return r.payload().text }

// AnswerClock are, of a protocol-phase mock (a driver's handshake, heartbeat
// or auth), the moments of its answer's own clock reads (RawOf, answerClock):
// the instants its answer holds, between its request and its answer as
// keploy stamped them, that its request does not, which the dependency read
// from its clock while it answered. No value came from one of them
// (instants.go, rule 2). nil for a data-plane mock, or one whose answer or
// span is not known: then every instant of it is a place a value may have
// come from. A copy; r keeps its own.
func (r Raw) AnswerClock() []time.Time { return append([]time.Time(nil), r.payload().answerClock...) }

// WithServed is r as served, or not, earlier in the test: the same text,
// fields and answer clock reads.
func (r Raw) WithServed(served bool) Raw {
	r.served = served
	if !served {
		r.first, r.last, r.asRecorded, r.live = 0, 0, false, nil
		r.unseen, r.views, r.olderTest, r.servedAfter = false, nil, false, false
		r.test, r.prev = 0, false
	}
	return r
}

// ServedAsRecorded is r, which F served (ServedIn, WithServed), as served
// unchanged: the application sent its request as recorded (no part of it
// learned as noise or bound as a variable in F) and F gave it the recorded
// answer (no variable, template value or clock stamp of F's own in it),
// packet for packet, but for the values the replay copies from the live
// request or numbers itself (Tracker.ServedMockAsRecorded). An adapter
// says it only where it knows both. Under the rule a copy follows its
// source (ClassifyFollowing) only such a recording shows what F sent and
// gave the application there: a word of it F gave (follows.excusedRaw),
// and a source the call's value moved away from while it did not move
// (appearedIn). Of a Raw F did not serve it says nothing, and keploy then
// reads that F gave nothing there (fail closed).
func (r Raw) ServedAsRecorded() Raw {
	r.asRecorded = r.served
	return r
}

// AsRecorded reports whether F served r unchanged (ServedAsRecorded).
func (r Raw) AsRecorded() bool { return r.served && r.asRecorded }

// ServedInAnOlderTest is r, which F served (ServedIn, WithServed), as served
// only in an older test of the set than the call's: never at the set's
// start-up, between tests or in the call's own test. Under the rule a copy
// follows its source (ClassifyFollowing) an instant whole that its answer
// gave the application is then set aside as the source of a value that
// moved apart from what F gave there, by F's view (ServedAsRecorded,
// ServedLive), as an instant the application sent at any place is
// (appearedIn, follows.refute); with no view stated it stays the value's
// source (a founder ruling, 2026-10-29). An answer given anywhere else
// stays its source whatever F gave there (a founder decision: a data-plane
// answer's instant is a variable, which every replay checks).
// Order.ServedView says it where F's serves of the mock show it; an adapter
// need not. Of a Raw F did not serve it says nothing.
func (r Raw) ServedInAnOlderTest() Raw {
	r.olderTest = true
	return r
}

// InAnOlderTest reports whether F served r only in an older test of the set
// than the call's (ServedInAnOlderTest).
func (r Raw) InAnOlderTest() bool { return r.served && r.olderTest }

// ServedBeforeTheTest is r, marked as a recording F gave the application only
// before the call's test began: at the set's start-up, between tests or in an
// older test, never in the call's own test. Order.ServedView says it where
// F's serves of the mock show it, each in an order keploy can tell; an
// adapter need not. Of a Raw F did not serve it says nothing.
func (r Raw) ServedBeforeTheTest() Raw {
	r.beforeTest = true
	return r
}

// BeforeTheTest reports whether F served r only before the call's test began
// (ServedBeforeTheTest).
func (r Raw) BeforeTheTest() bool { return r.served && r.beforeTest }

// viewUnstated reports whether F served r and no adapter said what F gave
// the application there: not as recorded (ServedAsRecorded), with no view
// (ServedLive) and none it keeps no one view of (ServedChanged). keploy
// cannot tell what F gave the application there, so a word a value holds now
// that may stand there is refused, as where a serve's view could not be read
// (unaccounted): fail closed. Every other rule reads that F gave nothing
// there. Of a Raw F did not serve it is false: it needs no view. So it is
// of one F gave the application only after the call reached keploy
// (servedAfter): whatever F gave there, the call's request was sent first.
func (r Raw) viewUnstated() bool {
	return r.served && !r.servedAfter && !r.asRecorded && r.live == nil && !r.unseen
}

// asOfArrival is r with F's view of it as of the call's arrival: where every
// serve of it the read saw came after the call reached keploy, or in a
// request still aloft then (servedAfter), F had given the application none
// of its answer by the arrival, so no view F stated of it changed
// (ServedLive, ServedChanged) is a place a word the call holds came from,
// whether it was stated before the call's read or after it. The Mongo learn
// step states its view just before it writes the answer, so a call that
// arrived while the answer was unwritten would otherwise be refused a fresh
// word that stands in that view by chance, or not, by which read came first.
// A serve told as recorded stays so: it holds no word the recording does
// not. Every other r is returned as it is.
func (r Raw) asOfArrival() Raw {
	if r.servedAfter {
		r.live, r.views, r.unseen = nil, nil, false
	}
	return r
}

// ServedLive is r, which F served (ServedIn, WithServed) changed, with F's
// view of it: live is RawOf of the mock as F's application sent its request
// and F answered it. Its fields stand for r's by their paths (rawField.path):
// what F gave the application at a field of r's payload is live's text at
// the field of the same path. Under the rule a copy follows its source
// (ClassifyFollowing) a word of the value at a field F gave another value
// at, which the value took none of the words of, is no word the value copied
// there (follows.excusedRaw, appearedIn's refute: movedAway); where they
// drifted together, or the view lacks the field, it stays where the value
// came from. A word the value holds now that stands in the view and not in
// the recorded text is refused, under ClassifyGiven too (unaccounted): the
// recording did not give it there. A live that was not read from its mock,
// or of another mock or call than r's, is a view keploy could not read, as
// ServedChanged reads one: F served r changed and keploy cannot tell what
// it gave the application there, so every word a value holds now that may
// stand there is refused (fail closed), never read as F having given
// nothing there. Of a Raw F did not serve it says nothing. ServedAsRecorded,
// where an adapter also says it, reads first, except past a view that could
// not be read.
func (r Raw) ServedLive(live Raw) Raw {
	r.live, r.unseen, r.views = nil, false, nil
	if !r.served {
		return r
	}
	if lv, ok := r.viewOf(live); ok {
		r.live = lv
		return r
	}
	r.asRecorded, r.unseen = false, true
	return r
}

// ServedChanged is r, which F served (ServedIn, WithServed), as served
// changed in ways keploy keeps no one view of: serves of it in the running
// set gave the application different views (views, each RawOf of the mock
// as F's application sent its request and F answered it, as ServedLive
// takes one), or a serve's view could not be read (none). keploy cannot
// tell which of them a later call read, nor what an unread one gave, so a
// word a value holds now that stands in any of the views and not in the
// recorded text is refused, under ClassifyGiven too (unaccounted), never
// learned as noise; where a view could not be read, so is every word a
// value holds now. Every other rule reads that F gave nothing there (Live is
// false): fail closed. A view that was not read from its mock, or of another
// mock or call than r's, is one that could not be read. Of a Raw F did not
// serve it says nothing.
func (r Raw) ServedChanged(views ...Raw) Raw {
	r.live, r.asRecorded, r.unseen, r.views = nil, false, r.served, nil
	if !r.served {
		return r
	}
	read := make([]*Raw, 0, len(views))
	for _, v := range views {
		lv, ok := r.viewOf(v)
		if !ok {
			return r
		}
		read = append(read, lv)
	}
	r.views = read
	return r
}

// viewOf is live read as F's view of r (ServedLive, ServedChanged); false
// where it is none: a Raw of another mock or call than r's, or one that
// could not be read from its mock. Both callers read false as a view that
// could not be read (unseen, no views): fail closed.
func (r Raw) viewOf(live Raw) (*Raw, bool) {
	if live.mock != r.mock || live.call != r.call {
		return nil, false
	}
	// The view is what F served, not its recording's payload, yet it bears
	// the recording's identity (MockID: one name and the same times), and
	// the set's caches by recording (setDerived, bodyStore) would hand it
	// what they keep of the recording's: the view would read as the
	// recording, and a word only the view holds would pass. It is read now,
	// through its own loader where it has one, and kept by none of them (a
	// view the set's store of views read, Order.viewRead, has no loader:
	// its payload is the store's).
	var b rawBody
	if live.src != nil {
		b = loadBody(live.src.name, live.src.load)
	} else {
		b = live.payload()
	}
	if !b.read {
		return nil, false
	}
	live.live, live.src, live.id, live.unseen, live.views = nil, nil, "", false, nil
	live.rText, live.rClock, live.rFields, live.rStamps, live.rRead = b.text, b.answerClock, b.fields, b.stamps, true
	return &live, true
}

// Live reports whether r carries F's view of what F served there
// (ServedLive; WithServed(false) drops it).
func (r Raw) Live() bool { return r.live != nil }

// readBefore is what r says of what F gave the application there before
// the call (givenWords.fRead, fAfter): read where F served it as recorded
// or changed with the one view it stated, and not only after the call
// reached keploy; after where every serve of it was (servedAfter).
func (r Raw) readBefore() (read, after bool) {
	return (r.AsRecorded() || r.Live()) && !r.servedAfter, r.servedAfter
}

// ServedAs is r as served once, the n-th serve of F's in the running set
// (ServedIn(n, n)).
func (r Raw) ServedAs(n int) Raw { return r.ServedIn(n, n) }

// ServedIn is r as served by F before the call, in the test or before it,
// first at its first-th serve in the running set and last at its last-th, in
// the one order F served the set's mocks in across its start-up, its tests
// and the gaps between them (learn.Order.Of; 1 the first serve), with the
// same text, fields and answer clock reads. A Raw served in an order not
// known (WithServed, RawOf, ServedIn(0, 0), or last before first) stands in
// any other's place the offset rule reads.
func (r Raw) ServedIn(first, last int) Raw {
	r.served, r.first, r.last = true, max(first, 0), max(last, 0)
	if r.first == 0 || r.last < r.first {
		r.first, r.last = 0, 0
	}
	return r
}

// fromMock reports whether r was read from a mock (RawOf, ReadRaw), whether
// its text could be read or not: the zero Raw, an exchange's payload its
// adapter gave none of, was not.
func (r Raw) fromMock() bool {
	return r.isRead() || r.mock != "" || r.served || r.call != "" || !r.at.IsZero()
}

// SentOn is r as its recording carried its request: on connection conn, the
// pos-th request its client sent there (1 the first; 0 unknown), with the
// same text, fields and answer clock reads. An adapter says it only where
// its protocol answers a connection's requests in the order they were sent
// (a Postgres connection: the invocation id's sequence), so that the
// recording gave the application the answers to two requests in flight
// together on one connection in the order of their positions
// (recordedOrder): a client that sends a block of statements in one write
// gives them one recorded instant. "" or 0 says nothing, and keploy then
// cannot tell the order of two such requests (fail closed).
func (r Raw) SentOn(conn string, pos uint64) Raw {
	r.conn, r.pos = conn, pos
	return r
}

// Nth is where F first served r's mock (ServedIn), 0 where it was not served
// or that order is not known.
func (r Raw) Nth() int { return r.first }

// Span is where F first and last served r's mock (ServedIn), 0, 0 where it
// was not served or that order is not known.
func (r Raw) Span() (first, last int) { return r.first, r.last }

// OfAnotherTest is r as a recording F gave the application before the call
// that is no earlier place of the call's own test (another recorded test's,
// or one served in an earlier test than the previous one): a place the
// offset rule, the word rule and the echo of what F gave there read, and no
// other rule does (Raw.elsewhere).
func (r Raw) OfAnotherTest() Raw {
	r.elsewhere = true
	return r
}

// AnotherTests reports whether r is a place the offset rule and the word
// rule alone read (OfAnotherTest).
func (r Raw) AnotherTests() bool { return r.elsewhere }

// ownPlaces are the places of raw every rule reads, in raw's order: raw
// without those the offset rule and the word rule alone read
// (OfAnotherTest). It is raw itself where there are none, and a part of it
// where they all stand after the rest (leafedAfterCall): a call reads every
// earlier recording of the set, and a copy of them per call was a call's
// largest part of the heap on api-server's round (277 MB at once over its
// handlers). The rules read raw and never write it.
func ownPlaces(raw []Raw) []Raw {
	n := len(raw)
	for n > 0 && raw[n-1].elsewhere {
		n--
	}
	own := raw[:n:n]
	for i, x := range own {
		if !x.elsewhere {
			continue
		}
		out := make([]Raw, i, n-1)
		copy(out, own[:i])
		for _, y := range own[i+1:] {
			if !y.elsewhere {
				out = append(out, y)
			}
		}
		return out
	}
	return own
}

// Kind is what a drifted leaf is learned as.
type Kind string

// The three kinds (design §7.2 step 6; an echo is the design's
// correlation). They never collapse into each other: noise is not compared,
// an echo is bound at the request and answered, a variable is asserted equal
// to the value at its earlier place.
const (
	KindNoise    Kind = "noise"
	KindEcho     Kind = "echo"
	KindVariable Kind = "variable"
	// KindClockOffset is an instant its protocol types that is a read of
	// the application's clock plus a constant offset (an expiry thirty
	// minutes after now): in its call's window in the recording and in
	// record's full round, at one offset (Learned.Offset). It is compared,
	// never noise: a replay checks the value it sees is a read in its own
	// call's window plus that offset (models.ClockOffset.Holds). The learn
	// step learns it only for a caller whose replay so compares it
	// (Window.ComparesOffsets); for any other it is unaccounted.
	KindClockOffset Kind = "clock-offset"
	// KindClockRead is a drifted leaf that is a plain read of the
	// application's clock whole (Learned.Read): compared, never noise. A
	// replay checks the value it sees is a read made in its own call's span
	// on the application's clock (models.ClockOffset.Holds at offset zero).
	// It is its own kind, never KindNoise with a read beside it, so that a
	// caller whose replay checks no clock read, and switches on the kind
	// alone, refuses it with its Why (clockReadUncheckedWhy, or the reason
	// keploy refused such a value before it learned it as a read) rather
	// than learn it as noise that lets any value pass at every replay. A
	// caller whose replay checks it writes it to models.MockSpec.Clocks
	// (Learned.Clock).
	KindClockRead Kind = "clock-read"
	// KindUnaccounted is a drift keploy can learn as none of the three:
	// no earlier place is its source, and yet its readings cannot show it
	// came from nowhere (unaccounted). The request is refused.
	KindUnaccounted Kind = "unaccounted"
)

// Place is where a value is: a mock, and, when a leaf names it, a side and
// the leaf. A place found in a mock's raw text has no side and no path.
type Place struct {
	Mock  string
	Side  Side
	Path  string
	Noise string
	// Var is the leaf's variable place, "" when it has none (Seen.Place).
	Var string
	// Live is the value F saw at the leaf.
	Live string
	// Whole: the leaf held the value whole (not as a word of a longer
	// value), so the value can be bound there.
	Whole bool
	// Own: the mock is one of the test's own (Earlier.Own).
	Own bool
	// Run: the mock was served while no test was open, or in an earlier
	// test of the set (Earlier.Run).
	Run bool
	// Given: the place is the test case's own request (Earlier.Given), no
	// call of the test: nothing binds a variable there, and a value found
	// there is refused.
	Given bool
	// Gave: the Given place is a value the test gave keploy (Earlier.Gave),
	// named by its variable (Path).
	Gave bool
	// Client: the Given place is a client test's request, which reached the
	// application from the test (Tracker.Incoming), not a request keploy
	// test sent: its test case binds a variable at Var, from the request
	// that pairs with it in each replay (models.MappedTestCase.Variables).
	// Decide (Input.Arrived) and ClassifyArrived set it: a reading told no
	// arrival in record's full round (ClassifyGiven, ClassifyIn) reads no
	// client test's request (arrivedBefore).
	Client bool
	// Claim, of a client test's request (Client) that held the value inside
	// a longer value (Whole false), is the word of the leaf's JWT claim that
	// held the recorded value in the recording and the value F saw in
	// record's full round, at one word (claimWord: a token the application
	// minted with an id in a claim, sent back to it), addressed at the place
	// Var names ("header.Authorization|jwt.cluster_id#0"): a replay decodes
	// the claim in the request that pairs with the test case and binds a
	// variable to its word (BindAt). "" where the leaf is no JWT in either
	// run, no claim holds the two values at one word, the leaf has no
	// variable place, or the place is a call's: a replay reads a call's
	// request only to put its recorded values back, and cannot write a
	// claim into a signed token (claimAt).
	Claim string
	// Word, of a client test's request (Client) that held the value inside
	// a longer value (Whole false) and no JWT claim held it (Claim ""), is
	// the word of the leaf that held the one word the value changed by
	// (ChangedWord: every other word and byte of it alike in both runs),
	// recorded and as F saw it, the leaf having changed by that word alone
	// too, addressed at the place Var names ("body.input.repo#3"; Var itself
	// where the leaf is that word whole): a key the application named after
	// a value the test sent ("CI identity: github <repo>"). A replay binds
	// a variable to that word of the request that pairs with the test case
	// (BindAt) and compares the value's changed word with it. "" where no
	// such word is, or the place is a call's, whose request a replay reads
	// only to put its recorded values back (wordBindAt).
	Word string
	// UseSteps, when non-empty on a place whose source sent the value whole
	// (Whole false, Var non-empty, and the source is a bindable call or client
	// request), is the decode/token or word step suffix (e.g. "|urltoken.3",
	// "|token.1", "#1", or "|pct#2") locating that value inside this call's
	// longer string leaf, such that replacing only that token or word in the
	// live leaf with the source's recorded value reproduces the recorded leaf
	// byte-for-byte (useTokenSteps). Stored as a string so Place remains
	// comparable.
	UseSteps string
	// UnbindableWhy, when non-empty, says why this place cannot bind a
	// variable (for example, a repeated or dotted/bracketed form key, or a
	// form body that could not be parsed).
	UnbindableWhy string
	// Name is the variable already at Var (Seen.Name), "" for none.
	Name string
	// Clock: the learn step learned the leaf as a plain read of the
	// application's clock (Seen.Clock).
	Clock bool
	// Offset is the read of the application's clock the learn step learned
	// the leaf, a request's, as (Seen.Offset): one plus a constant offset
	// (an expiry a year after its call), or a plain read, which Clock marks
	// too. nil where it learned none.
	Offset *models.ClockOffset
	// InStartUp: the mock was served in the test set's start-up, before its
	// first test began (Earlier.StartUp). Only the wording reads it.
	InStartUp bool
	// Field, of a place found in a raw mock's payload, is the field of its
	// spec that holds what was found, as the mock file names it
	// (rawField.describe; "" when it stands across two); Held is what was
	// found there: the value whole, or a part of it. Echo: what was found is
	// an instant of the value's, in another layout or at another resolution,
	// that the earlier places hold both ways (echoedInstants). They are the
	// evidence a reason names (evidence), which names Held by where it
	// stands in the value, never by its text.
	Field, Held string
	Echo        bool
	// liveAt, of an echo's place (Echo), is the earliest earlier place that
	// holds the moment F saw in the value (heldAt: "in <mock> at <field>"),
	// "" where none does: the other half of the echo's evidence, which a
	// reason names beside the place (echoFound).
	liveAt string
	// SetAside, of a place found in a raw mock's payload (Side ""): the
	// search found the recorded value there, and the rule a copy follows
	// its source sets it aside, as F gave the application nothing there
	// that holds the value the call carries now (notFromWhy), and keploy
	// cannot name where that value came from. The place is no source of
	// the value, and no binding gap: a caller's reason names it so, never
	// as the place the value is held earlier, and the leaf's Why says why.
	SetAside bool
	// AtCall, of a place found in a raw mock's payload: the mock was
	// recorded at the call's own instant (a fixture's whole second), which
	// keploy reads as one the recording may have given the application
	// before the call, the fail-closed side (Raw.earlierThan). A reason
	// naming the place says so (placeAt).
	AtCall bool
	// noTime: that mock's recorded time keploy cannot read, read as the
	// call's own instant (Raw.noTime): a reason says so (placeAt).
	noTime bool
	// unserved, of a place found in a raw mock's payload: record's full
	// round never served that mock before the call (Raw.Served false): a
	// reason says so (correction).
	unserved bool
	// startUp, of a place found in a raw mock's payload: the mock is a
	// connection's recorded start-up (Raw.startUp) and the value's word
	// stands there in a field a swap of start-ups can change (swapHolds),
	// whose words never vary, so a drifted value found there is refused
	// (startUpWhy).
	startUp bool
	// givenWhole: the place stands in an answer the application was given
	// (a leaf of an earlier exchange's response, or a field of a raw mock's
	// answer: answerPath) and holds the value whole, or its instant whole
	// in another layout or at another resolution (Echo, an exact instant):
	// never a part of it (a word held by chance) nor a value the
	// application sent. A replay serves that answer as recorded, so the
	// copy rule leaves a variable of it the answer's (classify). A typed
	// instant's source searches never mark it (instantServedFrom,
	// instantLeafFrom): they do not check that F's view held the value too,
	// and the echo keeps a copy F's view holds. A raw mock's field is marked
	// only where the full round does not refute the copy (copiedInBoth: F's
	// view held the value F saw there, or there is no view), at any field of
	// its answer that holds the value, which the place then names (an
	// upsert's createdAt and updatedAt, of which F's view holds the value F
	// saw at the second only: the second's copy), and never for
	// a value holding an escape (appearedIn's decoded site), which the copy
	// rule never reads as a clock read.
	givenWhole bool
	// sentBefore, of a place found in a raw mock's payload, is when that
	// mock was recorded, where the place may be a read of the clock the
	// application made before the call's test began, in the same second in
	// both runs: the value stands whole, as one instant, only in what the
	// application sent there (sentOnly); F gave the application the mock
	// only before the call's test began (Raw.BeforeTheTest), and F's stated
	// view of it (Raw.ServedLive) holds the value F saw. The zero time
	// otherwise. Only the rule for a start-up's same-second read
	// (classifyRead, ofSentBefore) reads it, which takes it only where the
	// recording made the mock before its test began too. A field a swap of
	// start-ups can change is refused before that rule reads anything
	// (startUpWhy).
	sentBefore time.Time
}

// atCallNote is what a reason says of a recording it names that was made at
// the call's own instant: keploy reads it as given to the application before
// the call, the fail-closed side, as every rule reads the equal instant.
//
// noTimeNote is what it says of one whose recorded time keploy cannot read
// (the zero time): read both ways, as one made at the call's own instant is.
const (
	atCallWords = "recorded at the call's own instant, so keploy reads it as given to the application before the call"
	atCallNote  = " (" + atCallWords + ")"
	noTimeWords = "recorded at a time keploy cannot read, so keploy reads it as given to the application before the call"
	noTimeNote  = " (" + noTimeWords + ")"
)

// Learned is what L learned about one drifted leaf of the paired mock.
type Learned struct {
	Kind     Kind
	Recorded Leaf
	Live     Leaf
	// From is a variable's earlier place, where it is bound.
	From Place
	// Echo are an echo's places in the paired mock's recorded answer.
	Echo []Leaf
	// Offset is, of a KindClockOffset, the offset its call's windows put
	// the value at from the application's clock in both runs; nil for any
	// other kind.
	Offset *models.ClockOffset
	// Read is, of a leaf that is a read of the application's clock whole
	// (KindClockRead), that read as a replay checks it: a zero
	// offset (models.ClockOffset.Plain) at the resolution the learn step
	// read it at, the coarsest of the two values' encodings and the
	// granularity they share. The leaf is an instant its protocol types that
	// names its moment or is a wall clock of no zone, or a text or a number
	// that is one such instant whole (readClockText), every word of it that
	// changed a read of the clock; of a wall clock of no zone, it carries the
	// zone the learn step read it in (models.ClockOffset.Zone, wallZone),
	// which a replay reads it in alone. A
	// caller whose replay checks it writes it to models.MockSpec.Clocks
	// (Clock), not to the request-body noise, so the value is still
	// compared: it must be a read of the clock made in its own call's window
	// (ClockReadHolds). A time of day whole (a type of its protocol, or a
	// text: timeOfDayOf), which names no day, is a read too, in the zone its
	// recording read it in (todRead), which a replay checks modulo a day in
	// its call's span. nil for any other leaf: a clock read that is only a
	// part of a longer value stays noise.
	Read *models.ClockOffset
	// Why, of an unaccounted drift, is why it cannot be noise; of noise
	// record's full round learned past a source it served unchanged that
	// the value moved away from (ClassifyFollowing), that source and why it
	// is none (follows.refute); of a variable
	// found in a raw mock's payload (From.Side "") or by the echo
	// (From.Echo), the evidence: what was found, where, that nothing showed
	// the value is a clock read, and how to correct it (evidence). It never
	// holds a value: it names a part of one by where it stands.
	Why string
	// Refuted, of a value learned as noise or as a read of the clock past
	// sources the search for it set aside under the rule a copy follows
	// its source (ClassifyFollowing, follows.refute: a place F gave the
	// application that the value moved apart from), names them and why
	// each is none (follows.refutedAll); "" otherwise. Noise's Why names
	// the first too; a read of the clock's does not (its Why is the
	// refusal of a caller whose replay checks no read), so a caller that
	// learns the read names them from here where it says what it learned.
	Refuted string
	// sourceWhy, of a KindUnaccounted leaf, is its Why where it was refused
	// for which source its moment has alone (a read of the clock outside its
	// call's window, an instant where keploy cannot tell the application's
	// clock, which only the time default's check by form settles, a
	// moment the start-up, an older test or an earlier read of the clock
	// gave, an instant built by an offset on a place that moved, as a read
	// of the clock plus that offset is: offsetWhy): what a clock rule
	// keploy.yml declares at its field settles (DeclaredClockLearned). ""
	// for every other refusal (a test case's request keploy could not read,
	// one that holds a moment the value lost), and stale (not Why) once a
	// later step refuses it for another reason.
	sourceWhy string
	// byOffset: the offset rule refused it (offsetWhy: built by an offset on
	// what the application was given, before any lead or window excused
	// it), which the rule's rescue in keploy mock's client tests reads
	// again without it (classifyRead).
	byOffset bool
	// offsetRefused: the offset rule's own refusal (offsetHeld) that the
	// HTTP learn step's re-read since the test began learned instead as
	// this read (sinceTestBegin, sinceRereadWindow). A clock rule keploy.yml
	// declares at the field decides that refusal, never this read
	// (DeclaredClockLearned): the rule's range, or its form, is what the
	// field is checked by; and mock.times: strict keeps the refusal
	// (OffsetReadUnder). nil for every other leaf.
	offsetRefused *Learned
	// clientAside and clientRule, where a declared clock rule in
	// ClassifyArrivedSources set aside an incoming client test request place
	// before classifying, carry that place and rule ID so the learned reason
	// names both.
	clientAside string
	clientRule  string
	// unreadWhy: the refusal of a changed instant its call's window shows
	// no read of the clock in, nor of the clock plus an offset
	// (clientTestUnread, textClockOffset; no cut keploy cannot tell), in
	// keploy mock's client tests, which the HTTP learn step's re-read since
	// the test began reads again (classifyRead); stale (not Why) once a
	// later step refuses it for another reason (unreadHeld).
	unreadWhy string
	// strictRefusal: the refusal the HTTP learn step's re-read since the
	// test began learned instead as this read (the offset rule's own,
	// offsetRefused, or one of no clock read, unreadWhy), which
	// mock.times: strict keeps (OffsetReadUnder). nil for every other leaf.
	strictRefusal *Learned
	// Bindable, of a KindUnaccounted leaf of keploy mock's client test
	// (DriftCache.ClientTests), says the value is one its test gave the
	// application, first sent at this call: keploy found no source of it
	// at an earlier place, no word of what changed standing at one, no echo
	// of it in the call's answer, and no read of the application's clock
	// in its call's window for the instant in it that changed (the
	// harness's `[E2E] app-crud-<UnixNano>`, made by the test's own clock,
	// which keploy does not see: clientTestUnread). Why stays the client
	// test's refusal (clientTestWhy), and a caller that binds no variable
	// refuses it so. A caller that does may learn it, in the test's own
	// recording only, as a variable of the test bound here: every replay
	// binds the value the call sends at this place, and a later call of
	// the test that sends it finds this place as its source (KindVariable)
	// and is held to the bound value, while a later call that sends
	// another value in its place is refused (no source; the recorded word
	// stands at this earlier place). It is never noise: a value the test
	// sends at one call only is bound and used nowhere, and the binding
	// place names it.
	Bindable bool
	// ByForm, of a variable bound whole whose field is a time (boundTime),
	// is the time default's check of it by its form alone, which a caller
	// takes where round F's call does not carry the bound place's value
	// (BoundTimeLearned); nil otherwise.
	ByForm *models.ClockOffset
}

// Classify decides each drifted leaf of the mock rec was paired with
// (design §7.2 step 6). at is when that mock's request was recorded;
// earlier are the HTTP mocks F served before it in the same test, leaf by
// leaf, and the test case's own request (Earlier.Given), read as they are;
// raw the other recordings that came before it: recorded before it, or
// served by F before it in the test, in the previous test, at the start-up
// or between tests (one marked OfAnotherTest is a place of the offset rule
// and the word rule alone); resp are the leaves of its recorded answer.
//
//   - Variable: the recorded value appeared earlier in the test's recording,
//     whatever its type there, in any kind of mock: whole, or a part of it
//     that drifted together with a part of the earlier value (sources). It
//     is asserted equal to the live value at that earlier place, wherever F
//     saw what: a value that came from somewhere is never stopped being
//     compared. The place a leaf names binds it: where the value was sent
//     whole, the test's own call before the run's (appeared); failing that,
//     the first raw mock holding it.
//
//   - Echo: the recorded answer echoes the recorded value (a scalar equal to
//     it, or a string holding it as a token).
//
//   - Noise otherwise: not compared, its type still enforced.
//
//   - Unaccounted: none of these, and yet the declared readings cannot show
//     it came from nowhere (unaccounted): refused, never noise. So is one a
//     word of which F gave the application in another test (givenWhy): a
//     value copied from another test's answer word for word is followed
//     nowhere, and refused naming it; and so is one whose changed instant
//     the echo finds in what F gave the application there, or in a
//     recording made after the call (echoedElsewhere), which moved as a read
//     of the clock does.
//
// A leaf its protocol types as one instant (Instant) is read whole, never
// word by word, and is noise only where its provenance shows a read of the
// application's clock (typed.go).
//
// An empty recorded value is never followed: it carries nothing to follow.
// dc keeps what each value drifted for the test (nil: for this call).
func Classify(dc *DriftCache, drift []string, live, rec Shape, at time.Time, earlier []Earlier, raw []Raw, resp []Leaf) []Learned {
	return ClassifyIn(dc, drift, live, rec, at, earlier, raw, resp, nil)
}

// ClassifyIn is Classify of a call whose clock reads were made in w
// (Tracker.CallWindow; nil: none): a drifted instant that is a read of each
// run's clock within it is a clock read, as one the lead moved is.
//
// A leaf its protocol types as one instant (Instant) is classified whole,
// never word by word (typed.go). A Raw that was not read from its mock
// (Raw.Read) refuses every drift: what it held cannot be told. Where the test
// case's own request could not be read (Earlier.Unread), every value that
// changed is refused rather than learned as noise or an echo: it may have
// come from the request, and keploy cannot tell. In keploy mock's client
// tests (DriftCache.ClientTests), which have no request place, a value with
// an instant that changed is noise or an echo only where each such instant
// lies, in both runs, within w, read on the application's clock: the lead
// shows no read there (given.go).
func ClassifyIn(dc *DriftCache, drift []string, live, rec Shape, at time.Time, earlier []Earlier, raw []Raw, resp []Leaf, w *Window) []Learned {
	return ClassifyGiven(dc, drift, live, rec, at, earlier, raw, resp, w, nil)
}

// GivenEarlier reads the recordings F gave the application earlier in the
// running set that no other rule reads (an earlier test's than the previous
// one, another recorded test's, the call's own paired recording F served
// before it), each as F served it (GivenPlaces.ServedIn), for the offset rule,
// the word rule and the echo of what F gave there (echoedElsewhere) alone:
// their places, their answers' words and instants, read once for the set,
// without their text (Order.GivenPlaces). It is read only where a changed
// instant reaches the offset rule or the echo, or a word of what changed
// reaches the word rule (givenWhy), and then once for the call. An error, or
// a recording it could not read (GivenPlaces.Read), names one whose text
// cannot be told: every changed instant or word that reaches either rule is
// then refused with it, never learned as noise.
type GivenEarlier func() ([]GivenPlaces, error)

// ClassifyGiven is ClassifyIn with the recordings F gave the application
// earlier in the set (given; nil: none), which the offset rule, the word rule
// and the echo of what F gave there read beside raw's.
//
// Its call's arrival is not told: no client test's request is a place of it
// (arrivedBefore). ClassifyArrived reads them.
func ClassifyGiven(dc *DriftCache, drift []string, live, rec Shape, at time.Time, earlier []Earlier, raw []Raw, resp []Leaf, w *Window, given GivenEarlier) []Learned {
	return classifyGiven(dc, drift, live, rec, at, time.Time{}, earlier, raw, resp, w, given, false, nil, false)
}

// ClassifyArrived is ClassifyGiven of a call that reached keploy at the
// real instant arrived in record's full round: each client test's request
// (Tracker.Incoming) that reached the application before the call in both
// runs (arrivedBefore) is an earlier place of it, as Decide reads them
// (Input.Arrived), where the request's test case binds a value the call
// carries whole (Place.Client). A zero arrived is ClassifyGiven.
func ClassifyArrived(dc *DriftCache, drift []string, live, rec Shape, at, arrived time.Time, earlier []Earlier, raw []Raw, resp []Leaf, w *Window, given GivenEarlier) []Learned {
	return classifyGiven(dc, drift, live, rec, at, arrived, earlier, raw, resp, w, given, false, nil, false)
}

// ClassifyArrivedSources is ClassifyArrived with sources, the per-field
// declared rules of keploy.yml (DeclaredBodySources), and timeForm, whether
// the time default is on. At any drifted leaf where a declared SourceClock
// rule's range holds both runs in w and the replay compares that check (a
// plain read or an offset-comparing window: declaredClockDropLeavesOK),
// incoming client test requests are dropped from the source search before
// classifying that leaf so in-scope DB and earlier answers stay eligible,
// matching Decide's instantLearned precedence. Under strict times when the
// call's recorded answer echoes the leaf, incoming client requests are also
// excluded from offsetPlaces so an in-window echoed field stays KindEcho
// (rewriting the answer with this run's value) rather than being refused as a
// client offset or captured by the coincidental client request.
func ClassifyArrivedSources(dc *DriftCache, drift []string, live, rec Shape, at, arrived time.Time, earlier []Earlier, raw []Raw, resp []Leaf, w *Window, given GivenEarlier, sources func(path string) (Source, bool), timeForm bool) []Learned {
	return classifyGiven(dc, drift, live, rec, at, arrived, earlier, raw, resp, w, given, false, sources, timeForm)
}

// classifyGiven is ClassifyGiven, its word rule read under the rule a copy
// follows its source where follow is set (ClassifyFollowing, follows.go).
//
// A recording record's full round gave the application before the call that
// was made at the call's own instant (a fixture's whole second, or two calls
// of one clock tick) cannot be shown, from the record, to have been given to
// the recorded application before the call or after it. So it is read both
// ways, and a drift is learned by the stricter of the two (stricterOf): as an
// earlier place of the call's own test, as one recorded a moment before the
// call is (Raw.earlierThan), and as a recording made at or after the call,
// which only what F served there counts for (OfAnotherTest: the offset rule,
// the word rule and the echo of what F gave, never a variable's search or
// the call's own echo). Read as an earlier place only, an instant of its
// answer that names the moment F saw by one rule and the recorded moment by
// another (15:50:40, rounded and cut to the minute) is the place both runs
// were given, so no copy, and the value would be learned as noise, while the
// same recording read as made after the call shows F's copy of what it
// served there, and refuses it. A value the first reading binds (a variable
// or an echo) and the second refuses is refused too, and its reason names
// where the first would have bound it (stricterOf): fail closed.
//
// An exchange served leaf by leaf (Earlier) is read by when its request was
// recorded as a Raw is: recorded after the call, as a recording made after
// the call in both readings (leafedAfterCall); at the call's own instant,
// both ways (leafedAtCall). Its leaves would otherwise read as an earlier
// place both runs were given, where a minute F's run rounded from what F
// served there names both moments and is learned as noise.
func classifyGiven(dc *DriftCache, drift []string, live, rec Shape, at, arrived time.Time, earlier []Earlier, raw []Raw, resp []Leaf, w *Window, given GivenEarlier, follow bool, sources func(path string) (Source, bool), timeForm bool) []Learned {
	if dc == nil {
		dc = NewDriftCache()
	}
	if dc.held != nil && dc.held.Load() {
		return heldLearned(drift, live, rec)
	}
	given = givenOnce(given)
	// A client test's request is a place of the call only where it reached
	// the application before the call in both runs (arrivedBefore): with
	// no arrival told (ClassifyGiven), none is.
	earlier = timedEarlier(arrivedBefore(earlier, at, arrived), at)
	raw = timedRaw(raw, at)
	earlier, raw = leafedAfterCall(earlier, raw, at)
	out := classifyRead(dc, drift, live, rec, at, earlier, raw, resp, w, given, follow, sources, timeForm)
	late, ok := givenAtCall(raw, at, given)
	if !ok {
		late = raw
	}
	lateEarlier, leafedLate := leafedAtCall(earlier, at)
	if !ok && len(leafedLate) == 0 {
		return dc.withAppZone(out, at)
	}
	if len(leafedLate) > 0 {
		late = append(append([]Raw(nil), late...), leafedLate...)
	}
	alone := classifyRead(dc, drift, live, rec, at, lateEarlier, late, resp, w, given, follow, sources, timeForm)
	for i := range out {
		out[i] = stricterOf(out[i], alone[i])
	}
	return dc.withAppZone(out, at)
}

// withAppZone is out with each clock read whose learning depends on the
// application's zone (models.ClockOffset.AppZoneMatters: a wall clock of no
// zone read in it, a value that names its moment cut coarser than a
// minute) naming the zone dc read it in (DriftCache.zone, zoneName;
// models.ClockOffset.AppZone), which a replay then reads it in on any
// machine where it cannot read the application's own zone in that run
// (CheckClockRead). One keploy could not read or name (dc read it in the
// process's zone, read with no name, else in the agent's own: InZone,
// Tracker.SetAppZoneUnnamed) names none: a replay that cannot read the
// application's zone either reads it in the agent's own, refusing a read
// cut to an hour or coarser (plain, or plus an offset), and its Meet with
// a named learning of the place names no zone (models.AppZoneApart), which
// a replay checks as CheckClockRead says.
func (dc *DriftCache) withAppZone(out []Learned, at time.Time) []Learned {
	if dc.zone == nil || dc.zoneNoName {
		return out
	}
	name := dc.zoneName
	if name == "" {
		if at.IsZero() {
			at = time.Now()
		}
		name = models.ZoneNameOf(dc.zone, at)
	}
	if name == "" {
		return out
	}
	for i := range out {
		for _, p := range []**models.ClockOffset{&out[i].Offset, &out[i].Read} {
			if *p != nil && (*p).AppZone == "" && (*p).AppZoneMatters() {
				o := **p
				o.AppZone = name
				*p = &o
			}
		}
	}
	return out
}

// leafedAfterCall is earlier without each exchange served leaf by leaf
// (Earlier) whose request was recorded after the call (at), and raw with
// each of them as a recording F gave the application before the call that is
// no earlier place of the call's own test (lateOf): it gave the recorded
// application nothing before the call, wherever F served it this run, so
// only what F served there counts (the offset rule, the word rule and the
// echo of what F gave), as for a Raw recorded after the call, never its
// leaves as a place both runs were given, which a variable binds at or which
// shows a moment of F's no copy. The test case's own request (Given) is no
// recording, and stays.
func leafedAfterCall(earlier []Earlier, raw []Raw, at time.Time) ([]Earlier, []Raw) {
	var kept []Earlier
	var moved []Raw
	for i, e := range earlier {
		if e.alwaysEarlier() || !e.At.After(at) {
			if moved != nil {
				kept = append(kept, e)
			}
			continue
		}
		if moved == nil {
			kept = append([]Earlier(nil), earlier[:i]...)
		}
		moved = append(moved, e.lateOf(false)...)
	}
	if moved == nil {
		return earlier, raw
	}
	return kept, append(append([]Raw(nil), raw...), moved...)
}

// timedEarlier is earlier with each exchange served leaf by leaf whose
// recorded time keploy cannot read (the zero time) read as one recorded at
// the call's own instant (at), and marked so (noTime): the record cannot show
// it was given to the recorded application before the call or after it, so
// it is read both ways (leafedAtCall), refused where either reading refuses,
// and a reason naming it says keploy cannot read when it was recorded. earlier
// is returned as it is where there is none.
func timedEarlier(earlier []Earlier, at time.Time) []Earlier {
	var out []Earlier
	for i, e := range earlier {
		if e.Given || !e.At.IsZero() || at.IsZero() {
			continue
		}
		if out == nil {
			out = append([]Earlier(nil), earlier...)
		}
		e.At, e.noTime = at, true
		if e.Payload.at.IsZero() {
			e.Payload.at = at
		}
		e.Payload.noTime = true
		out[i] = e
	}
	if out == nil {
		return earlier
	}
	return out
}

// timedRaw is raw with each recording of the call's own test whose recorded
// time keploy cannot read (the zero time) read as one made at the call's own
// instant (at), and marked so (noTime), as timedEarlier reads an exchange
// served leaf by leaf: the record cannot show it was given to the recorded
// application before the call or after it, so it is read both ways
// (givenAtCall), refused where either reading refuses, and a reason naming
// it says keploy cannot read when it was recorded. A recording of another
// test's (OfAnotherTest) is no place of the call's own test in either
// reading, and stays. raw is returned as it is where there is none.
func timedRaw(raw []Raw, at time.Time) []Raw {
	var out []Raw
	for i, x := range raw {
		if x.elsewhere || x.noTime || !x.at.IsZero() || at.IsZero() {
			continue
		}
		if out == nil {
			out = append([]Raw(nil), raw...)
		}
		x.at, x.noTime = at, true
		out[i] = x
	}
	if out == nil {
		return raw
	}
	return out
}

// leafedAtCall is earlier without each exchange served leaf by leaf whose
// request was recorded at the call's own instant (at; one whose recorded time
// keploy cannot read is read as one: timedEarlier), and each of them as a
// recording made at or after the call (lateOf), for the second reading of
// the call (classifyGiven): F served it in the test before the call, and the
// record cannot show it was given to the recorded application before the
// call or after it, so it is read both ways, as a Raw made at that instant is
// (givenAtCall), and refused where either reading refuses. late is nil where
// there is none, and earlier is then returned as it is.
func leafedAtCall(earlier []Earlier, at time.Time) (kept []Earlier, late []Raw) {
	for i, e := range earlier {
		if e.alwaysEarlier() || !e.At.Equal(at) {
			if late != nil {
				kept = append(kept, e)
			}
			continue
		}
		if late == nil {
			kept = append([]Earlier(nil), earlier[:i]...)
		}
		late = append(late, e.lateOf(true)...)
	}
	if late == nil {
		return earlier, nil
	}
	return kept, late
}

// lateOf is e, an exchange F served leaf by leaf before the call, as a
// recording F gave the application before the call that is no earlier place
// of the call's own test (Raw.OfAnotherTest), each served (late: one made at
// the call's own instant, read both ways: Raw.late): its payload, and what F
// served at each leaf of its answer (servedAnswer), since only what F served
// there counts. An exchange whose payload could not be read, or that came
// with none, is a recording whose text cannot be told: every drift is
// refused with payloadUnread's reason (rawUnread), never learned on the
// strength of its absence. Where its adapter said F served it as recorded
// (Earlier.servedAsRecorded), both are read so (Raw.ServedAsRecorded): what
// F served at its leaves is then its recording's own text. Where it gave F's
// view of the exchange instead (Earlier.View), both are read with that view
// (Raw.ServedLive: one that cannot be read refuses every word). Otherwise
// F's view of the payload is the one its adapter stated of the recording's
// serves after them (Earlier.told: Order.ServedView, the view of every serve
// of it the read saw, where each was told), or else one no adapter stated
// (Raw.viewUnstated), and so is that of what F served at its answer's
// leaves, which says nothing of the parts of the answer that are no leaf: a
// word a value holds now that may stand there is refused (fail closed).
func (e Earlier) lateOf(late bool) []Raw {
	x := e.Payload
	if !x.isRead() {
		x = Raw{mock: e.Mock, at: e.At, answered: e.Payload.answered, conn: e.Payload.conn, pos: e.Payload.pos, noTime: e.noTime, unread: payloadUnread(e)}
	}
	x.served = true
	out := []Raw{x}
	if a, ok := e.servedAnswer(); ok {
		out = append(out, a)
	}
	asRecorded := e.servedAsRecorded()
	viewed := !asRecorded && e.View != nil && !e.Given
	view := Raw{mock: e.Mock, at: e.At, answered: e.Payload.answered, served: true, call: e.Payload.call, src: &rawSource{name: e.Mock, load: e.View}}
	for i := range out {
		out[i] = out[i].OfAnotherTest()
		out[i].late = late
		switch {
		case asRecorded:
			out[i] = out[i].ServedAsRecorded()
		case viewed:
			out[i] = out[i].ServedLive(view)
		case e.told != nil:
			out[i] = e.told.order.ServedView(e.told.mock, out[i])
		}
	}
	return out
}

// servedAnswer is what F served at each leaf of e's answer (Seen of its
// Response, Live; never its answer's stamp), as a recording's text whose
// fields stand where the payload's answer does ("spec.resp.<leaf>"), served
// as the payload was: the values F gave the application there, a template
// value too, which its payload, the recording, may not hold. Its fields are
// the leaves' alone, none a key. The offset rule reads it by the leaves F
// served with another value than recorded (moves: servedMoves), keyed where
// the payload holds them, never by its own fields: those name no place
// another recording's payload does. false where e names no leaf of its
// answer.
func (e Earlier) servedAnswer() (Raw, bool) {
	root := e.answerRoot()
	x := Raw{mock: e.Mock, at: e.At, answered: e.Payload.answered, conn: e.Payload.conn, pos: e.Payload.pos, served: true, rRead: true, first: e.Payload.first, last: e.Payload.last, call: e.Payload.call, noTime: e.noTime, moves: e.servedMoves()}
	var sb strings.Builder
	for _, s := range e.Seen {
		if s.Side != Response || s.Stamp {
			continue
		}
		start := sb.Len()
		sb.WriteString(s.Live)
		x.rFields = append(x.rFields, rawField{start: start, end: sb.Len(), path: root + "." + s.Leaf.Path})
		sb.WriteByte('\n')
	}
	if len(x.rFields) == 0 {
		return Raw{}, false
	}
	x.rText = sb.String()
	return x, true
}

// answerRoot is the field of e's payload that holds its answer (answerFields:
// "Res" of an HTTP exchange), "Res" where the payload names none.
func (e Earlier) answerRoot() string {
	for _, f := range e.Payload.payload().fields {
		if r := fieldRoot(f.path); answerFields[r] {
			return r
		}
	}
	return "Res"
}

// servedMoves are the leaves of e's answer F served with another value than
// recorded (a template value; never its answer's stamp), each where e's
// payload holds it (servedMove): the payload's field it stands in, the
// longest whose path is the leaf's or holds it, and the key written before
// it there. A leaf no field of the payload holds stands in a field of its
// own.
func (e Earlier) servedMoves() []servedMove {
	root := e.answerRoot()
	var out []servedMove
	for _, s := range e.Seen {
		if s.Side != Response || s.Stamp || s.Live == s.Leaf.Value {
			continue
		}
		full := root + "." + s.Leaf.Path
		in := ""
		for _, f := range e.Payload.payload().fields {
			if f.key || len(f.path) <= len(in) {
				continue
			}
			if full == f.path || strings.HasPrefix(full, f.path+".") || strings.HasPrefix(full, f.path+"[") {
				in = f.path
			}
		}
		mv := servedMove{path: full, in: in, live: s.Live, quoted: s.Leaf.Type == String}
		if in == "" {
			mv.in = full
		}
		if rel := full[len(mv.in):]; strings.Contains(rel, ".") {
			name := rel[strings.LastIndexByte(rel, '.')+1:]
			if i := strings.IndexByte(name, '['); i >= 0 {
				name = name[:i]
			}
			mv.name = name
		}
		out = append(out, mv)
	}
	return out
}

// givenOnce is given read at most once, however often it is asked: both
// readings of a call (classifyGiven) read the set as one.
func givenOnce(given GivenEarlier) GivenEarlier {
	if given == nil {
		return nil
	}
	var (
		read bool
		set  []GivenPlaces
		err  error
	)
	return func() ([]GivenPlaces, error) {
		if !read {
			set, err = given()
			read = true
		}
		return set, err
	}
}

// givenAtCall is raw with each earlier place of the call's own test that
// was recorded at the call's own instant (at) and that F gave the
// application before the call (served in the test or before it: Raw.served;
// or anywhere earlier in the running set: given lists it) read as a
// recording made at or after the call is (OfAnotherTest), and whether there
// was one. One whose recorded time keploy cannot read (timedRaw) is such a
// place, and is looked up in the set by the time its mock was recorded with
// (the zero time), as the set lists it. The set is read only where such a
// place was not handed as served, and where it cannot be read, the place is
// taken as one F gave, the fail-closed side: the second reading then refuses
// what reaches the set.
func givenAtCall(raw []Raw, at time.Time, given GivenEarlier) ([]Raw, bool) {
	var (
		out     []Raw
		gave    map[string]bool
		gaveAll bool
		asked   bool
	)
	for i, x := range raw {
		if x.elsewhere || !x.at.Equal(at) {
			continue
		}
		if !x.served {
			if given == nil {
				continue
			}
			if !asked {
				asked = true
				set, err := given()
				gaveAll = err != nil
				gave = make(map[string]bool, len(set))
				for _, g := range set {
					gave[g.mock+"\x00"+g.at.String()] = true
				}
			}
			if !gaveAll && !gave[x.mock+"\x00"+x.recordedAt().String()] {
				continue
			}
		}
		if out == nil {
			out = append([]Raw(nil), raw...)
		}
		out[i] = x.OfAnotherTest()
		out[i].late = true
	}
	return out, out != nil
}

// stricterOf is the verdict of a drift read two ways (classifyGiven): the
// refusal of either, the earlier place's (asPlace) first; else what asPlace
// learned. The second reading reads fewer places of the call's own test and
// no more of anything else, so it finds no variable or echo that the first
// does not: only a refusal of its own.
//
// A value the earlier place's reading binds (a variable, or an echo) and
// the late reading refuses is refused too (fail closed): the recording may
// as well have been made after the call, where nothing binds it, and the
// value may be a copy of what F served there. Its reason says so, naming
// where the first reading would have bound it. That refuses an application
// that really did copy the value from a recording made at the call's own
// instant (a false red, never a false green).
//
// A value the late reading learns as the clock plus an offset
// (KindClockOffset), which the earlier place's reading binds (a variable,
// or an echo) or learns as noise or a plain read (KindClockRead), is
// refused too: the two readings explain
// it differently, and keploy cannot tell which the application did. One
// the earlier place's reading refuses keeps that refusal and its reason.
// (The earlier place's reading never learns an offset the late one does
// not: both read the clock alike, and the late one finds no binding the
// first does not.)
func stricterOf(asPlace, asLate Learned) Learned {
	if asPlace.Kind != KindUnaccounted && asLate.Kind == KindUnaccounted {
		if b := boundAt(asPlace); b != "" {
			asLate.Why += "; read as a recording made before the call, the value would be " + b + ", yet keploy refuses a value either reading refuses"
		}
		return asLate
	}
	if asLate.Kind == KindClockOffset && asPlace.Kind != KindClockOffset {
		if asPlace.Kind == KindUnaccounted {
			return asPlace
		}
		b := boundAt(asPlace)
		switch {
		case b != "":
		case asPlace.Kind == KindClockRead:
			b = "a plain read of the application's clock, at no offset"
		default:
			b = "noise, which no replay compares"
		}
		asLate.Why = "read as a recording made after the call, " + clockOffsetSeen(fieldName(asLate.Recorded), *asLate.Offset) + "; read as one made before it, the value would be " + b + ", and keploy refuses a value the two readings explain differently"
		asLate.Kind, asLate.Offset = KindUnaccounted, nil
		return asLate
	}
	return asPlace
}

// boundAt says where a reading binds its drifted value: a variable of the
// place it came from, or an echo of the call's answer; "" for any other.
func boundAt(ln Learned) string {
	switch ln.Kind {
	case KindVariable:
		return "a variable bound at " + placeAt(ln.From)
	case KindEcho:
		return "an echo of the call's own answer"
	}
	return ""
}

// skipRule names rules classifyRead's leaf can classify a value without, to
// tell which explanations of the value hold in the rounds.
type skipRule uint8

const (
	// skipSource: as a value no earlier place is the source of (no
	// variable's search: appearedIn, and an instant's searches of the
	// places that held the moment it was recorded with).
	skipSource skipRule = 1 << iota
	// skipOffset: as a value no moved place builds by an offset (no offset
	// rule: offsetOfValue, offsetFrom).
	skipOffset
	// skipBoth: as a value with neither (the copy rule's re-read).
	skipBoth = skipSource | skipOffset
)

// earlierSortAt is the recorded timestamp used to order e among earlier
// places: a client test's incoming HTTP request (e.incoming) leaves e.At
// zero (GivenRequest) and records its arrival in e.arrivedRec.
func earlierSortAt(e Earlier) time.Time {
	if e.incoming {
		return e.arrivedRec
	}
	return e.At
}

// classifyRead is classifyGiven of raw as handed: each Raw read as the one
// place it is.
func classifyRead(dc *DriftCache, drift []string, live, rec Shape, at time.Time, earlier []Earlier, raw []Raw, resp []Leaf, w *Window, given GivenEarlier, follow bool, sources func(path string) (Source, bool), timeForm bool) []Learned {
	placed := append([]Earlier(nil), earlier...)
	sort.SliceStable(placed, func(i, j int) bool { return earlierSortAt(placed[i]).Before(earlierSortAt(placed[j])) })
	// A value the test gave keploy (Earlier.Gave) is read by the rule that
	// finds a value whole or as a part (appearedIn, instantServedFrom) and
	// by no other: no moment, instant, offset, echo or order rule reads it,
	// so a value of the application's own clock learns as it does with no
	// given (withoutGave).
	served := withoutGave(placed)
	if len(drift) > 0 {
		dc.warm(raw)
	}
	unreadRaw := rawUnread(raw)
	// unreadOf is requestUnread of the change of one value from r to l: of
	// the call where no client test's request keploy could not read keeps
	// its words, else of that change (requestUnreadOf).
	callUnread, byWords := requestUnread(served), unreadWordsIn(served)
	unreadOf := func(r, l Leaf, w *Window) string {
		if !byWords {
			return callUnread
		}
		return dc.requestUnreadOf(served, r, l, w)
	}
	all := raw
	// The places F gave the application earlier in the set (given), read
	// once for the call, and only where the offset rule reads them.
	givenRead, givenUnread, givenSet := false, "", []GivenPlaces(nil)
	givenPlaces := func() (string, []GivenPlaces) {
		if !givenRead && given != nil {
			more, err := given()
			switch {
			case err != nil:
				givenUnread = "keploy cannot read back a recording record's full round gave the application earlier in the test set, so it cannot tell whether what changed came from it or was built on it: " + err.Error()
			default:
				givenUnread, givenSet = placesUnread(more), more
			}
		}
		givenRead = true
		return givenUnread, givenSet
	}
	// A reading is the recordings a leaf is read against: all of them, which
	// the offset rule and the word rule read (another recorded test's too:
	// OfAnotherTest), and raw, those every rule reads (ownPlaces); with the
	// moments their earlier places hold (eh: echoedIn) and the moved places
	// the offset rule reads (places: offset.go, with those F gave earlier in
	// the set), each read once for the reading, and only where a changed
	// instant or word reaches it: every leaf and window of every value read
	// against it holds them against the same places.
	type reading struct {
		all, raw  []Raw
		placed    []Earlier
		served    []Earlier
		offServed []Earlier
		eh        earlierHeld
		places    func() *offsetPlaces
	}
	readingOf := func(all []Raw, rdPlaced, rdServed, offServed []Earlier) *reading {
		rd := &reading{all: all, raw: ownPlaces(all), placed: rdPlaced, served: rdServed, offServed: offServed}
		var op *offsetPlaces
		rd.places = func() *offsetPlaces {
			if op == nil {
				unread, set := givenPlaces()
				op = dc.offsetPlacesOf(at, offServed, all, set)
				if unread != "" {
					op.unread = unread
				}
			}
			return op
		}
		return rd
	}
	// The call's reading: every recording before it.
	callReading := readingOf(all, placed, served, served)
	hasClients := slices.ContainsFunc(placed, func(e Earlier) bool { return e.incoming })
	var noClientReading *reading
	var noClientEchoReading *reading
	var clientsOnly []Earlier
	getClientsOnly := func() []Earlier {
		if clientsOnly == nil {
			for _, e := range placed {
				if e.incoming {
					clientsOnly = append(clientsOnly, e)
				}
			}
		}
		return clientsOnly
	}
	getNoClient := func(dropOffsetClients bool) (*reading, []Earlier) {
		if dropOffsetClients {
			if noClientEchoReading == nil {
				ncServed := withoutClients(served)
				noClientEchoReading = readingOf(all, withoutClients(placed), ncServed, ncServed)
			}
			return noClientEchoReading, getClientsOnly()
		}
		if noClientReading == nil {
			// Keep full served in offsetPlaces so offsetOfValue still detects
			// client-offset provenance and sets offsetRefused for
			// DeclaredClockLearned (which preserves rule range + timeForm).
			noClientReading = readingOf(all, withoutClients(placed), withoutClients(served), served)
		}
		return noClientReading, getClientsOnly()
	}
	out := make([]Learned, 0, len(drift))
	// leafIn classifies one changed leaf, r as recorded and l as F saw it,
	// as a value of the call whose window is w, against the recordings of
	// rd, without the rules skip names (skipRule), every other rule as it
	// stands.
	leafIn := func(rd *reading, r, l Leaf, w *Window, skip skipRule) Learned {
		raw, all, places, eh := rd.raw, rd.all, rd.places, &rd.eh
		rdPlaced, rdServed := rd.placed, rd.served
		if unreadRaw != "" {
			return Learned{Kind: KindUnaccounted, Recorded: r, Live: l, Why: unreadRaw}
		}
		unreadReq := unreadOf(r, l, w)
		if r.Type == Instant || l.Type == Instant {
			return dc.classifyInstant(r, l, at, rdPlaced, raw, resp, w, unreadReq, places, skip)
		}
		ln := Learned{Kind: KindNoise, Recorded: r, Live: l}
		var fol *follows
		if follow {
			fol = &follows{dc: dc, rec: r.Value, live: l.Value, at: at, served: rdServed, raw: raw, places: places}
		}
		if r.Value != "" {
			echo := Echoes(dc, r, resp)
			hasEcho := len(echo) > 0
			if from, ok := appearedInWith(dc, dc.ofIn(r.Value, l.Value, w, at), at, rdPlaced, raw, fol, eh, fol != nil && !hasEcho); ok && skip&skipSource == 0 {
				ln.Kind, ln.From = KindVariable, from
				if from.Side == "" || from.Echo {
					ln.Why = evidence(dc.ofIn(r.Value, l.Value, w, at), from)
				}
				if from.startUp {
					ln.Kind, ln.From, ln.Why = KindUnaccounted, Place{}, startUpWhy(dc.ofIn(r.Value, l.Value, w, at), from)
					ln.sourceWhy = ln.Why
				} else if from.Side == "" && !from.Echo {
					// Nothing F gave at from holds what the call carries
					// now: refused as before, naming the older test's
					// serve that gave it (a late call), or saying keploy
					// cannot name its source, never from (notFromWhy).
					// Where keploy cannot name the source, the leaf stays a
					// variable of from, as the search found it (the rule a
					// copy follows its source is ClassifyFollowing's), set
					// aside (Place.SetAside), and only its reason changes.
					switch why, late := dc.notFromWhy(dc.ofIn(r.Value, l.Value, w, at), from, at, rdPlaced, raw, places); {
					case late:
						ln.Kind, ln.From, ln.Why = KindUnaccounted, Place{}, why
						ln.sourceWhy = ln.Why
					case why != "":
						ln.From.SetAside, ln.Why = true, why
					}
				}
			} else if hasEcho {
				ln.Kind, ln.Echo = KindEcho, echo
			}
		}
		// Noise, or an echo, only where the test case's own request could be
		// read, and where it, as recorded, holds no moment the value was
		// recorded with that the request as sent does not give F's by (a
		// pick from it by the clock whose pick in F the request does not
		// list); and only where its readings account for all it changed. An
		// echo is answered, never asserted against a source.
		if ln.Kind == KindNoise || ln.Kind == KindEcho {
			v := dc.ofIn(r.Value, l.Value, w, at)
			why, sourced, offWhy, unreadWhy := "", false, "", ""
			// A client test's request is no place of the moments where the
			// call's own window holds each changed instant as a read of the
			// clock (readOverClients), and each moment the value lost is one
			// of those instants: the read goes before it, as main reads it.
			lost, inst := lostMoments(v), rdServed
			if !slices.ContainsFunc(lost, func(m moment) bool {
				return !slices.ContainsFunc(v.instants, func(p driftedInstant) bool { return p.rec.key == m.key })
			}) {
				inst = readOverClients(rdServed, w, v.instants, dc.zone)
			}
			if unreadReq != "" {
				why = unreadReq
			} else if where, asRecorded := dc.requestHolds(lost, v.liveMoments, inst); where != "" {
				why = requestHoldsWhy(where, asRecorded)
			} else if m, ok := offsetOfValue(v, places); ok && skip&skipOffset == 0 {
				// An instant of it built on a moved place by an offset, before
				// any lead or window excuses its words (offset.go).
				why = offsetWhy(m)
				offWhy = why
			} else if why = unaccountedWith(dc, v, at, rdServed, raw, fol, eh, fol != nil && ln.Kind != KindEcho); why != "" {
				sourced = true
				if fol != nil && fol.refused != "" {
					why += "; " + fol.refused
				}
			} else {
				// Nor a word of it in what F gave the application in
				// another test or in a recording made after the call, nor
				// an instant of it copied from there, or picked from it,
				// which the word rule leaves to the clock (the echo of
				// those places).
				if why = givenWhyWith(dc, v, at, rdServed, raw, places, fol, fol != nil && ln.Kind != KindEcho); why == "" {
					why = dc.echoedElsewhere(v.instants, at, inst, raw, places)
				} else if fol != nil && fol.refused != "" {
					why += "; " + fol.refused
				}
				sourced = why != ""
			}
			// Read as a value no earlier place is the source of and no moved
			// place builds by an offset (the copy rule's re-read, below:
			// skipSource and skipOffset), in keploy mock's client tests, a
			// text that is one instant whole in both runs (textClockRead:
			// an epoch's digits, a time with its zone, a wall clock of no
			// zone) that only the searches of the places a word or an
			// instant of it stands in refused (sourced: unaccounted,
			// givenWhy, echoedElsewhere; the minute "59" of a login's
			// Set-Cookie Expires) goes on as a value no search refused:
			// those searches look for its source, which this reading sets
			// aside. Every check that follows stands: its call's window
			// must show it a read of each run's clock (clientTestUnread),
			// or of each run's clock plus one constant offset
			// (textClockOffset: an expiresAt thirty days after the call's
			// now, as its text), and the window must hold it in a zone the
			// application's clock writes (windowHolds: a wall clock of no
			// zone, "2026-10-27 17:59:10" in Berlin, which the words' own
			// reading of the clock reads in UTC alone). A refusal of the
			// request's checks stands too, and anything else the reading
			// learns (noise, an echo, a refusal) the copy rule does not
			// take: it takes a read of the clock alone (sinceTestBegin).
			if sourced && skip&skipBoth == skipBoth && dc.clientTests && textClockRead(r.Value, l.Value) != nil {
				why = ""
			}
			// In keploy mock's client tests, a changed instant only where the
			// call's window shows it a read of the application's clock.
			bindable := false
			if why == "" && dc.clientTests {
				why = dc.clientTestUnread(v, w)
				// One instant whole in both runs that its window holds as
				// a read of the clock plus a constant offset (an
				// expires_at, as its millisecond text): that offset,
				// compared at every replay (textClockOffset), never noise,
				// so no order of the places the word rule let a word of it
				// go at (follows.followed, which orders noise) is needed:
				// a replay passes it only as the clock plus that offset.
				if why != "" {
					off, cutWhy, ok := dc.textClockOffset(r, l, v, w, resp)
					if ok {
						return off
					}
					if cutWhy != "" {
						why = clientCutAmbiguousWhy(cutWhy)
					} else {
						unreadWhy = why
					}
					// The test's value, first sent here (Learned.Bindable):
					// no source, no echo, no word of it at an earlier place
					// (unaccounted and givenWhy found none), none of it in
					// the call's own answer (echoedPart), and no word the
					// word rule let go in record's full round (follows), so
					// no order of places is needed either. Never where the
					// value may be a clock read at a cut keploy cannot tell
					// (cutWhy): that stays refused.
					bindable = cutWhy == "" && ln.Kind == KindNoise && skip&skipSource == 0 && echoedPart(dc, v, resp) == "" &&
						(fol == nil || fol.first == "" && fol.refuted == "")
				}
			}
			if why != "" {
				ln.Kind, ln.Why, ln.Echo = KindUnaccounted, why, nil
				ln.Bindable = bindable
				ln.byOffset = why == offWhy
				ln.unreadWhy = unreadWhy
				if ln.byOffset {
					// Which source its moment has is all the offset rule
					// cannot tell: a read of the clock plus that offset
					// moves as the place moved, so a clock rule settles it.
					ln.sourceWhy = why
				}
			}
		}
		// Noise only where no word of what changed comes back in the
		// call's own answer: an id sent inside a longer value (a GraphQL
		// argument, an OData filter) that the answer holds is an echo keploy
		// cannot answer with this run's value.
		if ln.Kind == KindNoise {
			if why := echoedPart(dc, dc.ofIn(r.Value, l.Value, w, at), resp); why != "" {
				ln.Kind, ln.Why = KindUnaccounted, why
			}
		}
		// Words the word rule let go in record's full round: noise only
		// where the recording and F gave the application the places before
		// the call in the same order (follows.followed); an echo they stood
		// beside stands on the same terms, and only where no instant of it
		// changed (follows.echoed).
		//
		// A source the search went past (follows.refute) counts as such a
		// word, whether or not the word rule let one go there: noise only
		// in the same order, and named in the noise it is learned as.
		if fol != nil && (fol.first != "" || fol.refuted != "") {
			switch ln.Kind {
			case KindNoise:
				ln = fol.followed(ln, at, rdServed, all)
				switch {
				case ln.Kind != KindNoise:
				case fol.refuted != "":
					ln.Why = fol.refuted + ", and keploy learns it as varying"
				case fol.moved != "":
					ln.Why = fol.moved + ", and keploy learns it as varying"
				case fol.chance != "":
					ln.Why = fol.chance + ", and keploy learns it as varying"
				}
			case KindEcho:
				// Past its own siblings alone, which F had not served
				// before the call, the echo stands (sibling.go).
				if fol.pastSiblingsOnly(all, r, KindEcho) {
					break
				}
				ln = fol.echoed(ln, dc.ofIn(r.Value, l.Value, w, at), at, rdServed, all)
			}
		}
		// A leaf set aside as no source (follows.refuteSeen), and nothing
		// else: an echo beside it stands as beside any source set aside
		// (follows.echoed); a value left noise is ordered below, once its
		// kind is final.
		asideOnly := fol != nil && fol.first == "" && fol.refuted == "" && fol.aside != ""
		if asideOnly && ln.Kind == KindEcho {
			ln = fol.echoed(ln, dc.ofIn(r.Value, l.Value, w, at), at, rdServed, all)
		}
		// A time of day whole (textTimeOfDay), which names no day, is a
		// read modulo a day (textTodRead), checked so at every replay.
		//
		// One instant whole that names its moment, made before its call's
		// window (in keploy test the lead shows a read made no later than
		// its call in a cutoff made minutes before its window, createdAt >=
		// now - 2m), is tried as an offset below zero first, as
		// classifyInstant tries a typed one: where its window shows it
		// before every read in it in both runs at one offset, and the
		// offset rule learns it (textClockOffset), that offset, checked at
		// every replay in its call's span; only otherwise the plain read,
		// as before. A value its window holds shows no offset.
		if v := dc.ofIn(r.Value, l.Value, w, at); ln.Kind == KindNoise && v.clock.whole {
			if off, _, ok := dc.textClockOffset(r, l, v, w, resp); ok {
				return off
			}
			ln.Read = textClockReadIn(r.Value, l.Value, dc.zone)
			if ln.Read == nil {
				ln.Read = dc.textTodRead(r.Value, l.Value, w, at)
			}
		}
		// A value that is one instant whole in both runs (readClockText),
		// learned as noise that the lead did not show a read of the clock
		// (Read nil), is never left noise, which would let any value pass at
		// every replay. In a call with no window (a test's own call, read by
		// the lead alone, or one whose window keploy could not tell) it is a
		// plain read of the clock, which every replay, record's confirming
		// round too, checks in its call's own span on the application's
		// clock (CheckClockRead): whether it moved by the lead in record's
		// full round depends on how late that round ran, which its verdict
		// must not. In a call whose window holds it in neither zone the
		// application's clock may write (UTC, the application's own:
		// Window.holdsRead) it is refused, as a read made before that window
		// or no plain read of the clock (outsideWindowWhy).
		//
		// Where keploy cannot tell which clock the application reads
		// (DriftCache.appClock), a call has no window and no replay can
		// check a read of the clock (Tracker.LiveSpan): one with no window
		// is refused here, at learn (noAppClockWhy), never learned as a read
		// only a replay refuses.
		//
		// One its window holds only as a wall clock of no zone in the
		// application's zone is a plain read of the clock too, never noise
		// left unchecked. Each read of a wall clock of no zone carries the
		// zone the learn step read it in (textReadZone), and a replay
		// checks it in that zone alone (clockReadIn).
		//
		// A time of day whole in both runs, which no window holds (it names
		// no day), is a read modulo a day all the same, never noise: every
		// replay checks it in its call's span (textTodRead).
		if ln.Kind == KindNoise && ln.Read == nil {
			if read := dc.textTodRead(r.Value, l.Value, w, at); read != nil {
				if w == nil && !dc.appClock {
					ln.Kind, ln.Why = KindUnaccounted, noAppClockWhy
				} else {
					ln.Read = read
				}
			} else if read := textClockReadIn(r.Value, l.Value, dc.zone); read != nil {
				switch {
				case w == nil && !dc.appClock:
					ln.Kind, ln.Why = KindUnaccounted, noAppClockWhy
					ln.sourceWhy = ln.Why
				case w == nil || dc.windowHolds(dc.ofIn(r.Value, l.Value, w, at), w):
					ln.Read = read
				default:
					ln.Kind, ln.Why = KindUnaccounted, outsideWindowWhy
					ln.sourceWhy = ln.Why
				}
			}
		}
		// A read whose two runs wrote it in two layouts (an ISO text, then
		// an epoch number; a time to the second, then to the minute), or in
		// one layout that names its zone in one run and none in the other
		// ("…Z", then a wall clock of no zone), is refused: a replay checks
		// the form its learn step saw, and this one saw two.
		switch {
		case ln.Read != nil && ln.Read.Layout == models.LayoutApart:
			ln.Kind, ln.Why, ln.Read = KindUnaccounted, textLayoutChangedWhy(r.Value, l.Value), nil
		case ln.Read != nil:
			if why := textFormChangedWhy(r.Value, l.Value); why != "" {
				ln.Kind, ln.Why, ln.Read = KindUnaccounted, why, nil
				break
			}
			if !models.LayoutTimeOfDay(ln.Read.Layout) {
				ln.Read.Zone = dc.textReadZone(r.Value, l.Value, w, at)
			}
			ln.Kind, ln.Why = KindClockRead, clockReadUncheckedWhy
		}
		// A value left noise, which no replay checks, whose source search
		// went past a leaf only (asideOnly): noise only where the recording
		// and F gave the application its candidate sources in the same
		// order, named so (follows.followed); refused otherwise. A read of
		// the clock (KindClockRead) is checked against its call's clock at
		// every replay, which no order of its sources changes.
		if asideOnly && ln.Kind == KindNoise {
			if ln = fol.followed(ln, at, rdServed, all); ln.Kind == KindNoise {
				ln.Why = fol.aside + ", and keploy learns it as varying"
			}
		}
		// No excuse from a place served only in an older test (a founder
		// ruling, 2026-11-02): a value left noise past a place F gave the
		// application only in an older test of the set is refused, naming
		// it (follows.noteOlder); a read of the clock stands.
		ln = fol.olderRefused(ln)
		if ln.Kind == KindNoise || ln.Kind == KindClockRead {
			ln.Refuted = fol.refutedAll()
		}
		return ln
	}
	// curReading is the reading for the drifted leaf currently classified:
	// callReading normally, or noClientReading when a declared clock rule
	// holds both runs in w and drops incoming client test requests first.
	curReading := callReading
	// leaf is leafIn against curReading, where a value found
	// carried from a sibling's place learned in a role a sibling passes on
	// is learned in that role (sibling.go): read again with those siblings
	// set aside, and taken only where that reading learns their role. That
	// reading is of the recordings left, its own (readingOf): no rule of it
	// reads a sibling, nor the moments or moved places a sibling holds.
	leaf := func(r, l Leaf, w *Window, skip skipRule) Learned {
		ln := leafIn(curReading, r, l, w, skip)
		if ln.Kind != KindVariable {
			return ln
		}
		own, role, ok := siblingsAside(all, r, ln.From)
		if !ok {
			return ln
		}
		if same := leafIn(readingOf(own, curReading.placed, curReading.served, curReading.offServed), r, l, w, skip); same.Kind == role {
			return same
		}
		return ln
	}
	// clientWord is ln, a text w learns as noise, learned instead as the read
	// of its one changed word in w, in keploy mock's client tests
	// (wordRead), the word read by rd.
	clientWord := func(ln Learned, w *Window, rd func(r, l Leaf, w *Window, skip skipRule) Learned) Learned {
		if dc.clientTests {
			if word, ok := wordRead(ln, w, rd); ok {
				return word
			}
		}
		return ln
	}
	// OfRun is ln, the reading of (r, l) in w, under the run's rule: the run's
	// variable (Place.Run: a value the set's start-up or an earlier test sent)
	// that, read as a value no earlier place is the source of and no moved place
	// builds by an offset, is a plain read of the clock its own call's window
	// holds in both runs, the whole value or one word of it (clientWord, the word
	// read by the leaf alone), is learned as that read, checked in that window at
	// every replay, never as the variable (founder, 2026-10-30). Its own call
	// holds it by the rules the leaf learns its own reads by
	// (DriftCache.readsOwn): an instant its window holds, a time of day its
	// window holds modulo a day, and any read in a call keploy knows no window
	// of, which the leaf learns in its call's own span. Where that window does
	// not hold it, one that holds it in one run's own window and since its test
	// began in the other (Window.oneRunSinceBegin, the copy rule's windows below:
	// a full round slower than the recording) learns it as that read since its
	// test began. The earlier call held the same value in both runs, so it is a
	// read of the clock in the same second as well, and two calls that read one
	// clock in one second are a coincidence, not dataflow. As the variable, a
	// replay whose clock crosses a second between the two calls would fail the
	// later one, and the earlier call's place would carry a variable and a clock
	// read at once, which the HTTP replay refuses for every test, the earlier
	// one's included. Of an earlier place no clock read was learned at, a copy
	// neither run's own call's window holds (sent a minute later) stays the
	// variable, and so does one the re-read learns as anything but that read: an
	// id minted that second with a random word in it is refused read without its
	// source (the word drifted alike in both calls, which only dataflow
	// explains). Only the whole value, or its one changed word, read as the clock
	// is the clock's.
	//
	// Whose earlier place is itself a plain read of the clock (Place.Clock: the
	// earlier call's learn step learned it so), a copy the re-read does not learn
	// as this call's read is refused (clockSourceWhy), never followed, wherever
	// its call stands: keploy cannot tell a copy of that read from a read of the
	// clock made in the same second where keploy does not see it (a token the
	// test's client holds, minted at that second; a value this call made the same
	// second, which its answer echoes), and followed, the earlier place would
	// carry a variable and a clock read at once, which the HTTP replay refuses
	// for every test, the earlier one's included, and a replay whose two reads
	// cross a second would fail the later test.
	ofRun := func(ln Learned, r, l Leaf, w *Window) Learned {
		if ln.Kind != KindVariable || !ln.From.Run {
			return ln
		}
		for i, ow := range append([]*Window{w}, w.oneRunSinceBegin()...) {
			if !dc.readsOwn(r, l, ow, at) {
				continue
			}
			if own := clientWord(leaf(r, l, ow, skipBoth), ow, leaf); own.Kind == KindClockRead {
				if i > 0 {
					own, _ = sinceTestBegin(own)
				}
				return own
			}
		}
		if ln.From.Clock {
			ln.Kind, ln.From, ln.Why = KindUnaccounted, Place{}, clockSourceWhy(ln.From)
			ln.sourceWhy = ln.Why
		}
		return ln
	}
	// OfSentBefore is ln, the reading of (r, l) in w, under the rule for a start-
	// up's same-second read: a value whose source is a place found in a raw
	// mock's payload that the application sent before the call's test began in
	// both runs (Place.sentBefore: one instant whole, only in what the
	// application sent there; F gave it the mock only before the test began, its
	// stated view holding the value F saw; the recording made the mock before its
	// test's recorded begin, w.Rec.Began, so only keploy mock's client tests,
	// whose windows know each run's test begin) is read as a value no earlier
	// place is the source of and no moved place builds by an offset, and learned
	// as the plain read of the clock that reading gives, checked in its call's
	// window at every replay. That reading learns a read only where the call's
	// own window holds it in both runs (clientTestUnread, windowHolds); a read
	// plus an offset, or anything else it learns, is not taken. Two calls that
	// read one clock in one second in both runs are a coincidence keploy cannot
	// tell from a copy; a replay passes the later one's value only as a read made
	// in its own call's window, whichever second the start-up read. api-server's
	// TestAppCRUD: the pool's start-up sweep sent "expires_at <= now" in the
	// second the test's PAT PUT stamped lastUsedAt, in record and in its full
	// round.
	ofSentBefore := func(ln Learned, r, l Leaf, w *Window) Learned {
		from := ln.From
		if ln.Kind != KindVariable || from.sentBefore.IsZero() || w == nil || !from.sentBefore.Before(w.Rec.Began) {
			return ln
		}
		if own := leaf(r, l, w, skipBoth); own.Kind == KindClockRead {
			return own
		}
		return ln
	}
	// read is leaf under the run's rule (ofRun), the reading every word of a
	// text read alone in the call's window takes (wordRead), as the whole
	// value takes it below: a word an earlier test's call sent is the later
	// call's own read where a window of that call holds it so, and refused
	// where none does and the earlier call's learn step read it from the
	// clock, never left the noise of the text.
	read := func(r, l Leaf, w *Window, skip skipRule) Learned { return ofRun(leaf(r, l, w, skip), r, l, w) }
	for _, p := range drift {
		r, l := rec.Leaves[p], live.Leaves[p]
		curReading = callReading
		asidePlace, asideRule := "", ""
		if sources != nil && hasClients {
			if src, ok := sources(p); ok && src.Kind == SourceClock && declaredClockDropLeavesOK(r, l, src, w) {
				var clients []Earlier
				dropOffsetClients := !timeForm && len(Echoes(dc, r, resp)) > 0
				curReading, clients = getNoClient(dropOffsetClients)
				asidePlace = dc.clientSetAside(r, l, at, clients, w)
				if asidePlace != "" {
					asideRule = src.Rule
				}
			}
		}
		ln := leaf(r, l, w, 0)
		// A client test's own clock read made inside its call's window as
		// one word of a longer text (keploy mock's harness naming an app
		// "[E2E] stop-<UnixNano>", or "job <UnixNano> queued", by its own
		// clock, which keploy's launcher puts on the run's clock as it does
		// the application's), which that window learns as noise of that
		// word, is learned instead as a read of that word in its call's
		// window (wordRead: models.ClockOffset.Word), checked at every
		// replay, and the rest of the text is still compared. A text whose
		// changed word is no read of the clock in the window, or one more of
		// whose bytes changed, stays the noise the window learned.
		ln = clientWord(ln, w, read)
		// A read made before its call's window: in keploy mock's client
		// tests (the only calls whose window knows each run's test begin),
		// a value refused in its call's window is classified again in the
		// window from each run's test begin to the call (Window.sinceBegin:
		// an application that reads its clock once for a request and writes
		// it at a later call). Only a plain read of the clock it learns
		// there is taken (one instant whole in both runs, or a typed one),
		// checked at every replay from its test's begin
		// (models.SinceTestBegin); anything else it learns there (noise, a
		// variable, an echo, a read plus an offset) is not, and the refusal
		// stands: the wider window turns a refusal into a checked read,
		// never into noise.
		//
		// So does a text whose one changed word is such a read (sinceWord:
		// keploy mock's harness naming an app "[E2E] stop-<UnixNano>" by its
		// own clock, which keploy's launcher puts on the run's clock as it
		// does the application's), where the window from each run's test
		// begin learns the text as noise of that word alone: that word is
		// learned as a read since its test began (models.ClockOffset.Word),
		// checked at every replay, and the rest of the text is still
		// compared.
		if wb := w.sinceBegin(); ln.Kind == KindUnaccounted && wb != nil {
			if early := leaf(r, l, wb, 0); early.Kind == KindClockRead && early.Read != nil {
				early.Read.Since = models.SinceTestBegin
				ln = early
			} else if word, ok := sinceWord(early, wb, leaf); ok {
				ln = word
			}
		}
		// A read made before another goroutine's call: in keploy test's
		// server tests, a value refused in its call's window is classified
		// again in the window from where its test began in each run whose
		// span a call made after that begin starts (Window.fromTestBegin: a
		// queue's consumer beside the test's handler, served between the
		// handler's read and its call). Only a plain read of the clock it
		// learns there is taken, checked in its call's span at every replay,
		// which passes it from the test's begin too (CheckClockRead): here
		// the wider window turns a refusal into a checked read, never into
		// noise, a variable or a read plus an offset. Which words of a value
		// are the clock's is read in that window already, for every form of
		// the value (newDrift), so both windows' drifts read the same words
		// as data, and a part the call's window finds there the window from
		// the test's begin finds too: it learns no plain read for it. A text
		// whose changed words are all reads there is noise of those words,
		// as where no serve came between the read and its call. So is one
		// written in the text an encoded run decodes to (b64Pair reads that
		// text's clock words before decoding its runs), also where F served
		// a payload before the call whose view keploy cannot read: the
		// encoded run is read as its text is (plainRuns), so it is no word
		// such a payload may hold (unseenWhy, servedWhy), as that text
		// unencoded holds none.
		if wt := w.fromTestBegin(); ln.Kind == KindUnaccounted && wt != nil {
			if wide := leaf(r, l, wt, 0); wide.Kind == KindClockRead && wide.Read != nil {
				ln = wide
			}
		}
		// A copy of an earlier read of the clock that is a read in its own
		// call's window too: under the rule a copy follows its source
		// (follow), in keploy mock's client tests (the only calls whose
		// window knows each run's test begin), a value learned as a
		// variable of an earlier place (a copy of what the test's earlier
		// call sent, which held it in both runs) that, read as a value no
		// earlier place is the source of and no moved place builds by an
		// offset, is a read of the clock, or of the clock plus one constant
		// offset, that its call's window holds in one run and the window
		// since its test began holds in the other (Window.oneRunSinceBegin,
		// sinceTestBegin), is learned as that read since its test began
		// (models.SinceTestBegin), never as the variable. One run's own
		// window is enough: a full round that ran slower than the recording
		// (or faster) opens the call's window after a read the application
		// made several calls before, and the learning must not hang on how
		// fast the full round ran. Both explanations hold in the rounds, and
		// that read holds under both: the earlier place's read was made
		// after the test began too, and the application makes it again at
		// replay. Learned as a variable, a full round that made the two reads in one second
		// would bind the value to the earlier place, and one that made them
		// a second apart would learn a read, so a replay whose reads land a
		// second apart would miss, or not, by the full round's timing. The
		// offset rule is set aside in that reading as well: a copy that is
		// also an offset of a start-up stamp the application was given (the
		// rule below) holds as that read under all three explanations, and
		// read with the rule, it would stay the variable by the same
		// timing. A copy neither run's own window holds stays the variable
		// (the copy alone explains it), and so does anything else learned
		// as a value with no source (noise, an echo, a refusal). So does a whole copy of what an earlier
		// answer gave the application (Place.givenWhole: a dependency's
		// createdAt, or its expiresAt), which the application does not make
		// again: a replay serves that answer as recorded, so the copy then
		// holds the recorded stamp, which the variable passes and a read
		// since the test began refuses. A part of an answer held by chance
		// (a word of a login's cookie) and a copy of what the application
		// sent are no such place.
		if follow && ln.Kind == KindVariable && !ln.From.givenWhole {
			for _, ow := range w.oneRunSinceBegin() {
				if own, ok := sinceTestBegin(leaf(r, l, ow, skipBoth)); ok {
					ln = own
					break
				}
			}
		}
		// The run's variable, under the run's rule (ofRun); a start-up's
		// same-second read, under its rule (ofSentBefore).
		ln = ofSentBefore(ofRun(ln, r, l, w), r, l, w)
		// A value built by an offset on what the application was given that
		// is a read in its own call's window too: under the rule a copy
		// follows its source (follow), in keploy mock's client tests (the
		// only calls whose window knows each run's test begin), a value the
		// offset rule refuses (offset.go: an instant the recording gave the
		// application, and the one record's full round gave it in its place,
		// each that offset before the value) that, read without that rule,
		// is a read of the clock, or of the clock plus one constant offset,
		// its call's window holds in both runs (sinceTestBegin), is learned
		// as that read since its test began (models.SinceTestBegin), never
		// refused. Both explanations hold in the rounds (a start-up
		// recording's stamp, minutes before the test began, that record's
		// full round's start-up wrote as many minutes before its own), and
		// that read holds under both: a replay passes the value only inside
		// its test's span on the application's clock, whichever it was built
		// on. Refused, the test would be set aside for a place a replay can
		// check. Where the rule refused it (Learned.byOffset), the windows
		// the copy rule reads hold it too (Window.oneRunSinceBegin: one
		// run's own window, the other run's since its test began): a full
		// round slower than the recording opens the call's window after a
		// read the application made at the start of its handler, so the
		// learning does not hang on how fast the full round ran (api-
		// server's app.createdAt, read half a second and a second boundary
		// before its audit in record's full round). Those windows take a
		// plain read alone, as the window from each run's test begin does:
		// a read plus an offset there spans half a second and a second
		// boundary of offsets, which no replay could check tightly. A value
		// neither run's own window holds stays refused (the offset alone
		// explains it), and so does anything else the value reads as
		// without the rule (noise, another refusal, the clock plus an
		// offset in one run's own window alone).
		//
		// Read without the rule a copy follows its source (the HTTP
		// adapter's learn step: ClassifyArrived), only the offset rule's own
		// refusal (offsetHeld) and the refusal of an instant its call's
		// window shows no read of the clock in (unreadHeld) are read so,
		// while each is still the leaf's refusal: a value the windows above
		// hold as a read of the clock, or of the clock plus one constant
		// offset, is a time all the same (the 2026-11-11 ruling: a time
		// never blocks a test by default), and a replay holds it to its
		// test's span. One run's own window and the other's since its test
		// began (Window.oneRunSinceBegin) take a read plus an offset here
		// too, read as a replay that compares one reads it
		// (Window.ComparesOffsets): an application that stamps a record at
		// the start of its handler and builds its expiry on the stamp
		// (api-server's key records, a year or a day on), whose full round
		// ran the calls before the PUT across a second boundary, so that
		// only the window since the test began holds the stamp's second.
		// A read plus an offset there is learned with the offsets both
		// windows hold, which the true one lies in, and a replay checks it
		// from its test's begin. Any other refusal there stays, and so does
		// a value neither run's own window holds. The read keeps the
		// refusal it stands in for: the offset rule's (Learned.offsetRefused),
		// which a clock rule keploy.yml declares at the field decides instead
		// (DeclaredClockLearned), and either (Learned.strictRefusal), which
		// keploy.yml's mock.times: strict keeps (OffsetReadUnder).
		unread := !follow && unreadHeld(ln)
		if wb := w.sinceBegin(); (follow || offsetHeld(ln) || unread) && ln.Kind == KindUnaccounted && wb != nil {
			refused := ln
			if own, ok := sinceTestBegin(leaf(r, l, sinceRereadWindow(w, follow), skipOffset)); ok {
				ln = own
			} else if ln.byOffset || unread {
				for _, ow := range w.oneRunSinceBegin() {
					if own, ok := sinceTestBegin(leaf(r, l, ow, skipOffset)); ok && own.Kind == KindClockRead {
						ln = own
						break
					}
					if follow {
						continue
					}
					if own, ok := sinceTestBegin(leaf(r, l, ow.ComparesOffsets(), skipOffset)); ok && own.Kind == KindClockOffset {
						ln = own
						break
					}
				}
			}
			if !follow && ln.Kind != KindUnaccounted {
				if refused.byOffset {
					ln.offsetRefused = &refused
				}
				ln.strictRefusal = &refused
			}
		}
		// A client test's read of an instant whose zone after a space is
		// UTC's says where a keploy that did not read such a zone learned
		// it, a wall clock word of its date and time (withWallWord), so a
		// mock that holds that learning meets this one as the one read.
		if dc.clientTests {
			ln = withWallWord(ln)
		}
		if asidePlace != "" {
			ln = withClientAside(ln, asidePlace, asideRule)
		}
		out = append(out, ln)
	}
	return out
}

// clientSetAside reports the incoming client test request place among clients
// that held (r, l) and was set aside by a declared clock rule; "" where no
// client place matched (or where the plain call window already excluded
// clients from requestHolds).
func (dc *DriftCache) clientSetAside(r, l Leaf, at time.Time, clients []Earlier, w *Window) string {
	if len(clients) == 0 {
		return ""
	}
	if r.Type == Instant || l.Type == Instant {
		rt, okR := readTyped(r)
		lt, okL := readTyped(l)
		if !okR || !okL {
			return ""
		}
		recM, liveM := rt.moment(rt.res), lt.moment(lt.res)
		if from, ok := dc.instantServedFrom(r, recM, liveM, clients); ok {
			return clientAsidePlace(from)
		}
		if from, ok := dc.instantLeafFrom(r, recM, clients); ok {
			return clientAsidePlace(from)
		}
		if len(readOverClients(clients, w, []driftedInstant{{rec: recM, live: liveM}}, dc.zone)) > 0 {
			if mock, path, _ := dc.requestHoldsPlace([]moment{recM}, []moment{liveM}, clients); mock != "" {
				return mock + " " + path
			}
		}
		return ""
	}
	if r.Value == "" {
		return ""
	}
	v := dc.ofIn(r.Value, l.Value, w, at)
	if from, ok := appearedIn(dc, v, at, clients, nil, nil, &earlierHeld{}); ok {
		if from.Word == "" && !from.Whole && from.Claim == "" && from.UseSteps == "" && from.Path != "" {
			if idx := clientWordIndex(clients, from.Mock, from.Path, r.Value); idx >= 0 {
				from.Word = from.Path + "#" + strconv.Itoa(idx)
			}
		}
		return clientAsidePlace(from)
	}
	if len(readOverClients(clients, w, v.instants, dc.zone)) > 0 {
		if mock, path, _ := dc.requestHoldsPlace(lostMoments(v), v.liveMoments, clients); mock != "" {
			return mock + " " + path
		}
	}
	return ""
}

// withClientAside annotates ln (and any stored offsetRefused / strictRefusal)
// with the incoming client request place set aside under rule so every
// outcome (clock read, offset, variable, echo, noise, or refusal) names both.
func withClientAside(ln Learned, place, rule string) Learned {
	ln.clientAside, ln.clientRule = place, rule
	if ln.offsetRefused != nil {
		cp := withClientAside(*ln.offsetRefused, place, rule)
		ln.offsetRefused = &cp
	}
	if ln.strictRefusal != nil {
		cp := withClientAside(*ln.strictRefusal, place, rule)
		ln.strictRefusal = &cp
	}
	noteFor := func(s string) string {
		note := "set aside " + place
		if !strings.Contains(s, "keploy.yml's rule "+rule) {
			note += " under keploy.yml's rule " + rule
		}
		if s == "" {
			return note
		}
		return s + "; " + note
	}
	switch ln.Kind {
	case KindClockRead:
		if ln.Read != nil {
			cp := *ln.Read
			cp.Why = noteFor(cp.Why)
			ln.Read = &cp
		}
		ln.Why = noteFor(ln.Why)
	case KindClockOffset:
		if ln.Offset != nil {
			cp := *ln.Offset
			cp.Why = noteFor(cp.Why)
			ln.Offset = &cp
		}
		ln.Why = noteFor(ln.Why)
	default:
		if ln.sourceWhy != "" && ln.sourceWhy == ln.Why {
			ln.sourceWhy = noteFor(ln.sourceWhy)
		}
		if ln.unreadWhy != "" && ln.unreadWhy == ln.Why {
			ln.unreadWhy = noteFor(ln.unreadWhy)
		}
		ln.Why = noteFor(ln.Why)
	}
	return ln
}

// clockSourceWhy is why a value an earlier call of the run sent at from (the
// run's place, Place.Run: the test set's start-up's call, or an earlier
// test's), which that call's learn step learned as a plain read of the
// application's clock (Place.Clock), is refused in a later call that does not
// hold it as its own read of the clock. It names the earlier call and the
// place, never the value.
func clockSourceWhy(from Place) string {
	return "its recorded value was sent in " + placeAt(from) + ", " + RunCallWhose(from) + ", where keploy learned it as a read of the application's clock, and this call does not hold it as its own read of the clock. keploy cannot tell a copy of that read from a read of the clock made in the same second where keploy does not see it (a token the test's client holds, minted at that second, or a value this call made that second, which its answer echoes), so it follows neither. If the field is a time the application reads from its own clock, declare it noise in keploy.yml, and keploy stops comparing it"
}

// RunCallWhose says whose call the run's place from (Place.Run) is: the
// test set's start-up's, or an earlier test's, never the running test's.
func RunCallWhose(from Place) string {
	if from.InStartUp {
		return "the test set's start-up's call"
	}
	return "an earlier test's call"
}

// sinceRereadWindow is the window the offset rule's refusal is read again
// in without that rule: w under the rule a copy follows its source
// (follow), as before; otherwise w for a replay that compares a read of the
// clock plus a constant offset (Window.ComparesOffsets), which it does for
// a read checked from its test's begin (CheckClockRead, spanOf: the span
// from the running test's begin to the call), the only reading that re-read
// takes (sinceTestBegin).
func sinceRereadWindow(w *Window, follow bool) *Window {
	if follow {
		return w
	}
	return w.ComparesOffsets()
}

// OffsetReadUnder is ln as a learn step whose store says timeForm
// (integrations.TimeFormOf: the time default on) takes it: ln itself under the
// time default. Every other leaf is ln.
func OffsetReadUnder(ln Learned, timeForm bool) Learned {
	if timeForm || ln.strictRefusal == nil {
		return ln
	}
	return *ln.strictRefusal
}

// unreadHeld reports whether ln's refusal is still that of an instant its
// call's window shows no read of the clock in (Learned.unreadWhy): no later
// step refused it for another reason.
func unreadHeld(ln Learned) bool {
	return ln.unreadWhy != "" && ln.unreadWhy == ln.Why
}

// offsetHeld reports whether ln's refusal is still the offset rule's own
// (Learned.byOffset): the rule refused it, and no later step refused it for
// another reason, which makes its sourceWhy stale (not Why).
func offsetHeld(ln Learned) bool {
	return ln.byOffset && ln.sourceWhy != "" && ln.sourceWhy == ln.Why
}

// sinceTestBegin is ln, a value its own call's window holds as a read of the
// clock (KindClockRead) or as a read of the clock plus one constant offset
// in both runs (KindClockOffset: an expiry thirty days after the call's
// now), checked since its test began (models.SinceTestBegin): the reading
// the two rules a copy follows its source by learn a value as where another
// explanation holds in the rounds too (a copy of an earlier place, an
// offset of a given instant), which holds under both. ok is false for any
// other ln (noise, a variable, an echo, a refusal), which those rules leave
// as the first classification learned it.
func sinceTestBegin(ln Learned) (Learned, bool) {
	switch {
	case ln.Kind == KindClockRead && ln.Read != nil:
		ln.Read.Since = models.SinceTestBegin
	case ln.Kind == KindClockOffset && ln.Offset != nil:
		ln.Offset.Since = models.SinceTestBegin
	default:
		return ln, false
	}
	return ln, true
}

// sinceWord is wordRead of early in wb, a call's window from each run's
// test begin, the word's read checked from its test's begin
// (models.SinceTestBegin).
func sinceWord(early Learned, wb *Window, leaf func(r, l Leaf, w *Window, skip skipRule) Learned) (Learned, bool) {
	own, ok := wordRead(early, wb, leaf)
	if ok {
		own.Read.Since = models.SinceTestBegin
	}
	return own, ok
}

// wordRead is early, a text a window w learns as noise (no read of it
// whole: Read nil), learned instead as a read of the clock in w of the one
// word of it that changed (clockWordIn): the word, read alone in w by leaf
// as a value of its own (every rule of a value: its sources, its echo, a
// read plus an offset, the form and zone it is read in), is a plain read of
// the clock (KindClockRead), and the text around it is the same in both
// runs. The read carries where the word stands in the recorded text, with
// the length and SHA-256 of the text on each side of it, never the text
// (models.ClockOffset.Word), so a replay reads the word alone as the clock
// and compares the rest. ok is false for anything else (a text two words of
// which changed, one whose changed word is no read in w, or one leaf learns
// otherwise), which stays as w learned it: a word read turns noise into a
// checked read, and a refusal into one, never into noise.
func wordRead(early Learned, w *Window, leaf func(r, l Leaf, w *Window, skip skipRule) Learned) (Learned, bool) {
	if early.Kind != KindNoise || early.Read != nil {
		return early, false
	}
	r, l := early.Recorded, early.Live
	before, rw, lw, after, ok := clockWordIn(r.Value, l.Value, w)
	if !ok || before == "" && after == "" {
		return early, false
	}
	wr, wl := r, l
	wr.Value, wl.Value = rw, lw
	own := leaf(wr, wl, w, 0)
	if own.Kind != KindClockRead || own.Read == nil {
		return early, false
	}
	own.Recorded, own.Live = r, l
	own.Read.Word = models.ClockWordOf(r.Value, len(before), len(r.Value)-len(after))
	if own.Refuted == "" {
		own.Refuted = early.Refuted
	}
	return own, true
}

// rawUnread says why the classifier refuses raw: one of them was not read
// from its mock (Raw.Read: the zero Raw, or one built otherwise than by
// RawOf), so what it held cannot be told; "" when every one was.
func rawUnread(raw []Raw) string {
	for _, x := range raw {
		if x.isRead() {
			continue
		}
		if why := x.unreadWhy(); why != "" {
			return why
		}
		name := "a recording of the test"
		if x.mock != "" {
			name = x.mock
		}
		return "keploy could not read " + name + ", an earlier place of the call, from its mock (learn.RawOf), so it cannot tell whether what changed came from there: a fault of keploy's, which keploy reports rather than learn anything"
	}
	return ""
}

// echoedPart says where the call's recorded answer (resp) holds a word of
// what drifted value v changed (a word it lost, or one outside the longest
// common subsequences, recorded side; no part of a clock read the lead
// moved, or read in its call's window), in any declared form of the answer,
// in its case or folded; "" when nowhere. Every value is read so, whatever it
// looks like: the words of an instant's date and time are words like any
// other. An answer's leaf its protocol types as one instant has none.
func echoedPart(dc *DriftCache, v *valueDrift, resp []Leaf) string {
	for i := range readings {
		words := map[string]bool{}
		for t := range v.lost[i] {
			if !clockWord(t, true, v, v.clock) {
				words[t] = true
			}
		}
		for t := range v.movedRec[i] {
			if !allClock(t, true, v.clock) {
				words[t] = true
			}
		}
		if len(words) == 0 {
			continue
		}
		for _, a := range resp {
			if a.Value == "" || a.Type == Instant {
				// An answer's instant its protocol types has no words: one
				// that holds a moment of the value is an echo (Echoes).
				continue
			}
			toks := dc.rawTokens(a.Value)[i]
			for t := range words {
				if toks[t] || toks[strings.ToLower(t)] {
					return "a word of it comes back in the answer at " + a.Path + ", which keploy cannot answer with this run's value"
				}
			}
		}
	}
	return ""
}

// run is a part of a value that drifted between record and F: what the
// recording held there and what F saw there.
type run struct{ rec, live string }

// segment is a stretch of a value that is all word characters (letters and
// digits) or none.
type segment struct {
	text string
	word bool
}

// wordByte reports whether c continues a word of a value: an ASCII letter
// or digit, or any byte of a character beyond ASCII (an emoji, a CJK or
// Cyrillic word drifts as a word too).
func wordByte(c byte) bool { return isWord(c) || c >= 0x80 }

// idByte reports whether c continues an id of a value: a word byte, or '-'
// or '_', which ids of the URL-safe alphabets carry inside them (nanoid,
// base64url, token_urlsafe), so the same id splits into a different number
// of words run to run.
func idByte(c byte) bool { return wordByte(c) || c == '-' || c == '_' }

// segmentsBy are the stretches of s that are all bytes word says continue a
// word, or none.
func segmentsBy(s string, word func(byte) bool) []segment {
	return slices.Collect(segmentsOf(s, word))
}

// segmentsOf yields segmentsBy(s, word) in order, keeping none: a reader that
// takes each stretch once (tokensBy, wordsBy) builds no list of them. The
// list tokensBy built of each text it read was the replay agent's largest
// allocation: over half the bytes it allocated in a profile of
// api-server's tests.
func segmentsOf(s string, word func(byte) bool) iter.Seq[segment] {
	return func(yield func(segment) bool) {
		for i := 0; i < len(s); {
			w, j := word(s[i]), i+1
			for j < len(s) && word(s[j]) == w {
				j++
			}
			if !yield(segment{s[i:j], w}) {
				return
			}
			i = j
		}
	}
}

// runsBy are the parts of a drifted value that drifted (its runs):
// recorded and live read word by word (as word says), each maximal stretch
// of changed words that no unchanged word interrupts, with what separates
// them ("<uuid>" of "<uuid>.json", "00:41Z" of a clock reading, both ids of
// "a-<id>-b-<id>"). A recorded and a live value of different makes are one
// stretch: what lies between their common start and end, with the words it
// touches.
func runsBy(recorded, live string, word func(byte) bool) []run {
	r, l := segmentsBy(recorded, word), segmentsBy(live, word)
	aligned := len(r) == len(l) && len(r) > 0 && r[0].word == l[0].word
	if !aligned {
		p, q := 0, 0
		for p < len(recorded) && p < len(live) && recorded[p] == live[p] {
			p++
		}
		for q < len(recorded)-p && q < len(live)-p && recorded[len(recorded)-1-q] == live[len(live)-1-q] {
			q++
		}
		rs, re := widen(recorded, p, len(recorded)-q, word)
		ls, le := widen(live, p, len(live)-q, word)
		if !hasWord(recorded[rs:re]) || !hasWord(live[ls:le]) {
			return nil
		}
		return []run{{recorded[rs:re], live[ls:le]}}
	}
	var out []run
	from := -1 // the run's first changed word
	last := -1 // its last
	flush := func() {
		if from >= 0 {
			var rb, lb strings.Builder
			for i := from; i <= last; i++ {
				rb.WriteString(r[i].text)
				lb.WriteString(l[i].text)
			}
			out = append(out, run{rb.String(), lb.String()})
		}
		from, last = -1, -1
	}
	for i := range r {
		if !r[i].word {
			continue
		}
		if r[i].text == l[i].text {
			flush()
			continue
		}
		if from < 0 {
			from = i
		}
		last = i
	}
	flush()
	return out
}

// widen is [i, j) of s with the words it touches at either end.
func widen(s string, i, j int, word func(byte) bool) (int, int) {
	if i > j {
		i = j
	}
	for i > 0 && word(s[i-1]) {
		i--
	}
	for j < len(s) && word(s[j]) {
		j++
	}
	return i, j
}

func hasWord(s string) bool {
	for i := 0; i < len(s); i++ {
		if wordByte(s[i]) {
			return true
		}
	}
	return false
}

// wordPairsBy are the changed words of a run, as word reads them, recorded
// and live, when both sides of it hold as many words (nil otherwise).
func wordPairsBy(x run, word func(byte) bool) []run {
	r, l := segmentsBy(x.rec, word), segmentsBy(x.live, word)
	if len(r) != len(l) {
		return nil
	}
	var out []run
	for i := range r {
		if r[i].word && l[i].word && r[i].text != l[i].text {
			out = append(out, run{r[i].text, l[i].text})
		}
	}
	return out
}

// readings are the ways a value is read into words: ASCII letters and
// digits (an id inside text of another script, "订单A7K29Q已发货"), those and
// any character beyond ASCII (an emoji, a CJK or Cyrillic word), and ids
// with '-' and '_' inside them (nanoid, base64url, token_urlsafe).
var readings = []func(byte) bool{isWord, wordByte, idByte}

// pieces are the parts of a drifted value that drifted, each recorded and
// live: its runs and their changed words, in every reading.
func pieces(recorded, live string) []run {
	seen := map[run]bool{}
	var out []run
	add := func(x run) {
		if !seen[x] {
			seen[x] = true
			out = append(out, x)
		}
	}
	for _, word := range readings {
		for _, x := range runsBy(recorded, live, word) {
			add(x)
			for _, w := range wordPairsBy(x, word) {
				add(w)
			}
		}
	}
	return out
}

// maxMovedCells bounds the table movedWords compares two word lists in;
// beyond it every word between their common start and end has moved.
const maxMovedCells = 1 << 18

// movedWords are the words of rec and of live (a value's words, recorded and
// live, in order) that are no part of a longest common subsequence of the
// two: a word lost or gained, one held once more, and one of each pair held
// in another order. Words that kept their order stay, however much changed
// around them. Two longest subsequences are taken, ties broken each way, and
// a word outside either has moved, so of two words that swapped both have.
func movedWords(rec, live []string) (movedRec, movedLive []string) {
	p := 0
	for p < len(rec) && p < len(live) && rec[p] == live[p] {
		p++
	}
	q := 0
	for q < len(rec)-p && q < len(live)-p && rec[len(rec)-1-q] == live[len(live)-1-q] {
		q++
	}
	r, l := rec[p:len(rec)-q], live[p:len(live)-q]
	if len(r) == 0 || len(l) == 0 || len(r)*len(l) > maxMovedCells {
		return r, l
	}
	// lcs[i][j] is the length of a longest common subsequence of r[i:] and
	// l[j:].
	w := len(l) + 1
	lcs := make([]int32, (len(r)+1)*w)
	for i := len(r) - 1; i >= 0; i-- {
		for j := len(l) - 1; j >= 0; j-- {
			switch {
			case r[i] == l[j]:
				lcs[i*w+j] = lcs[(i+1)*w+j+1] + 1
			case lcs[(i+1)*w+j] >= lcs[i*w+j+1]:
				lcs[i*w+j] = lcs[(i+1)*w+j]
			default:
				lcs[i*w+j] = lcs[i*w+j+1]
			}
		}
	}
	keptR, keptL := make([]int, len(r)), make([]int, len(l))
	for _, skipRec := range []bool{true, false} {
		i, j := 0, 0
		for i < len(r) && j < len(l) {
			switch {
			case r[i] == l[j] && lcs[i*w+j] == lcs[(i+1)*w+j+1]+1:
				keptR[i]++
				keptL[j]++
				i, j = i+1, j+1
			case lcs[(i+1)*w+j] > lcs[i*w+j+1] || lcs[(i+1)*w+j] == lcs[i*w+j+1] && skipRec:
				i++
			default:
				j++
			}
		}
	}
	for i, k := range keptR {
		if k < 2 {
			movedRec = append(movedRec, r[i])
		}
	}
	for j, k := range keptL {
		if k < 2 {
			movedLive = append(movedLive, l[j])
		}
	}
	return movedRec, movedLive
}

// isClock reports whether a piece whose changed words are changed
// (changedWords) drifted only with F's clock: each of them is a part of a
// clock read that moved by the lead, in either value (cs), and one changed.
func isClock(changed [2][]string, cs ...clockSet) bool {
	for side, words := range changed {
		for _, w := range words {
			if !clockSide(w, side == 0, cs) {
				return false
			}
		}
	}
	return len(changed[0])+len(changed[1]) > 0
}

// changedWords are the ASCII words of p (what a value held when recorded,
// and in F) that the other side does not hold, recorded [0] and live [1]:
// what isClock reads of a piece, read once as its drift is built, never once
// per place it is compared with.
func changedWords(p run) (out [2][]string) {
	r, l := tokensBy(p.rec, isWord), tokensBy(p.live, isWord)
	for w := range r {
		if !l[w] {
			out[0] = append(out[0], w)
		}
	}
	for w := range l {
		if !r[w] {
			out[1] = append(out[1], w)
		}
	}
	// In order: the same piece's words are the same, read by any test.
	sort.Strings(out[0])
	sort.Strings(out[1])
	return out
}

// clockSide reports whether word w is a clock word of one of cs, on its
// recorded side or its live one.
func clockSide(w string, recorded bool, cs []clockSet) bool {
	for _, c := range cs {
		if recorded && c.rec[w] || !recorded && c.live[w] {
			return true
		}
	}
	return false
}

// tokensBy are the words of s as word reads it.
func tokensBy(s string, word func(byte) bool) map[string]bool {
	out := map[string]bool{}
	for seg := range segmentsOf(s, word) {
		if seg.word {
			out[seg.text] = true
		}
	}
	return out
}

// wordsBy are the words of s as word reads it, in order.
func wordsBy(s string, word func(byte) bool) []string {
	var out []string
	for seg := range segmentsOf(s, word) {
		if seg.word {
			out = append(out, seg.text)
		}
	}
	return out
}

// inOrder are words, a set of v's words (of its recorded value, or of what F
// saw in it: recorded), in the order they stand there: where each first
// stands as a word in the value, then in each of its other forms in turn
// (decoded, case-folded, encoded), and by text where two stand at one place
// or at none. Wherever the first word a search finds names a place or a
// reason, the words are searched in this order: one input, one reason.
func (v *valueDrift) inOrder(words map[string]bool, recorded bool) []string {
	out := make([]string, 0, len(words))
	for w := range words {
		out = append(out, w)
	}
	texts := []string{v.live}
	if recorded {
		texts[0] = v.rec
	}
	for _, f := range v.forms {
		if recorded {
			texts = append(texts, f[0])
		} else {
			texts = append(texts, f[1])
		}
	}
	pos := make(map[string]int, len(out))
	for _, w := range out {
		off := 0
		p := -1
		for _, t := range texts {
			if i := tokenIndex(t, w); i >= 0 {
				p = off + i
				break
			}
			off += len(t) + 1
		}
		if p < 0 {
			p = off
		}
		pos[w] = p
	}
	sort.Slice(out, func(i, j int) bool {
		if pos[out[i]] != pos[out[j]] {
			return pos[out[i]] < pos[out[j]]
		}
		return out[i] < out[j]
	})
	return out
}

// valueDrift is what one drifted value (rec, live) changed, read once per
// test: its clock reads the lead moved, the words each reading finds the
// recorded value lost and the live one gained (in every declared form), its
// pieces, and its decoded form.
type valueDrift struct {
	rec, live    string
	clock        clockSet
	lost, gained []map[string]bool // by reading
	// movedRec and movedLive are the words of what changed, recorded and
	// live, by reading, in every form: the words outside a longest common
	// subsequence of the recorded and the live words (movedWords). A word
	// held in another order, or once more, is one. One the
	// quoted-printable form moved, which the value holds as written on
	// that side, is one only where it moved as written (newDrift).
	movedRec, movedLive []map[string]bool
	pieces              []run
	// pieceWords are each piece's changed words (changedWords), by piece.
	pieceWords [][2][]string
	// idParts are the words of the finer readings (isWord, wordByte) the
	// value holds, recorded [0] and live [1], only inside ids (idByte
	// words) that changed whole: an id the other side does not hold, of
	// more than one word, none of which the other side holds in any
	// reading. Such an id was made or copied as one (insideAnotherID).
	// Each word maps to the other words of its ids.
	idParts         [2]map[string]map[string]bool
	decRec, decLive string
	decoded         bool
	// forms are the value in the declared forms: raw where it has escapes,
	// and formsOf.
	forms [][2]string
	// recTok and liveTok are every word of the value, recorded and live,
	// in every form, by reading.
	recTok, liveTok []map[string]bool
	// begun: the value was read in a call's window from each run's test
	// begin (Window.begun), where the word rule lets every word of its runs
	// go (clockChanged).
	begun bool
	// encodedRec is the text the recorded value's encoded runs decode to
	// (b64Pair), "" when none.
	encodedRec string
	// plainRuns are the words, as F saw them, of the value's encoded runs
	// that the word rule reads as it reads their text (plainRunsOf), nil
	// where none.
	plainRuns map[string]bool
	// unparsed says what of its drift the declared readings cannot read
	// (unparsed).
	unparsed string
	// wholes are the value whole, recorded, in each declared form.
	wholes map[string]bool
	// The value's instants (instants.go, readInstants): instants are those
	// of its forms that changed; recKeys and liveKeys the moments its forms
	// hold, recorded and live, and recMoments and liveMoments those moments
	// in each spelling, in the order they stand.
	instants                []driftedInstant
	recKeys, liveKeys       map[instantKey]bool
	recMoments, liveMoments []moment
}

// DriftCache keeps each value's drift for one test of the learn step: the
// earlier places of a test are read once, not once per request. It also says
// whose tests they are (ClientTests), which the classifier reads with it, and
// the zone the application writes a wall clock of no zone in. One test's
// caches share what they keep (driftState); each call reads it in the zone
// of the process that made the call where keploy read it (InZone).
type DriftCache struct {
	*driftState
	// clientTests: the test is one of keploy mock's client tests
	// (ClientTests), set as the tracker makes the cache and never after.
	clientTests bool
	// zone is the zone the application writes a wall clock of no zone in,
	// beside UTC (Tracker.SetAppZone, or the call's own process: InZone),
	// nil for UTC alone: a client test's window reads such a wall clock in
	// those two only (Window.holdsRead), and so does the clock rule of one
	// its protocol types (instantClock).
	zone *time.Location
	// zoneName is zone's name, as a learning that depends on it names it
	// (withAppZone; models.ZoneNameOf, read once as the tracker sets it);
	// zoneNoName: keploy could not read the zone by name (Go's own reading
	// of a TZ it cannot read, or the agent's own zone where it could not
	// read the call's process's), so no learning names it.
	zoneName   string
	zoneNoName bool
	// appClock: the tracker knows which clock the application reads
	// (Tracker.SetAppClock), set as the tracker makes the cache and as the
	// agent sets the clock. false (a cache made otherwise, NewDriftCache)
	// where keploy cannot tell: a call then has no window, and no replay can
	// check a read of the clock (Tracker.LiveSpan), so an instant only a
	// call's window could show a read is refused at learn (noAppClockWhy),
	// never learned as a read that only a replay refuses.
	appClock bool
	// held is the tracker's hold of the learn step (Tracker.SetLearnHeld),
	// read at each classification: while it is set every changed value is
	// refused (heldWhy). nil (a cache made otherwise, NewDriftCache): never
	// held.
	held *atomic.Bool
}

// heldWhy is why a changed value is not learned while the learn step is held
// (Tracker.SetLearnHeld).
const heldWhy = "keploy record's full round learns nothing while a test that keeps its recording from an earlier record is open (a test this record did not record anew): what this call changed is learned onto no recording, which the record would not keep. If the test fails on it, record that test in this run too"

// heldLearned is every changed leaf of drift refused as the learn step is
// held (heldWhy).
func heldLearned(drift []string, live, rec Shape) []Learned {
	out := make([]Learned, 0, len(drift))
	for _, p := range drift {
		out = append(out, Learned{Kind: KindUnaccounted, Recorded: rec.Leaves[p], Live: live.Leaves[p], Why: heldWhy})
	}
	return out
}

// driftState is what one test's DriftCaches keep, shared by each zone it
// is read in (DriftCache.InZone).
type driftState struct {
	mu sync.Mutex
	m  map[driftKey]*valueDrift
	// mockText is each mock as Classify reads it (RawOf: its text and its
	// answer's clock reads), by mock: the store's mocks are read once per
	// test, not once per request.
	mockText map[*models.Mock]Raw
	// readText is each mock so read with its answer read back (ReadRaw), by
	// mock: apart from mockText, which RawOf fills with a parked mock's
	// text without its answer.
	readText map[*models.Mock]Raw
	// text keeps, by text, what is derived of it: its other forms
	// (rawExtra), its words (rawTokens), the instants it holds (spansOf);
	// by payload (rawKey), its texts and words with its answer's clock
	// reads blanked (searched, searchedTokens). Within a fixed budget
	// (textCache); nil for a cache not made by NewDriftCache, which keeps
	// none.
	text *textCache
	// set keeps what is read of a recording's payload alone for the
	// tracker's running set (setDerived); nil for a cache no tracker made.
	set *setDerived
}

// InZone is dc read in z, the zone the process that made a call writes a
// wall clock of no zone in (ProcZone, as the agent read it from the
// process), sharing what dc keeps: a learning that depends on the
// application's zone names z's name where it has one. dc itself where z is
// not known (keploy could not read the process's zone): the agent's own,
// which no learning names (a process's zone keploy cannot read may be any).
func (dc *DriftCache) InZone(z ProcZone) *DriftCache {
	if dc == nil {
		return nil
	}
	if z.Loc == nil {
		if dc.zoneNoName {
			return dc
		}
		c := *dc
		c.zoneName, c.zoneNoName = "", true
		return &c
	}
	c := *dc
	c.zone, c.zoneName, c.zoneNoName = z.Loc, z.Name, z.Name == ""
	return &c
}

// ClientTests reports whether dc is of one of keploy mock's client tests
// (Tracker.SetClientTests): a test harness's (a Playwright or CLI test, any
// harness), which gives the application its inputs and hands keploy no
// request of its own. A value the harness gave the application may change
// between the recording and record's full round, and move by about F's lead
// (a slot a minute on), and no earlier place of keploy's holds it. So there
// the lead shows no read of the application's clock, and a changed instant
// of a value (in any declared layout, or a leaf its protocol types as one)
// is learned as noise, or as an echo, only where it lies, in both runs,
// within its call's window on the application's clock as the agent's clock
// hooks report it (Window): a read of that clock for the call. Otherwise it
// is refused (ClassifyIn), and the reason says so (given.go). A
// NewDriftCache is no client test's: keploy test's, whose test case's
// request the learn step reads (Earlier.Given).
func (dc *DriftCache) ClientTests() bool { return dc != nil && dc.clientTests }

// Zone is the zone, beside UTC, in which a client test's window, and the
// clock rule of a wall clock its protocol types, read a wall clock of no
// zone (Tracker.SetAppZone): nil for UTC alone.
func (dc *DriftCache) Zone() *time.Location {
	if dc == nil {
		return nil
	}
	return dc.zone
}

// ClockReads is ClockReads of the cache's test: none in one of keploy mock's
// client tests (ClientTests), where the lead shows no read of the
// application's clock, so a value a test harness gave the application that
// the lead moved carries no clock evidence onto the variable it binds
// (models.MockVariable.Clock): a replay never lets two such variables
// share one live value (models.ReadInOneSecond).
func (dc *DriftCache) ClockReads(recorded, live string) []models.ClockRead {
	if dc.ClientTests() {
		return nil
	}
	return ClockReads(recorded, live)
}

// InstantClockRead is InstantClockRead of the cache's test: in one of keploy
// mock's client tests (ClientTests) the lead shows no read of the
// application's clock, so only w can; a wall clock of no zone is read in the
// cache's zone too (Zone).
func (dc *DriftCache) InstantClockRead(rec, live Leaf, w *Window) bool {
	return instantClockRead(rec, live, w, !dc.ClientTests(), dc.Zone())
}

// everyCacheSet, set by the package's tests alone
// (KEPLOY_LEARN_SET_EVERY_CACHE), gives every NewDriftCache a set cache of
// its own (setDerived), as a tracker gives each test of a set, so that the
// package's rows, most of which read a cache no tracker made, run the set's
// paths too: a part of a recording the set keeps under another part's key,
// or hands back for another, fails their rows there. false in keploy
// itself.
var everyCacheSet bool

// NewDriftCache makes an empty cache.
func NewDriftCache() *DriftCache {
	dc := &DriftCache{driftState: &driftState{m: map[driftKey]*valueDrift{}, mockText: map[*models.Mock]Raw{}, readText: map[*models.Mock]Raw{}, text: newTextCache()}}
	if everyCacheSet {
		dc.set = newSetDerived()
	}
	return dc
}

// ReadRaw is RawOf(m, served) with m's answer read back first when the agent
// parked it on disk (models.Mock.HasSpilledResponse), m's text read once for
// the test (a nil cache reads it now). RawOf reads a parked mock as it is,
// without its answer, so a value its answer held reads as appearing nowhere.
// err is non-nil when the answer cannot be read back: what it held cannot be
// told, and nothing may be learned on the strength of its absence.
func (dc *DriftCache) ReadRaw(m *models.Mock, served bool) (Raw, error) {
	if dc == nil || !m.HasSpilledResponse() {
		if dc == nil {
			return ReadRaw(m, served)
		}
		return dc.RawOf(m, served), nil
	}
	dc.mu.Lock()
	r, ok := dc.readText[m]
	dc.mu.Unlock()
	if ok {
		r.served = served
		return r, nil
	}
	r, err := ReadRaw(m, served)
	if err != nil {
		return r, err
	}
	dc.mu.Lock()
	if dc.readText == nil {
		dc.readText = map[*models.Mock]Raw{}
	}
	dc.readText[m] = r
	dc.mu.Unlock()
	return r, nil
}

// ReadRaw is RawOf with m's answer read back first when the agent parked it
// on disk, on a copy (the pooled mock keeps it parked); err is why it cannot
// be read back.
func ReadRaw(m *models.Mock, served bool) (Raw, error) {
	if !m.HasSpilledResponse() {
		return RawOf(m, served), nil
	}
	full := m.ShallowCopy()
	if err := full.HydrateResponse(); err != nil {
		return Raw{mock: m.Name, at: m.Spec.ReqTimestampMock, answered: m.Spec.ResTimestampMock, served: served, call: callOf(m)}, err
	}
	return RawOf(full, served), nil
}

// RawOf is RawOf(m, served), m's text read once for the set where a
// tracker's set keeps payloads (keepsPayloads: a lazy Raw, LazyRawOf, whose
// payload the set's store keeps by recording), and once for the test
// otherwise (a nil cache reads it now). Each test reads the payloads of
// every recording before its calls, and reading one is a JSON encode and
// decode of the whole recording: read once per test, a set's tests read its
// recordings once each (api-server's suite: about half of the agent's CPU).
// A recording whose answer the agent parked on disk is read as it is, once
// per test: ReadRaw is what reads it back.
func (dc *DriftCache) RawOf(m *models.Mock, served bool) Raw {
	if dc == nil {
		return RawOf(m, served)
	}
	if dc.set != nil && !m.HasSpilledResponse() && dc.set.keepsPayloads() {
		return dc.LazyRawOf(m, served, withAnswer(m))
	}
	dc.mu.Lock()
	r, ok := dc.mockText[m]
	dc.mu.Unlock()
	if ok {
		r.served = served
		return r
	}
	r = RawOf(m, served)
	dc.mu.Lock()
	if dc.mockText == nil {
		dc.mockText = map[*models.Mock]Raw{}
	}
	dc.mockText[m] = r
	dc.mu.Unlock()
	return r
}

// rawTokens are every word of a text in every declared form, by reading,
// read once for the test where dc keeps it (textCache).
func (dc *DriftCache) rawTokens(text string) []map[string]bool {
	return derivedOfText(dc, textTokens, text, func(own string) []map[string]bool { return tokensOfForms(textForms(own)) }, tokensBytes)
}

// extraOf is what text is searched in besides itself: its other declared
// forms (textForms: decoded, case-folded, and the text its encoded runs
// decode to), one per line.
func extraOf(text string) string { return strings.Join(textForms(text)[1:], "\n") }

// rawExtra is extraOf(text), read once for the test where dc keeps it
// (textCache).
func (dc *DriftCache) rawExtra(text string) string {
	return derivedOfText(dc, textExtra, text, extraOf, stringBytes)
}

// driftKey is a drifted value, with the window of the call it is read in
// (Window.key) and the call's recorded instant (UnixNano, 0 for none).
type driftKey struct {
	run
	w    [7]int64
	call int64
	// zone is the zone the clock reads were read in (DriftCache.zone): a
	// test's caches share what they keep across the zones of its calls'
	// processes (InZone), and a value one zone reads as a clock read
	// another may not. The key holds it, so it is never another's.
	zone *time.Location
}

// of is what the drifted value (rec, live) changed, as an earlier place
// holds it: its clock reads read by the lead alone, bounded by no call.
func (dc *DriftCache) of(rec, live string) *valueDrift { return dc.ofIn(rec, live, nil, time.Time{}) }

// ofIn is what the drifted value (rec, live) changed, its clock reads read
// by the lead and in w, the window of the call that carries it (nil: by the
// lead alone), the call recorded at call (zero: not known), which bounds
// what the lead moved (clockAt).
func (dc *DriftCache) ofIn(rec, live string, w *Window, call time.Time) *valueDrift {
	var at int64
	if !call.IsZero() {
		at = call.UnixNano()
	}
	k := driftKey{run{rec, live}, w.key(), at, dc.zone}
	dc.mu.Lock()
	d, ok := dc.m[k]
	dc.mu.Unlock()
	if ok {
		return d
	}
	lead := !dc.clientTests
	if w == nil && at == 0 {
		// Bounded by no call: the same for every test of the set, and in
		// every zone (driftOf).
		d = dc.set.driftOf(rec, live, lead)
	} else {
		d = newDrift(rec, live, w, lead, call, dc.zone)
	}
	dc.mu.Lock()
	dc.m[k] = d
	dc.mu.Unlock()
	return d
}

// newDrift is what the drifted value (rec, live) changed (ofIn), read with
// the lead where lead holds, in w (nil: by the lead alone), the call
// recorded at call (zero: not known), in zone. It depends on these alone, and
// nothing changes it once built: the set's tests share one bounded by no call
// (driftOf).
func newDrift(rec, live string, w *Window, lead bool, call time.Time, zone *time.Location) *valueDrift {
	// In a server test, which words of a form of the value are the clock's
	// is read in the window from each run's test begin too
	// (Window.fromTestBegin), the span in which the replay's check passes a
	// read (CheckClockRead): another goroutine's call served between the
	// read and the call that carries it bounds no read of this one, so its
	// words are not read as data, decoded (b64Pair, which reads the text an
	// encoded run decodes to for clock words in this window too before
	// decoding it again, where both sides hold the value's instants at the
	// same depth) or searched as the parts of a payload (appearedIn,
	// unaccounted), which would decide by chance, by the read's digits and
	// by that serve, between noise of the word, a variable no call binds
	// and a refusal. Whether the value is a
	// read of the clock (reads, whole) stays its call's window's: whole, the
	// window from the test's begin turns a refusal into a plain read alone
	// (ClassifyIn).
	wt := w.fromTestBegin()
	clockWordsOf := func(a, b string) clockSet {
		c := clockAt(a, b, w, lead, call, zone)
		if wt != nil {
			o := clockAt(a, b, wt, lead, call, zone)
			for x := range o.rec {
				c.rec[x] = true
			}
			for x := range o.live {
				c.live[x] = true
			}
		}
		return c
	}
	d := &valueDrift{rec: rec, live: live, clock: clockWordsOf(rec, live), begun: w != nil && w.begun}
	d.decRec, d.decLive = unescaped(rec), unescaped(live)
	d.decoded = d.decRec != rec || d.decLive != live
	// A value with escapes is read raw and decoded: a '%' or '\' may be
	// literal ("%<ref>%" of a LIKE, a Windows path), and a decode that
	// mangles it must not hide the word it stands before.
	merge := func(c clockSet) {
		for w := range c.rec {
			d.clock.rec[w] = true
		}
		for w := range c.live {
			d.clock.live[w] = true
		}
	}
	var dclock clockSet
	if d.decoded {
		dclock = clockWordsOf(d.decRec, d.decLive)
		merge(dclock)
	}
	forms, checked, qp, encoded, encN, runs := formsOf(rec, live, d.decRec, d.decLive, d.clock, clockWordsOf)
	d.encodedRec = encoded[0]
	// The clock reads of every other form searched (the first is the
	// decoded value, read above).
	for _, f := range forms[1:] {
		merge(clockWordsOf(f[0], f[1]))
	}
	if d.decoded {
		forms = append([][2]string{{rec, live}}, forms...)
		qp[0], qp[1] = qp[0]+1, qp[1]+1
		d.clock.whole = d.clock.whole || dclock.whole
		// Read raw, a clock read's escapes are no words of their own: an
		// escape's remnant glued to a clock word is one ("3A41Z" of
		// "%3A41Z", "n2026" of "\n2026").
		escapeClock(rec, d.clock.rec)
		escapeClock(live, d.clock.live)
	}
	// A case-folded form reads the clock's words case-folded too.
	for w := range d.clock.rec {
		d.clock.rec[strings.ToLower(w)] = true
	}
	for w := range d.clock.live {
		d.clock.live[strings.ToLower(w)] = true
	}
	d.forms = forms
	// What the readings cannot read whole, in every form checked (formsOf;
	// never the raw one of a value with escapes, whose '%' and '\' are the
	// escapes). Text of a script keploy reads only whole that changed is
	// named where it stands: in the value's own text, else in an encoded
	// run's (the last encN forms checked) or in its escapes' text, which
	// the quoted-printable form's, where it is checked, is too (scriptWhy).
	ownScript := !sameStrings(nonASCIIRuns(rec), nonASCIIRuns(live))
	for i, f := range checked {
		script := scriptWhy
		switch {
		case ownScript:
		case i >= len(checked)-encN:
			script = encodedScriptWhy
		default:
			script = escapedScriptWhy
		}
		if why := unparsed(f[0], f[1], d.clock, w, script); why != "" {
			d.unparsed = why
			break
		}
	}
	// The value whole in each form (each line of its decoded text) that
	// drifted: the same value whole in another place, in any reading, is
	// followed. A line both sides hold (a JWT's header) did not drift.
	// A line of the quoted-printable form that the value holds as written
	// is a line only where it is one as written: that form reads an "=0A"
	// as a line break in one run where the other run's bytes spell none
	// ("t=1730546884,v1=0A41..." splits at "v1" in one run only), and so
	// cuts a line the value never holds, as it groups words (below). A
	// line only that form shows (an id an escape hid) is one.
	liveLines := map[string]bool{}
	for _, f := range forms {
		for _, w := range strings.Split(f[1], "\n") {
			liveLines[w] = true
		}
	}
	heldAsWritten := func(w string) bool {
		for _, f := range forms[:qp[0]] {
			if strings.Contains(f[0], w) {
				return true
			}
		}
		return false
	}
	for k, f := range forms {
		inQP := k >= qp[0] && k < qp[1]
		for _, w := range strings.Split(f[0], "\n") {
			if w != "" && !liveLines[w] && (!inQP || !heldAsWritten(w)) {
				if d.wholes == nil {
					d.wholes = map[string]bool{}
				}
				d.wholes[w] = true
			}
		}
	}
	for _, word := range readings {
		lost, gained := map[string]bool{}, map[string]bool{}
		recTok, liveTok := map[string]bool{}, map[string]bool{}
		// The words of the value as written (the forms before the
		// quoted-printable one: raw, decoded, case-folded), recorded and
		// live, where it has a quoted-printable form.
		var written [2]map[string]bool
		if qp[0] < qp[1] {
			written = [2]map[string]bool{{}, {}}
		}
		for k, f := range forms {
			r, l := tokensBy(f[0], word), tokensBy(f[1], word)
			for t := range r {
				recTok[t] = true
				if !l[t] {
					lost[t] = true
				}
				if k < qp[0] && written[0] != nil {
					written[0][t] = true
				}
			}
			for t := range l {
				liveTok[t] = true
				if !r[t] {
					gained[t] = true
				}
				if k < qp[0] && written[1] != nil {
					written[1][t] = true
				}
			}
		}
		d.lost, d.gained = append(d.lost, lost), append(d.gained, gained)
		d.recTok, d.liveTok = append(d.recTok, recTok), append(d.liveTok, liveTok)
		// A word the quoted-printable form moved that the value holds as
		// written on that side moved only where it moved as written: that
		// form reads an "=XX" as an escape in one run where the other
		// run's bytes spell none ("Signature=41ab..." reads
		// "SignatureAab..." in one run, "Signature=b1cd..." as written in
		// the other), and so groups a word with its neighbour in one run
		// only, a word that stands at its place in both. A word only that
		// form shows (an id an escape hid, "A7K29Q" of "=23A7K29Q") moved
		// where it says.
		movedRec, movedLive := map[string]bool{}, map[string]bool{}
		for k, f := range forms {
			inQP := k >= qp[0] && k < qp[1]
			mr, ml := movedWords(wordsBy(f[0], word), wordsBy(f[1], word))
			for _, t := range mr {
				if !inQP || !written[0][t] {
					movedRec[t] = true
				}
			}
			for _, t := range ml {
				if !inQP || !written[1][t] {
					movedLive[t] = true
				}
			}
		}
		d.movedRec, d.movedLive = append(d.movedRec, movedRec), append(d.movedLive, movedLive)
	}
	d.plainRuns = d.plainRunsOf(forms, runs, encoded[1])
	d.readIDParts(forms)
	// Pieces of the value in every form.
	for _, f := range forms {
		d.pieces = append(d.pieces, pieces(f[0], f[1])...)
	}
	for _, p := range d.pieces {
		d.pieceWords = append(d.pieceWords, changedWords(p))
	}
	d.pruneRandomTokenSubWords()
	// Its instants (instants.go).
	d.readInstants()
	return d
}

// clockWord reports whether token t, which value d lost (recorded) or
// gained, changed only with F's clock: every ASCII word of it the other side
// of d does not hold is a clock word of one of cs (a token whose words the
// other side all holds is only regrouped: nothing new).
func clockWord(t string, recorded bool, d *valueDrift, cs ...clockSet) bool {
	// The other side's ASCII words in every form (readings[0] is isWord).
	other := d.liveTok[0]
	if !recorded {
		other = d.recTok[0]
	}
	ws := tokensBy(t, isWord)
	if len(ws) == 0 {
		// No word of a clock read: never one.
		return false
	}
	for w := range ws {
		if !other[w] && !clockSide(w, recorded, cs) {
			return false
		}
	}
	return true
}

// unescaped is s with its percent-escapes decoded and its backslash escapes
// read: "\uXXXX" (and an escaped surrogate pair) as the character it names,
// "\\" as "\", "\/" as the "/" it escapes (a JSON writer's escape of a
// URL's or a base64 text's '/'), and the others of a JSON string ("\n",
// "\t", "\"") as a space, a separator: a value right after one
// ("uploads%2F<id>", "\n<id>") is a word of its own there.
//
// It scans by hand (every text form of every value read goes through it,
// most of them holding no escape at all); unescapedByPattern in the tests is
// the regular-expression reading it must agree with on every text.
func unescaped(s string) string {
	t, _ := unescapedBy(s, false)
	return t
}

// unescapedAt is unescaped(s) and, for each place j of it (0 to its
// length), the place in s where the text before j ends: s[:at[j]] reads as
// its first j bytes, and s[at[j]:at[k]] as those from j to k; -1 where j
// falls inside what an escape reads as (between two bytes of a character
// "\u00e9" names), at any pass. It costs a pass over s for each pass of
// unescaped, however many places are looked up.
func unescapedAt(s string) (string, []int) {
	return unescapedBy(s, true)
}

// unescapedBy is unescaped(s), and its places (unescapedAt) where track is
// set (else nil).
func unescapedBy(s string, track bool) (string, []int) {
	var at []int
	if track {
		// Guard against int overflow in len(s)+1 before allocating (CodeQL
		// go/allocation-size-overflow); strings beyond 64 MiB fall back to
		// overflow-safe append.
		const maxUnescapeTrackPrealloc = 1 << 26
		if len(s) <= maxUnescapeTrackPrealloc {
			at = make([]int, len(s)+1)
			for i := range at {
				at[i] = i
			}
		} else {
			for i := 0; i <= len(s); i++ {
				at = append(at, i)
			}
		}
	}
	// Each escape on its own (a stray '%' leaves the others to decode), and
	// again while that changes anything, a few times at most (a value
	// encoded inside a value encoded again: "%252F", "\\\\n"). Every escape
	// read is shorter than its text, so a pass that reads one changes s.
	for i := 0; i < 4; i++ {
		d := s
		for step := range 3 {
			// Called directly on a value of this frame: a text with no
			// escape costs no allocation.
			e := escapes{s: d, track: track}
			switch step {
			case 0:
				percentsDecoded(&e)
			case 1:
				surrogatesRead(&e)
			default:
				backslashesRead(&e)
			}
			var pos []int
			d, pos = e.text()
			// What this step read is placed in s by where its text
			// stands in what the steps before it gave.
			if pos != nil {
				for j, k := range pos {
					if k >= 0 {
						pos[j] = at[k]
					}
				}
				at = pos
			}
		}
		if d == s {
			break
		}
		s = d
	}
	return s, at
}

// escapes is a text built from s with some of its escapes read, left to
// right, none overlapping: b holds it from where something was first read
// (nil: none was, the text is s), last is where in s what is not yet
// copied starts, and where track is set pos[j] is where in s byte j of the
// text starts (-1 for each byte but the first of what an escape reads as).
type escapes struct {
	s     string
	b     []byte
	last  int
	track bool
	pos   []int
}

// readByte writes c, what the escape of n bytes at i of s reads as.
func (e *escapes) readByte(i, n int, c byte) {
	k := e.begin(i)
	e.b = append(e.b, c)
	e.read(i, n, k)
}

// readRune writes r, what the escape of n bytes at i of s reads as, in
// UTF-8 (the replacement character where r is none).
func (e *escapes) readRune(i, n int, r rune) {
	k := e.begin(i)
	e.b = utf8.AppendRune(e.b, r)
	e.read(i, n, k)
}

// begin copies s as it is up to i, where an escape starts, and is where
// in the text what it reads as starts.
func (e *escapes) begin(i int) int {
	if e.b == nil {
		e.b = make([]byte, 0, len(e.s))
	}
	e.copyTo(i)
	return len(e.b)
}

// read places what the escape of n bytes at i reads as, written from k of
// the text on: its first byte at i, the others nowhere (-1).
func (e *escapes) read(i, n, k int) {
	if e.track {
		e.pos = append(e.pos, i)
		for range len(e.b) - k - 1 {
			e.pos = append(e.pos, -1)
		}
	}
	e.last = i + n
}

// copyTo copies s as it is up to i.
func (e *escapes) copyTo(i int) {
	if e.track {
		for k := e.last; k < i; k++ {
			e.pos = append(e.pos, k)
		}
	}
	e.b = append(e.b, e.s[e.last:i]...)
}

// text is the text built and, where track is set and something was read,
// its places in s (pos, and len(s) for its end); s itself and nil where
// nothing was read.
func (e *escapes) text() (string, []int) {
	if e.b == nil {
		return e.s, nil
	}
	e.copyTo(len(e.s))
	if e.track {
		e.pos = append(e.pos, len(e.s))
	}
	return string(e.b), e.pos
}

// percentsDecoded reads each "%XX" (two hex digits, either case) of e.s as
// the byte it names, left to right, none overlapping.
func percentsDecoded(e *escapes) {
	s := e.s
	for i := 0; ; {
		j := strings.IndexByte(s[i:], '%')
		if j < 0 {
			break
		}
		i += j
		if !hexAt(s, i+1, 2) {
			i++
			continue
		}
		e.readByte(i, 3, byte(hexValue(s[i+1:i+3])))
		i += 3
	}
}

// surrogatesRead reads each high and low surrogate of e.s escaped as two
// \uXXXX ("😀") as the one character beyond the basic plane they
// name (an emoji), left to right, none overlapping.
func surrogatesRead(e *escapes) {
	s := e.s
	for i := 0; ; {
		j := strings.IndexByte(s[i:], '\\')
		if j < 0 {
			break
		}
		i += j
		if !escapedSurrogatePairAt(s, i) {
			i++
			continue
		}
		// Four hex digits each: 16 bits.
		e.readRune(i, 12, utf16.DecodeRune(rune(hexValue(s[i+2:i+6])), rune(hexValue(s[i+8:i+12]))))
		i += 12
	}
}

// escapedSurrogatePairAt reports whether s holds at i a high surrogate
// escaped as \uXXXX (D800-DBFF) and right after it a low one (DC00-DFFF).
func escapedSurrogatePairAt(s string, i int) bool {
	if i+12 > len(s) || s[i+6] != '\\' {
		return false
	}
	return s[i] == '\\' && s[i+1] == 'u' && s[i+2]|0x20 == 'd' && strings.IndexByte("89abAB", s[i+3]) >= 0 && hexAt(s, i+4, 2) &&
		s[i+7] == 'u' && s[i+8]|0x20 == 'd' && strings.IndexByte("cdefCDEF", s[i+9]) >= 0 && hexAt(s, i+10, 2)
}

// backslashesRead reads each backslash escape of a JSON string in e.s, left
// to right, none overlapping: "\uXXXX" as the character it names (a JSON
// writer's escape of what is beyond ASCII; a lone surrogate names none: the
// replacement character), "\\" as "\", "\/" as "/", and "\n", "\r",
// "\t", "\b", "\f" and "\"" as a space.
func backslashesRead(e *escapes) {
	s := e.s
	for i := 0; ; {
		j := strings.IndexByte(s[i:], '\\')
		if j < 0 || i+j+1 >= len(s) {
			break
		}
		i += j
		var r rune
		n := 2
		switch c := s[i+1]; {
		case c == 'u' && hexAt(s, i+2, 4):
			// Four hex digits: 16 bits.
			r, n = rune(hexValue(s[i+2:i+6])), 6
		case c == '\\' || c == '/':
			r = rune(c)
		case strings.IndexByte(`nrtbf"`, c) >= 0:
			r = ' '
		default:
			i++
			continue
		}
		e.readRune(i, n, r)
		i += n
	}
}

// hexValue is the number the hex digits h (either case, checked by the
// caller with hexAt) write.
func hexValue(h string) uint32 {
	var v uint32
	for i := 0; i < len(h); i++ {
		c := h[i]
		switch {
		case c <= '9':
			c -= '0'
		default:
			c = (c | 0x20) - 'a' + 10
		}
		v = v<<4 | uint32(c)
	}
	return v
}

// sources reports whether the earlier place e (what F saw drift there) is
// where the drifted value v came from, whole or in part (whole: the earlier
// place held v's recorded value whole, the recorded value appeared there:
// design v14 §7.2 step 6; a whole repeated clock value is followed too, not
// learned as noise). A part counts where the two drifted together
// (co-drift), recorded and live alike, however short:
//
//   - in one reading of the values or of their percent- and
//     backslash-decoded forms, the two both lost a word and both gained a
//     word, wherever they sit and whatever else changed around them
//     ("<id>" of "<id>.json", of "doc:<id>", of "uploads%2F<id>"; "<trace>"
//     of "<trace>:<span1>" and "<trace>:<span2>"; a ref next to a fresh
//     base64 signature in two callback URLs);
//   - or a piece of one (a run or a changed word) is a token of the other
//     where the other drifted: its recorded text in the recorded value and
//     its live text in the live one, neither in the other side.
//
// What drifted only because F's clock runs FullRoundLead past the recording
// is no part: a word that is a part of a clock read that moved by exactly
// the lead, in either value (two clock reads of one second in other
// precisions or forms share their minute and second; two UUID v7s of one
// minute share their time group). Every other shared changed word is a value
// that flowed.
func sources(e, v *valueDrift) (found, whole bool) {
	return sourcesBy(e, v, false)
}

// sourcesBy is sources, where gave says e is a value the test gave keploy
// (Earlier.Gave): a source only by its text, whole or as a part, never by a
// moment it names (holdsMomentOf), which a read of the application's own
// clock in the same second names by coincidence. Its exact text inside v,
// recorded and live, glued to letters or digits too, is a part however it
// moved (gaveDrifted): the test chose it, so its moving by the lead (a nonce
// of the test's clock, which F runs as the application's) makes it no read
// of the application's clock. A fraction of one of v's instants is no part
// ("14" of "11:14:17"): a short given beside the application's clock read
// names no value that flowed.
func sourcesBy(e, v *valueDrift, gave bool) (found, whole bool) {
	if e.rec == v.rec {
		return true, true
	}
	// The same value whole in another reading (decoded, a base64 run's
	// text): it flowed, and cannot be bound there.
	for w := range v.wholes {
		if e.wholes[w] {
			return true, false
		}
	}
	// A whole clock read standing whole in the other's base64 text (a
	// JWT's iat): a whole repeated value, as in a payload.
	if e.clock.whole && v.b64Holds(e) || v.clock.whole && e.b64Holds(v) {
		return true, false
	}
	drifted := func(p run, rec, live string) bool {
		return ContainsToken(rec, p.rec) && ContainsToken(live, p.live) && !ContainsToken(live, p.rec) && !ContainsToken(rec, p.live)
	}
	if gave && (gaveDrifted(e.rec, e.live, v.rec, v.live) || v.decoded && gaveDrifted(e.rec, e.live, v.decRec, v.decLive)) {
		return true, false
	}
	// v drifted with e also where e held a moment of v's that changed both
	// ways, in any layout (instants.go, rule 1), or v's text whole, recorded
	// and live; its words co-drift below as any value's do. This only finds
	// more. A clock read the lead moved, or read in its call's window, in
	// either is no part, as its words are none below: two clock reads of one
	// moment drift alike whatever made them.
	if !v.clock.whole && !e.clock.whole {
		whole := run{v.rec, v.live}
		if !gave && e.holdsMomentOf(v) || drifted(whole, e.rec, e.live) || v.decoded && drifted(run{v.decRec, v.decLive}, e.rec, e.live) || e.decoded && drifted(whole, e.decRec, e.decLive) {
			return true, false
		}
	}
	for i := range readings {
		lost, gained := false, false
		for t := range v.lost[i] {
			if e.lost[i][t] && !clockWord(t, true, v, v.clock, e.clock) {
				lost = true
				break
			}
		}
		for t := range v.gained[i] {
			if e.gained[i][t] && !clockWord(t, false, v, v.clock, e.clock) {
				gained = true
				break
			}
		}
		if lost && gained {
			return true, false
		}
	}
	for i, p := range v.pieces {
		if !isClock(v.pieceWords[i], v.clock, e.clock) && (drifted(p, e.rec, e.live) || e.decoded && drifted(p, e.decRec, e.decLive)) {
			return true, false
		}
	}
	for i, p := range e.pieces {
		if !isClock(e.pieceWords[i], e.clock, v.clock) && (drifted(p, v.rec, v.live) || v.decoded && drifted(p, v.decRec, v.decLive)) {
			return true, false
		}
	}
	return false, false
}

// gaveDrifted reports whether a value the test gave (rec as recorded, live
// as it gave it in record's full round, never the same: appearedIn skips a
// given that did not move) drifted inside a value (vRec as recorded, vLive
// as F saw it): its recorded text in vRec and its live text in vLive
// (gaveIn). Either text also on the other side ("<live>,<rec>", a short
// given's chance match) still makes the value a part of the given: refused,
// naming it, a red that is safe, never a value learned unchecked.
func gaveDrifted(rec, live, vRec, vLive string) bool {
	return gaveIn(vRec, rec) && gaveIn(vLive, live)
}

// gaveIn reports whether s holds g, a value the test gave, by its exact text
// at any position, glued to letters or digits or between words, where it
// cuts none of s's instants (instantSpans): each instant of s it overlaps,
// it holds whole. The whole of an instant it can be ("<unix s>" of
// "rep-<unix s>"), never a fraction of one.
func gaveIn(s, g string) bool {
	if g == "" {
		return false
	}
	var spans []instant
	read := false
	for i := 0; i <= len(s)-len(g); {
		j := strings.Index(s[i:], g)
		if j < 0 {
			return false
		}
		start := i + j
		if !read {
			spans, read = instantSpans(s), true
		}
		if !cutsInstant(spans, start, start+len(g)) {
			return true
		}
		i = start + 1
	}
	return false
}

// cutsInstant reports whether the text [start, end) holds a fraction of one
// of spans: it overlaps the instant and does not hold it whole.
func cutsInstant(spans []instant, start, end int) bool {
	for _, sp := range spans {
		if sp.start < end && start < sp.end && (start > sp.start || end < sp.end) {
			return true
		}
	}
	return false
}

// appeared is the earlier place of the test's recording the drifted value
// (recorded, now) came from: a leaf of an HTTP mock F served before (every
// one of them came earlier in the test) that F saw drift (sources), else a
// raw mock served before or recorded before at (of which F saw no live
// value).
func appeared(dc *DriftCache, recorded, now string, at time.Time, served []Earlier, raw []Raw) (Place, bool) {
	return appearedIn(dc, dc.of(recorded, now), at, served, raw, nil, nil)
}

// appearedIn is appeared of the drifted value v, read in its call's window.
//
// Under the rule a copy follows its source (fol non-nil: record's full
// round, ClassifyFollowing), a raw mock F served unchanged (Raw.AsRecorded)
// whose payload holds a word of the recorded value (the value whole, or a
// word of what it lost), but not the value F saw, is no place the value
// came from: F sent and gave the application that payload as recorded
// (Raw.ServedAsRecorded), and the value moved, while a copy moves with its
// source. The search goes on past it (fol.refuted names the first such
// place, which a value learned as noise names: follows.refute); the word
// rule then reads its words as the rule reads every word both runs gave
// (follows.excusedRaw, followed). A place F did not serve, or served
// changed, or whose payload holds the value F saw too, stays where the
// value came from. A leaf F served as recorded (Seen.Live) is no place
// either way: it did not drift.
// A leaf that held the recorded value whole is the value's source only where
// it held the value F saw too: one F saw hold another value is set aside the
// same way, and named so (follows.refuteSeen). A value the test gave keploy
// (Earlier.Gave) is a place by its text alone, whole or as a part
// (sourcesBy), and read by no later rule: never set aside by what record's
// full round sent where it stands (refuteSeen), so a call that carried the
// given whole when recorded and another value in the full round stays the
// given's, refused naming it, never learned as noise.
func appearedIn(dc *DriftCache, v *valueDrift, at time.Time, served []Earlier, raw []Raw, fol *follows, eh *earlierHeld) (Place, bool) {
	return appearedInWith(dc, v, at, served, raw, fol, eh, fol != nil)
}

func appearedInWith(dc *DriftCache, v *valueDrift, at time.Time, served []Earlier, raw []Raw, fol *follows, eh *earlierHeld, skipShort bool) (Place, bool) {
	recorded := v.rec
	// The place is where the value was sent whole, not where it was answered or
	// sent inside a longer value (a variable is bound where the application sent
	// it, whole): the test's own call that sent it first, else the run's where a
	// plan binds it (callBinds); then a client test's request that sent it whole;
	// then a call that sent it whole where no plan binds it (the pool's; then a
	// call inside a longer value, the test's own first, else the run's, else
	// another's; an answer that gave it only when no call sent it. Earliest
	// within each. A client test's request whose JWT claim holds the value
	// (Place.Claim) is a place to bind it, ranked after a call that sent it whole
	// where a plan binds it and before the test's request that sent it whole
	// (clientWholeRank), so before a call no plan binds at (one that sent it
	// whole where none binds it, or inside a longer value: an auth check, a
	// forwarded token): such a call never hides the claim. A client test's
	// request that held the one word the value changed by (Place.Word) is a place
	// to bind that word, ranked after the test's request that sent the value
	// whole and before such a call, for the same reason. A bindable source that
	// sent a single token whole inside this leaf (Place.UseSteps, every
	// surrounding byte identical) ranks next (own call, then run call, then
	// client request), before unbindable places. rank scales placeRank by 8 so
	// every sub-rank lies between.
	var best Place
	rank := 8 * noPlaceRank
	for _, e := range served {
		for _, s := range e.Seen {
			// A place F saw hold its recorded value did not drift: the
			// value there is the same every run, and a value that drifted
			// here did not come from it.
			if s.Live == s.Leaf.Value {
				continue
			}
			var ok, whole bool
			switch {
			case e.Gave:
				// A value the test gave: whole, or a part of its text only.
				ok, whole = sourcesBy(dc.of(s.Leaf.Value, s.Live), v, true)
			case s.Leaf.Type == Instant:
				// An instant its protocol types has no words: what v drifted
				// with there is its moments (dc.instantSource).
				ok, whole = dc.instantSource(s, v), s.Leaf.Value == recorded
			default:
				ok, whole = sources(dc.of(s.Leaf.Value, s.Live), v)
			}
			if !ok || !e.Gave && fol.refuteSeen(e, s, whole, v) {
				continue
			}
			pr := placeRank(e, s, whole)
			p, r := seenPlace(e, s, whole), 8*pr
			if !whole && pr < noPlaceRank {
				if p.Claim = claimAt(p, s.Leaf.Value, s.Live, recorded, v.live); p.Claim != "" {
					r = 8*clientWholeRank - 2
				} else if p.Word = wordBindAt(p, s.Leaf.Value, s.Live, recorded, v.live); p.Word != "" {
					r = 8*clientWholeRank + 2
				} else if !s.SubLeaf && !s.Used && p.Var != "" && ((p.Side == Request && !p.Given && p.CallBinds()) || (p.Client && p.Side == Request && !p.Gave)) {
					ur := 8*clientWholeRank + 5
					switch {
					case p.Own && p.Side == Request && !p.Given:
						ur = 8*clientWholeRank + 3
					case p.Run && p.Side == Request && !p.Given:
						ur = 8*clientWholeRank + 4
					}
					if ur < rank {
						if steps, ok := useTokenSteps(recorded, v.live, s.Leaf.Value, s.Live); ok {
							p.UseSteps = steps
							r = ur
						}
					}
				}
			}
			if r < rank {
				best, rank = p, r
				// A leaf its protocol types as one instant, its instant whole
				// in the value's own layout (a findAndModify's createdAt
				// copied as epoch seconds): a whole copy too.
				if s.Leaf.Type == Instant && !whole {
					best.givenWhole = s.Side == Response && dc.instantWhole(s.Leaf, recorded)
				}
			}
			if rank == 0 {
				return best, true
			}
		}
	}
	if rank < 8*noPlaceRank {
		return best, true
	}
	// No other rule reads a value the test gave (classifyRead).
	served = withoutGave(served)
	// The echo (instants.go): where an earlier place holds the moment F saw
	// in v (a pick from served data, by its clock), a place that holds the
	// moment v was recorded with is where it came from, before any lead or
	// window excuses a word of it. An exchange F served leaf by leaf first,
	// then a raw mock (below).
	echoed := dc.echoedIn(v, at, served, raw, eh)
	if from, ok := dc.echoServed(echoed, recorded, v.live, served); ok {
		from.liveAt = dc.heldAt(echoed, at, served, raw)
		return from, true
	}
	// Of a mock with no live view, F cannot tell whether a place drifted:
	// the recorded value, or what of it drifted (a changed word, a piece),
	// counts as a token of its payload (a token stored in a row before it
	// went out in "Bearer <token>"), but for what drifted with F's clock. A
	// whole clock read the lead moved counts only where it stands whole
	// there (a payload holding it with more precision, a zone or a date
	// around it holds a clock read of its own form, which is noise). It errs
	// to refusing.
	//
	// Instants (instants.go): a payload is searched with a protocol-phase
	// answer's own clock reads blanked (rule 2), but where the payloads hold
	// the instant F saw too (echoedInstants). Every value is searched whole
	// and by its words and pieces, whatever it looks like: only a clock read
	// its call's window or the lead shows (clockIn), a provenance, is none.
	//
	// The words are searched in the order they stand in the value (inOrder),
	// never in a set's: the first one found names the place and the reason.
	var searched []string
	if !v.clock.whole {
		searched = append(searched, recorded)
	}
	for i := range readings {
		for _, t := range v.inOrder(v.lost[i], true) {
			if t != recorded && !clockWord(t, true, v, v.clock) {
				searched = append(searched, t)
			}
		}
	}
	for i, p := range v.pieces {
		if p.rec != recorded && !isClock(v.pieceWords[i], v.clock) {
			searched = append(searched, p.rec)
		}
	}
	keep := dc.stampsEchoed(v, served, raw)
	// What a payload must hold for the search to find a value in it
	// (mayHold): each value's runs of letters and digits. A payload whose
	// words (searchWords, read once for the set) hold no searched value's
	// runs is not read: the search finds nothing there.
	runs := make([][]string, len(searched))
	for i, w := range searched {
		runs[i] = wordsBy(w, isWord)
	}
	var wholeRuns, decRuns []string
	if v.clock.whole {
		wholeRuns = wordsBy(recorded, isWord)
		if v.decoded {
			decRuns = wordsBy(v.decRec, isWord)
		}
	}
	// A payload that holds only a part of the value (a word, a piece, or a
	// decoded or case-folded form of one, a start-up's word included) is its
	// place only where no later payload holds the value whole (a whole
	// clock read, its decoded text, or the value as one token), or the
	// moment it was recorded with (echoRaw): a short word stands in an
	// opaque payload by chance (a stamp's digits decode to a word a start-up
	// look-up's JSON holds), while the value whole stands where the
	// application sent it, in whichever payload that is. Where none does,
	// the earliest part stands. The search past a part sets later places
	// aside as it would with no part found (fol.refute). A variable found
	// here never reads what it set aside; a re-read that takes no source
	// (skipSource) does, and only refuses more for it (follows.followed,
	// Learned.Bindable), never less.
	var part Place
	var parted bool
	for _, x := range raw {
		if !x.earlierThan(at) {
			continue
		}
		atCall := x.at.Equal(at)
		if from, ok := dc.echoRaw(x, echoed); ok {
			from.AtCall, from.noTime, from.unserved = atCall, x.noTime, !x.served
			from.startUp = x.swapHolds(x.payload().text, raw, func(own string) bool { return dc.holdsRecorded(own, echoed) })
			from.liveAt = dc.heldAt(echoed, at, served, raw)
			return from, true
		}
		if words, ok := dc.searchWords(x, keep); ok {
			may := v.clock.whole && (mayHold(words, wholeRuns) || v.decoded && mayHold(words, decRuns))
			for i := 0; i < len(runs) && !may; i++ {
				may = mayHold(words, runs[i])
			}
			if !may {
				continue
			}
		}
		texts := dc.searched(x, keep)
		if v.clock.whole {
			// A whole clock read standing whole in what the application
			// sent at x (its request, every field of x holding it: sentOnly)
			// follows the rule a copy follows its source (follows.refute),
			// as a word does below under it, in every step: where F gave
			// the application x as recorded, or its view shows F's
			// application sent another value there than the one this call
			// sent, the value moved and x's did not move with it, so it is
			// no copy of x (two reads of the clock in one second of the
			// recording, the later one's call's window holding it). The
			// search goes on to x's other words. A view holding the value
			// F saw, or none, keeps x the value's source: a copy of an
			// instant read earlier and a read of the clock in that second
			// are then one value. An instant x's answer gave the
			// application is followed as the same value whole, as before,
			// whatever F gave there (a founder decision: a data-plane
			// answer's instant is a variable, which every replay checks),
			// but one it gave the application only in an older test of the
			// set (Raw.InAnOlderTest), which follows the rule as a sent one
			// does: where F's stated view shows the value moved apart from
			// it, the value is no copy of it, and the refuted place is named
			// (a founder ruling, 2026-10-29). With no view stated it stays
			// the source. A sent one F had not served before the call at all
			// is no source either (follows.notServed): in F the application
			// sent the call first.
			for _, text := range texts {
				// A whole copy of a stamp x's answer gave the application is
				// marked so (Place.givenWhole) only where the full round does
				// not refute it (copiedInBoth): where F's view of x held the
				// value F saw, or x has none. The decoded value's twin below
				// marks nothing: it is reached only where the value holds an
				// escape, which no clock layout reads, so the copy rule's
				// second classification never learns that value as a read,
				// and a mark there would never be read.
				held, whole := recorded, true
				if !containsWholeClock(text, recorded) {
					if !v.decoded || !containsWholeClock(text, v.decRec) {
						continue
					}
					held, whole = v.decRec, false
				}
				swap := x.swapHolds(text, raw, func(own string) bool { return containsWholeClock(own, held) })
				var field string
				var given bool
				if whole {
					field, given = dc.wholeFieldOf(x, texts, recorded, v.live)
				} else {
					field, _ = dc.fieldOf(x, texts, held)
				}
				p := Place{Mock: x.mock, Field: field, Held: held, AtCall: atCall, noTime: x.noTime, unserved: !x.served, startUp: swap, givenWhole: given}
				if whole && !x.noTime && x.BeforeTheTest() && x.Live() && ContainsToken(x.live.payload().text, v.live) && sentOnly(x, texts, held) {
					p.sentBefore = x.at
				}
				rf := fol
				if rf == nil {
					// A step that reads no word under the rule (ClassifyGiven)
					// reads a whole clock read under it all the same: it
					// needs only x and what F gave there.
					rf = &follows{dc: dc, rec: v.rec, live: v.live, at: at}
				}
				sent := sentOnly(x, texts, held)
				if !swap && (x.InAnOlderTest() || sent) && rf.refute(x, texts, keep, v, p) {
					break
				}
				// A recording F had not served before the call is no source
				// of the instant the application sent there (notServed):
				// the search goes on, and a value no other place holds is
				// read as the call's own read of the clock.
				if whole && !swap && sent && rf.notServed(x, texts, v, p) {
					break
				}
				return p, true
			}
		}
		for _, w := range searched {
			if (ContainsToken(texts[0], w) || ContainsToken(texts[1], w)) && !insideAnotherID(v, texts, w, true) {
				field, given := dc.fieldOf(x, texts, w)
				p := Place{Mock: x.mock, Field: field, Held: w, AtCall: atCall, noTime: x.noTime, unserved: !x.served, givenWhole: given && w == recorded}
				p.startUp = x.swapHolds(texts[0], raw, func(own string) bool { return holdsToken(own, w) })
				// A word of a connection's start-up a swap can change is
				// never set aside as a source the value moved away from: F
				// may have given the application's connection another
				// connection's start-up, whose word the value then copied
				// (isStartUp, swapHolds). The value is refused there
				// (startUpWhy). A word every start-up carries alike reads
				// as any recording's.
				//
				// A payload F served as recorded is set aside whole: F gave
				// every word of it. One F gave its view of (ServedLive) is
				// set aside a word at a time, its fields read one by one
				// (liveAt), so the search goes on to the value's next word
				// there: a field F gave another value at that the value
				// drifted with stays a place.
				if !p.startUp && fol.refute(x, texts, keep, v, p) {
					if x.AsRecorded() {
						break
					}
					continue
				}
				if w == recorded {
					return p, true
				}
				if skipShort && v.chanceShortSubPart(w, recorded, true) && !rawHoldsLiveGain(x, v) {
					followed := false
					if fol != nil && x.served && x.Live() {
						fv, _ := fol.dc.liveAt(x, texts[0], keep, v, func(own string) bool { return holdsToken(own, p.Held) })
						followed = fv == fFollowed
					}
					if !followed {
						continue
					}
				}
				if !parted {
					part, parted = p, true
				}
				break
			}
		}
	}
	return part, parted
}

// echoServed is the place of an exchange F served leaf by leaf (or the test
// case's request) that holds, as recorded, in every form (a typed time of
// day as the echo reads it, seenHoldsRecorded), the moment a drifted value
// (recorded) was recorded with, by the rule the echo found it a copy by
// (echoedIn, holdsRecorded): the first by placeRank. ok is false when none
// does. A client test's request that held it inside a longer value names
// the word the value changed by where it held that word (Place.Word: the
// value as recorded, and live, as F saw it, wordBindAt), and ranks as
// appearedIn ranks it: after the test's request that sent the value whole
// and before a call that sent it inside a longer value, which binds
// nothing and never hides that word. A client test's request field F saw
// hold its recorded value did not drift, so the value did not come from
// it, as appearedIn passes over such a place.
func (dc *DriftCache) echoServed(echoed []echoMatch, recorded, live string, served []Earlier) (Place, bool) {
	if len(echoed) == 0 {
		return Place{}, false
	}
	var best Place
	rank := 2 * noPlaceRank
	for _, e := range served {
		for _, s := range e.Seen {
			if e.incoming && s.Live == s.Leaf.Value {
				continue
			}
			if !dc.holdsRecorded(s.Leaf.Value, echoed) && !dc.holdsRecorded(dc.rawExtra(s.Leaf.Value), echoed) && !seenHoldsRecorded(s.Leaf, s.Leaf.Value, echoed) {
				continue
			}
			whole := s.Leaf.Value == recorded
			p, r := seenPlace(e, s, whole), 2*placeRank(e, s, whole)
			if p.Word = wordBindAt(p, s.Leaf.Value, s.Live, recorded, live); p.Word != "" {
				r = 2*clientWholeRank + 1
			}
			if r < rank {
				best, rank = p, r
				best.Echo, best.givenWhole = true, s.Side == Response
			}
		}
	}
	return best, rank < 2*noPlaceRank
}

// echoRaw is the place of payload x that holds the recorded moment of one of
// echoed (echoServed): the field that does, in every form (a token's
// base64 or URL-encoded text), else the payload, in every form.
// ok is false when x holds none. The instants it reads of x are read once
// for the set where dc keeps x's (fieldMoments, payloadMoments).
func (dc *DriftCache) echoRaw(x Raw, echoed []echoMatch) (Place, bool) {
	if len(echoed) == 0 {
		return Place{}, false
	}
	if fields, ok := dc.fieldMoments(x); ok {
		// A key's moments are none (fieldMoments): x's payload is read
		// only to name the field that holds one.
		for i := range fields {
			if holdsRecordedIn(fields[i], echoed) {
				f := x.payload().fields[i]
				return Place{Mock: x.mock, Field: f.describe(), Echo: true, givenWhole: answerPath(f.path)}, true
			}
		}
		if holdsRecordedIn(dc.payloadMoments(x), echoed) {
			return Place{Mock: x.mock, Echo: true}, true
		}
		return Place{}, false
	}
	xb := x.payload()
	for _, f := range xb.fields {
		if own := xb.text[f.start:f.end]; !f.key && (dc.holdsRecorded(own, echoed) || dc.holdsRecorded(dc.rawExtra(own), echoed)) {
			return Place{Mock: x.mock, Field: f.describe(), Echo: true, givenWhole: answerPath(f.path)}, true
		}
	}
	if dc.holdsRecorded(xb.text, echoed) || dc.holdsRecorded(dc.rawExtra(xb.text), echoed) {
		return Place{Mock: x.mock, Echo: true}, true
	}
	return Place{}, false
}

// heldAt names the earliest place that holds the moment F saw of one of
// echoed (holdsLive: an exchange F served leaf by leaf, as recorded or as F
// served it, a typed time of day there as the echo reads it, seenHoldsLive,
// then a raw mock served earlier or recorded before at): "in <mock> at
// <field>", "" when none does.
func (dc *DriftCache) heldAt(echoed []echoMatch, at time.Time, served []Earlier, raw []Raw) string {
	holds := func(text string) bool {
		return dc.holdsLive(text, echoed) || dc.holdsLive(dc.rawExtra(text), echoed)
	}
	for _, e := range served {
		for _, s := range e.Seen {
			// As echoedIn reads it: what F served, or gave the application
			// as its test case's request, not what the application itself
			// sent where it drifted.
			if holds(s.Leaf.Value) || seenHoldsLive(s.Leaf, s.Leaf.Value, echoed) || (s.Side == Response || e.Given || s.Live == s.Leaf.Value) && (holds(s.Live) || seenHoldsLive(s.Leaf, s.Live, echoed)) {
				return "in " + e.Mock + " at " + s.Leaf.Path
			}
		}
	}
	for _, x := range raw {
		if !x.earlierThan(at) {
			continue
		}
		note := x.atNote(at)
		// The instants of x's fields and payload, as holds reads them, are
		// read once for the set where dc keeps x's: its payload is read
		// only to name the field that holds one.
		if forms, ok := dc.fieldForms(x); ok {
			for i := range forms {
				if holdsLiveIn(forms[i], echoed) {
					return "in " + x.mock + " at " + x.payload().fields[i].describe() + note
				}
			}
			if holdsLiveIn(dc.payloadMoments(x), echoed) {
				return "in " + x.mock + "'s payload" + note
			}
			continue
		}
		xb := x.payload()
		for _, f := range xb.fields {
			if !f.key && holds(xb.text[f.start:f.end]) {
				return "in " + x.mock + " at " + f.describe() + note
			}
		}
		if holds(xb.text) {
			return "in " + x.mock + "'s payload" + note
		}
	}
	return ""
}

// evidence is why the drifted value v is a variable of from (appearedIn), a
// place in a raw mock's payload or one the echo found, as a reason names it:
// what was found there and in which field, why no clock read of the
// application's accounts for it, and how to correct it. It names a part of
// the value by where it stands in it, never by its text: a value may be a
// credential.
func evidence(v *valueDrift, from Place) string {
	at := placeAt(from)
	var found, provenance string
	switch {
	case from.Echo:
		found, provenance = echoFound(at, from.liveAt), echoProvenance
	case from.Held == v.rec || from.Held == v.decRec:
		found = "its recorded value stands whole in " + at
	default:
		found = "a part of its recorded value (" + partOf(v.rec, from.Held) + ") stands in " + at
	}
	if provenance == "" {
		provenance = notClock(v)
	}
	return found + "; " + provenance + ", so keploy follows it as a value from there. " + correction(from.Mock, from.unserved)
}

// startUpWhy is why a drifted value v whose recorded value, or a part of
// it, stands in a connection's recorded start-up where a swap of start-ups
// can change it (from: isStartUp, swapHolds) is refused: a word a start-up
// carries never varies, and the value that changed may be a copy of
// another connection's start-up.
func startUpWhy(v *valueDrift, from Place) string {
	at := placeAt(from)
	var found string
	switch {
	case from.Echo:
		found = echoFound(at, from.liveAt)
	case from.Held == v.rec || from.Held == v.decRec:
		found = "its recorded value stands whole in " + at
	default:
		found = "a part of its recorded value (" + partOf(v.rec, from.Held) + ") stands in " + at
	}
	return found + ", a connection's recorded start-up. A word a start-up carries where connections differ (a backend pid, a secret key, a server parameter set per connection) never varies, and keploy gives each connection the application opens a recorded start-up by the order the connections open in, not by what each sent: a connection may get another connection's start-up, and a value that changed may be a copy of its word, so keploy cannot tell a copy from a varying value. If the field changes every run on its own, declare it noise in keploy.yml, and keploy stops comparing it"
}

// placeAt names where from stands, as a reason names it: "<mock> at
// <leaf or field>", or "<mock>'s payload", and that its mock was recorded at
// the call's own instant where it was (Place.AtCall).
func placeAt(from Place) string {
	note := ""
	switch {
	case from.noTime:
		note = noTimeNote
	case from.AtCall:
		note = atCallNote
	}
	switch {
	case from.Path != "":
		return from.Mock + " at " + from.Path + note
	case from.Field != "":
		return from.Mock + " at " + from.Field + note
	}
	return from.Mock + "'s payload" + note
}

// echoFound is what the echo found, at at (evidence), and where the moment
// F saw stands (liveAt, heldAt's "in <mock> at <field>"; not named where ""):
// both halves of the echo, so a reader can check each. echoProvenance is why
// that move shows no read of the clock.
func echoFound(at, liveAt string) string {
	found := "the moment it was recorded with stands in " + at + ", and the moment record's full round saw in it stands earlier in the test too"
	if liveAt != "" {
		found += ", " + liveAt
	}
	return found
}

const echoProvenance = "a pick from what the application was given, by its clock, moves as a read of the clock does, so its move shows no read of the clock"

// notClock says why no read of the application's clock accounts for v.
func notClock(v *valueDrift) string {
	if len(v.clock.reads) > 0 {
		return "a part of it is a read of the application's clock, but that part is not"
	}
	return "nothing shows the value is a read of the application's clock (it did not move by the lead that record's full round runs ahead of the recording, and no window of its call shows a read)"
}

// correction is how to correct a refusal of a value found in mock. Where
// record's full round never served mock before the call (unserved:
// Raw.Served false, Place.unserved), the reason says so, rather than that
// keploy cannot follow the value there yet: that round gave the application
// nothing from there.
func correction(mock string, unserved bool) string {
	head := "If the field is a time the application reads from its own clock, declare it noise in keploy.yml, and keploy stops comparing it; otherwise it flowed from " + mock
	if unserved {
		return head + ", its source recording, which record's full round never served before this call (its own call missed earlier, was answered from another recording, or was not made)"
	}
	return head + ", where keploy cannot follow it yet"
}

// partOf names where part stands in value, by its characters' places,
// never by its text: "its characters 15 to 26", or "a part of it in another
// form" (decoded, case-folded) where value holds it in none of its own. A
// word stands where value first holds it as a word (tokenIndex), so the
// word "0" of a hash "$2a$08$Kx9/0.…" is named at its own place, not at the
// "0" of the word "08"; a part value holds as no word, at its first place.
func partOf(value, part string) string {
	i := tokenIndex(value, part)
	if i < 0 {
		i = strings.Index(value, part)
	}
	if part == "" || i < 0 {
		return "a part of it in another form"
	}
	a := utf8.RuneCountInString(value[:i]) + 1
	return "its characters " + strconv.Itoa(a) + " to " + strconv.Itoa(a+utf8.RuneCountInString(part)-1)
}

// placeRank orders the places a value may have come from (appearedIn): a
// call that sent it whole where a plan binds it (callBinds) first, the
// test's own before the run's; then a client test's request that sent it
// whole, where its test case binds it (clientWholeRank); then a call that
// sent it whole where no plan binds it (the run's without the proven
// switch before the pool's); then a call that sent it inside a longer
// value, the test's own before the run's, the run's before another's; then
// an answer, or the test case's own request, the earlier first. A place
// that uses the run's variable (Seen.Name) is none (noPlaceRank): its value
// came from the run's place that binds it, which a later call uses too,
// never a second variable bound at the use. A place that already carries a
// sub-leaf variable address (Seen.SubLeaf) matched whole also returns
// noPlaceRank so a later call never binds a whole-leaf variable on top of
// that sub-leaf address (which would overlap at replay). Invariant (shared
// with RunVariable): whenever a SubLeaf address was learned in the same
// round, the variable's bind source is among the earlier places, so
// skipping the SubLeaf leaf resolves to that bind source rather than
// losing provenance; partial (!whole) matches keep the leaf visible at
// unbindable rank so unrelated flowed tokens are still refused.
func placeRank(e Earlier, s Seen, whole bool) int {
	if models.RunVariable(s.Name) || (s.SubLeaf && whole) {
		return noPlaceRank
	}
	// A client test's request that sent the value whole binds it at the
	// place a replay reads in the request that pairs with its test case
	// (seenVar), whoever made the value. A call that sent it inside a
	// longer value (an auth check, a forwarded token) binds nothing there
	// (Place.BindAt): it never hides the place that binds the value.
	if e.incoming && whole && seenVar(e, s) != "" {
		return clientWholeRank
	}
	// The test case's own request is what the application was given, as an
	// answer is: a call that sent the value, where it can be bound, is
	// named before it.
	if s.Side != Request || e.Given {
		return noPlaceRank - 1
	}
	r := 2
	switch {
	case e.Own:
		r = 0
	case e.Run:
		r = 1
	}
	switch {
	case !whole:
		r += clientWholeRank + 3
	case !callBinds(e.Own, e.Run):
		r += clientWholeRank
	}
	return r
}

// clientWholeRank is placeRank's of a client test's request that sent the
// value whole where its test case binds it: after every call that sent it
// whole where a plan binds it (0 and 1), before every call that sent it
// whole where none does (3 and 4) or inside a longer value (5 to 7).
// noPlaceRank is placeRank's of a place that uses the run's variable, which
// is no place: a search starts at it and names a place only below it.
const (
	clientWholeRank = 2
	noPlaceRank     = 9
)

// CallBinds says whether a plan binds a variable at the call p names, which
// sent the value whole: the test's own call (Own), or the run's (Run: the
// set's start-up's, or an earlier test's own call). A client test's request
// (Client) is no call: its test case binds there (BindAt).
func (p Place) CallBinds() bool { return callBinds(p.Own, p.Run) }

func callBinds(own, run bool) bool { return own || run }

// SentWhere says where in the run from's place was sent, as a reason names
// it: in the test set's start-up (InStartUp), in an earlier test of the set
// (Run), else earlier in the test (the test's own call, a mock of the pool
// F served in it, or its client test's request). A reason never says
// "earlier in the test" of a place the running test did not send.
func SentWhere(from Place) string {
	switch {
	case from.InStartUp:
		return "in the test set's start-up"
	case from.Run:
		return "in an earlier test of the set"
	}
	return "earlier in the test"
}

// withoutGave is earlier without the values the test gave keploy
// (Earlier.Gave), earlier itself where it holds none: what every rule but
// the one that finds a value whole or as a part reads (classifyRead).
func withoutGave(earlier []Earlier) []Earlier {
	for i, e := range earlier {
		if !e.Gave {
			continue
		}
		out := append(make([]Earlier, 0, len(earlier)-1), earlier[:i]...)
		for _, e := range earlier[i+1:] {
			if !e.Gave {
				out = append(out, e)
			}
		}
		return out
	}
	return earlier
}

// seenPlace is the place s of e is.
func seenPlace(e Earlier, s Seen, whole bool) Place {
	return Place{Mock: e.Mock, Side: s.Side, Path: s.Leaf.Path, Noise: s.Leaf.Noise,
		Var: seenVar(e, s), Live: s.Live, Whole: whole, Own: e.Own, Run: e.Run, Given: e.Given, Gave: e.Gave, Client: e.incoming, Name: s.Name, Clock: s.Clock,
		Offset: s.Offset, InStartUp: e.StartUp, UnbindableWhy: s.Leaf.UnnamedWhy, givenWhole: s.Side == Response && whole}
}

// seenVar is the variable place of s, a leaf of e (Seen.Place). A client
// test's request (Earlier.incoming, its leaves named by their paths alone,
// GivenRequest) binds a variable of its test case at the place a replay
// reads in the request that pairs with it (VarPlace; its body's leaves are
// those of a JSON body, jsonSeen), none at a leaf of a body that declares no
// media type (Seen.Undeclared), nor at one no place names (the body whole,
// the request's names).
func seenVar(e Earlier, s Seen) string {
	if !e.incoming || s.Undeclared {
		return s.Place
	}
	v, _ := VarPlace(s.Leaf, true)
	return v
}

// echoedIn are v's changed instants the echo takes for a copy of what the
// application was given (echoedInstants): a payload served earlier in the
// test or recorded before at (raw), in every form, and every value of an
// exchange F served earlier (served), on either side, as recorded and as F
// served it (an answer's), in every form. nil when none.
// eh, where not nil, holds the moments of these earlier places, read once
// for the call.
func (dc *DriftCache) echoedIn(v *valueDrift, at time.Time, served []Earlier, raw []Raw, eh *earlierHeld) []echoMatch {
	if len(v.instants) == 0 {
		return nil
	}
	if eh == nil {
		eh = &earlierHeld{}
	}
	held, recorded := eh.of(dc, at, served, raw)
	return echoedInstants(v, held, recorded)
}

// earlierHeld are the moments a call's earlier places hold (earlierMoments,
// recordedMoments), read the first time a value of the call is held against
// them (echoedIn) and kept for the call's other values, leaves and windows:
// every one of them reads the same places (the call's at, served and raw),
// and none changes what they hold. Each is read by one call alone.
type earlierHeld struct {
	held, recorded *heldMoments
}

// of are the moments the earlier places of a call recorded at at hold
// (earlierMoments) and those their recordings hold (recordedMoments), read
// once.
func (eh *earlierHeld) of(dc *DriftCache, at time.Time, served []Earlier, raw []Raw) (held, recorded *heldMoments) {
	if eh.held == nil {
		eh.held, eh.recorded = dc.earlierMoments(at, served, raw), dc.recordedMoments(at, served, raw)
	}
	return eh.held, eh.recorded
}

// earlierMoments are the moments the earlier places of a call recorded at
// at hold, as the echo reads them (echoedIn): every payload served earlier
// in the test or recorded before at (raw), in every form, as it stands, and
// every value of an exchange F served earlier (served), on either side, as
// recorded and as F served it, in every form, and the test case's own
// request, as recorded and as sent.
func (dc *DriftCache) earlierMoments(at time.Time, served []Earlier, raw []Raw) *heldMoments {
	var held heldMoments
	for _, x := range raw {
		if x.earlierThan(at) {
			held.addMoments(dc.payloadMoments(x))
		}
	}
	for _, e := range served {
		for _, s := range e.Seen {
			dc.heldIn(&held, s.Leaf.Value, dc.rawExtra(s.Leaf.Value))
			heldSeen(&held, s.Leaf, s.Leaf.Value)
			// What F served (an answer's value, or a request's that did not
			// drift), and the test case's request as keploy test sent it
			// (Earlier.Given). What the application itself sent in F, where
			// it drifted, is its own output, whose co-drift with v sources
			// reads: two reads of the clock in one moment drift alike.
			if s.Side == Response || e.Given || s.Live == s.Leaf.Value {
				dc.heldIn(&held, s.Live, dc.rawExtra(s.Live))
				heldSeen(&held, s.Leaf, s.Live)
			}
		}
	}
	return &held
}

// recordedMoments are the moments the recordings of a call's earlier places
// hold, as recorded: every payload served earlier in the test or recorded
// before at (raw), and every value of an exchange F served earlier (served)
// as recorded, in every form, and the test case's own request as recorded.
func (dc *DriftCache) recordedMoments(at time.Time, served []Earlier, raw []Raw) *heldMoments {
	var held heldMoments
	for _, x := range raw {
		if x.earlierThan(at) {
			held.addMoments(dc.payloadMoments(x))
		}
	}
	for _, e := range served {
		for _, s := range e.Seen {
			dc.heldIn(&held, s.Leaf.Value, dc.rawExtra(s.Leaf.Value))
			heldSeen(&held, s.Leaf, s.Leaf.Value)
		}
	}
	return &held
}

// Echoes are the answer leaves that hold r's recorded value: a scalar equal
// to it (WholeEcho, a place it can be answered at), and every other place
// keploy cannot answer it at: a string or a key of the answer's JSON objects
// (Keys) holding it as a token, in any declared form (rawExtra: decoded,
// case-folded, inside base64), an instant its protocol types (Instant) that
// the value holds, in any layout and form, and an unnamed leaf equal to it.
func Echoes(dc *DriftCache, r Leaf, resp []Leaf) []Leaf {
	if r.Value == "" {
		return nil
	}
	if dc == nil {
		dc = NewDriftCache()
	}
	var out []Leaf
	for _, a := range resp {
		switch {
		case WholeEcho(r, a), a.Unnamed && a.Value == r.Value:
			out = append(out, a)
		case a.Type == Instant:
			// An answer's instant its protocol types echoes the value
			// where the value holds that moment, in any layout and form:
			// it has no words to hold.
			if ti, ok := readTyped(a); ok {
				m := ti.moment(ti.res)
				if dc.holdsExact(r.Value, m) || dc.holdsExact(dc.rawExtra(r.Value), m) {
					out = append(out, a)
				}
			}
		case a.Type == String || a.Type == Keys:
			if ContainsToken(a.Value, r.Value) {
				out = append(out, a)
				continue
			}
			if ContainsToken(strings.ToLower(a.Value), strings.ToLower(r.Value)) {
				out = append(out, a)
				continue
			}
			if f := dc.rawExtra(a.Value); f != "" && (ContainsToken(f, r.Value) || ContainsToken(f, strings.ToLower(r.Value))) {
				out = append(out, a)
			}
		}
	}
	return out
}

// WholeEcho reports whether answer leaf a holds r's recorded value as its
// whole value, a string, a number or a boolean (an id sent as text may come
// back as a number): a place the value can be answered at.
func WholeEcho(r, a Leaf) bool {
	if a.Unnamed || r.Value == "" || a.Value != r.Value {
		return false
	}
	switch a.Type {
	case String, Number, Bool:
		return true
	}
	return false
}

// payloadKeys are the fields of a mock's spec that say where and when it was
// recorded, or what keploy learned of it (its noise, correlations, variables
// and clock reads, each with the line the learn step wrote for it), not what
// it carried: a value found in them did not flow from the mock. A clock
// read's line quotes what both runs read at its place: read as payload, the
// moment record's full round read there was a moment the application was
// given, and the echo paired a read of the clock made in the same second
// with it.
var payloadKeys = map[string]bool{
	"metadata": true, "created": true, "reqtimestampmock": true, "restimestampmock": true,
	"reqbodynoise": true, "correlations": true, "variables": true, "clocks": true, "timestamp": true, "async": true,
}

// RawOf is a mock as Classify reads it when no leaf names its values: its
// recorded request and answer, the payload only, as one text.
func RawOf(m *models.Mock, served bool) Raw {
	if everyRawLazy != nil {
		return everyRawLazy(m, served)
	}
	return rawOfNow(m, served)
}

// payloadDecodes counts the payloads rawOfNow read (a JSON encode and
// decode of the whole recording each), for the rows: one atomic add next to
// that read. Nothing in keploy reads it.
var payloadDecodes atomic.Int64

// rawOfNow is RawOf: m's payload read now.
func rawOfNow(m *models.Mock, served bool) Raw {
	payloadDecodes.Add(1)
	r := Raw{mock: m.Name, at: m.Spec.ReqTimestampMock, answered: m.Spec.ResTimestampMock, served: served, call: callOf(m)}
	v, ok := payloadValue(payloadSpec(m.Spec))
	if !ok {
		return r
	}
	r.rRead, r.startUp = true, isStartUp(m)
	if !m.HasSpilledResponse() {
		r.id = MockID(m)
	}
	// The payload's own text, not its JSON: a JSON string escapes what
	// separates a value from its neighbours ("\r\n" of a RESP frame), and a
	// value after an escape would be no token there. Go struct field names of
	// models.MockSpec (such as "postgresV3", "query", "response") are omitted
	// so YAML/JSON schema keywords never masquerade as application data, while
	// user-data map keys (headers, parameterStatus, BSON docs) are kept.
	payload := dropKeys(v, 0)
	r.rText, r.rFields = textFieldsForSpec(payload)
	if r.startUp {
		for i, f := range r.rFields {
			r.rFields[i].conn = !f.key && connFields[f.path]
		}
	}
	if m.IsProtocolPhase() {
		r.rClock = answerClock(payload, m.Spec.ReqTimestampMock, m.Spec.ResTimestampMock)
	}
	r.rStamps = answerStamps(r.rText, r.rFields, m.Spec.ReqTimestampMock, m.Spec.ResTimestampMock)
	return r
}

// isStartUp reports whether m is a connection's recorded start-up: what the
// server answered a connection's opening with (a Postgres start-up: its
// protocol version, the server's version and parameters, the backend pid
// and secret key; the SSLRequest's answer before it). Record's full round
// gives each connection the application opens one of the recorded start-ups
// by the order the connections open in, not by what each connection sent,
// so two connections whose roles in the application differ between the
// recording and F (a pool's threads that open in either order) each get the
// other's. A word a start-up carries where the start-ups differ (its
// backend pid and secret key, swapHolds) is therefore never a source that
// can vary: the recorded value copied it from its connection's start-up,
// and a value that changed may be a copy of another connection's
// (startUpWhy). Only a PostgresV3 session mock is read so; the older
// Postgres kinds, which carry their start-up in packets, and other
// protocols' start-ups are read as any recording.
func isStartUp(m *models.Mock) bool {
	return m.Kind == models.PostgresV3 && m.Spec.PostgresV3 != nil && m.Spec.PostgresV3.Type == models.PostgresV3TypeSession
}

// connFields are the fields of a connection's recorded start-up (isStartUp)
// that are the connection's own, whatever the server and the other
// start-ups recorded: its backend pid and secret key (BackendKeyData), as
// textFields names them.
var connFields = map[string]bool{
	"postgresV3.session.backendProcessID": true,
	"postgresV3.session.backendSecretKey": true,
}

// callOf is the call m answers, as one recording of a call is given in place
// of another: its kind, and of an HTTP call its method, its authority and
// how many segments its path has (the operation the HTTP adapter pairs a
// request within). Another kind is read as one call: two of its recordings
// may each stand in for the other, which only refuses more.
func callOf(m *models.Mock) string {
	call := string(m.Kind)
	if r := m.Spec.HTTPReq; r != nil {
		host, path := r.URL, ""
		if u, err := models.ParseRequestURL(r.URL); err == nil {
			host, path = u.Host, u.Path
		}
		call += " " + string(r.Method) + " " + host + " /" + strconv.Itoa(len(strings.Split(strings.TrimPrefix(path, "/"), "/")))
	}
	return call
}

// payloadValue is spec as its JSON decodes (DecodeJSON of json.Marshal):
// the payload rawOfNow reads. An HTTP request's or answer's body that is
// valid UTF-8 stays out of that round trip (keepBodies) and is put back
// after it where the round trip decodes it (putBack): JSON encodes a valid
// UTF-8 string, whatever it escapes, and decodes it back to the same
// string, so the value is the round trip's without encoding and decoding,
// byte by byte, a body of megabytes. A body that is not valid UTF-8 goes
// through the round trip, which reads each invalid byte as U+FFFD; and if
// a kept body's place in the decoded value is not its field's empty string
// (an encoding that left the field out or put it elsewhere), the whole
// spec goes through the round trip as it is. With models' JSON tags today
// that never happens: "Req" and "Res" are written whenever they are not
// nil, and "body" has no omitempty, so dropping the fallback gives the same
// value; it is there so that a tag changed later reads the plain round
// trip, not a payload with a body missing.
func payloadValue(spec models.MockSpec) (interface{}, bool) {
	out, kept := keepBodies(spec)
	v, ok := roundTrip(out)
	if ok && !putBack(v, kept) {
		return roundTrip(spec)
	}
	return v, ok
}

// roundTrip is spec encoded as JSON and decoded (DecodeJSON).
func roundTrip(spec models.MockSpec) (interface{}, bool) {
	b, err := json.Marshal(spec)
	if err != nil {
		return nil, false
	}
	return DecodeJSON(b)
}

// keptBody is a body keepBodies kept out of a spec's round trip: the key
// of its request or answer in the spec's JSON, and the body.
type keptBody struct {
	key, body string
}

// keepBodies is spec with the body of its HTTP request and of its answer
// each emptied where it is valid UTF-8, and those bodies. spec is not
// changed: the request and answer emptied are copies.
func keepBodies(spec models.MockSpec) (models.MockSpec, []keptBody) {
	var kept []keptBody
	if r := spec.HTTPReq; r != nil && utf8.ValidString(r.Body) {
		c := *r
		kept = append(kept, keptBody{key: "Req", body: c.Body})
		c.Body = ""
		spec.HTTPReq = &c
	}
	if r := spec.HTTPResp; r != nil && utf8.ValidString(r.Body) {
		c := *r
		kept = append(kept, keptBody{key: "Res", body: c.Body})
		c.Body = ""
		spec.HTTPResp = &c
	}
	return spec, kept
}

// putBack writes each kept body into v, a round trip's value of the spec
// keepBodies emptied them in, where the round trip decoded its emptied
// body: v's object under the body's key, at "body". It reports false, and
// v is not to be read, where that place does not hold the empty string.
func putBack(v interface{}, kept []keptBody) bool {
	for _, k := range kept {
		top, _ := v.(map[string]interface{})
		side, _ := top[k.key].(map[string]interface{})
		if b, isString := side["body"].(string); !isString || b != "" {
			return false
		}
		side["body"] = k.body
	}
	return true
}

// payloadSpec is spec without what says, below the spec's own fields
// (payloadKeys), where and when it was recorded: a Postgres query's
// invocation id (its statement's hash, connection, recorded instant and
// sequence; models.PostgresV3QuerySpec.InvocationID). Its date and time words
// are the recording's own clock, and a value found there did not flow from
// it: read as payload, a clock the app read late in F (past what the lead
// accounts for) was a value from that recording, refused as changed. Nor
// the session settings its answer was written in (its TimeZone, DateStyle
// and IntervalStyle): the server's, which the application never reads as a
// value (a zone name, "ISO, MDY").
//
// Nor what frames it on the wire: a Mongo frame's header (its length, its
// request id, the id it answers, its opcode) and a MySQL packet's (its
// payload's length, its sequence id). The driver and the server count
// them, the application never reads them, and a number of them that is a
// word of a value (a 4-digit group of a minted UUID that is a reply's
// requestId) is chance, never its source. Nor the digits of a Postgres
// statement's parameter markers ($1, $2 ...: pgMarkersBlanked), syntax that
// says where each of its values goes: the "1" of "$1" is no word of data.
// Nor an HTTP answer's marks (models.HTTPAnswerMarks): when each part of it
// reached the application on record, a clock as its resTimestampMock is.
// spec is not changed: the copy is.
func payloadSpec(spec models.MockSpec) models.MockSpec {
	// DNS resolution is infrastructure transport (rcode=0, qclass=1, qtype=1,
	// TTL, container IPs), never application business data handed to the app.
	spec.DNSReq = nil
	spec.DNSResp = nil
	if r := spec.HTTPResp; r != nil && r.Marks != nil {
		c := *r
		c.Marks = nil
		spec.HTTPResp = &c
	}
	if pg := spec.PostgresV3; pg != nil {
		p := *pg
		// Keploy's internal mock discriminator ("query", "session", "catalog",
		// "data", "generator") is never application data.
		p.Type = ""
		if p.Session != nil {
			s := *p.Session
			// Wire handshake framing (3.0, S/N, observed auth mode) is never
			// application data; keep ServerVersion, ParameterStatus, and
			// BackendProcessID/BackendSecretKey (connFields).
			s.ProtocolVersion = ""
			s.SSLResponse = ""
			s.ObservedAuthMode = ""
			p.Session = &s
		}
		if p.Query != nil {
			q := *p.Query
			q.Class = ""
			q.Lifetime = ""
			q.SQLAstHash = ""
			q.ParamOIDs = nil
			q.VolatilePositions = nil
			q.InvocationID = ""
			q.PrecedingTxState = ""
			q.BindFormats = nil
			q.ResultFormats = nil
			if r := q.Response; r != nil && (r.TimeZone != "" || r.DateStyle != "" || r.IntervalStyle != "" || len(r.RowDescription) > 0) {
				c := *r
				c.TimeZone, c.DateStyle, c.IntervalStyle = "", "", ""
				// RowDescription carries Postgres wire column metadata (typeOid,
				// tableOid, typeSize, format), never application row values.
				c.RowDescription = nil
				q.Response = &c
			}
			q.SQLNormalized = pgMarkersBlanked(q.SQLNormalized, len(q.BindValues)+len(q.Literals))
			p.Query = &q
		}
		spec.PostgresV3 = &p
	}
	if len(spec.MongoRequests) > 0 {
		reqs := make([]models.MongoRequest, len(spec.MongoRequests))
		for i, r := range spec.MongoRequests {
			r.Header = nil
			reqs[i] = r
		}
		spec.MongoRequests = reqs
	}
	if len(spec.MongoResponses) > 0 {
		resps := make([]models.MongoResponse, len(spec.MongoResponses))
		for i, r := range spec.MongoResponses {
			r.Header = nil
			resps[i] = r
		}
		spec.MongoResponses = resps
	}
	if len(spec.MySQLRequests) > 0 {
		reqs := make([]mysql.Request, len(spec.MySQLRequests))
		for i, r := range spec.MySQLRequests {
			reqs[i] = stripMySQLRequestPayload(r)
		}
		spec.MySQLRequests = reqs
	}
	if len(spec.MySQLResponses) > 0 {
		resps := make([]mysql.Response, len(spec.MySQLResponses))
		for i, r := range spec.MySQLResponses {
			resps[i] = stripMySQLResponsePayload(r)
		}
		spec.MySQLResponses = resps
	}
	return spec
}

// unframed is a MySQL packet's info without its header (payloadSpec): its
// type alone. A copy: p is not changed.
func unframed(p *mysql.PacketInfo) *mysql.PacketInfo {
	if p == nil {
		return nil
	}
	return &mysql.PacketInfo{Type: p.Type}
}

// stripMySQLRequestPayload returns a shallow copy of r with wire framing
// metadata stripped while keeping application query/parameter data intact.
func stripMySQLRequestPayload(r mysql.Request) mysql.Request {
	r.Header = unframed(r.Header)
	switch msg := r.Message.(type) {
	case *mysql.QueryPacket:
		if msg != nil {
			r.Message = map[string]interface{}{
				"query":      msg.Query,
				"parameters": stripMySQLParams(msg.Parameters),
			}
		}
	case *mysql.StmtExecutePacket:
		if msg != nil {
			r.Message = map[string]interface{}{
				"statement_id": msg.StatementID,
				"parameters":   stripMySQLParams(msg.Parameters),
			}
		}
	}
	return r
}

func stripMySQLParams(params []mysql.Parameter) []interface{} {
	if len(params) == 0 {
		return nil
	}
	out := make([]interface{}, len(params))
	for i, p := range params {
		out[i] = p.Value
	}
	return out
}

// stripMySQLResponsePayload returns a shallow copy of r with MySQL wire
// framing and column-definition schema metadata stripped (analogous to
// PostgresV3's RowDescription stripping) while preserving all application
// row values, column names, LastInsertID/AffectedRows, and error messages.
func stripMySQLResponsePayload(r mysql.Response) mysql.Response {
	r.Header = unframed(r.Header)
	if r.Message != nil {
		// When Message holds the decoded response, Payload is duplicate raw
		// wire bytes and only inflates WarmSet memory and CPU.
		r.Payload = ""
	}
	switch msg := r.Message.(type) {
	case *mysql.TextResultSet:
		if msg != nil {
			r.Message = stripMySQLRows(len(msg.Rows), func(i int) []mysql.ColumnEntry {
				if msg.Rows[i] == nil {
					return nil
				}
				return msg.Rows[i].Values
			})
		}
	case *mysql.BinaryProtocolResultSet:
		if msg != nil {
			r.Message = stripMySQLRows(len(msg.Rows), func(i int) []mysql.ColumnEntry {
				if msg.Rows[i] == nil {
					return nil
				}
				return msg.Rows[i].Values
			})
		}
	}
	return r
}

func stripMySQLRows(n int, rowValues func(int) []mysql.ColumnEntry) map[string]interface{} {
	if n == 0 {
		return nil
	}
	rows := make([]map[string]interface{}, 0, n)
	for i := 0; i < n; i++ {
		vals := rowValues(i)
		if len(vals) == 0 {
			continue
		}
		row := make(map[string]interface{}, len(vals))
		for j, cell := range vals {
			if cell.Value == nil {
				continue
			}
			k := cell.Name
			if k == "" {
				k = strconv.Itoa(j)
			}
			row[k] = cell.Value
		}
		if len(row) > 0 {
			rows = append(rows, row)
		}
	}
	if len(rows) == 0 {
		return nil
	}
	return map[string]interface{}{"rows": rows}
}

// textOf writes a decoded models.MockSpec payload's non-struct keys and scalars
// to sb, each on a line of its own, in a stable order — matching textFieldsForSpec.
func textOf(v interface{}, sb *strings.Builder) {
	var walk func(v interface{}, path string)
	walk = func(v interface{}, path string) {
		switch t := v.(type) {
		case map[string]interface{}:
			keys := make([]string, 0, len(t))
			for k := range t {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			for _, k := range keys {
				p := k
				if path != "" {
					p = path + "." + k
				}
				if !isSpecStructPath(p) {
					sb.WriteString(k)
					sb.WriteByte('\n')
				}
				walk(t[k], p)
			}
		case []interface{}:
			for i, child := range t {
				walk(child, path+"["+strconv.Itoa(i)+"]")
			}
		case string:
			sb.WriteString(t)
			sb.WriteByte('\n')
		case json.Number:
			sb.WriteString(t.String())
			sb.WriteByte('\n')
		case bool:
			sb.WriteString(strconv.FormatBool(t))
			sb.WriteByte('\n')
		}
	}
	walk(v, "")
}

// textFields is v's text as textOf writes it, with where each of its
// scalars and keys stands in it (rawField).
func textFields(v interface{}) (string, []rawField) {
	return textFieldsWithFilter(v, false)
}

// textFieldsForSpec is textFields for a decoded models.MockSpec payload:
// Go struct field names of models.MockSpec (such as "postgresV3", "query",
// "response") are omitted from the text and field slice so Keploy's own YAML
// schema keywords never match as data handed to the app, while map keys that
// carry real user data (HTTP headers, parameterStatus, BSON/JSON keys) remain.
func textFieldsForSpec(v interface{}) (string, []rawField) {
	return textFieldsWithFilter(v, true)
}

func textFieldsWithFilter(v interface{}, skipSpecStructKeys bool) (string, []rawField) {
	var sb strings.Builder
	var fields []rawField
	var walk func(v interface{}, path string)
	scalar := func(s, path string, key bool) {
		start := sb.Len()
		sb.WriteString(s)
		fields = append(fields, rawField{start: start, end: sb.Len(), path: path, key: key})
		sb.WriteByte('\n')
	}
	walk = func(v interface{}, path string) {
		switch t := v.(type) {
		case map[string]interface{}:
			keys := make([]string, 0, len(t))
			for k := range t {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			for _, k := range keys {
				p := k
				if path != "" {
					p = path + "." + k
				}
				if !skipSpecStructKeys || !isSpecStructPath(p) {
					scalar(k, p, true)
				}
				walk(t[k], p)
			}
		case []interface{}:
			for i, child := range t {
				walk(child, path+"["+strconv.Itoa(i)+"]")
			}
		case string:
			scalar(t, path, false)
		case json.Number:
			scalar(t.String(), path, false)
		case bool:
			scalar(strconv.FormatBool(t), path, false)
		}
	}
	walk(v, "")
	return sb.String(), fields
}

var (
	specStructPathsOnce sync.Once
	specStructPathsMap  map[string]bool
)

func specStructPaths() map[string]bool {
	specStructPathsOnce.Do(func() {
		specStructPathsMap = make(map[string]bool)
		collectStructJSONPaths(reflect.TypeOf(models.MockSpec{}), "", make(map[reflect.Type]bool), specStructPathsMap)
	})
	return specStructPathsMap
}

func collectStructJSONPaths(t reflect.Type, prefix string, active map[reflect.Type]bool, out map[string]bool) {
	for t.Kind() == reflect.Pointer || t.Kind() == reflect.Slice || t.Kind() == reflect.Array {
		t = t.Elem()
	}
	if t.Kind() != reflect.Struct || active[t] {
		return
	}
	active[t] = true
	defer delete(active, t)

	for i := 0; i < t.NumField(); i++ {
		sf := t.Field(i)
		if !sf.IsExported() {
			continue
		}
		tag := sf.Tag.Get("json")
		if tag == "-" {
			continue
		}
		name, _, _ := strings.Cut(tag, ",")
		if name == "" && sf.Anonymous {
			collectStructJSONPaths(sf.Type, prefix, active, out)
			continue
		}
		if name == "" {
			name = sf.Name
		}
		p := name
		if prefix != "" {
			p = prefix + "." + name
		}
		out[p] = true
		ft := sf.Type
		for ft.Kind() == reflect.Pointer || ft.Kind() == reflect.Slice || ft.Kind() == reflect.Array {
			ft = ft.Elem()
		}
		if ft.Kind() == reflect.Struct {
			collectStructJSONPaths(ft, p, active, out)
		}
	}
}

func isSpecStructPath(path string) bool {
	if !strings.ContainsRune(path, '[') {
		return specStructPaths()[path]
	}
	var b strings.Builder
	b.Grow(len(path))
	inBracket := false
	for i := 0; i < len(path); i++ {
		c := path[i]
		if c == '[' {
			inBracket = true
			continue
		}
		if inBracket {
			if c == ']' {
				inBracket = false
			}
			continue
		}
		b.WriteByte(c)
	}
	return specStructPaths()[b.String()]
}

// fieldOf is the field of x's text, as searched (texts: its text and its
// other forms, a stamp and an answer clock read blanked), that holds word w
// as a token, in its own text or in a declared form of it; "" when none
// does (w stands across two fields). answer: that field stands in x's
// answer, a value of it, not a key (answerPath): what x gave the
// application, not what the application sent.
func (dc *DriftCache) fieldOf(x Raw, texts [2]string, w string) (field string, answer bool) {
	if f, ok := fieldWith(x, texts, w); ok {
		return f.describe(), !f.key && answerPath(f.path)
	}
	return "", false
}

// fieldWith is the field fieldOf names; ok is false when none holds w.
func fieldWith(x Raw, texts [2]string, w string) (f rawField, ok bool) {
	eachFieldWith(x, texts, w, func(g rawField) bool {
		f, ok = g, true
		return false
	})
	return f, ok
}

// eachFieldWith calls yield on each field of x, its text as searched in
// texts[0], that holds word w as a token: first those that hold it in their
// own text, then those that hold it in a declared form of it (a field can
// come in both), each in x's order, until yield returns false. fieldWith is
// the first.
func eachFieldWith(x Raw, texts [2]string, w string, yield func(rawField) bool) {
	xb := x.payload()
	for _, f := range xb.fields {
		if f.end > len(texts[0]) {
			break
		}
		if ContainsToken(texts[0][f.start:f.end], w) && !yield(f) {
			return
		}
	}
	for _, f := range xb.fields {
		if f.end > len(texts[0]) {
			break
		}
		for _, form := range textForms(texts[0][f.start:f.end])[1:] {
			if ContainsToken(form, w) {
				if !yield(f) {
					return
				}
				break
			}
		}
	}
}

// wholeFieldOf is fieldOf of a drifted value's whole clock read (rec as
// recorded, live as F saw it) found in x: given where any field of x's
// answer that holds rec is one the full round does not refute the copy of
// (copiedInBoth), and then that field; else the first field that holds rec,
// unmarked. An answer can hold the recorded stamp at two fields (an
// upsert's createdAt and updatedAt, equal when record made the entity)
// while F's view holds the value F saw at the second only: the copy is the
// second's in both runs, and stays that answer's variable.
func (dc *DriftCache) wholeFieldOf(x Raw, texts [2]string, rec, live string) (field string, given bool) {
	first, ok := fieldWith(x, texts, rec)
	if !ok {
		return "", false
	}
	in := func(own string) bool { return containsWholeClock(own, live) }
	eachFieldWith(x, texts, rec, func(f rawField) bool {
		if !f.key && answerPath(f.path) && dc.copiedInBoth(x, f, in) {
			field, given = f.describe(), true
			return false
		}
		return true
	})
	if !given {
		field = first.describe()
	}
	return field, given
}

// copiedInBoth reports whether record's full round leaves field f of x, a
// field of x's answer that holds a drifted value's recorded value whole,
// the source of a whole copy (Place.givenWhole): F gave the application
// there what in finds (the value as F saw it), in its own text or a
// declared form of it, so the copy moved with its source; or x has no view
// by F (not served, or served changed with no view: ServedLive), and keploy
// cannot tell. False where F served x as recorded (Raw.AsRecorded) while
// the value moved, or gave the application, at the field of f's path in its
// view, another value, or no such field: the full round refutes the copy (a
// copy moves with its source), and the copy rule learns the read of the
// clock since the test began that both runs hold (classify).
func (dc *DriftCache) copiedInBoth(x Raw, f rawField, in func(own string) bool) bool {
	var view rawBody
	switch {
	case x.AsRecorded():
		view = x.payload()
	case x.Live():
		view = x.live.payload()
	default:
		return true
	}
	for _, g := range view.fields {
		if g.path == f.path && g.key == f.key && g.end <= len(view.text) {
			own := view.text[g.start:g.end]
			return in(own) || in(dc.rawExtra(own))
		}
	}
	return false
}

// sentOnly reports whether every field of x's text as searched (texts[0])
// that holds the whole clock read held, in its own text or in a declared
// form of it, stands in x's request (requestPath), and one does: an instant
// the application sent at x, which it made itself. False where one stands
// in x's answer, which the application was given, or where none holds it
// alone (it stands across two fields).
func sentOnly(x Raw, texts [2]string, held string) bool {
	found := false
	for _, f := range x.payload().fields {
		if f.end > len(texts[0]) {
			break
		}
		own := texts[0][f.start:f.end]
		holds := containsWholeClock(own, held)
		for _, form := range textForms(own)[1:] {
			if holds {
				break
			}
			holds = containsWholeClock(form, held)
		}
		if !holds {
			continue
		}
		if !requestPath(f.path) {
			return false
		}
		found = true
	}
	return found
}

// holdsToken reports whether a field's text own holds word w as a token, in
// its own text or in a declared form of it (fieldOf).
func holdsToken(own, w string) bool {
	if ContainsToken(own, w) {
		return true
	}
	for _, form := range textForms(own)[1:] {
		if ContainsToken(form, w) {
			return true
		}
	}
	return false
}

// swapHolds reports whether x, a connection's recorded start-up, holds what
// in finds (a word, a whole clock, an echoed moment) in a field a swap of
// start-ups can change: the connection's own backend pid or secret key
// (rawField.conn), or a field another start-up of raw recorded otherwise
// or lacks (a server parameter set per connection), or in no one field.
// text is x's text as searched. A field every start-up recorded alike (the
// protocol and server versions, the server's parameters: 0, 3, 16, 4096,
// on, UTC, UTF8 on Postgres 16) is no such field: whichever start-up F gave
// a connection, it carried the same word there, so a value that changed
// while it did not is read as any recording's word. False for any other
// mock.
func (x Raw) swapHolds(text string, raw []Raw, in func(own string) bool) bool {
	if !x.startUp {
		return false
	}
	held := false
	for _, f := range x.payload().fields {
		if f.end > len(text) || !in(text[f.start:f.end]) {
			continue
		}
		held = true
		if f.conn || x.differs(f, raw) {
			return true
		}
	}
	return !held
}

// differs reports whether a start-up of raw lacks x's field f, or recorded
// it otherwise: a swap of start-ups can change the word there. x itself,
// in raw too, never differs.
func (x Raw) differs(f rawField, raw []Raw) bool {
	own := x.payload().text[f.start:f.end]
	for _, y := range raw {
		if !y.startUp {
			continue
		}
		same := false
		for _, g := range y.payload().fields {
			if g.path == f.path && g.key == f.key {
				same = y.payload().text[g.start:g.end] == own
				break
			}
		}
		if !same {
			return true
		}
	}
	return false
}

// specNames are the names a mock file gives the spec's fields whose JSON
// names differ (an HTTP mock's req and resp, a Mongo mock's requests and
// responses, a generic mock's buffers).
var specNames = map[string]string{
	"Req": "req", "Res": "resp", "http2Req": "req", "http2Resp": "resp",
	"MongoRequests": "requests", "MongoResponses": "responses",
	"RequestBin": "genericrequests", "ResponseBin": "genericresponses", "Message": "message", "Origin": "origin",
}

// describe is f as a reason names it: by the names the mock file gives it
// ("spec.resp.header.Date").
func (f rawField) describe() string {
	var b strings.Builder
	b.WriteString("spec")
	for _, seg := range strings.Split(f.path, ".") {
		name, index := seg, ""
		if i := strings.IndexByte(seg, '['); i >= 0 {
			name, index = seg[:i], seg[i:]
		}
		if n, ok := specNames[name]; ok {
			name = n
		}
		b.WriteString("." + name + index)
	}
	if f.key {
		return "the name of " + b.String()
	}
	return b.String()
}

// dropKeys is v without what payloadKeys names of the spec itself (depth
// 0) and the timestamps of its requests and answers (depth 1): never a key
// of the payload's own values (a jsonb document's "metadata" or "created").
func dropKeys(v interface{}, depth int) interface{} {
	switch t := v.(type) {
	case map[string]interface{}:
		out := make(map[string]interface{}, len(t))
		for k, child := range t {
			lk := strings.ToLower(k)
			if depth == 0 && payloadKeys[lk] || depth == 1 && lk == "timestamp" {
				continue
			}
			out[k] = dropKeys(child, depth+1)
		}
		return out
	case []interface{}:
		out := make([]interface{}, len(t))
		for i, child := range t {
			out[i] = dropKeys(child, depth+1)
		}
		return out
	}
	return v
}

// commaFraction is a decimal comma's fraction after a time (a Python or
// Log4j stamp, "10:00:41,123 "): milli-, micro- or nanoseconds, then a
// zone, a space or the end.
var commaFraction = regexp.MustCompile(`^,(?:\d{3}){1,3}(?:[ Z+-]|$)`)

// containsWholeClock reports whether text holds clock read v as it stands:
// as a token that no longer clock read of the text strictly holds (one with
// more precision, a zone, or a date around it is a clock read of its own
// form). The same value whole is a whole repeated value, followed (a
// refusal, where it cannot be bound); "1760436041,42", the next column of a
// row, is still the second whole.
//
// The text's clock reads are read (clockSpans) only once v stands in it as a
// token, and once: the learn step asks this of every payload served earlier
// in the set, for each changed clock read (appearedIn), and a payload that
// does not hold v has no read to tell apart.
func containsWholeClock(text, v string) bool {
	if v == "" {
		return false
	}
	var spans [][]int
	read := false
	for i := 0; i <= len(text)-len(v); {
		j := strings.Index(text[i:], v)
		if j < 0 {
			return false
		}
		at := i + j
		if tokenAt(text, v, at) {
			if !read {
				spans, read = clockSpans(text), true
			}
			longer := false
			for _, sp := range spans {
				if sp[0] <= at && at+len(v) <= sp[1] && sp[1]-sp[0] > len(v) {
					// A comma after a datetime is as likely the next
					// field of a row as a decimal comma: it errs to
					// the whole value.
					if sp[0] == at && strings.HasPrefix(text[at+len(v):sp[1]], ",") && !commaFraction.MatchString(text[at+len(v):]) {
						continue
					}
					longer = true
					break
				}
			}
			if !longer {
				return true
			}
		}
		i = at + 1
	}
	return false
}

// escapeClock adds to set (clock words of a value) each raw word of s that
// is an escape's remnant glued to one ("3A41Z" of "%3A41Z", "n2026" of
// "\\n2026").
func escapeClock(s string, set map[string]bool) {
	hexDigit := func(c byte) bool { return c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F' }
	i := 0
	for _, seg := range segmentsBy(s, isWord) {
		w := seg.text
		if seg.word && i > 0 {
			switch {
			case s[i-1] == '%' && len(w) > 2 && hexDigit(w[0]) && hexDigit(w[1]) && set[w[2:]]:
				set[w] = true
			case s[i-1] == '\\' && len(w) > 1 && strings.IndexByte("nrtbf", w[0]) >= 0 && set[w[1:]]:
				set[w] = true
			}
		}
		i += len(w)
	}
}

// clockSpans are the spans of text each clock layout matches, layout by
// layout (containsWholeClock). A variable so a row can count the texts read.
var clockSpans = func(text string) [][]int {
	var spans [][]int
	for _, lay := range clockLayouts {
		spans = append(spans, lay.matches(lay.re, text, 0, len(text))...)
	}
	return spans
}

// b64Holds reports whether the text d's recorded encoded runs decode to
// (a JWT's claims) holds the recorded value of o whole, as it stands
// (containsWholeClock).
func (d *valueDrift) b64Holds(o *valueDrift) bool {
	if d.encodedRec == "" {
		return false
	}
	return containsWholeClock(d.encodedRec, o.rec) || o.decoded && containsWholeClock(d.encodedRec, o.decRec)
}

// ReadBack is where a value of a recorded answer was written earlier in this
// run, by a write the read is linked to, with another value than its
// recording's: the request place, held whole, of the earliest exchange served
// before that marked a place a variable can hold Written into record
// (Seen.Record), whose recorded value is r's and whose live value differs
// from it. record is the record the read names, as the adapter names it (the
// record its filter or its identity names); "" for a read the adapter links
// to no record, which reads nothing back.
//
// That is where the value was first stored, so every read of it, and every
// later write that carries it on, follows one variable. A call that answers
// with what an earlier call wrote (a time, a code the application made and
// stored) is then answered with what this run wrote there: r's place is an
// answer place of the variable bound at that earlier place.
//
// What decides is the evidence alone: the write drifted, the adapter marked
// the place Written, and the read names the record it wrote. A value is read
// back whatever its length, script or type (the request place's type is not
// compared with r's: an id stored as a number is read back as text), and a
// value no linked write stored is never read back, however it looks.
//
// Every write into the record of r's recorded value is a value r may be, and
// the evidence does not say which write r reads: another field's, or a later
// write of one field (which carries the value on when it holds the same live
// value, and replaces it when it holds another). One at no place a variable
// can hold is one too: the store answers what it wrote all the same, though
// no variable is bound there. r is read back only when every such write holds
// one live value, other than the recorded one: a write that drifted to
// another, one that kept the recorded value, and one whose live value F
// could not read ("": it may hold anything) are each another value r may be,
// in whichever order they came, so r is read back from none, and its drift
// stays unexplained.
func ReadBack(r Leaf, record string, earlier []Earlier) (Place, bool) {
	if r.Unnamed || r.Value == "" || record == "" {
		return Place{}, false
	}
	served := append([]Earlier(nil), earlier...)
	sort.SliceStable(served, func(i, j int) bool { return served[i].At.Before(served[j].At) })
	var first Place
	found := false
	// live is the live value every write of r's recorded value holds, once
	// one was seen (wrote).
	live, wrote := "", false
	for _, e := range served {
		if e.Given {
			continue
		}
		for _, s := range e.Seen {
			if s.Side != Request || !s.Written || s.Record != record || s.Leaf.Value != r.Value {
				continue
			}
			if !wrote {
				live, wrote = s.Live, true
			} else if s.Live != live {
				return Place{}, false
			}
			if s.Place == "" || found {
				continue
			}
			first = Place{Mock: e.Mock, Side: Request, Path: s.Leaf.Path, Noise: s.Leaf.Noise,
				Var: s.Place, Live: s.Live, Whole: true, Own: e.Own, Run: e.Run, Name: s.Name}
			found = true
		}
	}
	// No write is at a place a variable can hold, the writes kept the
	// recorded value, or F could not read it: nothing this run wrote is r's.
	if !found || live == r.Value || live == "" {
		return Place{}, false
	}
	return first, true
}

// Named is e with each request place that holds one of vars (as its bind or
// a use) naming that variable (Seen.Name), the first by name when two hold
// one place, and each request leaf clocks (the call's learn step's clock
// reads, by leaf path, as MockSpec.Clocks keys them) holds as a plain read
// marked so (Seen.Clock), and each such leaf with the read it holds
// (Seen.Offset). An echo is not named: it is its call's alone, and
// a later call that reads its value back binds it there as a variable of the
// test (ReadBack). e's own Seen is left as it was: the result holds a copy,
// with no name or mark at any other place.
func Named(e Earlier, vars models.MockVariables, clocks map[string]models.ClockOffset) Earlier {
	names := make([]string, 0, len(vars))
	for name := range vars {
		names = append(names, name)
	}
	sort.Strings(names)
	at := map[string]string{}
	subLeaf := map[string]bool{}
	used := map[string]bool{}
	recordPlace := func(raw, name string, isUse bool) {
		if raw == "" {
			return
		}
		if at[raw] == "" {
			at[raw] = name
		}
		if addr, err := variables.ParseAddress(raw); err == nil {
			if base := addr.Place.String(); base != "" {
				if len(addr.Steps) > 0 || addr.Word >= 0 {
					subLeaf[base] = true
				}
				if isUse {
					used[base] = true
				}
			}
		} else if isUse {
			used[raw] = true
		}
	}
	for _, name := range names {
		v := vars[name]
		if v.Echo {
			continue
		}
		recordPlace(v.Bind, name, false)
		for _, u := range v.Use {
			recordPlace(u, name, true)
		}
	}
	e.Seen = append([]Seen(nil), e.Seen...)
	for i, s := range e.Seen {
		e.Seen[i].Name = ""
		e.Seen[i].SubLeaf = false
		e.Seen[i].Used = false
		if s.Side == Request && s.Place != "" {
			e.Seen[i].Name = at[s.Place]
			e.Seen[i].SubLeaf = subLeaf[s.Place]
			e.Seen[i].Used = used[s.Place]
		}
		o, clock := clocks[s.Leaf.Path]
		e.Seen[i].Clock = s.Side == Request && clock && o.Plain()
		e.Seen[i].Offset = nil
		if s.Side == Request && clock {
			o.Why = ""
			e.Seen[i].Offset = &o
		}
	}
	return e
}

// readIDParts sets d.idParts from the value's declared forms (recorded,
// live), after its tokens (recTok, liveTok) are read.
func (d *valueDrift) readIDParts(forms [][2]string) {
	for side := 0; side < 2; side++ {
		otherTok := d.liveTok
		if side == 1 {
			otherTok = d.recTok
		}
		heldByOther := func(t string) bool {
			for _, tok := range otherTok {
				if tok[t] {
					return true
				}
			}
			return false
		}
		inside, outside := map[string]map[string]bool{}, map[string]bool{}
		for _, f := range forms {
			for _, id := range wordsBy(f[side], idByte) {
				fine := map[string]bool{}
				for _, word := range []func(byte) bool{isWord, wordByte} {
					for _, w := range wordsBy(id, word) {
						fine[w] = true
					}
				}
				whole := len(fine) > 1 && !heldByOther(id)
				for w := range fine {
					if heldByOther(w) {
						whole = false
					}
				}
				for w := range fine {
					if !whole || w == id {
						outside[w] = true
						continue
					}
					if inside[w] == nil {
						inside[w] = map[string]bool{}
					}
					for o := range fine {
						if o != w {
							inside[w][o] = true
						}
					}
				}
			}
		}
		for w, others := range inside {
			if !outside[w] {
				if d.idParts[side] == nil {
					d.idParts[side] = map[string]map[string]bool{}
				}
				d.idParts[side][w] = others
			}
		}
	}
}

// minSubPartLen is the minimum rune length for a sub-word or sub-piece sliced
// out of a longer multi-part value that changed in multiple non-clock words
// (e.g. a random decimal "123.45" -> "789.12", numeric "12.34" -> "56.78", IP,
// JSONB with multiple random fields, or composite random token) to be treated
// as provenance against earlier places or payloads. Whole-value matches
// (part == whole), single-word counter/prefix drifts ("k-1" -> "k-3",
// "batch-00" -> "batch-07", "q-1" -> "q-2"), timestamps/instants, and decoded
// runs are never suppressed.
const minSubPartLen = 3

// instantWordSet returns whether any instant span covers all of s, and the
// set of isWord tokens inside every instant span of s.
func instantWordSet(s string) (whole bool, words map[string]bool) {
	spans := instantSpans(s)
	if len(spans) == 0 {
		return false, nil
	}
	words = map[string]bool{}
	for _, sp := range spans {
		if sp.start == 0 && sp.end == len(s) {
			whole = true
		}
		for w := range tokensBy(s[sp.start:sp.end], isWord) {
			words[w] = true
		}
	}
	return whole, words
}

func (v *valueDrift) inInstantToken(t string, recorded bool) bool {
	if len(v.instants) == 0 {
		return false
	}
	s := v.rec
	if !recorded {
		s = v.live
	}
	_, words := instantWordSet(s)
	return words[t]
}

func isClockToken(part string, recorded bool, cs clockSet) bool {
	if clockSide(part, recorded, []clockSet{cs}) {
		return true
	}
	for w := range tokensBy(part, isWord) {
		if clockSide(w, recorded, []clockSet{cs}) {
			return true
		}
	}
	return false
}

func (v *valueDrift) hasMultipleChangedWords() bool {
	if v.clock.whole || len(v.lost) == 0 || len(v.gained) == 0 {
		return false
	}
	recSet := tokensBy(v.rec, isWord)
	liveSet := tokensBy(v.live, isWord)
	if (v.decoded || len(v.instants) > 0) && (len(recSet) < 4 || len(liveSet) < 4) {
		return false
	}
	var recInstWords, liveInstWords map[string]bool
	if len(v.instants) > 0 {
		recWhole, rw := instantWordSet(v.rec)
		liveWhole, lw := instantWordSet(v.live)
		if recWhole || liveWhole {
			return false
		}
		recInstWords, liveInstWords = rw, lw
	}
	recChanged := 0
	for t := range recSet {
		if !liveSet[t] && !isClockToken(t, true, v.clock) && !recInstWords[t] {
			recChanged++
			if recChanged >= 2 {
				break
			}
		}
	}
	if recChanged < 2 {
		return false
	}
	liveChanged := 0
	for t := range liveSet {
		if !recSet[t] && !isClockToken(t, false, v.clock) && !liveInstWords[t] {
			liveChanged++
			if liveChanged >= 2 {
				return true
			}
		}
	}
	return false
}

// subPartCountsAsEvidence reports whether a sub-word or sub-piece sliced out
// of a longer multi-part value carries enough length and entropy to count as
// provenance evidence (>= minSubPartLen runes AND >= unreadFloorBits bits).
// 1-2 character fragments carry at most 2*log2(36) ≈ 10.34 bits (< 11 bits),
// while 3+ letters/hex or 4+ digits cross both thresholds.
func subPartCountsAsEvidence(part string) bool {
	return utf8.RuneCountInString(part) >= minSubPartLen && wordBits(part) >= unreadFloorBits
}

func (v *valueDrift) chanceShortSubPart(part, whole string, recorded bool) bool {
	if part == whole || subPartCountsAsEvidence(part) {
		return false
	}
	if isClockToken(part, recorded, v.clock) || v.inInstantToken(part, recorded) {
		return false
	}
	if v.decoded && !tokensBy(whole, isWord)[part] && !tokensBy(whole, wordByte)[part] {
		return false
	}
	return v.hasMultipleChangedWords()
}

// rawHoldsLiveGain reports whether x was served with a stated live view that
// holds an evidence-sized word v gained (subPartCountsAsEvidence), showing x
// co-drifted with v rather than colliding by chance on a 1-2 character
// sub-part.
func rawHoldsLiveGain(x Raw, v *valueDrift) bool {
	if !x.served || !x.Live() {
		return false
	}
	liveText := x.live.payload().text
	if liveText == "" {
		return false
	}
	for i := range readings {
		for g := range v.gained[i] {
			if !subPartCountsAsEvidence(g) {
				continue
			}
			if ContainsToken(liveText, g) {
				return true
			}
		}
	}
	return false
}

// randomTokenChanceMaxLen is the maximum length of a delimiter-split sub-word
// inside an opaque base64url random token that pruneRandomTokenSubWords treats
// as a chance fragment (1-3 characters, such as "a" or "x9" between '-'/'_'
// inside a 43-character random API key). Any sub-word of 4 or more characters
// (including short integer IDs such as 4821 or 48213377) is always preserved.
const randomTokenChanceMaxLen = 3

// pruneRandomTokenSubWords prunes 1-3 character chance sub-words from a
// whole-leaf URL-safe base64url random token (randomToken: >= tokenBits of
// changed base64url entropy, not hex-only, not decoded text) in
// ClassifyFollowing/ClassifyGiven. Without this, '-' or '_' inside a random
// base64url token (for example "kep_<43-char-base64url>") splits into 1-3
// character fragments under isWord/wordByte that collide by chance with
// unrelated earlier mocks, while readIDParts is defeated by a shared prefix
// such as "kep_".
//
// Whole-token forms (which idByte holds intact in lost[2]/gained[2]) and every
// sub-word of 4 or more characters are always preserved so real whole copies
// and embedded IDs (including 4-to-9-digit integer IDs inside composites) are
// never suppressed. Standard base64 tokens containing '+', '/', or '=' are
// skipped automatically because idByte does not hold them whole in lost[2].
func (d *valueDrift) pruneRandomTokenSubWords() {
	if d.decoded || !randomToken(d.rec, d.live) {
		return
	}
	// Never prune unless idByte (readings[2]) holds both whole values (this
	// also skips standard base64 with '+', '/', '='), so eachChanged can never
	// become vacuous.
	if len(d.lost) <= 2 || len(d.gained) <= 2 || !d.lost[2][d.rec] || !d.gained[2][d.live] {
		return
	}
	// Strip shared literal prefix/suffix (e.g. "REF-" on a prefixed hex ID vs
	// "kep_" on a base64url API key): only prune when the changed body itself
	// is a non-hex opaque base64url token containing '-' or '_' that would
	// otherwise fragment it into chance sub-words.
	head := 0
	for head < min(len(d.rec), len(d.live)) && d.rec[head] == d.live[head] {
		head++
	}
	r, l := d.rec[head:], d.live[head:]
	for len(r) > 0 && len(l) > 0 && r[len(r)-1] == l[len(l)-1] {
		r, l = r[:len(r)-1], l[:len(l)-1]
	}
	hexOnly := func(s string) bool { return strings.Trim(strings.ToLower(s), "-_0123456789abcdef") == "" }
	if hexOnly(r) || hexOnly(l) || (!strings.ContainsAny(r, "-_") && !strings.ContainsAny(l, "-_")) {
		return
	}
	keepRec := func(t string) bool {
		return t == d.rec || strings.EqualFold(t, d.rec) || len(t) > randomTokenChanceMaxLen
	}
	keepLive := func(t string) bool {
		return t == d.live || strings.EqualFold(t, d.live) || len(t) > randomTokenChanceMaxLen
	}
	for i := range d.lost {
		for t := range d.lost[i] {
			if !keepRec(t) {
				delete(d.lost[i], t)
			}
		}
		for t := range d.gained[i] {
			if !keepLive(t) {
				delete(d.gained[i], t)
			}
		}
		for t := range d.movedRec[i] {
			if !keepRec(t) {
				delete(d.movedRec[i], t)
			}
		}
		for t := range d.movedLive[i] {
			if !keepLive(t) {
				delete(d.movedLive[i], t)
			}
		}
	}
	kept := d.pieces[:0]
	keptWords := d.pieceWords[:0]
	for i, p := range d.pieces {
		if keepRec(p.rec) || keepLive(p.live) {
			kept = append(kept, p)
			keptWords = append(keptWords, d.pieceWords[i])
		}
	}
	d.pieces, d.pieceWords = kept, keptWords
}

// insideAnotherID reports whether t, a word of value v (recorded, or as it
// stands now) found in x, an earlier recording (served or unserved), is no
// source of v there: t stands in v only inside ids that changed whole
// (idParts), and x's searched texts hold it only inside other ids
// (heldAsID): ids that hold no other word of v's id around it. An id that
// changed in every word was made or copied as one, so a colliding sub-word
// (such as a 4-hex group of a random v4 UUID) inside an unrelated id is no
// source of v. Where x holds the word as an id of its own, or inside an id
// that holds another word of v's id (v's id whole, or a part of it), or
// v's id kept a word, x stays a candidate source.
func insideAnotherID(v *valueDrift, texts [2]string, t string, recorded bool) bool {
	side := 1
	if recorded {
		side = 0
	}
	others, ok := v.idParts[side][t]
	if !ok {
		return false
	}
	return !heldAsID(texts[0], t, others) && !heldAsID(texts[1], t, others)
}

// wordInsideAnotherID reports whether w, a changed word of d (on side
// recorded), stands in d only inside ids that changed whole (idParts) and
// text holds w only inside unrelated ids (!heldAsID).
func (d *valueDrift) wordInsideAnotherID(text, w string, recorded bool) bool {
	side := 1
	if recorded {
		side = 0
	}
	others, ok := d.idParts[side][w]
	if !ok {
		return false
	}
	return !heldAsID(text, w, others)
}

// heldAsID reports whether s holds the word t as an id of its own, or
// inside an id (a run of idByte) that holds one of others, other words of
// the id t stands in, as a word too.
func heldAsID(s, t string, others map[string]bool) bool {
	if t == "" {
		return false
	}
	for i := 0; i <= len(s)-len(t); {
		j := strings.Index(s[i:], t)
		if j < 0 {
			return false
		}
		at := i + j
		i = at + 1
		if at > 0 && isWord(s[at-1]) || at+len(t) < len(s) && isWord(s[at+len(t)]) {
			continue // inside a longer word: not the word t
		}
		from, to := at, at+len(t)
		for from > 0 && idByte(s[from-1]) {
			from--
		}
		for to < len(s) && idByte(s[to]) {
			to++
		}
		if from == at && to == at+len(t) {
			return true
		}
		for _, word := range []func(byte) bool{isWord, wordByte} {
			for _, w := range wordsBy(s[from:to], word) {
				if w != t && others[w] {
					return true
				}
			}
		}
	}
	return false
}
