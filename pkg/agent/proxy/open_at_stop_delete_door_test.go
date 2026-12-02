package proxy

import (
	"runtime"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
)

func openAtStopPollMock(now time.Time, lifetime models.Lifetime) *models.Mock {
	m := &models.Mock{
		Version: models.GetVersion(),
		Name:    "mock-20",
		Kind:    models.HTTP,
		Spec: models.MockSpec{
			Metadata:         map[string]string{"name": "Http", "type": "HTTP_CLIENT", "operation": "POST"},
			ReqTimestampMock: now,
			ResTimestampMock: now,
			HTTPReq: &models.HTTPReq{
				Method:     models.Method("POST"),
				ProtoMajor: 1,
				ProtoMinor: 1,
				URL:        "http://sqs.us-east-1.localhost.localstack.cloud:4566/000000000000/localstack-queue/",
				Header: map[string]string{
					"Content-Type": "application/x-amz-json-1.0",
					"X-Amz-Target": "AmazonSQS.ReceiveMessage",
				},
				Body: `{"MaxNumberOfMessages":10,"QueueUrl":"http://sqs.us-east-1.localhost.localstack.cloud:4566/000000000000/localstack-queue","WaitTimeSeconds":4}`,
			},
			Fault: &models.Fault{Kind: models.FaultTimeout, OpenAtStop: true, Observed: "no answer by the recording's end"},
		},
	}
	m.TestModeInfo.Lifetime = lifetime
	return m
}

func mockStillInView(mm *MockManager, name string, perTest bool) bool {
	if perTest {
		ms, _ := mm.GetFilteredMocks()
		for _, m := range ms {
			if m != nil && m.Name == name {
				return true
			}
		}
		return false
	}
	ms, _ := mm.GetUnFilteredMocks()
	for _, m := range ms {
		if m != nil && m.Name == name {
			return true
		}
	}
	return false
}

// TestDeleteDoorOpenAtStopReturnsAndDoesNotEvict verifies that every consume
// door handles a Fault.OpenAtStop recording without re-entering the round lock
// or evicting the mock from its tier, in both KEPLOY_PROVEN=0 and
// KEPLOY_PROVEN=1 modes and across both the per-test and reusable/startup
// tiers.
func TestDeleteDoorOpenAtStopReturnsAndDoesNotEvict(t *testing.T) {
	doors := []string{
		"DeleteFilteredMock",
		"DeleteUnFilteredMock",
		"DeleteStartupMock",
		"MarkMockAsUsed",
		"UpdateUnFilteredMock",
	}
	tiers := []struct {
		name    string
		perTest bool
	}{
		{name: "reusable", perTest: false},
		{name: "perTest", perTest: true},
	}
	for _, proven := range []string{"0", "1"} {
		for _, tier := range tiers {
			for _, door := range doors {
				t.Run("proven="+proven+"/"+tier.name+"/"+door, func(t *testing.T) {
					t.Setenv(provenswitch.Env, proven)
					now := time.Now()
					open := openAtStopPollMock(now, models.LifetimePerTest)
					mm := NewMockManager(nil, nil, zap.NewNop())
					t.Cleanup(mm.Close)
					if tier.perTest {
						open.TestModeInfo.IsFiltered = true
						mm.SetMocksWithWindow([]*models.Mock{open}, nil, now.Add(-time.Minute), now.Add(time.Minute))
					} else {
						mm.SetMocksWithWindow(nil, []*models.Mock{open}, models.BaseTime, now.Add(time.Hour))
					}
					if proven == "1" {
						if tier.perTest {
							mm.ServeExactTest("test-1", []*models.Mock{open})
						} else {
							mm.ServeExactPool("-", []string{open.Name})
						}
					}
					if !mockStillInView(mm, open.Name, tier.perTest) {
						t.Fatalf("premise: open-at-stop mock %q not staged in %s tier (proven=%s)", open.Name, tier.name, proven)
					}

					// Fetch the staged copy as a parser does before consuming it.
					var target *models.Mock
					if tier.perTest {
						if ms, _ := mm.GetFilteredMocks(); len(ms) > 0 {
							target = ms[0]
						}
					} else {
						if ms, _ := mm.GetUnFilteredMocks(); len(ms) > 0 {
							target = ms[0]
						}
					}
					if target == nil {
						target = open
					}

					done := make(chan bool, 1)
					go func() {
						switch door {
						case "DeleteFilteredMock":
							done <- mm.DeleteFilteredMock(*target)
						case "DeleteUnFilteredMock":
							done <- mm.DeleteUnFilteredMock(*target)
						case "DeleteStartupMock":
							done <- mm.DeleteStartupMock(*target)
						case "MarkMockAsUsed":
							done <- mm.MarkMockAsUsed(*target)
						case "UpdateUnFilteredMock":
							cp := *target
							done <- mm.UpdateUnFilteredMock(target, &cp)
						}
					}()

					select {
					case ok := <-done:
						// UpdateUnFilteredMock on a mock staged only in the filtered
						// tier legitimately returns false when not in m.unfiltered;
						// all other doors (including all three delete doors and
						// MarkMockAsUsed) must succeed without evicting.
						if door != "UpdateUnFilteredMock" && !ok {
							t.Fatalf("%s returned false for open-at-stop mock (proven=%s tier=%s), want true", door, proven, tier.name)
						}
					case <-time.After(5 * time.Second):
						buf := make([]byte, 1<<22)
						buf = buf[:runtime.Stack(buf, true)]
						for _, g := range strings.Split(string(buf), "\n\n") {
							if strings.Contains(g, "open_at_stop_delete_door_test.go") && strings.Contains(g, "lockRound") {
								t.Logf("stuck goroutine:\n%s", g)
							}
						}
						t.Fatalf("%s of an open-at-stop recording did not return in 5s (proven=%s tier=%s): self-deadlock", door, proven, tier.name)
					}

					// Open-at-stop mock must remain in its tier after every door.
					if !mockStillInView(mm, open.Name, tier.perTest) {
						t.Fatalf("%s evicted open-at-stop mock %q from %s tier (proven=%s)", door, open.Name, tier.name, proven)
					}

					// Every succeeding door must record consumption as Updated (never Deleted)
					// so --remove-unused-mocks keeps the mock and FaultsServed reports it.
					if door != "UpdateUnFilteredMock" || !tier.perTest {
						consumed := mm.GetConsumedMocks()
						found := false
						for _, st := range consumed {
							if st.Name == open.Name {
								found = true
								if st.Usage != models.Updated {
									t.Fatalf("%s recorded Usage=%v for open-at-stop mock %q, want %v", door, st.Usage, open.Name, models.Updated)
								}
							}
						}
						if !found {
							t.Fatalf("%s did not record open-at-stop mock %q in GetConsumedMocks()", door, open.Name)
						}
					}

					// Under exact serving, the round lock must remain free so the
					// next view install returns immediately.
					if proven == "1" {
						installed := make(chan struct{})
						go func() {
							mm.ServeExactPool("-", nil)
							close(installed)
						}()
						select {
						case <-installed:
						case <-time.After(3 * time.Second):
							t.Fatalf("ServeExactPool blocked after %s: round lock is wedged", door)
						}
					}
				})
			}
		}
	}
}

