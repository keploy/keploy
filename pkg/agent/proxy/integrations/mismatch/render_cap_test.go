package mismatch

import (
	"encoding/json"
	"strings"
	"testing"
)

// TestWithRenderedRequestsPreservesLargeJSON verifies that WithRenderedRequests
// preserves rendered request strings larger than 4 KiB untruncated so report
// consumers (such as MongoDB shape inspection and JUnit output) always see the
// full valid JSON document.
func TestWithRenderedRequestsPreservesLargeJSON(t *testing.T) {
	largeVal := strings.Repeat("alpha-\u00e9-\u65e5-\U0001f680-", 1024)
	mockDoc := `{"find":"orders","filter":{"tenant":"acme","payload":"` + largeVal + `"}}`
	liveDoc := `{"find":"orders","filter":{"tenant":"beta","payload":"` + largeVal + `"}}`
	if len(mockDoc) <= 4096 || len(liveDoc) <= 4096 {
		t.Fatalf("expected payloads > 4096 bytes, got mock=%d live=%d", len(mockDoc), len(liveDoc))
	}

	rep := NewReport(ProtocolMongo, "find orders").
		WithRenderedRequests(mockDoc, liveDoc).
		Build()

	if rep.ClosestMockReq != mockDoc {
		t.Fatalf("ClosestMockReq was modified: got len=%d want len=%d", len(rep.ClosestMockReq), len(mockDoc))
	}
	if rep.ReceivedReq != liveDoc {
		t.Fatalf("ReceivedReq was modified: got len=%d want len=%d", len(rep.ReceivedReq), len(liveDoc))
	}
	if !json.Valid([]byte(rep.ClosestMockReq)) {
		t.Fatal("ClosestMockReq is no longer valid JSON")
	}
	if !json.Valid([]byte(rep.ReceivedReq)) {
		t.Fatal("ReceivedReq is no longer valid JSON")
	}
}
