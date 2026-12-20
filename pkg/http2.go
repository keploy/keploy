// Package pkg provides common utilities for gRPC and HTTP/2 handling
package pkg

import (
	"bytes"
	"compress/flate"
	"compress/gzip"
	"compress/zlib"
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/protocolbuffers/protoscope"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/neterr"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
	"golang.org/x/net/http2"
	"golang.org/x/net/http2/hpack"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/stats"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

// HTTP/2 constants
const (
	// DefaultMaxFrameSize is the default maximum frame size as per HTTP/2 spec (16KB)
	DefaultMaxFrameSize = 16384
	// MaxFrameSize is the maximum allowed frame size (16MB)
	MaxFrameSize = 16777215 // 2^24 - 1
	// HTTP2Preface is the HTTP/2 connection preface
	HTTP2Preface        = "PRI * HTTP/2.0\r\n\r\nSM\r\n\r\n"
	MaxDynamicTableSize = 8192
)

// rawMessage is a wrapper for byte slices to satisfy the proto.Message interface.
type rawMessage struct {
	data []byte
}

func (m *rawMessage) Reset()         { *m = rawMessage{} }
func (m *rawMessage) String() string { return string(m.data) }
func (*rawMessage) ProtoMessage()    {}

// passthroughCodec keeps 'proto' on the wire but avoids re-encoding.
type passthroughCodec struct{}

func (passthroughCodec) Name() string { return "proto" } // server already knows this one
func (passthroughCodec) Marshal(v interface{}) ([]byte, error) {
	if m, ok := v.(*rawMessage); ok {
		return m.data, nil // send bytes exactly as we received them
	}
	return proto.Marshal(v.(proto.Message))
}
func (passthroughCodec) Unmarshal(data []byte, v interface{}) error {
	if m, ok := v.(*rawMessage); ok {
		m.data = append([]byte(nil), data...)
		return nil
	}
	return proto.Unmarshal(data, v.(proto.Message))
}

// createLengthPrefixedMessage creates a GrpcLengthPrefixedMessage from a raw message payload.
func createLengthPrefixedMessage(data []byte) models.GrpcLengthPrefixedMessage {
	return models.GrpcLengthPrefixedMessage{
		CompressionFlag: 0,
		MessageLength:   uint32(len(data)),
		DecodedData:     protoscope.Write(data, protoscope.WriterOptions{}),
	}
}

// FrameReader reads the frames of one direction of an HTTP/2 connection, one
// complete frame at a time, in order, with one Framer for all of them. A
// header block a peer splits across a HEADERS frame and CONTINUATION frames
// (one larger than a frame) is one block (RFC 9113 §6.10): the Framer accepts
// the CONTINUATION frames that follow a HEADERS frame without END_HEADERS,
// and refuses any other frame between them, as the RFC does. Each frame read
// alone, by a Framer that had seen no frame before it, a CONTINUATION was
// refused as following no HEADERS frame, and the parser of that direction gave
// up on the connection.
//
// A frame it returns is valid until the next ReadFrame (the Framer reuses its
// buffer).
type FrameReader struct {
	src frameSource
	fr  *http2.Framer
}

// frameSource is what a FrameReader's Framer reads: the frame ReadFrame was
// given.
type frameSource struct{ b []byte }

func (s *frameSource) Read(p []byte) (int, error) {
	if len(s.b) == 0 {
		return 0, io.EOF
	}
	n := copy(p, s.b)
	s.b = s.b[n:]
	return n, nil
}

// NewFrameReader is a FrameReader for one direction of a connection, from its
// first frame (after the client's preface).
func NewFrameReader() *FrameReader {
	r := &FrameReader{}
	r.fr = http2.NewFramer(nil, &r.src) // reads frames up to MaxFrameSize
	return r
}

// ReadFrame reads data, exactly one complete frame (its header and payload),
// as the next frame of the direction.
func (r *FrameReader) ReadFrame(data []byte) (http2.Frame, error) {
	r.src.b = data
	frame, err := r.fr.ReadFrame()
	if err != nil {
		if detail := r.fr.ErrorDetail(); detail != nil {
			return nil, fmt.Errorf("%w: %v", err, detail)
		}
		return nil, err
	}
	if left := len(r.src.b); left > 0 {
		r.src.b = nil
		return nil, fmt.Errorf("%d bytes after the frame", left)
	}
	return frame, nil
}

// HTTP2StreamState represents the state of an HTTP/2 stream
type HTTP2StreamState struct {
	// Stream identification
	ID        uint32
	RequestID string
	ParentID  string

	// Timing
	startTime time.Time
	endTime   time.Time
	// startPaused: recording was paused as the request's first frame was
	// read (HandleFrameRead).
	startPaused bool

	// ===== Request (incoming frames) =====
	reqHeaderFrags       [][]byte
	reqHeadersReceived   bool
	reqDataFrames        [][]byte
	reqEndStreamReceived bool
	// reqEndsWithBlock: a HEADERS frame with END_STREAM began the header
	// block still open; the stream ends at that block's end.
	reqEndsWithBlock bool

	// ===== Response (outgoing frames) =====
	respHeaderFrags       [][]byte
	respHeadersReceived   bool
	respTrailersReceived  bool
	respDataFrames        [][]byte
	respEndStreamReceived bool
	// respEndsWithBlock: as reqEndsWithBlock, for the response.
	respEndsWithBlock bool

	// gRPC specific state
	grpcReq  *models.GrpcReq
	grpcResp *models.GrpcResp

	// Each side's DATA bytes once it has ended, and its header fields as
	// they came, every value of a repeated name kept (GrpcHeaders keeps
	// one): the request's own block, the response's, and its trailers'.
	// What they are is decided once the stream is complete
	// (GetCompleteStreams): a gRPC call's messages, or an HTTP request's
	// bodies and headers. The response's side can end before the request's
	// header block, read on the other direction's goroutine, says which.
	reqRaw, respRaw                      []byte
	reqFields, respFields, trailerFields []hpack.HeaderField

	// answerNoted: the stream, an HTTP request, has been listed with its
	// answer's headers (TakeAnswered); answerUntaken: and not taken yet, so
	// whether its answer is recorded is still to be decided, and it is not
	// handed on complete (GetCompleteStreams) until it is. dropped: its
	// answer is not recorded (Drop): its bytes are not kept, and it is
	// forgotten once complete.
	answerNoted, answerUntaken, dropped bool

	// Completion
	isComplete bool
}

// HTTP2Stream represents a complete HTTP/2 stream
type HTTP2Stream struct {
	ID       uint32
	GRPCReq  *models.GrpcReq
	GRPCResp *models.GrpcResp
	// RequestPaused reports that recording was paused as the request's first
	// frame was read (HandleFrameRead): the order of the read and the pause,
	// not the request's time, puts the call in the pause.
	RequestPaused bool
	// HTTPReq and HTTPResp, set in place of GRPCReq and GRPCResp, are a
	// stream that is not a gRPC call (its content-type is not
	// application/grpc...) as the HTTP request and response it is: an HTTP
	// request sent over cleartext HTTP/2 (h2c), which shares gRPC's
	// preface, not its framing. ReqTime and RespTime are its request's first
	// frame's time and its response's end.
	HTTPReq           *http.Request
	HTTPResp          *http.Response
	ReqTime, RespTime time.Time
	// MessageErr, when set, says a gRPC call's compressed message cannot be
	// inflated (ErrUndecodableGrpcMessage), or a side's messages, inflated
	// and together, come to more than the test-case size limit
	// (ErrDecompressedTooLarge): the call is no test case.
	MessageErr error
}

// DefaultStreamManager implements stream management
type DefaultStreamManager struct {
	mutex   sync.RWMutex
	streams map[uint32]*HTTP2StreamState
	buffer  []byte
	logger  *zap.Logger

	// Two separate HPACK decoders: one per direction
	decoderIn  *hpack.Decoder // incoming (client -> server)
	decoderOut *hpack.Decoder // outgoing (server -> client)

	// answered: HTTP requests whose answer's headers have come, not taken
	// yet (TakeAnswered).
	answered []*HTTP2Stream
}

// NewStreamManager creates a new stream manager
func NewStreamManager(logger *zap.Logger) *DefaultStreamManager {
	return &DefaultStreamManager{
		streams:    make(map[uint32]*HTTP2StreamState),
		buffer:     make([]byte, 0, DefaultMaxFrameSize),
		logger:     logger,
		decoderIn:  hpack.NewDecoder(MaxDynamicTableSize, nil),
		decoderOut: hpack.NewDecoder(MaxDynamicTableSize, nil),
	}
}

// HandleFrame processes an HTTP/2 frame
// isOutgoing=false => incoming (client->server) => REQUEST side
// isOutgoing=true  => outgoing (server->client) => RESPONSE side
func (sm *DefaultStreamManager) HandleFrame(frame http2.Frame, isOutgoing bool, frameTime time.Time) error {
	return sm.HandleFrameRead(frame, isOutgoing, frameTime, false)
}

// HandleFrameRead processes an HTTP/2 frame as HandleFrame does, and notes
// whether recording was paused (pausedAtRead) as the frame was read: when the
// frame is its stream's first request frame, the stream it completes says so
// (HTTP2Stream.RequestPaused).
func (sm *DefaultStreamManager) HandleFrameRead(frame http2.Frame, isOutgoing bool, frameTime time.Time, pausedAtRead bool) error {
	sm.mutex.Lock()
	defer sm.mutex.Unlock()

	streamID := frame.Header().StreamID
	if streamID == 0 {
		// Handle SETTINGS frames to keep HPACK decoders in sync with
		// the negotiated dynamic table size. Without this, the decoders
		// stay at the initial MaxDynamicTableSize (8192) and fail to
		// decode headers when the peer negotiates a larger table via
		// SETTINGS_HEADER_TABLE_SIZE.
		if sf, ok := frame.(*http2.SettingsFrame); ok && !sf.IsAck() {
			sm.updateDecoderTableSize(sf, isOutgoing)
		}
		return nil
	}

	// Init stream
	if _, exists := sm.streams[streamID]; !exists {
		prefix := "Incoming_"
		if isOutgoing {
			prefix = "Outgoing_"
		}
		requestID := fmt.Sprintf(prefix+"%d", streamID)
		sm.streams[streamID] = &HTTP2StreamState{
			ID:        streamID,
			RequestID: requestID,
		}
	}
	s := sm.streams[streamID]
	if !isOutgoing && s.startTime.IsZero() {
		s.startTime = frameTime
		s.startPaused = pausedAtRead
	}

	switch f := frame.(type) {

	case *http2.HeadersFrame:
		// Copy the header block fragment — http2.Framer reuses its internal
		// buffer, so f.HeaderBlockFragment() becomes invalid after the next
		// ReadFrame() call.
		fragCopy := make([]byte, len(f.HeaderBlockFragment()))
		copy(fragCopy, f.HeaderBlockFragment())

		// A HEADERS frame with END_STREAM ends its stream with its header
		// block, the CONTINUATION frames that follow it included: they are
		// part of it (RFC 9113 §8.1). The stream ends at the block's end
		// (endHeaderBlock), and a response's end is the time of the frame
		// that ends the block, as a frame's time is that of the chunk that
		// completes it.
		if isOutgoing {
			s.respHeaderFrags = append(s.respHeaderFrags, fragCopy)
			if f.StreamEnded() {
				s.respEndsWithBlock = true
			}
		} else {
			s.reqHeaderFrags = append(s.reqHeaderFrags, fragCopy)
			if f.StreamEnded() {
				s.reqEndsWithBlock = true
			}
		}
		if f.HeadersEnded() {
			if err := sm.endHeaderBlock(s, isOutgoing, frameTime); err != nil {
				return err
			}
		}

	case *http2.ContinuationFrame:
		contCopy := make([]byte, len(f.HeaderBlockFragment()))
		copy(contCopy, f.HeaderBlockFragment())

		if isOutgoing {
			s.respHeaderFrags = append(s.respHeaderFrags, contCopy)
		} else {
			s.reqHeaderFrags = append(s.reqHeaderFrags, contCopy)
		}
		if f.HeadersEnded() {
			if err := sm.endHeaderBlock(s, isOutgoing, frameTime); err != nil {
				return err
			}
		}

	case *http2.DataFrame:
		// Copy the data — http2.Framer reuses its internal buffer, so
		// f.Data() becomes invalid after the next ReadFrame() call.
		dataCopy := make([]byte, len(f.Data()))
		copy(dataCopy, f.Data())

		if s.dropped {
			dataCopy = nil
		}
		if isOutgoing {
			if dataCopy != nil {
				s.respDataFrames = append(s.respDataFrames, dataCopy)
			}
			if f.StreamEnded() {
				s.respEndStreamReceived = true
				if err := sm.processCompleteMessage(s /*isOutgoing=*/, true); err != nil {
					return err
				}
				s.endTime = frameTime
				sm.checkStreamCompletion(streamID)
			}
		} else {
			if dataCopy != nil {
				s.reqDataFrames = append(s.reqDataFrames, dataCopy)
			}
			if f.StreamEnded() {
				s.reqEndStreamReceived = true
				if err := sm.processCompleteMessage(s /*isOutgoing=*/, false); err != nil {
					return err
				}
				sm.checkStreamCompletion(streamID)
			}
		}
	}

	return nil
}

// endHeaderBlock decodes the header block that ended on stream s, its
// fragments joined (processHeaderBlock), and, when the HEADERS frame that
// began it had END_STREAM, ends that side of the stream; a response's at
// frameTime, the time of the frame that ended the block. Stamped with the
// HEADERS frame's time instead, a block split across chunks ended its call
// before the chunk that completed it: the HEADERS frame's chunk was let go
// as completing no call, and a stop that asked before the next chunk was
// noted heard "clear", then a call from before it came.
func (sm *DefaultStreamManager) endHeaderBlock(s *HTTP2StreamState, isOutgoing bool, frameTime time.Time) error {
	if err := sm.processHeaderBlock(s, isOutgoing); err != nil {
		return err
	}
	sm.noteAnswerLocked(s)
	if !isOutgoing {
		if !s.reqEndsWithBlock {
			return nil
		}
		s.reqEndsWithBlock = false
		s.reqEndStreamReceived = true
		if err := sm.processCompleteMessage(s /*isOutgoing=*/, false); err != nil {
			return err
		}
		sm.checkStreamCompletion(s.ID)
		return nil
	}
	if !s.respEndsWithBlock {
		return nil
	}
	s.respEndsWithBlock = false
	s.respEndStreamReceived = true
	s.endTime = frameTime
	// gRPC error responses send a single header block with END_STREAM that
	// merges initial headers and trailers (grpc-status, grpc-message).
	// processHeaderBlock treated it as initial headers, so respTrailersReceived
	// is still false. Promote the initial headers to trailers so that
	// checkStreamCompletion can mark the stream complete.
	if s.respHeadersReceived && !s.respTrailersReceived {
		if s.grpcResp == nil {
			s.grpcResp = &models.GrpcResp{}
		}
		s.grpcResp.Trailers = models.GrpcHeaders{
			PseudoHeaders:   maps.Clone(s.grpcResp.Headers.PseudoHeaders),
			OrdinaryHeaders: maps.Clone(s.grpcResp.Headers.OrdinaryHeaders),
		}
		s.respTrailersReceived = true
	}
	if err := sm.processCompleteMessage(s /*isOutgoing=*/, true); err != nil {
		return err
	}
	sm.checkStreamCompletion(s.ID)
	return nil
}

// updateDecoderTableSize reads SETTINGS_HEADER_TABLE_SIZE from a SETTINGS
// frame and updates the appropriate HPACK decoder.
//
// SETTINGS from the client (isOutgoing=false) tells the server what table size
// the client's decoder supports → the server's encoder will use that size →
// we update decoderOut (which decodes server responses).
//
// SETTINGS from the server (isOutgoing=true) tells the client what table size
// the server's decoder supports → the client's encoder will use that size →
// we update decoderIn (which decodes client requests).
// maxHPACKDynamicTableSize caps the HPACK dynamic table to prevent unbounded
// memory growth from a peer advertising a very large table via SETTINGS.
const maxHPACKDynamicTableSize uint32 = 64 * 1024

func (sm *DefaultStreamManager) updateDecoderTableSize(sf *http2.SettingsFrame, isOutgoing bool) {
	sf.ForeachSetting(func(s http2.Setting) error {
		if s.ID == http2.SettingHeaderTableSize {
			size := s.Val
			if size > maxHPACKDynamicTableSize {
				size = maxHPACKDynamicTableSize
			}
			if isOutgoing {
				sm.decoderIn.SetMaxDynamicTableSize(size)
				sm.logger.Debug("updated request HPACK decoder table size from server SETTINGS",
					zap.Uint32("requested_size", s.Val), zap.Uint32("applied_size", size))
			} else {
				sm.decoderOut.SetMaxDynamicTableSize(size)
				sm.logger.Debug("updated response HPACK decoder table size from client SETTINGS",
					zap.Uint32("requested_size", s.Val), zap.Uint32("applied_size", size))
			}
		}
		return nil
	})
}

// processHeaderBlock decodes accumulated header fragments for the given side
func (sm *DefaultStreamManager) processHeaderBlock(s *HTTP2StreamState, isOutgoing bool) error {
	var headerBlock []byte
	var fields []hpack.HeaderField
	var err error

	if isOutgoing {
		if len(s.respHeaderFrags) == 0 {
			return nil
		}
		headerBlock = bytes.Join(s.respHeaderFrags, nil)
		s.respHeaderFrags = nil

		fields, err = sm.decoderOut.DecodeFull(headerBlock)
		if err != nil {
			return fmt.Errorf("failed to decode response headers: %v", err)
		}

		h := ProcessHeaders(fields)

		if !s.respHeadersReceived {
			// An informational answer (100 Continue, 103 Early Hints)
			// comes before the response's own headers (RFC 9113 §8.1): it
			// is neither them nor trailers.
			if strings.HasPrefix(h.PseudoHeaders[":status"], "1") {
				return nil
			}
			// Initial response headers
			if s.grpcResp == nil {
				s.grpcResp = &models.GrpcResp{}
			}
			s.grpcResp.Headers = *h
			s.respFields = fields
			s.respHeadersReceived = true
			return nil
		}

		// Subsequent headers on response side are trailers
		if s.grpcResp == nil {
			s.grpcResp = &models.GrpcResp{}
		}
		s.grpcResp.Trailers = *h
		s.trailerFields = fields
		s.respTrailersReceived = true
		return nil

	} else {
		if len(s.reqHeaderFrags) == 0 {
			return nil
		}
		headerBlock = bytes.Join(s.reqHeaderFrags, nil)
		s.reqHeaderFrags = nil

		fields, err = sm.decoderIn.DecodeFull(headerBlock)
		if err != nil {
			return fmt.Errorf("failed to decode request headers: %v", err)
		}

		h := ProcessHeaders(fields)

		// gRPC client rarely sends request trailers; treat first block as headers
		if !s.reqHeadersReceived {
			if s.grpcReq == nil {
				s.grpcReq = &models.GrpcReq{}
			}
			s.grpcReq.Headers = *h
			s.reqFields = fields
			s.reqHeadersReceived = true
			return nil
		}

		// If you want to store client trailers, add a Trailers field to GrpcReq in your model and set it here.
		return nil
	}
}

// GetCompleteStreams returns all completed HTTP/2 streams
func (sm *DefaultStreamManager) GetCompleteStreams() []*HTTP2Stream {
	sm.mutex.Lock()
	defer sm.mutex.Unlock()

	var completed []*HTTP2Stream

	for id, stream := range sm.streams {
		if stream.isComplete && stream.dropped {
			delete(sm.streams, id)
			continue
		}
		// Listed since its answer's headers came, and not decided yet: a
		// stream answer (Drop) must not be handed on as a call before it
		// is. The emitter's next pass takes it first (TakeAnswered), and
		// the chunk that completed it is let go only after that pass.
		if stream.isComplete && stream.answerUntaken {
			continue
		}
		if stream.isComplete {
			http2Stream := &HTTP2Stream{
				ID:            id,
				RequestPaused: stream.startPaused,
				ReqTime:       stream.startTime,
				RespTime:      stream.endTime,
			}
			if isGRPCCall(stream.grpcReq, stream.grpcResp) {
				stream.grpcReq.Timestamp = stream.startTime
				stream.grpcResp.Timestamp = stream.endTime
				// Its messages, from each side's bytes, inflated with the
				// side's grpc-encoding when compressed; a side with none (an
				// error answer's) keeps no body.
				// Every message of a side, in wire order: a streaming
				// call's are all its test (Body, then AdditionalMessages).
				if len(stream.reqRaw) > 0 {
					msgs, err := ingressMessages(stream.reqRaw, stream.grpcReq.Headers.OrdinaryHeaders["grpc-encoding"])
					if len(msgs) > 0 {
						stream.grpcReq.SetMessages(msgs)
					}
					if err != nil {
						http2Stream.MessageErr = fmt.Errorf("request: %w", err)
					}
				}
				if len(stream.respRaw) > 0 {
					msgs, err := ingressMessages(stream.respRaw, stream.grpcResp.Headers.OrdinaryHeaders["grpc-encoding"])
					if len(msgs) > 0 {
						stream.grpcResp.SetMessages(msgs)
					}
					if err != nil && http2Stream.MessageErr == nil {
						http2Stream.MessageErr = fmt.Errorf("response: %w", err)
					}
				}
				stream.reqRaw, stream.respRaw = nil, nil
				http2Stream.GRPCReq, http2Stream.GRPCResp = stream.grpcReq, stream.grpcResp
			} else {
				http2Stream.HTTPReq, http2Stream.HTTPResp = streamAsHTTP(stream)
			}
			completed = append(completed, http2Stream)
		}
	}

	return completed
}

// noteAnswerLocked lists s with its answer's headers (TakeAnswered) once
// both its request's and its answer's headers are read, in whichever order
// the two directions' parsers read them, when it is an HTTP request (not a
// gRPC call): whether the answer is recorded is known then, at its headers
// (a stream, a static asset), as on the HTTP/1.x path. Caller holds mutex.
func (sm *DefaultStreamManager) noteAnswerLocked(s *HTTP2StreamState) {
	if s.answerNoted || !s.reqHeadersReceived || !s.respHeadersReceived || isGRPCCall(s.grpcReq, s.grpcResp) {
		return
	}
	s.answerNoted, s.answerUntaken = true, true
	req, resp := streamAsHTTP(s)
	sm.answered = append(sm.answered, &HTTP2Stream{ID: s.ID, HTTPReq: req, HTTPResp: resp, RequestPaused: s.startPaused, ReqTime: s.startTime})
}

// TakeAnswered returns the HTTP requests whose answer's headers have come
// since it was last called, each with its request's headers and its
// answer's (no bodies), and forgets them. A stream is not handed on
// complete (GetCompleteStreams) until it has been taken here, so its
// answer is decided first (Drop).
func (sm *DefaultStreamManager) TakeAnswered() []*HTTP2Stream {
	sm.mutex.Lock()
	defer sm.mutex.Unlock()
	a := sm.answered
	sm.answered = nil
	for _, st := range a {
		if s := sm.streams[st.ID]; s != nil {
			s.answerUntaken = false
		}
	}
	return a
}

// Drop says stream id's answer is not recorded (a stream, a static asset
// left out): what it holds of its bodies goes, it keeps none of the bytes
// still to come however long it lasts, and it is forgotten once complete,
// with no call built of it.
func (sm *DefaultStreamManager) Drop(streamID uint32) {
	sm.mutex.Lock()
	defer sm.mutex.Unlock()
	s := sm.streams[streamID]
	if s == nil {
		return
	}
	s.dropped = true
	s.reqDataFrames, s.respDataFrames, s.reqRaw, s.respRaw = nil, nil, nil, nil
	if s.isComplete {
		delete(sm.streams, streamID)
	}
}

// ResetStream forgets a stream that either side reset (RST_STREAM) before it
// was complete: no call is built of it, and what it held goes. It reports
// whether the stream ended so, which a stream it holds nothing of did too. A
// complete stream is its capture's (GetCompleteStreams, CleanupStream): it
// stays, and ResetStream reports false. A frame of the stream handled after
// the reset is the other side's (one side sends nothing after its own reset,
// and what it sent before is handled before it): it starts the stream again
// with that side's frames only, so it never completes.
func (sm *DefaultStreamManager) ResetStream(streamID uint32) bool {
	sm.mutex.Lock()
	defer sm.mutex.Unlock()
	if s := sm.streams[streamID]; s != nil && s.isComplete {
		return false
	}
	delete(sm.streams, streamID)
	return true
}

// CleanupStream removes a stream from the manager
func (sm *DefaultStreamManager) CleanupStream(streamID uint32) {
	sm.mutex.Lock()
	defer sm.mutex.Unlock()
	delete(sm.streams, streamID)
}

// processCompleteMessage assembles the DATA frames of the given side, once it
// has ended, into its bytes; GetCompleteStreams reads them as what the stream
// is.
func (sm *DefaultStreamManager) processCompleteMessage(s *HTTP2StreamState, isOutgoing bool) error {
	if isOutgoing {
		if s.grpcResp == nil {
			s.grpcResp = &models.GrpcResp{}
		}
		if len(s.respDataFrames) == 0 {
			// gRPC error responses have no DATA frame — body is empty.
			// Leave grpcResp.Body as zero value so the stream is still marked complete.
			return nil
		}
		s.respRaw = bytes.Join(s.respDataFrames, nil)
		s.respDataFrames = nil
		return nil

	} else {
		if len(s.reqDataFrames) == 0 {
			return nil
		}
		s.reqRaw = bytes.Join(s.reqDataFrames, nil)
		s.reqDataFrames = nil

		if s.grpcReq == nil {
			s.grpcReq = &models.GrpcReq{}
		}
		return nil
	}
}

// checkStreamCompletion decides when a stream is complete (request done + response done with trailers)
func (sm *DefaultStreamManager) checkStreamCompletion(streamID uint32) {
	s := sm.streams[streamID]
	if s == nil || s.isComplete == false {
		// Request considered "done" once END_STREAM seen on request side and headers received.
		reqDone := s.reqHeadersReceived && s.reqEndStreamReceived

		// Response considered "done" once headers + trailers received and
		// END_STREAM on response. An HTTP response sent over HTTP/2 has no
		// trailers unless it says so: it is done at its END_STREAM. Waiting
		// for trailers, it was never complete and never recorded, and was
		// held until its connection closed.
		respDone := s.respHeadersReceived && s.respEndStreamReceived &&
			(s.respTrailersReceived || (reqDone && !isGRPCCall(s.grpcReq, s.grpcResp)))

		if reqDone && respDone {
			sm.logger.Debug("Stream completed", zap.Any("stream", s))
			s.isComplete = true
		}
	}
}

// isGRPCCall reports whether a stream is a gRPC call: its request's
// content-type is application/grpc (alone or with a suffix: +proto, +json),
// or its answer is gRPC's, with a grpc-status or a gRPC content-type, which
// no HTTP answer carries. A client that left the request's content-type out
// and was answered in gRPC made a gRPC call.
func isGRPCCall(req *models.GrpcReq, resp *models.GrpcResp) bool {
	isGRPCType := func(h map[string]string) bool {
		return strings.HasPrefix(strings.ToLower(strings.TrimSpace(h["content-type"])), "application/grpc")
	}
	if req != nil && isGRPCType(req.Headers.OrdinaryHeaders) {
		return true
	}
	if resp == nil {
		return false
	}
	for _, h := range []map[string]string{resp.Headers.OrdinaryHeaders, resp.Trailers.OrdinaryHeaders} {
		if _, ok := h["grpc-status"]; ok || isGRPCType(h) {
			return true
		}
	}
	return false
}

// streamAsHTTP is a stream that is not a gRPC call as the HTTP request and
// response it is, as http.ReadRequest / ReadResponse would give them on the
// HTTP/1.x path: its pseudo-headers as the method, path, host and status,
// its other header fields as headers (every value of a repeated name), the
// response's trailers as its Trailer, and its DATA bytes as the bodies, as
// sent.
func streamAsHTTP(s *HTTP2StreamState) (*http.Request, *http.Response) {
	var reqHdrs, respHdrs models.GrpcHeaders
	if s.grpcReq != nil {
		reqHdrs = s.grpcReq.Headers
	}
	if s.grpcResp != nil {
		respHdrs = s.grpcResp.Headers
	}
	ph := reqHdrs.PseudoHeaders
	method := ph[":method"]
	if method == "" {
		method = http.MethodGet
	}
	path := ph[":path"]
	u, err := url.ParseRequestURI(path)
	if err != nil {
		u = &url.URL{Path: path}
	}
	reqHeader := fieldsHeader(s.reqFields)
	host := ph[":authority"]
	if host == "" {
		host = reqHeader.Get("Host")
	}
	// As http.ReadRequest: the host is the request's Host, not a header.
	reqHeader.Del("Host")
	req := &http.Request{
		Method:        method,
		URL:           u,
		Proto:         "HTTP/2.0",
		ProtoMajor:    2,
		Header:        reqHeader,
		Host:          host,
		RequestURI:    path,
		Body:          io.NopCloser(bytes.NewReader(s.reqRaw)),
		ContentLength: int64(len(s.reqRaw)),
	}
	status, _ := strconv.Atoi(respHdrs.PseudoHeaders[":status"])
	var trailer http.Header
	// Trailers of their own only: a response that is one header block has
	// none, though it is kept as its trailers too (endHeaderBlock).
	if len(s.trailerFields) > 0 {
		trailer = fieldsHeader(s.trailerFields)
	}
	resp := &http.Response{
		Status:        strings.TrimSpace(fmt.Sprintf("%d %s", status, http.StatusText(status))),
		StatusCode:    status,
		Proto:         "HTTP/2.0",
		ProtoMajor:    2,
		Header:        fieldsHeader(s.respFields),
		Trailer:       trailer,
		Body:          io.NopCloser(bytes.NewReader(s.respRaw)),
		ContentLength: int64(len(s.respRaw)),
		Request:       req,
	}
	return req, resp
}

// fieldsHeader is a header block's fields as an http.Header, every value of
// a repeated name kept, pseudo-headers left out. A request's cookie, which
// an HTTP/2 client may split into a field per cookie, is joined back into
// one value with "; " (RFC 9113 §8.2.3), as the HTTP/1.x request it stands
// for carries it: kept as several values, they were recorded joined with
// "," and replayed as one cookie.
func fieldsHeader(fields []hpack.HeaderField) http.Header {
	h := http.Header{}
	var cookies []string
	for _, f := range fields {
		switch {
		case strings.HasPrefix(f.Name, ":"):
		case f.Name == "cookie":
			cookies = append(cookies, f.Value)
		default:
			h.Add(f.Name, f.Value)
		}
	}
	if len(cookies) > 0 {
		h.Set("Cookie", strings.Join(cookies, "; "))
	}
	return h
}

// normalizeCapturedGRPCHeaderValue converts C-core gRPC true-binary "-bin"
// header values (proposal G1: a leading NUL byte followed by raw binary bytes)
// into unpadded base64 at capture time so every recorded "-bin" header is valid
// UTF-8 and survives JSON/YAML transport without losing non-UTF-8 octets to
// U+FFFD replacement characters.
func normalizeCapturedGRPCHeaderValue(name, value string) string {
	if strings.HasSuffix(strings.ToLower(name), "-bin") && strings.HasPrefix(value, "\x00") {
		return base64.RawStdEncoding.EncodeToString([]byte(value[1:]))
	}
	return value
}

// ProcessHeaders converts HPACK header fields to a map. A name the block
// carries more than once keeps every value in wire order: split "cookie"
// fields are joined with "; " (RFC 9113 §8.2.3), and all other repeated
// metadata names are joined with ", ", as a gRPC client reads them (grpc-go
// appends one value per field) and as keploy's replay client joins them
// (grpcHeadersOf). Repeated values are collected in a slice and joined once so
// many repeats stay O(N) instead of quadratic.
func ProcessHeaders(fields []hpack.HeaderField) *models.GrpcHeaders {
	headers := &models.GrpcHeaders{
		PseudoHeaders:   make(map[string]string),
		OrdinaryHeaders: make(map[string]string),
	}

	var multi map[string][]string
	for _, field := range fields {
		if len(field.Name) > 0 && field.Name[0] == ':' {
			headers.PseudoHeaders[field.Name] = field.Value
			continue
		}
		val := normalizeCapturedGRPCHeaderValue(field.Name, field.Value)
		if multi != nil {
			if vals, ok := multi[field.Name]; ok {
				multi[field.Name] = append(vals, val)
				continue
			}
		}
		if prev, ok := headers.OrdinaryHeaders[field.Name]; ok {
			if multi == nil {
				multi = make(map[string][]string)
			}
			multi[field.Name] = []string{prev, val}
			continue
		}
		headers.OrdinaryHeaders[field.Name] = val
	}
	for name, vals := range multi {
		sep := ", "
		if strings.EqualFold(name, "cookie") && headers.PseudoHeaders[":method"] != "" {
			// A request's only (its block carries :method): an answer's
			// values are joined with ", ", as the replay client joins the
			// answer it reads (metadataValue).
			sep = "; "
		}
		headers.OrdinaryHeaders[name] = strings.Join(vals, sep)
	}

	return headers
}

// IsGRPCGatewayRequest checks if the stream appears to be from gRPC-gateway that proxies http requests to grpc services
func IsGRPCGatewayRequest(stream *HTTP2Stream) bool {
	if stream == nil || stream.GRPCReq == nil {
		return false
	}

	// Check for HTTP gateway specific headers
	headers := stream.GRPCReq.Headers.OrdinaryHeaders
	gatewayHeaders := []string{
		"grpc-gateway-user-agent",
	}

	for _, header := range gatewayHeaders {
		if _, exists := headers[header]; exists {
			return true
		}
	}

	return false
}

// isGRPCConnectionLost reports whether err is a gRPC call whose connection to
// the app failed before the server answered: the HTTP/2 connection
// SimulateGRPC dialed reset, broke or closed before the server's preface came,
// or what came was not one (an HTTP/1 server on the port). grpc-go reports
// that as codes.Unavailable and keeps only the cause's text (toRPCErr), so the
// code is all there is to know it by.
func isGRPCConnectionLost(err error) bool {
	return status.Code(err) == codes.Unavailable
}

// isGRPCNoAnswer reports whether err is a gRPC call that got no answer in time
// or was cancelled. grpc-go turns the end of the call's context into
// codes.DeadlineExceeded or codes.Canceled and keeps no cause, so the code is
// all there is to know it by.
func isGRPCNoAnswer(err error) bool {
	switch status.Code(err) {
	case codes.DeadlineExceeded, codes.Canceled:
		return true
	}
	return false
}

// isGRPCCanceled reports whether err is a gRPC call cancelled under it, which
// grpc-go reports as codes.Canceled with no cause (see isGRPCNoAnswer).
func isGRPCCanceled(err error) bool {
	return status.Code(err) == codes.Canceled
}

// isGRPCTimeout reports whether err is a gRPC call that exceeded its deadline.
func isGRPCTimeout(err error) bool {
	return status.Code(err) == codes.DeadlineExceeded
}

// unreachableGRPCAuthority is err, or, when a gRPC call lost its connection
// after the dial went through (isGRPCConnectionLost) at an address reach says
// the app's server on appPort (the port the test was recorded on, 0 when not
// known) can never be reached at, the *UnreachableAppPortError saying why:
// docker accepts a connection to a published port and drops it when the app
// listens only on 127.0.0.1 in its container. Such a connection never brings
// the server's preface, so the call fails creating its stream.
func unreachableGRPCAuthority(ctx context.Context, reach AppPortReachability, authority string, appPort uint16, err error) error {
	if reach == nil || !isGRPCConnectionLost(err) {
		return err
	}
	host, port, splitErr := net.SplitHostPort(authority)
	if splitErr != nil {
		return err
	}
	if unreachable := unreachableAppPort(ctx, reach, host, port, appPort, err); unreachable != nil {
		return unreachable
	}
	return err
}

// SimulateGRPC simulates a gRPC call and returns the response
// This is a simplified version using gRPC client instead of manual HTTP/2 frame handling
// dialTCPWithConnRefusedRetry dials authority over TCP, retrying a pure
// connection-refused (the app is still coming up): on a context EndsWithApp
// marked, once authority accepts a connection, with only the context ending
// the wait; on any other, up to maxConnRefusedRetries with the shared growing
// backoff. A refused dial sent zero bytes and consumed zero mocks, so the
// re-dial is idempotent; any other dial error, exhaustion of the attempts, or
// a cancelled context returns immediately, and so does a refusal at an
// address reach says the app's server on appPort (the port the test was
// recorded on, 0 when not known) can never be reached at.
func dialTCPWithConnRefusedRetry(ctx context.Context, logger *zap.Logger, authority string, reach AppPortReachability, appPort uint16) (net.Conn, error) {
	var wait reSendWait
	defer wait.end()
	for attempt := 0; ; attempt++ {
		conn, err := net.Dial("tcp", authority)
		if err == nil {
			return conn, nil
		}
		if !isPreResponseConnRefused(err) {
			return nil, err
		}
		if attempt == 0 {
			if host, port, splitErr := net.SplitHostPort(authority); splitErr == nil {
				if unreachable := unreachableAppPort(ctx, reach, host, port, appPort, err); unreachable != nil {
					return nil, unreachable
				}
			}
		}
		if AppExitEnds(ctx) {
			if waitErr := waitToReSend(ctx, logger, "gRPC test's dial", authority, err, &wait); waitErr != nil {
				return nil, waitErr
			}
			continue
		}
		if attempt >= maxConnRefusedRetries {
			return nil, err
		}
		logger.Debug("gRPC dial refused; the app may still be coming up — retrying",
			zap.Int("attempt", attempt+1), zap.Int("maxRetries", maxConnRefusedRetries), zap.Error(err))
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(connRefusedRetryBackoff * time.Duration(attempt+1)):
		}
	}
}