// TestDeleteFilteredTierFallbackDoesNotReenterRoundLock verifies that
// deleteFilteredTier's startup-tier fallback calls deleteStartupTier directly
// rather than re-entering the public deleteStartupMock -> consumeValueAt ->
// exactConsumeAt -> lockRound path when invoked while round.mu is held.
func TestDeleteFilteredTierFallbackDoesNotReenterRoundLock(t *testing.T) {
	t.Setenv(provenswitch.Env, "1")
	now := time.Now()
	m := &models.Mock{
		Version: models.GetVersion(),
		Name:    "startup-mock-1",
		Kind:    models.HTTP,
		Spec: models.MockSpec{
			Metadata:         map[string]string{"name": "Http", "type": "HTTP_CLIENT", "operation": "POST"},
			ReqTimestampMock: now,
			ResTimestampMock: now,
			HTTPReq: &models.HTTPReq{
				Method: models.Method("POST"),
				URL:    "http://example.internal/poll",
			},
		},
	}
	m.TestModeInfo.Lifetime = models.LifetimePerTest

	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.SetMocksWithWindow(nil, []*models.Mock{m}, models.BaseTime, now.Add(time.Hour))
	mm.ServeExactPool("-", []string{m.Name})

	mm.lockRound()
	ok := mm.deleteFilteredTier(*m)
	mm.exact.round.mu.Unlock()
	if !ok {
		t.Fatal("deleteFilteredTier fallback to startup tier returned false, want true")
	}
}

// TestRoundLockReentryPanicsLoudly verifies that roundMutex panics immediately
// instead of hanging silently if a goroutine already holding round.mu attempts
// to lock it again, and that unlocking restores normal acquisition.
func TestRoundLockReentryPanicsLoudly(t *testing.T) {
	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)

	mm.lockRound()
	var panicked any
	func() {
		defer func() { panicked = recover() }()
		mm.lockRound()
	}()
	mm.exact.round.mu.Unlock()

	if panicked == nil {
		t.Fatal("re-entering lockRound on the owning goroutine did not panic")
	}
	if !strings.Contains(panicked.(string), "round lock re-entered") {
		t.Fatalf("unexpected panic message: %v", panicked)
	}

	// Subsequent lock/unlock must succeed cleanly.
	mm.lockRound()
	mm.exact.round.mu.Unlock()
}

