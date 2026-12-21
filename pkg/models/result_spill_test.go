package models

import (
	"os"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"
)

func spillResult() TestResult {
	return TestResult{
		Kind: HTTP, Name: "set", Status: TestStatusFailed, TestCaseID: "test-1",
		Req: HTTPReq{Method: "POST", URL: "http://app/x", Header: map[string]string{"A": "b"}, Body: strings.Repeat("q", 4096), BodyRaw: BinaryBytes("raw")},
		Res: HTTPResp{StatusCode: 200, Body: strings.Repeat("r", 8192),
			StreamBody: []HTTPStreamChunk{{TS: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), Data: []HTTPStreamDataField{{Key: "data", Value: "x"}}}}},
		GrpcReq: GrpcReq{Body: GrpcLengthPrefixedMessage{MessageLength: 3, DecodedData: "req"}, AdditionalMessages: []GrpcLengthPrefixedMessage{{DecodedData: "more", Seq: 2}}},
		GrpcRes: GrpcResp{Body: GrpcLengthPrefixedMessage{DecodedData: "res"}},
		Result: Result{BodyResult: []BodyResult{
			{Normal: false, Type: JSON, Expected: `{"a":1}`, Actual: `{"a":2}`},
			{Normal: true, Type: Plain, NoiseGuards: map[string]NoiseGuard{"x": {}}},
		}},
	}
}

// Take leaves the result it is given whole, gives one without bodies, and
// RestoreBodies puts every body back as it was.
func TestResultBodySpillTakeAndRestore(t *testing.T) {
	s, err := NewResultBodySpill()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	orig := spillResult()
	want := spillResult()
	got, err := s.Take(&orig)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(orig, want) {
		t.Fatal("Take changed the result it was given")
	}
	if got.Bodies == nil {
		t.Fatal("Take kept no bodies")
	}
	stripped := want.WithoutBodies()
	cmp := got
	cmp.Bodies = nil
	if !reflect.DeepEqual(cmp, stripped) {
		t.Fatalf("the result Take gives\n%+v\nwant it without its bodies\n%+v", cmp, stripped)
	}
	// A copy restored leaves the result it was copied from without bodies.
	restored := got
	if err := restored.RestoreBodies(); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(restored, want) {
		t.Fatalf("restored\n%+v\nwant\n%+v", restored, want)
	}
	if got.Result.BodyResult[0].Expected != "" || got.GrpcReq.AdditionalMessages[0].DecodedData != "" || got.Bodies == nil {
		t.Error("restoring a copy put bodies back into the result it was copied from")
	}
	// Taken twice: the same spill, nothing written again.
	again, err := s.Take(&got)
	if err != nil || again.Bodies != got.Bodies {
		t.Errorf("Take of a result already taken = %v, %v; want it as it is", again.Bodies, err)
	}
}

// A result with no body is not written to the spill; empty fields stay as
// they were (nil or empty), so a report of it is unchanged.
func TestResultBodySpillNoBodies(t *testing.T) {
	s, err := NewResultBodySpill()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	res := TestResult{TestCaseID: "t", Req: HTTPReq{BodyRaw: BinaryBytes{}}, Result: Result{BodyResult: []BodyResult{{Normal: true}}}}
	got, err := s.Take(&res)
	if err != nil || got.Bodies != nil || !reflect.DeepEqual(got, res) {
		t.Fatalf("Take of a result with no body = %+v, %v; want it as it is", got, err)
	}
}

// Once the spill is closed its file is gone, and a result whose bodies were
// in it says so rather than give a report without them.
func TestResultBodySpillClosed(t *testing.T) {
	s, err := NewResultBodySpill()
	if err != nil {
		t.Fatal(err)
	}
	r := spillResult()
	got, err := s.Take(&r)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if err := got.RestoreBodies(); err == nil {
		t.Fatal("RestoreBodies after the spill closed gave no error")
	}
	if _, err := s.Take(&r); err == nil {
		t.Fatal("Take on a closed spill gave no error")
	}
}

// The spill's file is made in the temporary directory, readable by its owner
// alone, and, on a system that lets an open file be removed, removed at once:
// a process killed with the spill open (an OOM kill, SIGKILL) leaves no
// request or response body on disk. Its bodies still read back.
func TestResultBodySpillLeavesNoFileBehind(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	t.Setenv("TMP", tmp)
	t.Setenv("TEMP", tmp)
	s, err := NewResultBodySpill()
	if err != nil {
		t.Fatal(err)
	}
	// Never closed, as a killed process never closes it.
	fi, err := s.f.Stat()
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" {
		if perm := fi.Mode().Perm(); perm != 0o600 {
			t.Errorf("the spill file's mode is %o; want 0600", perm)
		}
		left, _ := os.ReadDir(tmp)
		if len(left) != 0 {
			t.Errorf("the spill left %v in the temporary directory while open; want it removed at once", left)
		}
	} else if !strings.HasPrefix(s.f.Name(), tmp) {
		t.Errorf("the spill file %s is not in the temporary directory %s", s.f.Name(), tmp)
	}
	r := spillResult()
	got, err := s.Take(&r)
	if err != nil {
		t.Fatal(err)
	}
	if err := got.RestoreBodies(); err != nil || got.Res.Body != r.Res.Body {
		t.Fatalf("the bodies of an unlinked spill did not read back: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
}
