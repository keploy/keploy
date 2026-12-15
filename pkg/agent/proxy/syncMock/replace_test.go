package manager

import (
	"sync"
	"testing"
)

func TestReplaceForTestSwapsAndRestoresIdempotently(t *testing.T) {
	orig := Get()
	first := New(nil)
	restoreFirst := ReplaceForTest(first)
	t.Cleanup(restoreFirst)

	if Get() != first {
		t.Fatalf("Get() = %p, want first replacement %p", Get(), first)
	}

	second := New(nil)
	restoreSecond := ReplaceForTest(second)
	if Get() != second {
		t.Fatalf("Get() = %p, want nested replacement %p", Get(), second)
	}

	// Restoring the inner replacement puts the outer replacement back.
	restoreSecond()
	if Get() != first {
		t.Fatalf("after inner restore, Get() = %p, want %p", Get(), first)
	}

	// Calling the inner restore a second time must be a no-op and must not
	// clobber a later replacement.
	third := New(nil)
	restoreThird := ReplaceForTest(third)
	defer restoreThird()
	restoreSecond()
	if Get() != third {
		t.Fatalf("second call to inner restore clobbered Get(): got %p, want %p", Get(), third)
	}

	restoreThird()
	restoreFirst()
	if Get() != orig {
		t.Fatalf("after restoring all replacements, Get() = %p, want original %p", Get(), orig)
	}
}

func TestReplaceForTestPanicsOnNil(t *testing.T) {
	orig := Get()
	defer func() {
		if r := recover(); r == nil {
			t.Fatal("ReplaceForTest(nil) did not panic")
		}
		if Get() != orig {
			t.Fatalf("ReplaceForTest(nil) mutated global manager: got %p, want %p", Get(), orig)
		}
	}()
	ReplaceForTest(nil)
}

func TestReplaceForTestPanicsOnOutOfOrderRestore(t *testing.T) {
	orig := Get()
	t.Cleanup(func() {
		if Get() != orig {
			instance.Store(orig)
		}
	})

	first := New(nil)
	restoreFirst := ReplaceForTest(first)
	second := New(nil)
	restoreSecond := ReplaceForTest(second)

	var panicked any
	func() {
		defer func() {
			panicked = recover()
		}()
		restoreFirst()
	}()
	if panicked == nil {
		t.Fatal("out-of-order restore did not panic")
	}
	if Get() != second {
		t.Fatalf("out-of-order restore mutated global manager: got %p, want %p", Get(), second)
	}

	// Restore the inner replacement cleanly, then put orig back because
	// restoreFirst's sync.Once was consumed by the panicking call.
	restoreSecond()
	if Get() != first {
		t.Fatalf("after restoring second, Get() = %p, want %p", Get(), first)
	}
	instance.Store(orig)
	if Get() != orig {
		t.Fatalf("Get() = %p, want original %p", Get(), orig)
	}
}

func TestReplaceForTestRaceFreeWithConcurrentGet(t *testing.T) {
	orig := Get()
	var wg sync.WaitGroup
	stop := make(chan struct{})
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
					if Get() == nil {
						t.Errorf("Get() returned nil during ReplaceForTest")
						return
					}
				}
			}
		}()
	}

	for range 200 {
		restore := ReplaceForTest(New(nil))
		restore()
	}
	close(stop)
	wg.Wait()
	if Get() != orig {
		t.Fatalf("Get() = %p after concurrent swaps, want original %p", Get(), orig)
	}
}
