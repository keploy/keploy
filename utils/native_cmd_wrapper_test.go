package utils

import (
	"sync"
	"testing"
)

func TestNativeCommandWrapper(t *testing.T) {
	t.Cleanup(func() { SetNativeCommandWrapper(nil) })

	const orig = "go run ./cmd/server"

	t.Run("transforms Native kind", func(t *testing.T) {
		var seen string
		calls := 0
		SetNativeCommandWrapper(func(cmd string) string {
			calls++
			seen = cmd
			return "env WRAP=1 " + cmd
		})

		got := wrapNativeCommand(Native, orig)
		want := "env WRAP=1 " + orig
		if got != want {
			t.Fatalf("wrapNativeCommand(Native, %q) = %q, want %q", orig, got, want)
		}
		if calls != 1 || seen != orig {
			t.Fatalf("wrapper calls=%d seen=%q, want calls=1 seen=%q", calls, seen, orig)
		}
	})

	t.Run("ignores non-Native kinds", func(t *testing.T) {
		calls := 0
		SetNativeCommandWrapper(func(cmd string) string {
			calls++
			return "env WRAP=1 " + cmd
		})

		for _, kind := range []CmdType{Empty, DockerRun, DockerCompose, DockerStart, FromContainer} {
			got := wrapNativeCommand(kind, orig)
			if got != orig {
				t.Errorf("wrapNativeCommand(%q, %q) = %q, want %q", kind, orig, got, orig)
			}
		}
		if calls != 0 {
			t.Fatalf("wrapper called %d times for non-Native kinds, want 0", calls)
		}
	})

	t.Run("falls back to original when wrapper returns empty string", func(t *testing.T) {
		calls := 0
		SetNativeCommandWrapper(func(string) string {
			calls++
			return ""
		})

		got := wrapNativeCommand(Native, orig)
		if got != orig {
			t.Fatalf("wrapNativeCommand(Native, %q) = %q, want %q", orig, got, orig)
		}
		if calls != 1 {
			t.Fatalf("wrapper calls=%d, want 1", calls)
		}
	})

	t.Run("falls back to original when cleared with nil", func(t *testing.T) {
		SetNativeCommandWrapper(func(cmd string) string {
			return "env WRAP=1 " + cmd
		})
		SetNativeCommandWrapper(nil)

		got := wrapNativeCommand(Native, orig)
		if got != orig {
			t.Fatalf("wrapNativeCommand(Native, %q) after nil = %q, want %q", orig, got, orig)
		}
	})

	t.Run("concurrent set and wrap is race-free", func(t *testing.T) {
		var wg sync.WaitGroup
		for i := 0; i < 4; i++ {
			wg.Add(1)
			go func(id int) {
				defer wg.Done()
				for j := 0; j < 200; j++ {
					if (id+j)%2 == 0 {
						SetNativeCommandWrapper(func(cmd string) string { return "wrapped " + cmd })
					} else {
						SetNativeCommandWrapper(nil)
					}
					got := wrapNativeCommand(Native, orig)
					if got != orig && got != "wrapped "+orig {
						t.Errorf("unexpected wrapped command: %q", got)
					}
				}
			}(i)
		}
		wg.Wait()
		SetNativeCommandWrapper(nil)
	})
}