// SimulateGRPC sends tc's gRPC request to the app and returns its answer.
func SimulateGRPC(ctx context.Context, tc *models.TestCase, testSetID string, logger *zap.Logger, cfg SimulationConfig) (*models.GrpcResp, error) {
	// tc arrives as it is to be sent: a replay renders its placeholders
	// (pkg/templates) on a copy before handing it here.
	grpcReq := tc.GrpcReq

	logger.Info("starting test for", zap.String("test case", models.HighlightString(tc.Name)), zap.String("test set", models.HighlightString(testSetID)))

	// Extract target address from headers
	authority, ok := grpcReq.Headers.PseudoHeaders[":authority"]
	if !ok {
		return nil, fmt.Errorf("missing :authority header")
	}

	// Determine which port to use for test execution.
	var err error
	recorded := authority
	authority, err = ResolveTestTarget(authority, cfg.URLReplacements, cfg.PortMappings, cfg.ConfigHost, tc.AppPort, cfg.ConfigPort, false, logger.With(zap.String("testcase", tc.Name)))
	if err != nil {
		return nil, err
	}
	authority = PublishedTarget(ctx, cfg, recorded, authority, tc.AppPort, false)

	// Extract method path
	path, ok := grpcReq.Headers.PseudoHeaders[":path"]
	if !ok {
		return nil, fmt.Errorf("missing :path header")
	}

	// Create a TCP connection, retrying a pure connection-refused. A slow-starting
	// gRPC app (especially a docker app under CI load) can briefly refuse
	// connections while still coming up; a refused dial sent zero bytes and
	// consumed zero mocks, so the re-dial is safe. Mirrors the HTTP replay path's
	// doRequestWithConnRefusedRetry — a genuinely-down app still fails fast after
	// the bounded attempts.
	conn, err := dialTCPWithConnRefusedRetry(ctx, logger, authority, cfg.AppPortReachability, tc.AppPort)
	if err != nil {
		return nil, fmt.Errorf("failed to dial: %w", err)
	}
	defer func() {
		if cerr := conn.Close(); cerr != nil && !strings.Contains(cerr.Error(), "use of closed network connection") {
			logger.Error("failed to close connection", zap.Error(cerr))
		}
	}()

	// A call recorded over TLS (:scheme https) is replayed over TLS, as an
	// HTTP test case whose URL is https:// is (SimulateHTTP): the app on its
	// port serves TLS only. The handshake is keploy's own, on the connection
	// it dialed, so what follows reads the app's HTTP/2 frames, not its
	// ciphertext (pingWatch, answerWatch). The certificate is verified, as an
	// HTTP replay's is: against the system's roots, or the replay's own TLS
	// configuration when it has one (SimulationConfig.TLSConfig, a cluster
	// replay's pinned certificate).
	//
	// :scheme is what the app's client said, and a client behind a TLS
	// terminator (a load balancer's TLS listener, a gateway) says https while
	// the app itself serves cleartext: an answer that is not TLS at all (the
	// first record is no TLS handshake, and no TLS record was seen first) when
	// the dialed peer is loopback, the target host equals
	// SimulationConfig.CleartextGRPCFallbackHost, or the dialed host:port
	// equals SimulationConfig.CleartextGRPCFallbackTarget, or a loopback
	// connection closed/reset before any TLS record by an app confirmed to
	// speak cleartext HTTP/2 (as happens on Windows when a cleartext gRPC
	// server's TCP RST overtakes its initial SETTINGS frame, or on a loopback
	// h2c server that rejects a bad preface before writing SETTINGS), is such
	// an app, and the call is sent to that same peer address again in
	// cleartext, on a new connection, as recorded. Neither fallback runs for a
	// peer address whose TLS handshake already succeeded in this run
	// (TLSVerifiedAddrs), and a dropped handshake on a non-loopback peer is
	// never downgraded to cleartext. The handshake is bounded as the call is
	// (APITimeout, else defaultGrpcCallTimeout): an app that accepts and then
	// says nothing cannot hang the test set.
	if strings.EqualFold(grpcReq.Headers.PseudoHeaders[":scheme"], "https") {
		hsTimeout := time.Duration(cfg.APITimeout) * time.Second
		if hsTimeout <= 0 {
			hsTimeout = defaultGrpcCallTimeout
		}
		hsCtx, cancelHS := context.WithTimeout(ctx, hsTimeout)
		peek := &tlsPeekConn{Conn: conn}
		tlsConn, err := grpcTLSHandshake(hsCtx, peek, recorded, cfg.TLSConfig, cfg.PeerOwnerChecker, cfg.TLSVerifiedAddrs)
		var notTLS tls.RecordHeaderError
		cleartext := false
		cleartextByDrop := false
		redialAddr := authority
		switch {
		case err == nil:
			conn = tlsConn
		case errors.As(err, &notTLS) && !peek.sawTLSRecord() && allowCleartextGRPCFallback(conn, authority, cfg):
			cleartext = true
			if addr := conn.RemoteAddr(); addr != nil {
				redialAddr = addr.String()
			}
		case !peek.sawTLSRecord() && isTLSHandshakeDropWithoutTLS(err) && isLoopbackPeer(conn) && !cfg.TLSVerifiedAddrs.Has(conn.RemoteAddr().String()) && isCleartextHTTP2Server(hsCtx, conn.RemoteAddr().String()):
			cleartext = true
			cleartextByDrop = true
			redialAddr = conn.RemoteAddr().String()
		default:
			cancelHS()
			peerAddr := ""
			if addr := conn.RemoteAddr(); addr != nil {
				peerAddr = addr.String()
			}
			if errors.As(err, &notTLS) && !peek.sawTLSRecord() && !cfg.TLSVerifiedAddrs.Has(peerAddr) {
				return nil, fmt.Errorf("TLS handshake with the app for a call recorded over TLS: the server did not answer with TLS; to replay this gRPC test over plain HTTP/2 use --base-path http://%s when the app is already running (keploy then starts no app and mocks no call), or reach the app at localhost when keploy starts it: %w", formatDialedHostPort(authority), err)
			}
			return nil, fmt.Errorf("TLS handshake with the app for a call recorded over TLS: %w", err)
		}
		cancelHS()
		if cleartext {
			if cleartextByDrop {
				logger.Debug("the loopback app dropped the TLS handshake and answered a cleartext HTTP/2 probe; replaying in cleartext",
					zap.String("testcase", tc.Name))
			} else {
				logger.Debug("the app answered a call recorded with :scheme https in cleartext: its TLS ends before it; replaying in cleartext",
					zap.String("testcase", tc.Name))
			}
			_ = conn.Close()
			redialed, dialErr := dialTCPWithConnRefusedRetry(ctx, logger, redialAddr, cfg.AppPortReachability, tc.AppPort)
			if dialErr != nil {
				return nil, fmt.Errorf("failed to dial %s for cleartext fallback after TLS handshake error (%w): %w", redialAddr, err, dialErr)
			}
			conn = redialed
		}
	}

	// Create gRPC client connection using the TCP connection. Under the
	// proven switch the app's frames are watched (pingWatch): a stream it
	// keeps open past its recording ends on its keepalives (row W1).
	//
	// With no clock on the app's answer, the stall rule (answerWatch) ends an
	// exchange the app makes no progress on: the whole call waits on the
	// app, and AnswerStallGrace of keploy's runnable time with no frame of
	// the exchange (pingWatch tells it which: never a keepalive) cuts it.
	var dialed net.Conn = conn
	var pings *pingWatch
	answer := newAnswerWatch(ctx, cfg)
	defer answer.stop()
	defer answer.waiting()()
	ctx = answer.bind(ctx)
	answer.closeOnCut(conn)
	if provenswitch.On() {
		pings = newPingWatch(conn)
		pings.answer = answer
		dialed = pings
	}
	dialer := func(context.Context, string) (net.Conn, error) { return dialed, nil }

	recvLimit := grpcRecvLimit(tc.GrpcResp)
	recvOrigin := &grpcRecvOriginTracker{}
	clientConn, err := grpc.DialContext(
		ctx,
		authority,
		grpc.WithContextDialer(dialer),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithStatsHandler(recvOrigin),
		grpc.WithDefaultCallOptions(grpc.ForceCodec(passthroughCodec{}), grpc.MaxCallRecvMsgSize(recvLimit)),
	)
	if err != nil {
		return nil, fmt.Errorf("failed to create gRPC client connection: %w", err)
	}
	defer func() {
		if cerr := clientConn.Close(); cerr != nil && !strings.Contains(cerr.Error(), "use of closed network connection") {
			logger.Error("failed to close gRPC client connection", zap.Error(cerr))
		}
	}()

	// Prepare metadata from ordinary headers (excluding pseudo headers).
	md := outgoingGRPCMetadata(grpcReq.Headers.OrdinaryHeaders)

	// Bound the whole call, because the drain below is now a loop.
	//
	// A single RecvMsg was self-limiting. Draining to io.EOF is not: a bidi
	// stream the server holds open — server reflection is exactly that shape
	// — never reaches EOF, so without a deadline one bad test case blocks
	// until the entire test-run context dies, taking the rest of the test set
	// with it and attributing the hang to nothing in particular.
	//
	// APITimeout is the same knob the HTTP replay path uses. Zero means the
	// caller did not set one, so fall back rather than leaving it unbounded.
	//
	// Unbounded (the proven switch, and no apiTimeout of the user's) sets no
	// clock: the drain ends on the app's end of the stream (rule 15, row
	// W1), or, on a stream the app holds open past its recording, on its
	// keepalives (pingWatch): the test then has no verdict.
	parentCtx := ctx
	var apiTimeout time.Duration
	var apiTimeoutCtx context.Context
	if !cfg.Unbounded {
		timeout := time.Duration(cfg.APITimeout) * time.Second
		if timeout > 0 {
			apiTimeout = timeout
		} else {
			timeout = defaultGrpcCallTimeout
		}
		var cancelCall context.CancelFunc
		ctx, cancelCall = context.WithTimeout(ctx, timeout)
		defer cancelCall()
		if apiTimeout > 0 {
			apiTimeoutCtx = ctx
		}
	}
	wrapAPITimeout := func(err error) error {
		if apiTimeout <= 0 || apiTimeoutCtx == nil || !errors.Is(apiTimeoutCtx.Err(), context.DeadlineExceeded) {
			return nil
		}
		if parentCtx.Err() != nil || isNonAPITimeoutTransportErr(err) {
			return nil
		}
		if isGRPCTimeout(err) || errors.Is(err, context.DeadlineExceeded) {
			return &AppTimeoutError{TestCase: tc.Name, Duration: apiTimeout, Err: err}
		}
		return nil
	}

	// Create context with metadata
	callCtx := metadata.NewOutgoingContext(ctx, md)
	// A stream the app keeps open past its recording is cut through its
	// own context (pingWatch).
	if pings != nil {
		streamCtx, cancelStream := context.WithCancel(ctx)
		defer cancelStream()
		callCtx = metadata.NewOutgoingContext(streamCtx, md)
		pings.arm(recordedMessagesComplete(tc.GrpcResp), cancelStream)
		answer.onCut(cancelStream)
	}

	reqMsgs := grpcReq.AllMessages()
	if answer != nil {
		answer.describe(path, grpcRequestSize(reqMsgs))
	}

	if cfg.OnGotConn != nil {
		resume := holdAnswerStall(ctx)
		err := cfg.OnGotConn(ctx)
		resume()
		if err != nil {
			return nil, WrapSendAborted(err)
		}
	}

	// Create a new stream
	stream, err := clientConn.NewStream(callCtx, &grpc.StreamDesc{
		StreamName:    path,
		ServerStreams: true,
		ClientStreams: true,
	}, path)
	if err != nil {
		if answer.didStall() {
			return nil, answer.err()
		}
		if te := wrapAPITimeout(err); te != nil {
			return nil, te
		}
		return nil, fmt.Errorf("failed to create stream: %w", unreachableGRPCAuthority(ctx, cfg.AppPortReachability, authority, tc.AppPort, err))
	}

	// Send every recorded request message, in order.
	//
	// A client-streaming or bidi call records N messages; sending only the
	// first replays a different request from the one that was captured, and
	// the server's response to it is not the response that was recorded.
	//
	// AllMessages() always yields at least one element, including for a
	// zero-value body — the health check records message_length 0 with empty
	// decoded_data and expects exactly one empty message. An empty payload
	// here is a real message, not the absence of one.
	for i, m := range reqMsgs {
		var requestPayload []byte
		if m.DecodedData != "" {
			// Parse the protoscope format back to bytes
			scanner := protoscope.NewScanner(m.DecodedData)
			var err error
			requestPayload, err = scanner.Exec()
			if err != nil {
				return nil, fmt.Errorf("failed to parse request payload (message %d of %d): %w", i, len(reqMsgs), err)
			}
		}
		if err := stream.SendMsg(&rawMessage{data: requestPayload}); err != nil {
			if answer.didStall() {
				return stalledStart(stream, answer), answer.err()
			}
			if te := wrapAPITimeout(err); te != nil {
				return nil, te
			}
			return nil, fmt.Errorf("failed to send request (message %d of %d): %w", i, len(reqMsgs), err)
		}
	}

	// Close the send side of the stream
	if err := stream.CloseSend(); err != nil {
		if answer.didStall() {
			return stalledStart(stream, answer), answer.err()
		}
		if te := wrapAPITimeout(err); te != nil {
			return nil, te
		}
		return nil, fmt.Errorf("failed to close send: %w", err)
	}

	// Read the response headers. grpc-go hands a call that fails here, a
	// connection lost after the request went among them, to RecvMsg below and
	// answers nil; the error check stays for a client that does not.
	respHeaders, err := stream.Header()
	if err != nil {
		if answer.didStall() {
			return stalledStart(stream, answer), answer.err()
		}
		if te := wrapAPITimeout(err); te != nil {
			return nil, te
		}
		return nil, fmt.Errorf("failed to get response headers: %w", err)
	}

	// Drain the response stream to io.EOF.
	//
	// A single RecvMsg captures the first message of a server-streaming or
	// bidi response and abandons the rest, which also tears the connection
	// down early — so the app handler aborts and any dependency calls behind
	// messages 2..N never run.
	//
	// TRAILERS MUST BE READ AFTER THE DRAIN, NOT AFTER THE FIRST MESSAGE.
	// grpc-go only populates Trailer() once RecvMsg has returned a non-nil
	// error. Reading it earlier returns an empty map, the grpc-status fixup
	// below then fabricates "0", and a stream that died partway replays as a
	// clean success — the worst possible outcome, because it looks correct.
	var respMsgs []models.GrpcLengthPrefixedMessage
	var drainErr error
	for {
		responseMsg := &rawMessage{}
		err := stream.RecvMsg(responseMsg)
		if err == io.EOF {
			break
		}
		if err != nil {
			// Not fatal: this error IS the RPC's outcome and belongs in the
			// mock. Stop draining and record it below, rather than discarding
			// a partial stream and the reason it ended.
			drainErr = err
			// Its code, never its message: the app's server writes that
			// (an echo of what it refused); the mock records it.
			logger.Debug("gRPC response stream ended with an error; recording what arrived",
				zap.String("method", path), zap.Int("messages", len(respMsgs)), zap.String("code", status.Code(err).String()))
			break
		}
		respMsgs = append(respMsgs, createLengthPrefixedMessage(responseMsg.data))
		if pings != nil && pings.gotMessage(len(respMsgs)) {
			break
		}
	}
	// Every recorded message came, then a keepalive beyond them before any
	// end: the app kept the stream open past its recording (pingWatch, on
	// the wire's order). The messages that came before the keepalive are
	// returned, with ErrStreamHeldOpen: the test has no verdict, and what the
	// app sent after it is not its answer. A message beyond the recording
	// among them still fails the comparison, as before.
	//
	// A stream that stalled short of its recording (two keepalives, and no
	// message between them) is returned with ErrStreamStalled: the messages
	// that came, then the recording's for the rest, which the app never
	// sent, so that only what came is compared.
	heldOpen, heldAt, stalled := pings.heldOpen()
	heldOpen = heldOpen && len(respMsgs) >= heldAt
	if heldOpen && stalled && heldAt == 0 {
		// Keepalives, and no message: nothing of the answer to compare.
		// It fails closed, not judged (ErrAnswerStalled), never a pass on
		// the recording's fill.
		headers, data := pings.heldAnswer()
		if headers {
			return headersOnly(respHeaders), keptOpenWithNothing(path, headers, data)
		}
		return nil, keptOpenWithNothing(path, headers, data)
	}
	if heldOpen {
		respMsgs, drainErr = respMsgs[:heldAt], nil
		if recorded := tc.GrpcResp.AllMessages(); stalled && heldAt < len(recorded) {
			respMsgs = append(respMsgs, recorded[heldAt:]...)
		}
	}
	// The stall rule cut the exchange, and no keepalive held it open: an
	// answer that never began, or none of whose messages came, is nothing to
	// compare (ErrAnswerStalled), and a stream the app went silent on is
	// judged on what came, the recording's rest in place of what did not
	// (the stall's own fill), not judged as a whole.
	var silent error
	if !heldOpen && drainErr != nil && answer.didStall() {
		if !answer.answered.Load() {
			return nil, answer.err()
		}
		if len(respMsgs) == 0 {
			return headersOnly(respHeaders), answer.err()
		}
		recorded := tc.GrpcResp.AllMessages()
		came := len(respMsgs)
		silent = streamCut(answer.err(), came, len(recorded), "message")
		if came < len(recorded) {
			respMsgs = append(respMsgs, recorded[came:]...)
		}
		drainErr = nil
		heldOpen = true
	}
	if len(respMsgs) == 0 {
		// A response carrying only trailers is legitimate (an error status, or
		// a client-streaming call the server rejects). Keep one empty message
		// so the recorded shape matches what a single RecvMsg used to produce.
		//
		// GrpcResp can now express "zero messages" honestly via NoMessages, and
		// this site deliberately does NOT use it. This is the ingress SIMULATE
		// path: the value built here is the ACTUAL response, compared field by
		// field against a mock recorded earlier. Every such mock predates the
		// flag and carries one empty message for this shape, so emitting zero
		// here would report a body.message_count mismatch (0 vs 1) on
		// recordings that are perfectly fine. The honest zero belongs on the
		// EGRESS record path, where both sides move together.
		respMsgs = append(respMsgs, createLengthPrefixedMessage(nil))
	}

	// Now that the stream is finished, the trailers are real. One the app
	// held open has none: the drain may have left it before its cut was
	// done.
	var trailers metadata.MD
	if !heldOpen {
		trailers = stream.Trailer()
	}

	// Construct the response
	grpcResp := &models.GrpcResp{
		Headers: grpcHeadersOf(respHeaders),
		Trailers: models.GrpcHeaders{
			PseudoHeaders:   make(map[string]string),
			OrdinaryHeaders: make(map[string]string),
		},
	}

	// Convert trailers
	for k, v := range trailers {
		val := metadataValue(k, v)
		if strings.HasPrefix(k, ":") {
			grpcResp.Trailers.PseudoHeaders[k] = val
		} else {
			grpcResp.Trailers.OrdinaryHeaders[k] = val
		}
	}

	// The real status comes from the terminal RecvMsg error, NOT from the
	// trailer map.
	//
	// grpc-go consumes grpc-status and grpc-message off the wire and turns
	// them into the error RecvMsg returns; Trailer() carries only the
	// application's own custom trailers. So a stream that ended INTERNAL has
	// no grpc-status key at all, and the default below would fabricate "0" —
	// replaying a failed RPC as a clean pass. Reading the status off the
	// error is what makes a mid-stream failure visible.
	if drainErr != nil {
		if st, ok := status.FromError(drainErr); ok {
			if recvOrigin.isClientRecvOrigin() {
				if receivedBytes, hitLimit := parseCLIGRPCRecvLimitRefusal(st, recvLimit); hitLimit {
					fields := []zap.Field{
						zap.String("method", path),
						zap.Int("recv_limit_bytes", recvLimit),
					}
					if receivedBytes > 0 {
						fields = append(fields, zap.Int("received_bytes", receivedBytes))
					}
					logger.Warn("gRPC response exceeded CLI recording-derived receive limit", fields...)
				}
			}
			grpcResp.Trailers.OrdinaryHeaders["grpc-status"] = strconv.Itoa(int(st.Code()))
			if msg := st.Message(); msg != "" {
				grpcResp.Trailers.OrdinaryHeaders["grpc-message"] = msg
			}
		}
	}

	// Ensure mandatory gRPC status is present
	if _, ok := grpcResp.Trailers.OrdinaryHeaders["grpc-status"]; !ok {
		grpcResp.Trailers.OrdinaryHeaders["grpc-status"] = "0"
	}
	if _, ok := grpcResp.Trailers.OrdinaryHeaders["grpc-message"]; !ok {
		grpcResp.Trailers.OrdinaryHeaders["grpc-message"] = ""
	}

	grpcResp.SetMessages(respMsgs)

	logger.Info("successfully completed gRPC simulation",
		zap.String("method", path), zap.Int("response_messages", len(respMsgs)))
	if silent != nil {
		return grpcResp, silent
	}
	if heldOpen && stalled {
		return grpcResp, ErrStreamStalled
	}
	if heldOpen {
		return grpcResp, ErrStreamHeldOpen
	}
	return grpcResp, nil
}

