package http

import (
	"strings"
	"testing"

	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.keploy.io/server/v3/pkg/variables"
)

// Replay of an auto-learned prefixed base64url random token (MockVariable.TokenForm)
// accepts a fresh token keeping the constant prefix, exact length, and base64url
// tail alphabet, and refuses wrong prefixes ("other_...", "kepusr_..."), short or
// malformed values ("x"), non-base64url characters, and verbatim recorded reuse.
func TestVariables_PrefixedBase64URLTokenFormEnforcedAtReplay(t *testing.T) {
	t.Setenv(provenswitch.Env, "1")
	const (
		rec   = "kepreq_UOaxmw8VCH6nUTz7W2XuDDQ-aB1cD2eF3gH4iJ5kL6m"
		fresh = "kepreq_HP2TvGuf2Yg8_altIbSU8YB7xY9zW8vU7tS6rQ5pO4n"
	)
	form := &models.TokenForm{
		Prefix:  "kepreq_",
		Length:  len(rec),
		Charset: models.TokenCharsetBase64URL,
	}
	mockWith := func(echo bool, f *models.TokenForm) *varDb {
		v := bindV(rec, "body.id")
		v.Echo = echo
		v.TokenForm = f
		return &varDb{perTest: []*models.Mock{at(varMock("mock-1", "POST", "http://store/oauth/requests",
			`{"id":"`+rec+`"}`, 201, `{}`, models.MockVariables{"reqId": v}), 1)}}
	}

	for _, echo := range []bool{false, true} {
		mode := "bind"
		if echo {
			mode = "echo"
		}
		t.Run(mode+"/valid fresh kepreq_ token passes", func(t *testing.T) {
			if ok, _, diag := matchVar(t, newHTTP(), mockWith(echo, form), liveReq("POST", "/oauth/requests", `{"id":"`+fresh+`"}`)); !ok {
				t.Fatalf("valid fresh kepreq_ token refused: %+v", diag)
			}
		})
		for _, tc := range []struct {
			name string
			val  string
			f    *models.TokenForm
			want string
		}{
			{"wrong prefix other_", "other__HP2TvGuf2Yg8_altIbSU8YB7xY9zW8vU7tS6rQ5pO4n", form, "token value of another shape"},
			{"wrong prefix kepusr_", "kepusr_HP2TvGuf2Yg8_altIbSU8YB7xY9zW8vU7tS6rQ5pO4n", form, "token value of another shape"},
			{"single char x", "x", form, "token value of another shape"},
			{"wrong length", "kepreq_HP2TvGuf2Yg8_altIbSU8YB7xY9zW8vU7tS6rQ5pO4", form, "token value of another shape"},
			{"non-base64url char", "kepreq_HP2TvGuf2Yg8+altIbSU8YB7xY9zW8vU7tS6rQ5pO4n", form, "token value of another shape"},
			{"recorded value reused", rec, form, "token value reused"},
			{"invalid token form fails closed", fresh, &models.TokenForm{Prefix: "kepreq_", Length: 50, Charset: "bad"}, "invalid token form"},
		} {
			t.Run(mode+"/"+tc.name, func(t *testing.T) {
				ok, _, diag := matchVar(t, newHTTP(), mockWith(echo, tc.f), liveReq("POST", "/oauth/requests", `{"id":"`+tc.val+`"}`))
				wantProblem(t, ok, diag, tc.want)
			})
		}
	}

	t.Run("diffAt redacts live token on secret header and body field", func(t *testing.T) {
		const secretBad = "other__SECRET_LIVE_TOKEN_VALUE_1234567890abcdefghi"
		for _, tc := range []struct {
			name     string
			rawPlace string
			val      string
			places   redactedPlaces
			want     string
		}{
			{
				name:     "secret body field wrong shape",
				rawPlace: "body.token",
				val:      secretBad,
				places:   redactedPlaces{fields: map[string]bool{"token": true}},
				want:     "token value of another shape",
			},
			{
				name:     "secret header wrong shape",
				rawPlace: "header.authorization",
				val:      secretBad,
				places:   redactedPlaces{headers: map[string]bool{"authorization": true}},
				want:     "token value of another shape",
			},
			{
				name:     "secret body field recorded reuse",
				rawPlace: "body.token",
				val:      rec,
				places:   redactedPlaces{fields: map[string]bool{"token": true}},
				want:     "token value reused",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				at, err := variables.ParseAddress(tc.rawPlace)
				if err != nil {
					t.Fatalf("ParseAddress(%q): %v", tc.rawPlace, err)
				}
				d := varDecl{
					name:      "reqTok",
					recorded:  rec,
					tokenForm: form,
					bind:      &varPlace{raw: tc.rawPlace, place: at.Place, at: at},
				}
				p := tokenFormProblem("mock-1", d, tc.val)
				if p == nil {
					t.Fatalf("tokenFormProblem returned nil for %s", tc.name)
				}
				out := p.diffAt(tc.places)
				if strings.Contains(out, tc.val) {
					t.Fatalf("SECRET LEAK: diffAt(%s) leaked live token %q in %q", tc.name, tc.val, out)
				}
				if !strings.Contains(out, valueRedacted) || !strings.Contains(out, tc.want) {
					t.Fatalf("diffAt(%s) = %q; want %q and %q", tc.name, out, valueRedacted, tc.want)
				}
			})
		}
	})
}
