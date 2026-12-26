package loader

import (
	"testing"

	"go.keploy.io/server/v3/config"
)

func TestStrictMockWindowExplicitOffTracking(t *testing.T) {
	t.Run("explicit false in keploy.yml sets StrictMockWindowExplicitOff", func(t *testing.T) {
		cfg, err := readWithFiles(writeConfig(t, "test:\n  strictMockWindow: false\n", ""))
		if err != nil {
			t.Fatalf("read: %v", err)
		}
		if cfg.Test.StrictMockWindow {
			t.Fatal("StrictMockWindow = true, want false")
		}
		if !cfg.Test.StrictMockWindowExplicitOff {
			t.Fatal("StrictMockWindowExplicitOff = false, want true")
		}
	})

	t.Run("explicit false with mixed key casing sets StrictMockWindowExplicitOff", func(t *testing.T) {
		cfg, err := readWithFiles(writeConfig(t, "Test:\n  STRICTMOCKWINDOW: false\n", ""))
		if err != nil {
			t.Fatalf("read: %v", err)
		}
		if !cfg.Test.StrictMockWindowExplicitOff {
			t.Fatal("StrictMockWindowExplicitOff = false, want true for case-folded key")
		}
	})

	t.Run("missing key leaves StrictMockWindowExplicitOff false even on zero-value Config", func(t *testing.T) {
		cfg, err := readWithFiles(writeConfig(t, "test:\n  delay: 5\n", ""))
		if err != nil {
			t.Fatalf("read: %v", err)
		}
		if cfg.Test.StrictMockWindowExplicitOff {
			t.Fatal("StrictMockWindowExplicitOff = true when key omitted, want false")
		}
	})

	t.Run("null value leaves StrictMockWindowExplicitOff false", func(t *testing.T) {
		cfg, err := readWithFiles(writeConfig(t, "test:\n  strictMockWindow: null\n", ""))
		if err != nil {
			t.Fatalf("read: %v", err)
		}
		if cfg.Test.StrictMockWindowExplicitOff {
			t.Fatal("StrictMockWindowExplicitOff = true for null value, want false")
		}
	})

	t.Run("explicit true leaves StrictMockWindowExplicitOff false", func(t *testing.T) {
		cfg, err := readWithFiles(writeConfig(t, "test:\n  strictMockWindow: true\n", ""))
		if err != nil {
			t.Fatalf("read: %v", err)
		}
		if !cfg.Test.StrictMockWindow {
			t.Fatal("StrictMockWindow = false, want true")
		}
		if cfg.Test.StrictMockWindowExplicitOff {
			t.Fatal("StrictMockWindowExplicitOff = true, want false")
		}
	})

	t.Run("override true cancels base explicit false", func(t *testing.T) {
		cfg, err := readWithFiles(writeConfig(t, "test:\n  strictMockWindow: false\n", "test:\n  strictMockWindow: true\n"))
		if err != nil {
			t.Fatalf("read: %v", err)
		}
		if !cfg.Test.StrictMockWindow {
			t.Fatal("StrictMockWindow = false, want true from override")
		}
		if cfg.Test.StrictMockWindowExplicitOff {
			t.Fatal("StrictMockWindowExplicitOff = true after override true, want false")
		}
	})

	t.Run("override false turns on StrictMockWindowExplicitOff", func(t *testing.T) {
		cfg, err := readWithFiles(writeConfig(t, "test:\n  delay: 5\n", "test:\n  strictMockWindow: false\n"))
		if err != nil {
			t.Fatalf("read: %v", err)
		}
		if cfg.Test.StrictMockWindow {
			t.Fatal("StrictMockWindow = true, want false from override")
		}
		if !cfg.Test.StrictMockWindowExplicitOff {
			t.Fatal("StrictMockWindowExplicitOff = false after override false, want true")
		}
	})

	t.Run("Go zero-value config leaves StrictMockWindowExplicitOff false", func(t *testing.T) {
		var cfg config.Config
		if cfg.Test.StrictMockWindowExplicitOff {
			t.Fatal("zero-value Config must have StrictMockWindowExplicitOff == false")
		}
	})
}