// grpcTLSHandshake is conn with keploy's TLS client handshake done on it, for
// a call recorded over TLS. The server name is the host the call was
// recorded to (its :authority), not the address the replay dialed, which a
// port mapping or a host override may have made another: the certificate
// names the service, not where keploy reaches it. HTTP/2 is asked for by
// ALPN, as a gRPC client asks. base, when set, is the replay's TLS
// configuration (its roots, a pinned certificate); its server name, when it
// has one, stands. When base is nil, checker (if set) may authorize automatic
// trust of an OS-verified launched-app peer. The peer's address goes into
// verified as soon as the handshake has succeeded, the protocol it then
// negotiated aside.
func grpcTLSHandshake(ctx context.Context, conn net.Conn, recordedAuthority string, base *tls.Config, checker ReplayPeerOwnerChecker, verified *TLSVerifiedAddrSet) (net.Conn, error) {
	tlsConn, err := handshakeReplayTLS(ctx, conn, replayTLSServerName(recordedAuthority), []string{"h2"}, base, checker)
	if err != nil {
		return nil, err
	}
	if addr := conn.RemoteAddr(); addr != nil {
		verified.Mark(addr.String())
	}
	if p := tlsConn.ConnectionState().NegotiatedProtocol; p != "" && p != "h2" {
		_ = tlsConn.Close()
		return nil, fmt.Errorf("the app negotiated %q, not HTTP/2", p)
	}
	return tlsConn, nil
}

