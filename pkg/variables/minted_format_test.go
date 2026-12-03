package variables

import (
	"strings"
	"testing"

	"go.keploy.io/server/v3/pkg/models"
)

func TestMintedWhyFormatUUID4(t *testing.T) {
	const (
		rec   = "fff805f2-e2c5-4c0e-a656-6ac238c8b5c9"
		live1 = "7a91c304-8b2d-4f19-9e01-2c4b8a7d6e5f"
		live2 = "11223344-5566-4777-8888-99aabbccddee"
	)
	bind := func(name, val string) Binding {
		return Binding{
			Name:     name,
			Value:    val,
			Recorded: rec,
			Mock:     "mock-5035",
			Place:    "body.cmd.filter.appId",
			Format:   models.VariableFormatUUID4,
		}
	}

	// Fresh valid v4 UUID passes.
	if why := MintedWhy(bind("appId", live1)); why != "" {
		t.Fatalf("valid fresh v4 UUID refused: %s", why)
	}

	// Non-v4 values are refused without claiming a keploy.yml rule.
	for _, bad := range []string{"seeded-app-name", "0199f1c4-8f40-7c3a-9b1e-2f6d3a4b5c6d", "fff805f2-e2c5-4c0e-0656-6ac238c8b5c9", "12345"} {
		why := MintedWhy(bind("appId", bad))
		if !strings.HasPrefix(why, "minted value of another shape:") {
			t.Fatalf("non-v4 %q: got %q; want prefix 'minted value of another shape:'", bad, why)
		}
		if strings.Contains(why, "keploy.yml") {
			t.Fatalf("non-v4 %q: auto-learned refusal must not mention keploy.yml: %q", bad, why)
		}
	}

	// Reusing the recorded UUID is refused.
	if why := MintedWhy(bind("appId", rec)); !strings.HasPrefix(why, "minted value reused:") || strings.Contains(why, "keploy.yml") {
		t.Fatalf("recorded reuse = %q; want 'minted value reused:' without keploy.yml", why)
	}

	// Unknown format fails closed.
	unknown := bind("appId", live1)
	unknown.Format = "ulid"
	if why := MintedWhy(unknown); !strings.HasPrefix(why, "minted value of another shape:") {
		t.Fatalf("unknown format = %q; want fail-closed refusal", why)
	}

	// Table tracks Format-minted values across scopes and rejects reuse.
	var tbl Table
	tbl.Start(nil)
	if _, _, _, ok := tbl.BindAll(tbl.Gen(), []Binding{bind("appId", live1)}); !ok {
		t.Fatal("first BindAll failed")
	}
	tbl.Start(nil) // new test scope: run-level minted set persists!
	if why, with := tbl.MintedWhy(bind("appId2", live1), nil); !strings.HasPrefix(why, "minted value reused:") || with.Mock != "mock-5035" {
		t.Fatalf("cross-scope reuse MintedWhy = (%q, %+v); want refused naming mock-5035", why, with)
	}
	if _, _, _, ok := tbl.BindAll(tbl.Gen(), []Binding{bind("appId2", live1)}); ok {
		t.Fatal("BindAll accepted reused Format-minted UUID across scopes")
	}
	if _, _, _, ok := tbl.BindAll(tbl.Gen(), []Binding{bind("appId2", live2)}); !ok {
		t.Fatal("BindAll rejected second fresh v4 UUID")
	}
}
