package textbody

import (
	"sync"
	"testing"

	"go.keploy.io/server/v3/pkg/models"
)

type stubComparator struct {
	fn func(Input) Outcome
}

func (s stubComparator) Compare(in Input) Outcome { return s.fn(in) }

func TestRegisterCompareAndClear(t *testing.T) {
	t.Cleanup(func() { Register(nil) })
	Register(nil)

	if out, ok := Compare(Input{}); ok || out.Handled || out.Result != nil {
		t.Fatalf("unregistered Compare = (%+v, %v), want zero+false", out, ok)
	}

	want := Outcome{
		Handled:  true,
		Compared: true,
		Matched:  true,
		Result:   &models.TextBodyResult{Status: models.TextBodyMatched, Compared: true},
	}
	Register(stubComparator{fn: func(in Input) Outcome { return want }})

	got, ok := Compare(Input{Strict: true})
	if !ok || !got.Handled || !got.Compared || !got.Matched || got.Result == nil || got.Result.Status != models.TextBodyMatched {
		t.Fatalf("registered Compare = (%+v, %v), want %+v", got, ok, want)
	}

	// Concurrent Register / Compare must be race-free.
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for j := 0; j < 200; j++ {
				if id%2 == 0 {
					Register(stubComparator{fn: func(Input) Outcome { return want }})
				} else {
					_, _ = Compare(Input{})
				}
			}
		}(i)
	}
	wg.Wait()

	Register(nil)
	if _, ok := Compare(Input{}); ok {
		t.Fatal("Compare returned ok=true after Register(nil)")
	}
}
