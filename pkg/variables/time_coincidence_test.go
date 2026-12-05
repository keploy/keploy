package variables

import (
	"testing"

	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
)

// TestTwoValues_TimeByFormAllowsCoincidenceOnlyWhenBothAreProvenTimes pins that
// under the T2 time default (TimeByForm=true), two proven non-minted time
// variables recorded with distinct timestamps may coincide on one live value in
// replay (across calls, within one call, and across run/test scopes), while
// strict/unmarked variables, mixed time+non-time pairs, and minted variables
// are still refused in both KEPLOY_PROVEN modes.
func TestTwoValues_TimeByFormAllowsCoincidenceOnlyWhenBothAreProvenTimes(t *testing.T) {
	for _, proven := range []string{"", "1"} {
		mode := "proven_off"
		if proven == "1" {
			mode = "proven_on"
		}
		t.Run(mode, func(t *testing.T) {
			t.Setenv(provenswitch.Env, proven)
			const live = "1764900000"
			t1 := Binding{Name: "created_at", Value: live, Recorded: "1764886801", Mock: "mock-3319", Place: "body.docs.msgs.0.created_at.$numberLong", TimeByForm: true}
			t2NextSec := Binding{Name: "created_at-2", Value: live, Recorded: "1764886802", Mock: "mock-3404", Place: "body.docs.msgs.0.created_at.$numberLong", TimeByForm: true}
			t2Far := Binding{Name: "created_at-2", Value: live, Recorded: "1764886815", Mock: "mock-3404", Place: "body.docs.msgs.0.created_at.$numberLong", TimeByForm: true}
			strict1 := Binding{Name: "created_at", Value: live, Recorded: "1764886801", Mock: "mock-3319", Place: "body.docs.msgs.0.created_at.$numberLong"}
			strict2 := Binding{Name: "created_at-2", Value: live, Recorded: "1764886802", Mock: "mock-3404", Place: "body.docs.msgs.0.created_at.$numberLong"}
			plainID := Binding{Name: "cluster_id", Value: live, Recorded: "1764886802", Mock: "mock-3404", Place: "body.docs.msgs.0.cluster_id"}
			minted := Binding{Name: "minted_ts", Value: live, Recorded: "1764886802", Mock: "mock-3404", Place: "body.docs.msgs.0.minted_ts", TimeByForm: true, Minted: &models.MintedShape{Rule: "r"}}

			cases := []struct {
				name    string
				held, b Binding
				refused bool
			}{
				{"two TimeByForm binds 1s apart at record", t1, t2NextSec, false},
				{"two TimeByForm binds 14s apart at record", t1, t2Far, false},
				{"reversed order of two TimeByForm binds", t2Far, t1, false},
				{"strict mode (TimeByForm=false on both)", strict1, strict2, true},
				{"TimeByForm held beside unmarked ID", t1, plainID, true},
				{"unmarked ID held beside TimeByForm", plainID, t1, true},
				{"TimeByForm held beside minted TimeByForm", t1, minted, true},
				{"minted TimeByForm held beside TimeByForm", minted, t1, true},
			}
			for _, tc := range cases {
				if got := TwoValues(tc.held, tc.b); got != tc.refused {
					t.Errorf("%s: TwoValues = %v, want %v", tc.name, got, tc.refused)
				}
			}

			// Verify Table.BindAll agrees across calls, within one call, and across run/test scopes.
			var tb Table
			tb.KeepRun()
			if _, _, _, ok := tb.BindAll(tb.Gen(), []Binding{t1}); !ok {
				t.Fatal("failed to bind run-scope TimeByForm created_at")
			}
			tb.Reset()
			if bad, with, _, ok := tb.BindAll(tb.Gen(), []Binding{t2Far}); !ok {
				t.Fatalf("BindAll refused coinciding TimeByForm across run/test scopes: bad=%+v with=%+v", bad, with)
			}
			t3 := Binding{Name: "created_at-3", Value: live, Recorded: "1764886899", Mock: "mock-3410", Place: "body.docs.msgs.0.created_at.$numberLong", TimeByForm: true}
			if bad, with, _, ok := tb.BindAll(tb.Gen(), []Binding{t3}); !ok {
				t.Fatalf("BindAll refused coinciding TimeByForm across calls: bad=%+v with=%+v", bad, with)
			}
			if _, _, _, ok := tb.BindAll(tb.Gen(), []Binding{plainID}); ok {
				t.Fatal("BindAll allowed non-TimeByForm ID to coincide with TimeByForm binding")
			}
			var tbSameCall Table
			tbSameCall.Start(nil)
			if bad, with, _, ok := tbSameCall.BindAll(tbSameCall.Gen(), []Binding{t1, t2NextSec}); !ok {
				t.Fatalf("BindAll refused two coinciding TimeByForm binds in one call: bad=%+v with=%+v", bad, with)
			}
			var tbStrict Table
			tbStrict.Start(nil)
			if _, _, _, ok := tbStrict.BindAll(tbStrict.Gen(), []Binding{strict1}); !ok {
				t.Fatal("failed to bind strict1")
			}
			if _, _, _, ok := tbStrict.BindAll(tbStrict.Gen(), []Binding{strict2}); ok {
				t.Fatal("BindAll allowed strict (TimeByForm=false) variables to coincide")
			}
		})
	}
}
