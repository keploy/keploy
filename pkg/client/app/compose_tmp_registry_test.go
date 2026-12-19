package app

import "testing"

// The registry is main's compose-cleanup ownership list
// (CreatedComposeTmps): it must accumulate this process's writes
// and hand out copies callers cannot mutate back into it.
func TestCreatedComposeTmpsRegistry(t *testing.T) {
	before := len(CreatedComposeTmps())
	registerComposeTmp("docker-compose-tmp.yaml")
	registerComposeTmp("docker-compose-tmp-1.yaml")

	got := CreatedComposeTmps()
	if len(got) != before+2 {
		t.Fatalf("registry size = %d, want %d (before %d + 2)", len(got), before+2, before)
	}
	if got[before] != "docker-compose-tmp.yaml" || got[before+1] != "docker-compose-tmp-1.yaml" {
		t.Fatalf("registry tail = %v, want the two registered paths in order", got[before:])
	}

	got[before] = "mutated"
	if again := CreatedComposeTmps(); again[before] == "mutated" {
		t.Fatal("CreatedComposeTmps returned the live slice; callers must get a copy")
	}
}
