package models

// LiveConnectionUse says a test case's request needed a live connection that
// someone else had opened to the application, which a replay never has.
//
// Some applications answer a request by asking a question of their own down a
// connection a client opened to them: a reverse tunnel an agent dials in and
// keeps open (HTTP/2 or HTTP/1 sent the other way), a WebSocket, a channel
// keploy cannot read. A replay starts the application with no such client
// connected, so the question has nowhere to go and the answer differs, though
// nothing in the application changed. The recorder sets it on the test case
// (TestCase.LiveConnection) when, while the test's request ran, the
// application asked questions on such a connection: the test cannot be
// replayed as recorded, and its failure is no Bug of the application.
type LiveConnectionUse struct {
	// Kind is how the application used the connection: LiveConnectionReverseHTTP2,
	// LiveConnectionReverseHTTP1, LiveConnectionOpaque or
	// LiveConnectionOpensChannel.
	Kind string `json:"kind" yaml:"kind" bson:"kind,omitempty"`
	// Link is how the recorder tied that use to this test's request:
	// LiveLinkContent, LiveLinkTime or LiveLinkUnreadable.
	Link string `json:"link" yaml:"link" bson:"link,omitempty"`
	// Path is the method and path of the question the application sent down
	// the connection, where it could be read: no query values, no body.
	Path string `json:"path,omitempty" yaml:"path,omitempty" bson:"path,omitempty"`
	// Detail is a short note from the recorder on what made the link, or
	// what it could not read; it names no value of the request.
	Detail string `json:"detail,omitempty" yaml:"detail,omitempty" bson:"detail,omitempty"`
}

// The kinds of live connection use (LiveConnectionUse.Kind).
const (
	// LiveConnectionReverseHTTP2 is HTTP/2 the application sent as the
	// client down a connection a peer opened to it (a reverse tunnel).
	LiveConnectionReverseHTTP2 = "reverse-http2"
	// LiveConnectionReverseHTTP1 is an HTTP/1 request the application sent
	// down a connection a peer opened to it.
	LiveConnectionReverseHTTP1 = "reverse-http1"
	// LiveConnectionOpaque is a connection a peer opened whose bytes keploy
	// does not parse (a WebSocket, an unknown binary protocol, ciphertext):
	// the application wrote to it and the peer answered.
	LiveConnectionOpaque = "opaque"
	// LiveConnectionOpensChannel is the test's own request opening the live
	// channel: the HTTP upgrade (101 Switching Protocols) that starts it.
	LiveConnectionOpensChannel = "opens-live-channel"
)

// How the recorder tied a live connection use to a test's request
// (LiveConnectionUse.Link).
const (
	// LiveLinkContent: the question the application sent down the connection
	// carried the test's request: its method and path, or an id the request
	// carried.
	LiveLinkContent = "content"
	// LiveLinkTime: the application used the connection while the test's
	// request ran, and nothing in the question named the request.
	LiveLinkTime = "time"
	// LiveLinkUnreadable: a live connection of the application's pod was open
	// while the test's request ran and keploy could not read it.
	LiveLinkUnreadable = "unreadable"
)