// TLSVerifiedAddrSet records dialed peer addresses (conn.RemoteAddr().String())
// whose TLS handshake succeeded during a replay run so later calls to the same
// address never fall back to cleartext. Nil receivers are safe no-ops.
type TLSVerifiedAddrSet struct {
	mu    sync.Mutex
	addrs map[string]struct{}
}

// NewTLSVerifiedAddrSet creates an empty per-run TLS-verified address set.
func NewTLSVerifiedAddrSet() *TLSVerifiedAddrSet {
	return &TLSVerifiedAddrSet{addrs: make(map[string]struct{})}
}

// Mark records addr as having completed a verified TLS handshake in this run.
func (s *TLSVerifiedAddrSet) Mark(addr string) {
	if s == nil || addr == "" {
		return
	}
	s.mu.Lock()
	if s.addrs == nil {
		s.addrs = make(map[string]struct{})
	}
	s.addrs[addr] = struct{}{}
	s.mu.Unlock()
}

// Has reports whether addr has already completed a TLS handshake in this run.
func (s *TLSVerifiedAddrSet) Has(addr string) bool {
	if s == nil || addr == "" {
		return false
	}
	s.mu.Lock()
	_, ok := s.addrs[addr]
	s.mu.Unlock()
	return ok
}

// isLoopbackPeer reports whether conn's dialed peer is on this machine's
// loopback interface so any cleartext probe or fallback stays off the network.
func isLoopbackPeer(conn net.Conn) bool {
	if conn == nil {
		return false
	}
	a, ok := conn.RemoteAddr().(*net.TCPAddr)
	return ok && a.IP.IsLoopback()
}

