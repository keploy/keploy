package models

import (
	"reflect"
	"strings"
	"sync"
	"testing"
)

// A mock's request keys are what its kind's parser declared, none for a kind
// with none; unregistering puts back what was there.
func TestRequestKeysAreTheParsersDeclaration(t *testing.T) {
	m := &Mock{Name: "m", Kind: HTTP}
	if got := RequestKeys(m); got != nil {
		t.Fatalf("a kind with no declared keys gave %q", got)
	}
	undo := RegisterRequestKeys(HTTP, func(*Mock) []string { return []string{"GET /a", "GET #1"} })
	if got := RequestKeys(m); !reflect.DeepEqual(got, []string{"GET /a", "GET #1"}) {
		t.Fatalf("RequestKeys = %q, want the declared GET /a, GET #1", got)
	}
	if got := RequestKeys(&Mock{Kind: Mongo}); got != nil {
		t.Fatalf("another kind's mock gave %q", got)
	}
	undo()
	if got := RequestKeys(m); got != nil || RequestKeys(nil) != nil {
		t.Fatalf("after unregistering RequestKeys = %q", got)
	}
}

// Two parsers sharing a kind (for example HTTP and SQS both on models.HTTP)
// must both remain active when registered via RegisterRequestKeys, returning
// the deduplicated union of their keys in registration order, with each
// unregister removing only its own registration.
func TestRegisterRequestKeys_AdditiveMultiRegistrant(t *testing.T) {
	httpExtractor := func(m *Mock) []string {
		if m.Spec.HTTPReq == nil || m.Spec.HTTPReq.URL == "" {
			return nil
		}
		if strings.HasPrefix(m.Spec.HTTPReq.URL, "/sqs-only") {
			return nil
		}
		return []string{string(m.Spec.HTTPReq.Method) + " " + m.Spec.HTTPReq.URL}
	}
	sqsExtractor := func(m *Mock) []string {
		if m.Spec.HTTPReq == nil {
			return nil
		}
		action := m.Spec.HTTPReq.Header["X-Amz-Target"]
		if action == "" {
			return nil
		}
		if m.Spec.HTTPReq.URL == "/shared" {
			return []string{"POST /shared", "sqs:" + action}
		}
		return []string{"sqs:" + action}
	}

	undoHTTP := RegisterRequestKeys(HTTP, httpExtractor)
	t.Cleanup(undoHTTP)
	undoSQS := RegisterRequestKeys(HTTP, sqsExtractor)
	t.Cleanup(undoSQS)

	// Nil registration must be ignored without clearing active extractors.
	undoNil := RegisterRequestKeys(HTTP, nil)
	undoNil()

	if !HasRequestKeys(HTTP) {
		t.Fatal("HasRequestKeys(HTTP) = false, want true")
	}

	httpOnly := &Mock{
		Name: "http-only",
		Kind: HTTP,
		Spec: MockSpec{HTTPReq: &HTTPReq{Method: "GET", URL: "/orders"}},
	}
	if got, want := RequestKeys(httpOnly), []string{"GET /orders"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("HTTP-only mock keys = %q, want %q (later SQS registration must not overwrite HTTP)", got, want)
	}

	sqsOnly := &Mock{
		Name: "sqs-only",
		Kind: HTTP,
		Spec: MockSpec{HTTPReq: &HTTPReq{
			Method: "POST",
			URL:    "/sqs-only",
			Header: map[string]string{"X-Amz-Target": "AmazonSQS.ReceiveMessage"},
		}},
	}
	if got, want := RequestKeys(sqsOnly), []string{"sqs:AmazonSQS.ReceiveMessage"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("SQS-only mock keys = %q, want %q", got, want)
	}

	both := &Mock{
		Name: "both-http-and-sqs",
		Kind: HTTP,
		Spec: MockSpec{HTTPReq: &HTTPReq{
			Method: "POST",
			URL:    "/shared",
			Header: map[string]string{"X-Amz-Target": "AmazonSQS.SendMessage"},
		}},
	}
	if got, want := RequestKeys(both), []string{"POST /shared", "sqs:AmazonSQS.SendMessage"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("shared mock keys = %q, want deduplicated union %q", got, want)
	}

	// Out-of-order unregister: removing HTTP leaves SQS active.
	undoHTTP()
	genAfterFirstUndo := MockRulesGeneration()
	// Second call must be a no-op and must not bump MockRulesGeneration.
	undoHTTP()
	if got := MockRulesGeneration(); got != genAfterFirstUndo {
		t.Fatalf("duplicate unregister bumped MockRulesGeneration from %d to %d", genAfterFirstUndo, got)
	}
	if !HasRequestKeys(HTTP) {
		t.Fatal("HasRequestKeys(HTTP) = false while SQS is still registered")
	}
	if got := RequestKeys(httpOnly); got != nil {
		t.Fatalf("after HTTP unregister, HTTP-only mock keys = %q, want nil", got)
	}
	if got, want := RequestKeys(sqsOnly), []string{"sqs:AmazonSQS.ReceiveMessage"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("after HTTP unregister, SQS-only mock keys = %q, want %q", got, want)
	}

	// Unregistering SQS removes the last extractor for HTTP.
	undoSQS()
	if HasRequestKeys(HTTP) {
		t.Fatal("HasRequestKeys(HTTP) = true after all extractors unregistered")
	}
	if got := RequestKeys(both); got != nil {
		t.Fatalf("after all unregistered, RequestKeys = %q, want nil", got)
	}
	if got := RequestKeys(nil); got != nil {
		t.Fatalf("RequestKeys(nil) = %q, want nil", got)
	}

	// Map-backed deduplication (>8 keys), empty non-nil slice skipping, and merged-slice
	// mutation isolation across 3 extractors.
	const bigKind Kind = "test-reqkeys-big-unique"
	srcA := []string{"k01", "k02", "k03", "k04", "k05", "k02"}
	uEmpty := RegisterRequestKeys(bigKind, func(*Mock) []string { return []string{} })
	t.Cleanup(uEmpty)
	uA := RegisterRequestKeys(bigKind, func(*Mock) []string { return srcA })
	t.Cleanup(uA)
	uB := RegisterRequestKeys(bigKind, func(*Mock) []string {
		return []string{"k05", "k06", "k07", "k08", "k09", "k10", "k01", "k11", "k10"}
	})
	t.Cleanup(uB)

	gotBig := RequestKeys(&Mock{Name: "big", Kind: bigKind})
	wantBig := []string{"k01", "k02", "k03", "k04", "k05", "k06", "k07", "k08", "k09", "k10", "k11"}
	if !reflect.DeepEqual(gotBig, wantBig) {
		t.Fatalf("RequestKeys(>8 unique) = %q, want %q", gotBig, wantBig)
	}
	// Mutating returned union must not mutate extractor A's backing slice.
	gotBig[0] = "MUTATED"
	if srcA[0] != "k01" {
		t.Fatalf("mutating merged keys mutated source slice: srcA[0] = %q", srcA[0])
	}
}

func TestRegisterRequestKeys_ConcurrentRaceSafe(t *testing.T) {
	const testKind Kind = "test-concurrent-reqkeys"
	baseUndo := RegisterRequestKeys(testKind, func(*Mock) []string { return []string{"base"} })
	t.Cleanup(baseUndo)

	m := &Mock{Name: "m", Kind: testKind}
	var wg sync.WaitGroup
	for g := 0; g < 4; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 200; i++ {
				u := RegisterRequestKeys(testKind, func(*Mock) []string { return []string{"extra", "base"} })
				_ = RequestKeys(m)
				u()
			}
		}()
	}
	for g := 0; g < 4; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 400; i++ {
				ks := RequestKeys(m)
				if len(ks) == 0 || ks[0] != "base" {
					t.Errorf("base key missing or out of order during concurrent register/unregister: %q", ks)
					return
				}
				if len(ks) > 2 || (len(ks) == 2 && (ks[1] != "extra" || ks[0] == ks[1])) {
					t.Errorf("unexpected duplicate or corrupted keys during concurrent register/unregister: %q", ks)
					return
				}
			}
		}()
	}
	wg.Wait()
}
