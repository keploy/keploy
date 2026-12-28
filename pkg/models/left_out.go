package models

import (
	"context"
	"time"
)

// A REQUEST LEFT OUT OF ITS RECORDING, TOLD TO THE RECORDING'S OWNER.
//
// A request the app served can end with no saved test case after the calls it
// made were handed on: they stay among the recording's mocks, owned by no
// test. A replay that derives the recording's background traffic from its
// saved test cases' windows would read such a call as the application's own
// work, and excuse a later test's miss of the same call. The left-out
// request's [start, end] span lets it tell the two apart
// (MockFilterParams.LeftOutWindows).
//
// An agent tells the spans it knows of on its test-case stream (LeftOutPart),
// and the recorder adds those of the test cases it does not save itself. Both
// reach the receiver of the recording's context (WithLeftOutReceiver); a
// recording without one keeps none.

// LeftOutPart is the form name of a multipart part of an agent's test-case
// stream that carries a LeftOutRequest. A client that predates it skips it, as
// it skips every part it does not know.
const LeftOutPart = "left-out"

// LeftOutVersion is the schema version of a LeftOutRequest.
const LeftOutVersion = 1

// Why a request was left out, as LeftOutRequest.Reason names it. A reader
// takes one it does not know as it is.
const (
	// LeftOutUnrecordedConnection: a connection of the app stopped being
	// recorded, or lost bytes, while it ran.
	LeftOutUnrecordedConnection = "unrecorded_connection"
	// LeftOutMemoryPressure: the memory guard's pause overlapped it.
	LeftOutMemoryPressure = "memory_pressure"
	// LeftOutLostMock: a mock it needs was lost.
	LeftOutLostMock = "lost_mock"
	// LeftOutInvalidWindow: its response is not dated after its request; the
	// span is widened (LeftOutSpan).
	LeftOutInvalidWindow = "invalid_window"
	// LeftOutStreamRefused: the stream did not take its test case.
	LeftOutStreamRefused = "stream_refused"
	// LeftOutEncodeFailed: its test case could not be encoded.
	LeftOutEncodeFailed = "encode_failed"
	// LeftOutNotHandedOn: its test case never reached its recording's stream
	// (the ingress ended first, or no stream took it in time).
	LeftOutNotHandedOn = "not_handed_on"
	// LeftOutOverSizeLimit: it is over keploy's size limit for a test case.
	LeftOutOverSizeLimit = "over_size_limit"
	// LeftOutUnreadable: its request or response could not be read or decoded.
	LeftOutUnreadable = "unreadable"
)

// LeftOutRequest is the span of a request that was left out of the recording,
// and why.
type LeftOutRequest struct {
	Version int       `json:"version"`
	Start   time.Time `json:"start"`
	End     time.Time `json:"end"`
	Reason  string    `json:"reason"`
}

// LeftOutInvalidWindowPad is the least a left-out request's span is widened by
// on each side when its timestamps do not order (LeftOutSpan);
// LeftOutInvalidWindowPadMax the most: stamps that disagree by more tell no
// span.
const (
	LeftOutInvalidWindowPad    = time.Second
	LeftOutInvalidWindowPadMax = 5 * time.Second
)

// LeftOutSpan is the span told for a left-out request stamped start and end:
// [start, end] when they order. When they do not, the stamps do not say when
// it ran: the span is [min - pad, max + pad], with pad the larger of how far
// they disagree and LeftOutInvalidWindowPad. A wider span keeps more calls off
// the background list, so ok is false, and no span is told, when they disagree
// by more than LeftOutInvalidWindowPadMax, or when one is missing.
func LeftOutSpan(start, end time.Time) (from, to time.Time, ok bool) {
	if start.IsZero() || end.IsZero() {
		return time.Time{}, time.Time{}, false
	}
	// By the wall clock, which is what is told (IsInvertedWindow).
	start, end = start.Round(0), end.Round(0)
	if end.After(start) {
		return start, end, true
	}
	by := start.Sub(end)
	if by > LeftOutInvalidWindowPadMax {
		return time.Time{}, time.Time{}, false
	}
	pad := max(by, LeftOutInvalidWindowPad)
	return end.Add(-pad), start.Add(pad), true
}

// NewLeftOutRequest is the LeftOutRequest of a request stamped start and end,
// left out for reason; ok is false when they tell no span (LeftOutSpan).
func NewLeftOutRequest(start, end time.Time, reason string) (r LeftOutRequest, ok bool) {
	from, to, ok := LeftOutSpan(start, end)
	if !ok {
		return LeftOutRequest{}, false
	}
	return LeftOutRequest{Version: LeftOutVersion, Start: from.UTC(), End: to.UTC(), Reason: reason}, true
}

type leftOutReceiverKey struct{}

// WithLeftOutReceiver returns a context on which a recording hands receive
// each request left out of it (HandLeftOut). receive may be called from
// several goroutines at once, and must not block for long: the recording's
// test-case stream waits for it. It travels in the context, as
// WithMockDocReceiver's does, so the interfaces a recording's embedder
// implements stay as they are. A nil receive is ignored.
func WithLeftOutReceiver(ctx context.Context, receive func(LeftOutRequest)) context.Context {
	if receive == nil {
		return ctx
	}
	return context.WithValue(ctx, leftOutReceiverKey{}, receive)
}

// HandLeftOut hands r to the receiver WithLeftOutReceiver installed on ctx.
// Without one, or for a span that does not order, it does nothing.
func HandLeftOut(ctx context.Context, r LeftOutRequest) {
	if r.Start.IsZero() || !r.End.After(r.Start) {
		return
	}
	if receive, ok := ctx.Value(leftOutReceiverKey{}).(func(LeftOutRequest)); ok {
		receive(r)
	}
}