// normalizeFallbackHost canonicalizes a bare hostname or IP literal (without
// port) for exact comparison against SimulationConfig.CleartextGRPCFallbackHost.
func normalizeFallbackHost(raw string) string {
	h := strings.TrimSpace(raw)
	if len(h) >= 2 && h[0] == '[' && h[len(h)-1] == ']' {
		h = h[1 : len(h)-1]
	}
	if ip := net.ParseIP(h); ip != nil {
		return ip.String()
	}
	return strings.ToLower(strings.TrimSuffix(h, "."))
}

// matchesCleartextFallbackHost reports whether authority's host component
// equals allowedHost (a caller-chosen hostname or IP literal without port).
func matchesCleartextFallbackHost(authority, allowedHost string) bool {
	allowed := normalizeFallbackHost(allowedHost)
	if allowed == "" {
		return false
	}
	targetHost := authority
	if h, _, err := net.SplitHostPort(authority); err == nil {
		targetHost = h
	}
	target := normalizeFallbackHost(targetHost)
	return target != "" && target == allowed
}

// matchesCleartextFallbackTarget reports whether authority's host and port
// both equal allowedTarget (an exact host:port opted in via --base-path
// http://host[:port]). Both inputs must carry a valid non-zero port.
func matchesCleartextFallbackTarget(authority, allowedTarget string) bool {
	allowedTarget = strings.TrimSpace(allowedTarget)
	if allowedTarget == "" {
		return false
	}
	allowedHostRaw, allowedPortRaw, err := net.SplitHostPort(allowedTarget)
	if err != nil {
		return false
	}
	targetHostRaw, targetPortRaw, err := net.SplitHostPort(strings.TrimSpace(authority))
	if err != nil {
		return false
	}
	allowedPort, err := strconv.ParseUint(allowedPortRaw, 10, 16)
	if err != nil || allowedPort == 0 {
		return false
	}
	targetPort, err := strconv.ParseUint(targetPortRaw, 10, 16)
	if err != nil || targetPort == 0 || targetPort != allowedPort {
		return false
	}
	allowedHost := normalizeFallbackHost(allowedHostRaw)
	targetHost := normalizeFallbackHost(targetHostRaw)
	return allowedHost != "" && targetHost == allowedHost
}

