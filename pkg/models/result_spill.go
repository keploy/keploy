package models

import (
	"bytes"
	"encoding/gob"
	"errors"
	"fmt"
	"io"
	"os"
	"runtime"
	"slices"
	"sync"
)

// ResultBodySpill keeps the bodies of a test set's results in a file while the
// set runs, so the results the set holds until its report is written hold
// none of them (TestResult.Bodies). It is safe for concurrent use. Close it
// once nothing reads a result it took bodies from.
//
// The file holds the requests and responses of a replay, tokens and personal
// data among them, so it is never made beside the tests (whose directory is
// committed), only in the temporary directory (os.TempDir: $TMPDIR), readable
// by its owner alone; and where an open file can be removed, it is removed as
// soon as it is made, so a process killed with it open (an OOM kill, SIGKILL)
// leaves nothing on disk. Elsewhere (Windows) Close removes it.
type ResultBodySpill struct {
	mu   sync.Mutex
	f    *os.File
	name string // set while the file has a name to remove at Close
	size int64
	err  error
}

// removeOpenFiles reports whether the system lets an open file be removed and
// still read and written through its descriptor.
var removeOpenFiles = runtime.GOOS != "windows"

// NewResultBodySpill makes a spill in a new file in the temporary directory.
func NewResultBodySpill() (*ResultBodySpill, error) {
	f, err := os.CreateTemp("", "keploy-result-bodies-*.spill")
	if err != nil {
		return nil, fmt.Errorf("failed to create the file a test set's result bodies are kept in: %w", err)
	}
	s := &ResultBodySpill{f: f, name: f.Name()}
	// os.CreateTemp makes the file 0600 already; said again where a umask or
	// a file system could leave it otherwise.
	if err := f.Chmod(0o600); err != nil && removeOpenFiles {
		_ = s.Close()
		return nil, fmt.Errorf("failed to make the file a test set's result bodies are kept in readable by its owner alone: %w", err)
	}
	if removeOpenFiles {
		if err := os.Remove(f.Name()); err != nil {
			_ = s.Close()
			return nil, fmt.Errorf("failed to remove the name of the file a test set's result bodies are kept in: %w", err)
		}
		s.name = ""
	}
	return s, nil
}

// Close closes the spill's file, and removes it where it still has a name. A
// result whose bodies are in it can no longer have them back.
func (s *ResultBodySpill) Close() error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.f == nil {
		return nil
	}
	err := s.f.Close()
	if s.name != "" {
		if rmErr := os.Remove(s.name); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) && err == nil {
			err = rmErr
		}
		s.name = ""
	}
	s.f = nil
	s.err = errors.New("the file the test set's result bodies were kept in was closed")
	return err
}

// SpilledBodies is where a result's bodies are in a ResultBodySpill.
type SpilledBodies struct {
	spill *ResultBodySpill
	off   int64
	n     int64
}

// spilledFields are the bodies of a result Take moves to the spill: each one
// only when not empty, so a result that had it empty is given nothing back.
type spilledFields struct {
	ReqBody    string
	ReqBodyRaw BinaryBytes
	ResBody    string
	ResBodyRaw BinaryBytes
	ResStream  []HTTPStreamChunk
	// GrpcReq and GrpcRes are each message's DecodedData, Body first, then
	// AdditionalMessages in order; nil when every one is empty.
	GrpcReq []string
	GrpcRes []string
	// Expected and Actual are by Result.BodyResult index; nil when every
	// one is empty.
	Expected []string
	Actual   []string
}

