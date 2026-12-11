package manager

import (
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func TestBeforeFirstTestCase(t *testing.T) {
	var nilMgr *SyncMockManager
	base := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	if !nilMgr.BeforeFirstTestCase(base, "pod-a") {
		t.Fatal("nil manager should report true before any test case")
	}

	t.Run("single destination (no SetDestinationOf)", func(t *testing.T) {
		m := New(zap.NewNop())
		if !m.BeforeFirstTestCase(base, "pod-a") {
			t.Fatal("expected true before any test case is sent")
		}
		firstAt := base.Add(10 * time.Second)
		if !SendTestCaseOf([]*SyncMockManager{m}, "pod-a", "tc-1", firstAt, firstAt.Add(time.Second), func() bool { return true }) {
			t.Fatal("SendTestCaseOf returned false")
		}
		if !m.BeforeFirstTestCase(firstAt.Add(-time.Nanosecond), "pod-a") {
			t.Fatal("request before first test case should be true")
		}
		if m.BeforeFirstTestCase(firstAt, "pod-a") {
			t.Fatal("request at first test case timestamp should be false")
		}
		if m.BeforeFirstTestCase(firstAt.Add(time.Second), "") {
			t.Fatal("request after first test case should be false")
		}
	})

	t.Run("multi destination (with SetDestinationOf)", func(t *testing.T) {
		m := New(zap.NewNop())
		m.SetDestinationOf(func(*models.Mock) string { return "pod-a" }, nil)
		firstAt := base.Add(10 * time.Second)
		if !SendTestCaseOf([]*SyncMockManager{m}, "pod-a", "tc-1", firstAt, firstAt.Add(time.Second), func() bool { return true }) {
			t.Fatal("SendTestCaseOf returned false")
		}
		if !m.BeforeFirstTestCase(firstAt.Add(-time.Nanosecond), "pod-a") {
			t.Fatal("request before first test case on pod-a should be true")
		}
		if m.BeforeFirstTestCase(firstAt, "pod-a") {
			t.Fatal("request at first test case on pod-a should be false")
		}
		if !m.BeforeFirstTestCase(firstAt.Add(time.Second), "pod-b") {
			t.Fatal("different destination pod-b with no sent test cases should still be true")
		}
	})
}