// formatDialedHostPort returns authority formatted cleanly as host:port (with
// brackets around IPv6 literals) for actionable user-facing messages.
func formatDialedHostPort(authority string) string {
	if h, p, err := net.SplitHostPort(authority); err == nil {
		return net.JoinHostPort(h, p)
	}
	return authority
}

// allowCleartextGRPCFallback reports whether SimulateGRPC may replay a :scheme
// https call in cleartext after receiving a non-TLS answer from conn.
func allowCleartextGRPCFallback(conn net.Conn, authority string, cfg SimulationConfig) bool {
	if conn == nil {
		return false
	}
	addr := conn.RemoteAddr()
	if addr == nil {
		return false
	}
	if cfg.TLSVerifiedAddrs.Has(addr.String()) {
		return false
	}
	return isLoopbackPeer(conn) ||
		matchesCleartextFallbackHost(authority, cfg.CleartextGRPCFallbackHost) ||
		matchesCleartextFallbackTarget(authority, cfg.CleartextGRPCFallbackTarget)
}

// tlsPeekConn wraps a net.Conn during a TLS client handshake and remembers the
// first two bytes read from the peer so SimulateGRPC can tell whether the peer
// ever started a TLS record before closing or resetting the connection.
type tlsPeekConn struct {
	net.Conn
	head    [2]byte
	headLen int
}

func (c *tlsPeekConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if n > 0 && c.headLen < len(c.head) {
		c.headLen += copy(c.head[c.headLen:], p[:n])
	}
	return n, err
}

// sawTLSRecord reports whether the first two bytes read from the peer match a
// TLS record header (content type 0x14..0x17, legacy protocol major version
// 0x03). An initial HTTP/2 frame begins with its 24-bit length (0x00 for any
// default-sized SETTINGS frame), never 0x14..0x17.
func (c *tlsPeekConn) sawTLSRecord() bool {
	return c.headLen >= 2 && c.head[0] >= 0x14 && c.head[0] <= 0x17 && c.head[1] == 0x03
}

// isTLSHandshakeDropWithoutTLS reports whether err is a peer close, reset, or
// broken pipe during the TLS handshake (never a certificate error, TLS alert,
// or timeout). A cleartext HTTP/2 (gRPC) server that reads only the 24-byte
// client preface from a TLS ClientHello and closes the socket with unread
// ClientHello bytes remaining emits a TCP RST (WSAECONNRESET on Windows,
// ECONNRESET on Linux) or EOF; on Windows Winsock discards queued receive
// bytes when the RST arrives, so crypto/tls surfaces wsarecv / WSAECONNRESET
// instead of tls.RecordHeaderError.
func isTLSHandshakeDropWithoutTLS(err error) bool {
	return errors.Is(err, io.EOF) ||
		errors.Is(err, io.ErrUnexpectedEOF) ||
		neterr.IsPeerReset(err) ||
		neterr.IsBrokenPipe(err)
}

// http2ClientPrefaceWithSettings is the RFC 9113 §3.4 HTTP/2 client connection
// preface followed by an empty client SETTINGS frame.
var http2ClientPrefaceWithSettings = []byte(HTTP2Preface + "\x00\x00\x00\x04\x00\x00\x00\x00\x00")

// isCleartextHTTP2Server probes whether authority speaks cleartext HTTP/2
// (h2c) by sending only the HTTP/2 connection preface and an empty SETTINGS
// frame (no RPC headers or payload) and verifying that the server's first
// 9-byte frame header is a valid non-ACK SETTINGS frame on stream 0
// (RFC 9113 §3.4, §6.5).
func isCleartextHTTP2Server(ctx context.Context, authority string) bool {
	if ctx.Err() != nil {
		return false
	}
	c, err := (&net.Dialer{}).DialContext(ctx, "tcp", authority)
	if err != nil {
		return false
	}
	defer func() { _ = c.Close() }()
	stop := context.AfterFunc(ctx, func() { _ = c.Close() })
	defer stop()
	if deadline, ok := ctx.Deadline(); ok {
		_ = c.SetDeadline(deadline)
	}
	if _, err := c.Write(http2ClientPrefaceWithSettings); err != nil {
		return false
	}
	var hdr [9]byte
	if _, err := io.ReadFull(c, hdr[:]); err != nil {
		return false
	}
	return isHTTP2ServerPrefaceHeader(hdr)
}

// isHTTP2ServerPrefaceHeader reports whether hdr is the 9-byte frame header of
// an RFC 9113 §3.4 server connection preface: a non-ACK SETTINGS frame (type
// 0x04, ACK flag 0x01 clear) on stream 0 whose payload length is a multiple of
// 6 octets and within DefaultMaxFrameSize (RFC 9113 §6.5).
func isHTTP2ServerPrefaceHeader(hdr [9]byte) bool {
	length := int(hdr[0])<<16 | int(hdr[1])<<8 | int(hdr[2])
	frameType := hdr[3]
	flags := hdr[4]
	streamID := binary.BigEndian.Uint32(hdr[5:9]) & 0x7fffffff
	return frameType == byte(http2.FrameSettings) &&
		(flags&byte(http2.FlagSettingsAck)) == 0 &&
		streamID == 0 &&
		length%6 == 0 &&
		length <= DefaultMaxFrameSize
}

// outgoingGRPCMetadata converts recorded HTTP/2 ordinary headers into grpc-go
// outgoing metadata.
//
// Two wire-vs-client rules apply:
//   - grpc-accept-encoding is dropped because the codecs the recording's client
//     could read are not the replay client's (forwarding deflate caused the app
//     to compress its answer with a codec the replay cannot read).
//   - "-bin" headers are stored as their HTTP/2 wire base64 values (joined with
//     ", " by ProcessHeaders when repeated), whereas grpc-go expects raw binary
//     bytes in metadata.MD and base64-encodes them itself on the wire. Without
//     decoding here, every "-bin" header (such as grpc-trace-bin or custom
//     binary metadata) is base64-encoded a second time on replay.
func outgoingGRPCMetadata(ordinary map[string]string) metadata.MD {
	md := metadata.New(nil)
	for k, v := range ordinary {
		if strings.HasPrefix(k, ":") {
			continue
		}
		if strings.EqualFold(k, "grpc-accept-encoding") {
			continue
		}
		key := strings.ToLower(k)
		if strings.HasSuffix(key, "-bin") {
			md.Append(key, decodeWireBinMetadata(v)...)
			continue
		}
		md.Append(key, v)
	}
	return md
}

func decodeWireBinMetadata(v string) []string {
	if v == "" {
		return []string{""}
	}
	// C-core gRPC true-binary "-bin" values (proposal G1: leading NUL byte +
	// raw bytes) saved in an older local YAML recording whose bytes were not
	// normalized at capture time. Strip the NUL prefix directly instead of
	// attempting base64 decoding (which would mis-decode valid ASCII like
	// "abcd" or split raw bytes that contain commas).
	if strings.HasPrefix(v, "\x00") {
		return strings.Split(v[1:], ", \x00")
	}
	parts := strings.Split(v, ",")
	decoded := make([]string, 0, len(parts))
	for _, part := range parts {
		token := strings.TrimSpace(part)
		var (
			b   []byte
			err error
		)
		if strings.Contains(token, "=") {
			b, err = base64.StdEncoding.DecodeString(token)
		} else {
			b, err = base64.RawStdEncoding.DecodeString(token)
		}
		if err != nil {
			// Fall back to raw bytes for non-base64 legacy/hand-crafted fixtures.
			return []string{v}
		}
		decoded = append(decoded, string(b))
	}
	return decoded
}

// metadataValue is one metadata name's values as a GrpcResp holds them, in
// the form a recording holds them (pkg.ProcessHeaders, off the wire): joined
// with ", " in the order sent. A binary value ("-bin") is written as the wire
// carries it, base64 (unpadded, as grpc-go sends it): grpc-go hands its
// caller the decoded bytes, which may hold ", " themselves (a google.rpc.Status
// in grpc-status-details-bin whose message does), and joined raw they could
// not be told apart again.
func metadataValue(name string, vals []string) string {
	if !strings.HasSuffix(name, "-bin") {
		return strings.Join(vals, ", ")
	}
	enc := make([]string, len(vals))
	for i, v := range vals {
		enc[i] = base64.RawStdEncoding.EncodeToString([]byte(v))
	}
	return strings.Join(enc, ", ")
}

// grpcHeadersOf is the response headers respHeaders as a GrpcResp holds them:
// with :status 200 and content-type application/grpc when the app sent none
// (the gRPC client hides :status; a successful call's is always 200).
func grpcHeadersOf(respHeaders metadata.MD) models.GrpcHeaders {
	h := models.GrpcHeaders{PseudoHeaders: make(map[string]string), OrdinaryHeaders: make(map[string]string)}
	for k, v := range respHeaders {
		val := metadataValue(k, v)
		if strings.HasPrefix(k, ":") {
			h.PseudoHeaders[k] = val
		} else {
			h.OrdinaryHeaders[k] = val
		}
	}
	if _, ok := h.PseudoHeaders[":status"]; !ok {
		h.PseudoHeaders[":status"] = "200"
	}
	if _, ok := h.OrdinaryHeaders["content-type"]; !ok {
		h.OrdinaryHeaders["content-type"] = "application/grpc"
	}
	return h
}

