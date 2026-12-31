package models

import (
	"context"
	"runtime"
	"testing"
	"time"
	"unsafe"
	"weak"
)

type stubDisplaySource struct {
	doc *Mock
}

func (s *stubDisplaySource) LoadPayload(_ context.Context, _ PayloadAt) (*Mock, error) {
	return s.doc, nil
}
func (s *stubDisplaySource) SetPayloadMutator(PayloadMutator) {}
func (s *stubDisplaySource) PayloadMutator() PayloadMutator   { return nil }

func TestOnDiskViewDoesNotPinPayloadOnDisk(t *testing.T) {
	now := time.Unix(1700000000, 0).UTC()
	src := &stubDisplaySource{}
	makeView := func() (*OnDiskView, weak.Pointer[payloadOnDisk]) {
		m := &Mock{
			Version: GetVersion(),
			Name:    "mock-view-detach",
			Kind:    HTTP,
			TestModeInfo: TestModeInfo{
				Lifetime: LifetimePerTest,
			},
			Spec: MockSpec{
				ReqTimestampMock: now,
				ResTimestampMock: now.Add(time.Millisecond),
				HTTPReq: &HTTPReq{
					Method: "GET",
					URL:    "http://api.example.com/v1/items",
					Header: map[string]string{"Host": "api.example.com"},
				},
				HTTPResp: &HTTPResp{
					StatusCode: 200,
					Body:       `{"ok":true}`,
				},
			},
		}
		m.LeavePayloadOnDiskForOverlap(src, PayloadAt{Offset: 128, Length: 512, Name: m.Name}, true)
		wp := weak.Make(m.onDisk)
		v := m.OnDiskView()
		return v, wp
	}

	view, wp := makeView()
	if view == nil {
		t.Fatal("OnDiskView returned nil")
	}

	for i := 0; i < 6 && wp.Value() != nil; i++ {
		runtime.GC()
	}
	if wp.Value() != nil {
		t.Fatalf("OnDiskView still pins *payloadOnDisk after *Mock was dropped; want payloadOnDisk GC'd before Test 1")
	}

	if got := view.Summary(); got == "" {
		t.Fatalf("view.Summary() = empty after payloadOnDisk GC")
	}
	if got := view.Target(); got == "" {
		t.Fatalf("view.Target() = empty after payloadOnDisk GC")
	}
	if got := view.RequestFingerprint(); got == "" {
		t.Fatalf("view.RequestFingerprint() = empty after payloadOnDisk GC")
	}
	if !view.RecordedAt().Equal(now) {
		t.Fatalf("view.RecordedAt() = %v, want %v", view.RecordedAt(), now)
	}
	if view.Lifetime() != LifetimePerTest {
		t.Fatalf("view.Lifetime() = %v, want %v", view.Lifetime(), LifetimePerTest)
	}
	runtime.KeepAlive(view)
}

func TestPayloadOnDiskStructSizeBounded(t *testing.T) {
	const maxSize = 240
	if got := unsafe.Sizeof(payloadOnDisk{}); got > maxSize {
		t.Fatalf("unsafe.Sizeof(payloadOnDisk{}) = %d bytes, want <= %d bytes (split protocol-rare fields into optional sub-structs)", got, maxSize)
	}
}