// TestOpenAtStopEvictingDoorAfterLearnEnded verifies that after the learn step
// has ended (mm.exact.learnEnded == true), consuming the open test's own
// open-at-stop recording through any evicting door prepares outside answers
// before taking round.mu so markUsedTier succeeds instead of returning false
// (which would cause a retrying parser to spin).
func TestOpenAtStopEvictingDoorAfterLearnEnded(t *testing.T) {
	for _, door := range []string{"DeleteFilteredMock", "DeleteUnFilteredMock", "DeleteStartupMock"} {
		t.Run(door, func(t *testing.T) {
			t.Setenv(provenswitch.Env, "1")
			now := time.Now()
			open := openAtStopPollMock(now, models.LifetimePerTest)
			open.TestModeInfo.IsFiltered = true
			mm := NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mm.Close)
			mm.SetMocksWithWindow([]*models.Mock{open}, nil, now.Add(-time.Minute), now.Add(time.Minute))
			mm.ServeExactTest("test-1", []*models.Mock{open})
			mm.exact.learnEnded.Store(true)

			ms, _ := mm.GetFilteredMocks()
			if len(ms) == 0 {
				t.Fatal("premise: open-at-stop mock not staged in per-test tier")
			}
			target := *ms[0]
			var ok bool
			switch door {
			case "DeleteFilteredMock":
				ok = mm.DeleteFilteredMock(target)
			case "DeleteUnFilteredMock":
				ok = mm.DeleteUnFilteredMock(target)
			case "DeleteStartupMock":
				ok = mm.DeleteStartupMock(target)
			}
			if !ok {
				t.Fatalf("%s refused the open test's own open-at-stop recording after learnEnded (outside answers not prepared)", door)
			}
			if !mockStillInView(mm, open.Name, true) {
				t.Fatalf("%s evicted open-at-stop mock %q after learnEnded", door, open.Name)
			}
			found := false
			for _, st := range mm.GetConsumedMocks() {
				if st.Name == open.Name {
					found = true
					if st.Usage != models.Updated {
						t.Fatalf("%s recorded Usage=%v after learnEnded, want %v", door, st.Usage, models.Updated)
					}
				}
			}
			if !found {
				t.Fatalf("%s did not record %q in GetConsumedMocks() after learnEnded", door, open.Name)
			}
		})
	}
}

// TestUnsetScopedBackgroundStartupDeleteRemovesFromStartupTier pins the
// narrowed switch-off behavior when background rules are armed and a
// startup-tier background recording is consumed through DeleteFilteredMock:
// calling deleteStartupTier directly removes the recording from m.startup
// rather than stranding it when an open scope already spent it in bg.
func TestUnsetScopedBackgroundStartupDeleteRemovesFromStartupTier(t *testing.T) {
	t1Start := time.Date(2026, 11, 27, 17, 11, 20, 0, time.UTC)
	for _, scopeOpen := range []bool{false, true} {
		name := "scope=closed"
		if scopeOpen {
			name = "scope=open"
		}
		t.Run(name, func(t *testing.T) {
			t.Setenv(provenswitch.Env, "")
			deliv := bootSQSJSONDelivery("sqs-bg-startup-del", t1Start.Add(-3*time.Second), t1Start.Add(-2990*time.Millisecond), `{"Messages":[{"MessageId":"m-bg","Body":"x"}]}`)
			mm := NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mm.Close)
			mm.ResetForReplaySession()
			mm.ArmSetFence()
			mm.SeedStartupCutoff(t1Start)
			mm.StageExactBackground(models.RecordedWithS12Routing)
			mm.SetMocksWithWindow([]*models.Mock{deliv.DeepCopy()}, nil, models.BaseTime, time.Now())
			mm.ServeExactBackground(models.RecordedWithS12Routing, nil, []string{deliv.Name})
			if scopeOpen {
				mm.windowMu.Lock()
				mm.scopeOpen = true
				mm.windowMu.Unlock()
			}
			bg, exact := mm.servedBackground(nil)
			if bg == nil || exact != scopeOpen {
				t.Fatalf("premise: want armed background with exact=%v (bg=%v exact=%v)", scopeOpen, bg != nil, exact)
			}
			stp, _ := mm.GetStartupMocks()
			var target *models.Mock
			for _, mk := range stp {
				if mk != nil && mk.Name == deliv.Name {
					target = mk
					break
				}
			}
			if target == nil {
				t.Fatal("premise: background delivery not staged in startup tier")
			}

			if !mm.DeleteFilteredMock(*target) {
				t.Fatalf("DeleteFilteredMock returned false for startup-tier background mock (scopeOpen=%v)", scopeOpen)
			}
			stpAfter, _ := mm.GetStartupMocks()
			for _, mk := range stpAfter {
				if mk != nil && mk.Name == deliv.Name {
					t.Fatalf("DeleteFilteredMock stranded startup-tier background mock %q in m.startup (scopeOpen=%v)", deliv.Name, scopeOpen)
				}
			}
			if scopeOpen && !bg.isSpent(deliv.Name) {
				t.Fatalf("expected background recording %q to be marked spent under open scope", deliv.Name)
			}
		})
	}
}