// headersOnly is the answer of a stream whose headers came and nothing more
// (an ErrAnswerStalled after its answer began): its headers, for the replay
// to judge them against the recording before it calls the stream not judged.
// nil with no metadata in hand: a start is never made up.
func headersOnly(respHeaders metadata.MD) *models.GrpcResp {
	if respHeaders == nil {
		return nil
	}
	return &models.GrpcResp{Headers: grpcHeadersOf(respHeaders)}
}

// stalledStart is what of the answer a call the stall rule cut while keploy
// still sent its request had: the app's headers, when they came before the
// cut (the cut call's Header returns at once), else nothing.
func stalledStart(stream grpc.ClientStream, answer *answerWatch) *models.GrpcResp {
	if !answer.answered.Load() {
		return nil
	}
	md, _ := stream.Header()
	return headersOnly(md)
}

// grpcRequestSize is the size of reqMsgs on the wire, their 5-byte prefixes
// with them: what the stall rule says of a request the app did not take
// whole. A payload that does not parse counts as empty.
func grpcRequestSize(reqMsgs []models.GrpcLengthPrefixedMessage) int64 {
	var n int64
	for _, m := range reqMsgs {
		n += 5
		if m.DecodedData != "" {
			if b, err := protoscope.NewScanner(m.DecodedData).Exec(); err == nil {
				n += int64(len(b))
			}
		}
	}
	return n
}

// recordedMessagesComplete is how many response messages complete resp, the
// recorded answer: a keepalive after them, under the proven switch, is one
// beyond the recording (pingWatch). One empty message is how a recording keeps
// an answer of trailers alone (SimulateGRPC), and also an empty message
// (google.protobuf.Empty): the recorded status, as a gRPC client reads it
// (models.GrpcResp.TrailersAsRead), tells them apart, an error being an
// answer of trailers alone, which none completes.
func recordedMessagesComplete(resp models.GrpcResp) int {
	msgs := resp.AllMessages()
	if len(msgs) == 1 && msgs[0].MessageLength == 0 && msgs[0].DecodedData == "" {
		if code := strings.TrimSpace(resp.TrailersAsRead().OrdinaryHeaders["grpc-status"]); code != "" && code != "0" {
			return 0
		}
	}
	return len(msgs)
}

// defaultGrpcCallTimeout bounds a replayed gRPC call when the caller supplies
// no APITimeout. It exists so the response drain can never hang a test set on
// a stream the server holds open; it is not a latency target.
const defaultGrpcCallTimeout = 30 * time.Second

// grpcRecvOriginTracker is a conservative zero-false-positive origin gate for
// SimulateGRPC's client receive-limit warning. It records whether the peer
// delivered response headers (InHeader) and/or a terminal trailer frame
// (InTrailer, including trailers-only responses). grpc-go invokes HandleRPC
// synchronously inside operateHeaders before closing the stream, so whenever
// a RESOURCE_EXHAUSTED status came from the peer (including a server's own
// 4 MiB request-size refusal), sawTrailer is guaranteed true and
// isClientRecvOrigin() returns false. Note that because InTrailer also fires
// on an OK server trailer, a small compressed response that fits inside the
// HTTP/2 flow-control window can deliver trailers before RecvMsg finishes
// decompressing and conservatively suppress the diagnostic warning —
// preferring a missed diagnostic over ever misattributing a server error.
type grpcRecvOriginTracker struct {
	sawHeader  atomic.Bool
	sawTrailer atomic.Bool
}

func (*grpcRecvOriginTracker) TagRPC(ctx context.Context, _ *stats.RPCTagInfo) context.Context {
	return ctx
}

func (t *grpcRecvOriginTracker) HandleRPC(_ context.Context, s stats.RPCStats) {
	switch s.(type) {
	case *stats.InHeader:
		t.sawHeader.Store(true)
	case *stats.InTrailer:
		t.sawTrailer.Store(true)
	}
}

func (*grpcRecvOriginTracker) TagConn(ctx context.Context, _ *stats.ConnTagInfo) context.Context {
	return ctx
}

func (*grpcRecvOriginTracker) HandleConn(context.Context, stats.ConnStats) {}

func (t *grpcRecvOriginTracker) isClientRecvOrigin() bool {
	return t != nil && t.sawHeader.Load() && !t.sawTrailer.Load()
}

// grpcDefaultMaxRecvMsgSize is grpc-go's client default receive limit
// (grpc.defaultClientMaxReceiveMessageSize): 4 MiB per message.
const grpcDefaultMaxRecvMsgSize = 4 << 20

// parseStrictNonNegInt parses a non-empty ASCII decimal string with no sign,
// whitespace, or trailing characters.
func parseStrictNonNegInt(s string) (int, bool) {
	if len(s) == 0 {
		return 0, false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return 0, false
		}
	}
	n, err := strconv.Atoi(s)
	if err != nil {
		return 0, false
	}
	return n, true
}

// parseCLIGRPCRecvLimitRefusal reports whether st matches grpc-go's exact
// client-side MaxCallRecvMsgSize refusal for recvLimit (anchored on both ends
// with no prefix/suffix so wrapped or different-limit app errors are not
// misattributed, and returning only parsed integers so raw server text is
// never logged).
func parseCLIGRPCRecvLimitRefusal(st *status.Status, recvLimit int) (receivedBytes int, matched bool) {
	if st == nil || st.Code() != codes.ResourceExhausted || recvLimit <= 0 {
		return 0, false
	}
	msg := st.Message()
	for _, prefix := range []string{
		"grpc: received message larger than max (",
		"grpc: message after decompression larger than max (",
	} {
		if rest, ok := strings.CutPrefix(msg, prefix); ok {
			body, ok := strings.CutSuffix(rest, ")")
			if !ok {
				return 0, false
			}
			gotStr, limStr, ok := strings.Cut(body, " vs. ")
			if !ok {
				return 0, false
			}
			got, ok1 := parseStrictNonNegInt(gotStr)
			lim, ok2 := parseStrictNonNegInt(limStr)
			if ok1 && ok2 && lim == recvLimit && got > recvLimit {
				return got, true
			}
			return 0, false
		}
	}
	if limStr, ok := strings.CutPrefix(msg, "grpc: received message after decompression larger than max "); ok {
		lim, ok := parseStrictNonNegInt(limStr)
		if ok && lim == recvLimit {
			return 0, true
		}
	}
	return 0, false
}

// grpcMaxRecvMsgSize is the single upper cap for a single gRPC response
// message accepted by SimulateGRPC (CLI test-driver client receiving responses
// from the app under test). It is intentionally distinct from
// github.com/keploy/integrations/pkg/grpcV2.DefaultMaxRecvMsgSize (the agent
// mock server's default cap on incoming app requests during replay, currently
// 16 MiB): the two caps govern opposite directions and need not match.
const grpcMaxRecvMsgSize = 64 << 20

// grpcRecvLimit is the largest answer message SimulateGRPC takes from the
// app: gRPC's per-message max receive size, which the protocol offers to
// bound what a client buffers, set from the recording. grpc-go's client
// default (4 MiB) refused every answer message over 4 MiB with
// RESOURCE_EXHAUSTED, a test failure no app change caused, though the
// recorders keep a side of up to 5 MiB (MaxGrpcInflateBytes) and a test case
// written by hand or a tool may hold more. A recording with a larger message
// raises it to twice that message plus 64 KiB, capped at grpcMaxRecvMsgSize:
// an answer that much larger than its recording differs from it whatever it
// holds, and is refused by the limit (its status RESOURCE_EXHAUSTED, a
// failure) rather than read whole. A message's size is the larger of its
// recorded length and its decoded text, so a hand-edited length cannot shrink
// the limit below the message.
func grpcRecvLimit(resp models.GrpcResp) int {
	largest := 0
	for _, m := range resp.AllMessages() {
		largest = max(largest, int(m.MessageLength), len(m.DecodedData))
	}
	if largest > (grpcMaxRecvMsgSize-64<<10)/2 {
		return grpcMaxRecvMsgSize
	}
	return max(grpcDefaultMaxRecvMsgSize, 2*largest+64<<10)
}

// CreateLengthPrefixedMessageFromPayload creates a GrpcLengthPrefixedMessage
// from the FIRST length-prefixed message in data.
//
// It honours the declared length rather than protoscoping everything after
// byte 5. Those are the same thing for a well-formed single message, where
// 5+length == len(data), and different for a stream: decoding past the
// declared end swallows the NEXT message's 5-byte header as if it were
// protobuf payload, producing a DecodedData that disagrees with the
// MessageLength beside it. Prefer SplitLengthPrefixedMessages when the input
// may carry more than one message.
//
// A declared length longer than the data available means the capture was
// truncated. The bytes present are still decoded — callers that must not
// serve a partial body detect it by comparing MessageLength against the
// re-encoded length — but nothing is invented to fill the gap.
func CreateLengthPrefixedMessageFromPayload(data []byte) models.GrpcLengthPrefixedMessage {
	msg := models.GrpcLengthPrefixedMessage{}

	// If the body is not length prefixed, we return the default value.
	if len(data) < 5 {
		return msg
	}

	// The first byte is the compression flag.
	msg.CompressionFlag = uint(data[0])

	// The next 4 bytes are message length.
	msg.MessageLength = binary.BigEndian.Uint32(data[1:5])

	end := 5 + int(msg.MessageLength)
	if end > len(data) || end < 5 {
		// Truncated capture, or a length so large it overflowed the add.
		end = len(data)
	}

	// The payload could be empty. We only parse it if it is present.
	if end > 5 {
		// Use protoscope to decode the message.
		msg.DecodedData = protoscope.Write(data[5:end], protoscope.WriterOptions{})
	}

	return msg
}

// ingressMessages is every message a call's side carries, in wire order,
// from its bytes (length-prefixed: a DATA frame may hold several messages, or
// part of one). An uncompressed message is read as
// CreateLengthPrefixedMessageFromPayload reads it, so a unary call is
// recorded exactly as it always was; a compressed one is inflated with the
// side's grpc-encoding and kept uncompressed (inflatedGrpcMessage). The
// side's messages together, compressed ones as they inflate, come to at most
// MaxGrpcInflateBytes: past it is ErrDecompressedTooLarge, with the messages
// before it (a stream of many small messages is bounded as one large one
// is). A compressed message cut short, or one that does not inflate, is
// ErrUndecodableGrpcMessage, with the messages before it; an uncompressed
// one cut short is kept as the bytes that came, as it always was. Bytes too
// few for a prefix (1 to 4) are kept as the side's one message when they
// are all it carries, as they always were, and dropped after a message: a
// fragment no message prefix covers is no message of the call.
func ingressMessages(raw []byte, encoding string) ([]models.GrpcLengthPrefixedMessage, error) {
	var msgs []models.GrpcLengthPrefixedMessage
	left := int64(MaxGrpcInflateBytes)
	for off := 0; off < len(raw); {
		rest := raw[off:]
		if len(rest) < 5 && off > 0 {
			break
		}
		end := len(rest)
		if len(rest) >= 5 {
			if e := 5 + int(binary.BigEndian.Uint32(rest[1:5])); e >= 5 && e <= len(rest) {
				end = e
			} else if rest[0] != 0 {
				return msgs, fmt.Errorf("%w: cut short", ErrUndecodableGrpcMessage)
			}
		}
		if len(rest) < 5 || rest[0] == 0 {
			// Uncompressed (or too short for a prefix): as it always was.
			if n := int64(max(end-5, 0)); n > left {
				return msgs, fmt.Errorf("gRPC messages come to more than %d bytes: %w", MaxGrpcInflateBytes, ErrDecompressedTooLarge)
			} else {
				left -= n
			}
			msgs = append(msgs, CreateLengthPrefixedMessageFromPayload(rest[:end]))
			off += end
			continue
		}
		msg, err := inflatedGrpcMessage(rest[0], rest[5:end], encoding, left)
		if err != nil {
			return msgs, err
		}
		left -= int64(msg.MessageLength)
		msgs = append(msgs, msg)
		off += end
	}
	return msgs, nil
}

