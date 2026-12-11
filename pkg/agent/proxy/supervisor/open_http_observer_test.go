package supervisor

import (
	"sync"
	"testing"
	"unsafe"
)

func TestSessionOpenHTTPObserver(t *testing.T) {
	if n := unsafe.Sizeof(Session{}); n > 640 {
		t.Fatalf("sizeof(Session) = %d > 640 bytes", n)
	}

	var nilSess *Session
	nilSess.SetOpenHTTPObserver("ignored")
	if got := nilSess.OpenHTTPObserver(); got != nil {
		t.Fatalf("nil Session.OpenHTTPObserver() = %v, want nil", got)
	}

	s := &Session{}
	s.SetOpenHTTPObserver(nil)
	if s.stops.Load() != nil {
		t.Fatal("SetOpenHTTPObserver(nil) allocated sessionStops on fresh Session")
	}
	var typedNil *struct{}
	s.SetOpenHTTPObserver(typedNil)
	if s.stops.Load() != nil {
		t.Fatal("SetOpenHTTPObserver(typed-nil) allocated sessionStops on fresh Session")
	}
	if got := s.OpenHTTPObserver(); got != nil {
		t.Fatalf("fresh Session.OpenHTTPObserver() = %v, want nil", got)
	}

	obs := "observer-token"
	s.SetOpenHTTPObserver(obs)
	if got := s.OpenHTTPObserver(); got != obs {
		t.Fatalf("OpenHTTPObserver() = %v, want %v", got, obs)
	}
	s.SetOpenHTTPObserver(typedNil)
	if got := s.OpenHTTPObserver(); got != nil {
		t.Fatalf("typed-nil cleared OpenHTTPObserver() = %v, want nil", got)
	}
	s.SetOpenHTTPObserver(obs)

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for j := 0; j < 50; j++ {
				if (id+j)%2 == 0 {
					s.SetOpenHTTPObserver(obs)
				} else {
					_ = s.OpenHTTPObserver()
				}
			}
		}(i)
	}
	wg.Wait()

	s.SetOpenHTTPObserver(nil)
	if got := s.OpenHTTPObserver(); got != nil {
		t.Fatalf("cleared OpenHTTPObserver() = %v, want nil", got)
	}
}