// Take moves res's bodies to the spill: the request and response bodies
// (Req, Res, each gRPC message's data) and each body row's expected and
// actual (Result.BodyResult). The returned result is res without them,
// sharing nothing res's bodies are in, with Bodies saying where they are;
// res itself is not changed. A result with no body, or one already taken,
// is returned as it is.
func (s *ResultBodySpill) Take(res *TestResult) (TestResult, error) {
	out := *res
	if res.Bodies != nil {
		return out, nil
	}
	var sf spilledFields
	took := false
	if res.Req.Body != "" {
		sf.ReqBody, out.Req.Body, took = res.Req.Body, "", true
	}
	if len(res.Req.BodyRaw) > 0 {
		sf.ReqBodyRaw, out.Req.BodyRaw, took = res.Req.BodyRaw, nil, true
	}
	if res.Res.Body != "" {
		sf.ResBody, out.Res.Body, took = res.Res.Body, "", true
	}
	if len(res.Res.BodyRaw) > 0 {
		sf.ResBodyRaw, out.Res.BodyRaw, took = res.Res.BodyRaw, nil, true
	}
	if len(res.Res.StreamBody) > 0 {
		sf.ResStream, out.Res.StreamBody, took = res.Res.StreamBody, nil, true
	}
	if data, ok := grpcData(res.GrpcReq.Body, res.GrpcReq.AdditionalMessages); ok {
		sf.GrpcReq, took = data, true
		out.GrpcReq.Body.DecodedData = ""
		out.GrpcReq.AdditionalMessages = withoutDecodedData(res.GrpcReq.AdditionalMessages)
	}
	if data, ok := grpcData(res.GrpcRes.Body, res.GrpcRes.AdditionalMessages); ok {
		sf.GrpcRes, took = data, true
		out.GrpcRes.Body.DecodedData = ""
		out.GrpcRes.AdditionalMessages = withoutDecodedData(res.GrpcRes.AdditionalMessages)
	}
	if rows := res.Result.BodyResult; slices.ContainsFunc(rows, func(b BodyResult) bool { return b.Expected != "" || b.Actual != "" }) {
		sf.Expected, sf.Actual = make([]string, len(rows)), make([]string, len(rows))
		out.Result.BodyResult = slices.Clone(rows)
		for i := range out.Result.BodyResult {
			sf.Expected[i], sf.Actual[i] = rows[i].Expected, rows[i].Actual
			out.Result.BodyResult[i].Expected, out.Result.BodyResult[i].Actual = "", ""
		}
		took = true
	}
	if !took {
		return out, nil
	}
	var buf bytes.Buffer
	if err := gob.NewEncoder(&buf).Encode(&sf); err != nil {
		return *res, fmt.Errorf("failed to encode the bodies of test result %s: %w", res.TestCaseID, err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.f == nil {
		return *res, s.err
	}
	off := s.size
	if _, err := s.f.WriteAt(buf.Bytes(), off); err != nil {
		return *res, fmt.Errorf("failed to keep the bodies of test result %s in %s: %w", res.TestCaseID, s.f.Name(), err)
	}
	s.size += int64(buf.Len())
	out.Bodies = &SpilledBodies{spill: s, off: off, n: int64(buf.Len())}
	return out, nil
}

// RestoreBodies puts back into r the bodies a ResultBodySpill took (Bodies),
// and clears Bodies; a result with none is left as it is. The slices it
// fills (the body rows, the gRPC messages) are r's own copies, so a result
// r was copied from keeps none of the bodies.
func (r *TestResult) RestoreBodies() error {
	b := r.Bodies
	if b == nil {
		return nil
	}
	buf := make([]byte, b.n)
	b.spill.mu.Lock()
	f, spillErr := b.spill.f, b.spill.err
	var err error
	if f == nil {
		err = spillErr
	} else {
		_, err = f.ReadAt(buf, b.off)
		if errors.Is(err, io.EOF) {
			err = io.ErrUnexpectedEOF
		}
	}
	b.spill.mu.Unlock()
	if err != nil {
		return fmt.Errorf("failed to read back the bodies of test result %s: %w", r.TestCaseID, err)
	}
	var sf spilledFields
	if err := gob.NewDecoder(bytes.NewReader(buf)).Decode(&sf); err != nil {
		return fmt.Errorf("failed to decode the bodies of test result %s: %w", r.TestCaseID, err)
	}
	if sf.ReqBody != "" {
		r.Req.Body = sf.ReqBody
	}
	if len(sf.ReqBodyRaw) > 0 {
		r.Req.BodyRaw = sf.ReqBodyRaw
	}
	if sf.ResBody != "" {
		r.Res.Body = sf.ResBody
	}
	if len(sf.ResBodyRaw) > 0 {
		r.Res.BodyRaw = sf.ResBodyRaw
	}
	if len(sf.ResStream) > 0 {
		r.Res.StreamBody = sf.ResStream
	}
	if sf.GrpcReq != nil {
		r.GrpcReq.AdditionalMessages = slices.Clone(r.GrpcReq.AdditionalMessages)
		putGrpcData(&r.GrpcReq.Body, r.GrpcReq.AdditionalMessages, sf.GrpcReq)
	}
	if sf.GrpcRes != nil {
		r.GrpcRes.AdditionalMessages = slices.Clone(r.GrpcRes.AdditionalMessages)
		putGrpcData(&r.GrpcRes.Body, r.GrpcRes.AdditionalMessages, sf.GrpcRes)
	}
	if sf.Expected != nil {
		r.Result.BodyResult = slices.Clone(r.Result.BodyResult)
		for i := range r.Result.BodyResult {
			if i < len(sf.Expected) {
				r.Result.BodyResult[i].Expected, r.Result.BodyResult[i].Actual = sf.Expected[i], sf.Actual[i]
			}
		}
	}
	r.Bodies = nil
	return nil
}

// grpcData is each message's DecodedData, body first; ok false when every
// one is empty.
func grpcData(body GrpcLengthPrefixedMessage, more []GrpcLengthPrefixedMessage) ([]string, bool) {
	ok := body.DecodedData != ""
	data := make([]string, 0, 1+len(more))
	data = append(data, body.DecodedData)
	for _, m := range more {
		data = append(data, m.DecodedData)
		ok = ok || m.DecodedData != ""
	}
	if !ok {
		return nil, false
	}
	return data, true
}

func putGrpcData(body *GrpcLengthPrefixedMessage, more []GrpcLengthPrefixedMessage, data []string) {
	if len(data) > 0 && data[0] != "" {
		body.DecodedData = data[0]
	}
	for i := range more {
		if i+1 < len(data) && data[i+1] != "" {
			more[i].DecodedData = data[i+1]
		}
	}
}

func withoutDecodedData(msgs []GrpcLengthPrefixedMessage) []GrpcLengthPrefixedMessage {
	if msgs == nil {
		return nil
	}
	out := slices.Clone(msgs)
	for i := range out {
		out[i].DecodedData = ""
	}
	return out
}

// WithoutBodies is r without the bodies a ResultBodySpill takes, and without
// Bodies: what a reader that needs none of them keeps.
func (r TestResult) WithoutBodies() TestResult {
	r.Req.Body, r.Req.BodyRaw = "", nil
	r.Res.Body, r.Res.BodyRaw, r.Res.StreamBody = "", nil, nil
	r.GrpcReq.Body.DecodedData = ""
	r.GrpcReq.AdditionalMessages = withoutDecodedData(r.GrpcReq.AdditionalMessages)
	r.GrpcRes.Body.DecodedData = ""
	r.GrpcRes.AdditionalMessages = withoutDecodedData(r.GrpcRes.AdditionalMessages)
	if len(r.Result.BodyResult) > 0 {
		r.Result.BodyResult = slices.Clone(r.Result.BodyResult)
		for i := range r.Result.BodyResult {
			r.Result.BodyResult[i].Expected, r.Result.BodyResult[i].Actual = "", ""
		}
	}
	r.Bodies = nil
	return r
}