// MaxGrpcInflateBytes bounds what one side of a gRPC call inflates to, all
// its messages together (SplitGrpcMessages, ingressMessages): the test-case
// size limit (hooks/conn MaxTestCaseSize, which imports this package), as
// the HTTP capture bounds a body it decompresses. A call whose messages
// inflate past it is no test case, as one past it on the wire is not; the
// bound stops a small compressed message (a zip bomb) from costing more.
const MaxGrpcInflateBytes = 5 * 1024 * 1024

// ErrUndecodableGrpcMessage reports a compressed gRPC message (compression
// flag set) that cannot be inflated: its codec is one keploy does not know
// (snappy, zstd, or identity with the flag set), or it does not inflate (one
// that inflates past the limit is ErrDecompressedTooLarge, a size skip).
// Recorded, it would be bytes no app reads as its
// message: no field view, no decode with a .proto, and a replay that sends it
// as an uncompressed message. The egress recorder skips such a call
// (integrations grpcV2 HasUndecodableBody); the ingress does too.
var ErrUndecodableGrpcMessage = errors.New("grpc: a compressed message cannot be inflated")

// InflateGrpcMessage returns a gRPC message's payload as the app's code sends
// and reads it: as it is when its compression flag is 0, else inflated with
// its direction's grpc-encoding: gzip (also when the header is missing:
// gzip is the codec gRPC mandates, as the egress recorder reads it) or
// deflate (zlib, or a raw deflate stream). It reads at most limit bytes of
// the inflated message: one past it is ErrDecompressedTooLarge. Anything
// else it cannot read is ErrUndecodableGrpcMessage.
//
// gRPC compresses each message on its own, with the codec the call names in
// grpc-encoding (grpc.UseCompressor): it is not the app's data, which a
// message carries as it is, but how gRPC sends it. Read as protobuf, the
// compressed bytes were recorded as a protoscope dump of gzip.
func InflateGrpcMessage(flag byte, payload []byte, encoding string, limit int64) ([]byte, error) {
	if flag == 0 {
		return payload, nil
	}
	var r io.Reader
	switch enc := strings.ToLower(strings.TrimSpace(encoding)); enc {
	case "", "gzip":
		zr, err := gzip.NewReader(bytes.NewReader(payload))
		if err != nil {
			return nil, fmt.Errorf("%w: gzip: %v", ErrUndecodableGrpcMessage, err)
		}
		defer func() { _ = zr.Close() }() // Close only repeats an error the read already returned
		r = zr
	case "deflate":
		// HTTP's deflate (RFC 9110) is a zlib stream; some peers send a raw
		// deflate stream under the name.
		if zr, err := zlib.NewReader(bytes.NewReader(payload)); err == nil {
			defer func() { _ = zr.Close() }()
			r = zr
		} else {
			fr := flate.NewReader(bytes.NewReader(payload))
			defer func() { _ = fr.Close() }()
			r = fr
		}
	default:
		return nil, fmt.Errorf("%w: grpc-encoding %q is not one keploy inflates", ErrUndecodableGrpcMessage, enc)
	}
	out, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, fmt.Errorf("%w: %s: %v", ErrUndecodableGrpcMessage, encoding, err)
	}
	if int64(len(out)) > limit {
		return nil, fmt.Errorf("gRPC message inflates past %d bytes: %w", limit, ErrDecompressedTooLarge)
	}
	return out, nil
}

// inflatedGrpcMessage is a gRPC message as recorded: its payload inflated
// (InflateGrpcMessage), so it is kept as the app's message, uncompressed
// (CompressionFlag 0, its own length), as the egress recorder keeps one and
// as replay's gRPC client reads the app's answer.
func inflatedGrpcMessage(flag byte, payload []byte, encoding string, limit int64) (models.GrpcLengthPrefixedMessage, error) {
	plain, err := InflateGrpcMessage(flag, payload, encoding, limit)
	if err != nil {
		return models.GrpcLengthPrefixedMessage{}, err
	}
	if int64(len(plain)) > limit {
		return models.GrpcLengthPrefixedMessage{}, fmt.Errorf("gRPC message of %d bytes past %d: %w", len(plain), limit, ErrDecompressedTooLarge)
	}
	msg := models.GrpcLengthPrefixedMessage{MessageLength: uint32(len(plain))} // #nosec G115 -- bounded by limit
	if len(plain) > 0 {
		msg.DecodedData = protoscope.Write(plain, protoscope.WriterOptions{})
	}
	return msg, nil
}

// SplitGrpcMessages is SplitLengthPrefixedMessages for a direction whose
// grpc-encoding is encoding: each compressed message is inflated, and kept
// uncompressed (inflatedGrpcMessage). A message that cannot be is
// ErrUndecodableGrpcMessage, with the messages before it. The direction's
// messages together, as the app sent them, are at most limit bytes
// (MaxGrpcInflateBytes): past it is ErrDecompressedTooLarge.
func SplitGrpcMessages(data []byte, encoding string, limit int64) ([]models.GrpcLengthPrefixedMessage, error) {
	var msgs []models.GrpcLengthPrefixedMessage
	left := limit
	for off := 0; off < len(data); {
		if len(data)-off < 5 {
			return msgs, fmt.Errorf("%w: %d trailing byte(s) after %d message(s), too few for a 5-byte prefix",
				ErrTrailingGrpcBytes, len(data)-off, len(msgs))
		}
		length := binary.BigEndian.Uint32(data[off+1 : off+5])
		end := off + 5 + int(length)
		if end < off+5 || end > len(data) {
			return msgs, fmt.Errorf("%w: message %d declares %d bytes but only %d remain",
				ErrTrailingGrpcBytes, len(msgs), length, len(data)-off-5)
		}
		msg, err := inflatedGrpcMessage(data[off], data[off+5:end], encoding, left)
		if err != nil {
			return msgs, fmt.Errorf("message %d: %w", len(msgs), err)
		}
		left -= int64(msg.MessageLength)
		msgs = append(msgs, msg)
		off = end
	}
	return msgs, nil
}

// ErrTrailingGrpcBytes reports that a length-prefixed chain did not consume
// its input exactly — the last message's declared length ran past the end of
// the buffer, or stopped short of it with fewer than 5 bytes left over.
var ErrTrailingGrpcBytes = errors.New("grpc: length-prefixed chain does not consume its buffer exactly")

// SplitLengthPrefixedMessages walks a contiguous stream of length-prefixed
// gRPC messages and returns them in wire order.
//
// THIS IS THE ONLY CORRECT WAY TO FIND MESSAGE BOUNDARIES, and the reason is
// worth stating because the obvious alternative is wrong. HTTP/2 DATA frame
// boundaries are NOT message boundaries: one message may span several frames,
// several messages may share one frame, and where the splits fall depends on
// MTU, flow-control windows and write batching. Recording one entry per frame
// would make the same RPC produce a different mock on every run and would
// replay a message split across two frames as two corrupt ones. Boundaries
// come from the 5-byte prefix and nowhere else.
//
// The walk is STRICT: the chain must consume the buffer exactly. A partial
// trailing message means the capture was cut off, and inventing a message
// from the remainder would record a body that cannot reproduce. Callers get
// ErrTrailingGrpcBytes and the messages decoded so far, so they can decide
// whether to skip the mock or record the prefix.
//
// An empty buffer yields no messages and no error — that is a legitimate
// direction (a client-streaming call whose response carries only trailers).
func SplitLengthPrefixedMessages(data []byte) ([]models.GrpcLengthPrefixedMessage, error) {
	var msgs []models.GrpcLengthPrefixedMessage
	for off := 0; off < len(data); {
		if len(data)-off < 5 {
			return msgs, fmt.Errorf("%w: %d trailing byte(s) after %d message(s), too few for a 5-byte prefix",
				ErrTrailingGrpcBytes, len(data)-off, len(msgs))
		}
		length := binary.BigEndian.Uint32(data[off+1 : off+5])
		end := off + 5 + int(length)
		if end < off+5 || end > len(data) {
			return msgs, fmt.Errorf("%w: message %d declares %d bytes but only %d remain",
				ErrTrailingGrpcBytes, len(msgs), length, len(data)-off-5)
		}
		msg := models.GrpcLengthPrefixedMessage{
			CompressionFlag: uint(data[off]),
			MessageLength:   length,
		}
		if length > 0 {
			msg.DecodedData = protoscope.Write(data[off+5:end], protoscope.WriterOptions{})
		}
		msgs = append(msgs, msg)
		off = end
	}
	return msgs, nil
}

// CreatePayloadFromLengthPrefixedMessages re-encodes a whole direction back
// into the contiguous wire form SplitLengthPrefixedMessages accepts.
func CreatePayloadFromLengthPrefixedMessages(msgs []models.GrpcLengthPrefixedMessage) ([]byte, error) {
	var out []byte
	for i, m := range msgs {
		b, err := CreatePayloadFromLengthPrefixedMessage(m)
		if err != nil {
			return nil, fmt.Errorf("message %d of %d: %w", i, len(msgs), err)
		}
		out = append(out, b...)
	}
	return out, nil
}

// CreatePayloadFromLengthPrefixedMessage converts a GrpcLengthPrefixedMessage to raw payload bytes
func CreatePayloadFromLengthPrefixedMessage(msg models.GrpcLengthPrefixedMessage) ([]byte, error) {
	scanner := protoscope.NewScanner(msg.DecodedData)
	encodedData, err := scanner.Exec()
	if err != nil {
		return nil, fmt.Errorf("could not encode grpc msg using protoscope: %v", err)
	}

	// Note that the encoded length is present in the msg, but it is also equal to the len of encodedData.
	// We should give the preference to the length of encodedData, since the mocks might have been altered.

	// Reserve 1 byte for compression flag, 4 bytes for length capture.
	payload := make([]byte, 1+4)
	payload[0] = uint8(msg.CompressionFlag)
	binary.BigEndian.PutUint32(payload[1:5], uint32(len(encodedData)))
	payload = append(payload, encodedData...)

	return payload, nil
}

// MaxGRPCFrameLength bounds the message length ReadGRPCFrame is willing to
// allocate for. The length prefix is 4 attacker-supplied bytes off the wire,
// so without a bound a single frame header asks for up to 4 GiB before any of
// the payload has been read — a trivial remote memory-exhaustion of the proxy.
// The bound matches the other wire-buffer caps in this repo (relay
// DefaultPerConnCap, the agent's outgoing mock buffer) and is an order of
// magnitude above grpc-go's own 4 MiB default receive limit, so it cannot
// reject a message a real gRPC peer would have accepted.
const MaxGRPCFrameLength = 64 * 1024 * 1024

// ReadGRPCFrame reads a gRPC frame from the given reader and returns it as a byte array
func ReadGRPCFrame(r io.Reader) ([]byte, error) {
	// Read compression flag (1 byte)
	compFlag := make([]byte, 1)
	if _, err := io.ReadFull(r, compFlag); err != nil {
		if err == io.EOF {
			return nil, err
		}
		return nil, fmt.Errorf("failed to read compression flag: %w", err)
	}

	// Read message length (4 bytes)
	lenBuf := make([]byte, 4)
	if _, err := io.ReadFull(r, lenBuf); err != nil {
		return nil, fmt.Errorf("failed to read message length: %w", err)
	}
	msgLen := binary.BigEndian.Uint32(lenBuf)
	// Bound BEFORE allocating: io.ReadFull can only reject an oversized
	// frame after make() has already committed the memory. The check also
	// keeps the 5+msgLen below from wrapping — in uint32 arithmetic
	// 5+0xFFFFFFFF is 4, which then panics in copy(frame[5:], msgBuf) with
	// "slice bounds out of range".
	if msgLen > MaxGRPCFrameLength {
		return nil, fmt.Errorf("grpc frame message length %d exceeds the %d byte limit", msgLen, MaxGRPCFrameLength)
	}

	// Read message data
	msgBuf := make([]byte, msgLen)
	if _, err := io.ReadFull(r, msgBuf); err != nil {
		return nil, fmt.Errorf("failed to read message: %w", err)
	}

	// Combine all parts. int arithmetic, not uint32: msgLen is bounded
	// above, but the widening makes the absence of wraparound local and
	// obvious rather than dependent on a check ten lines up.
	frame := make([]byte, 5+int(msgLen))
	frame[0] = compFlag[0]
	copy(frame[1:5], lenBuf)
	copy(frame[5:], msgBuf)

	return frame, nil
}
