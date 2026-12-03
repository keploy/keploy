package variables

import (
	"strings"
	"testing"

	"go.keploy.io/server/v3/pkg/models"
)

func TestTokenFormReplayEnforcement(t *testing.T) {
	const (
		rec   = "kepreq_UOaxmw8VCH6nUTz7W2XuDDQ-aB1cD2eF3gH4iJ5kL6m"
		fresh = "kepreq_HP2TvGuf2Yg8_altIbSU8YB7xY9zW8vU7tS6rQ5pO4n"
	)
	form := &models.TokenForm{
		Prefix:  "kepreq_",
		Length:  len(rec),
		Charset: models.TokenCharsetBase64URL,
	}
	mk := func(val string, f *models.TokenForm) Binding {
		return Binding{
			Name:      "reqId",
			Value:     val,
			Recorded:  rec,
			Mock:      "mock-2341",
			Place:     "body.docs.msgs.0._id",
			TokenForm: f,
		}
	}

	// Valid fresh kepreq_<43-char base64url> passes Bind and BindAll.
	tbl := new(Table)
	if got, ok := tbl.Bind(mk(fresh, form)); !ok || got.Value != fresh {
		t.Fatalf("Table.Bind(valid fresh kepreq_) = (%+v, %v); want ok", got, ok)
	}
	tblAll := new(Table)
	if bad, _, stale, ok := tblAll.BindAll(tblAll.Gen(), []Binding{mk(fresh, form)}); !ok || stale {
		t.Fatalf("Table.BindAll(valid fresh kepreq_) = (bad=%+v, stale=%v, ok=%v); want ok", bad, stale, ok)
	}

	// Invalid values MUST be refused at both Bind and BindAll.
	for _, tc := range []struct {
		name    string
		val     string
		form    *models.TokenForm
		wantWhy string
	}{
		{"wrong prefix other_", "other__HP2TvGuf2Yg8_altIbSU8YB7xY9zW8vU7tS6rQ5pO4n", form, "token value of another shape"},
		{"wrong prefix kepusr_", "kepusr_HP2TvGuf2Yg8_altIbSU8YB7xY9zW8vU7tS6rQ5pO4n", form, "token value of another shape"},
		{"single char x", "x", form, "token value of another shape"},
		{"short tail", "kepreq_HP2TvGuf2Yg8_altIbSU8YB7xY9zW8vU7tS6rQ5pO4", form, "token value of another shape"},
		{"non-base64url char", "kepreq_HP2TvGuf2Yg8+altIbSU8YB7xY9zW8vU7tS6rQ5pO4n", form, "token value of another shape"},
		{"recorded token reused verbatim", rec, form, "token value reused"},
		{"unknown charset fails closed", fresh, &models.TokenForm{Prefix: "kepreq_", Length: 50, Charset: "unknown"}, "invalid token form"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := mk(tc.val, tc.form)
			if why := TokenFormWhy(b); !strings.Contains(why, tc.wantWhy) {
				t.Fatalf("TokenFormWhy = %q; want substring %q", why, tc.wantWhy)
			}
			t1 := new(Table)
			if _, ok := t1.Bind(b); ok {
				t.Fatalf("FALSE PASS: Table.Bind accepted %q (%s)", tc.val, tc.name)
			}
			t2 := new(Table)
			if _, _, _, ok := t2.BindAll(t2.Gen(), []Binding{b}); ok {
				t.Fatalf("FALSE PASS: Table.BindAll accepted %q (%s)", tc.val, tc.name)
			}
		})
	}

	// A call-only binding (Binding.Call) carrying a TokenForm is still checked
	// by BindAll even when its Name is already bound in the table.
	t.Run("BindAll checks call-only binding with TokenForm even when Name is bound", func(t *testing.T) {
		tblCall := new(Table)
		if _, ok := tblCall.Bind(mk(fresh, form)); !ok {
			t.Fatal("initial valid bind failed")
		}
		badCall := mk("other__HP2TvGuf2Yg8_altIbSU8YB7xY9zW8vU7tS6rQ5pO4n", form)
		badCall.Call = true
		if _, _, _, ok := tblCall.BindAll(tblCall.Gen(), []Binding{badCall}); ok {
			t.Fatal("FALSE PASS: Table.BindAll accepted invalid call-only TokenForm binding on an already-bound name")
		}
	})
}
