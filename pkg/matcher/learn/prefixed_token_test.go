package learn

import (
	"encoding/base64"
	"errors"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
)

func wantPrefixedTokenForm(t *testing.T, d Decision, wantPrefix string, wantLen int) {
	t.Helper()
	if d.TokenForm == nil {
		t.Fatalf("missing TokenForm on whole OutcomeFresh decision %s; want prefix %q len %d", oDescribe([]Decision{d}), wantPrefix, wantLen)
	}
	if d.TokenForm.Prefix != wantPrefix || d.TokenForm.Length != wantLen || d.TokenForm.Charset != models.TokenCharsetBase64URL {
		t.Fatalf("TokenForm = %+v; want {Prefix:%q Length:%d Charset:%q}", *d.TokenForm, wantPrefix, wantLen, models.TokenCharsetBase64URL)
	}
}

// Prefixed URL-safe base64 random tokens (such as "kepreq_" + 32 random bytes
// encoded with base64.RawURLEncoding, 50 characters total) carry '-' and '_'
// as random alphabet characters inside their tail, not structural separators.
// When '-' or '_' splits the tail, learning must decide the token whole rather
// than word-by-word:
//   - at first appearance, carrying TokenForm (prefix + length + base64url
//     charset) for replay enforcement, even when R and F happen to pair on the
//     same separator pattern or a short chunk collides by chance in unrelated
//     earlier values of both runs;
//   - at later calls (such as a cleanup delete echoing an earlier insert),
//     binding whole to the earlier place in scope.
func TestPrefixedBase64URLTokenDecidedWhole(t *testing.T) {
	t.Run("paired with short chunk chance collision in both runs is learned fresh whole with TokenForm", func(t *testing.T) {
		const (
			// Both runs have one '-' (paired shape) at different offsets so '-'
			// is proven to be a random base64url byte rather than a fixed tag
			// delimiter; short chunks "4e3b" and "4c6a" stand in unrelated
			// earlier mocks of R and F respectively.
			rec  = "kepreq_UOaxmw8VCH6nUTz7W2XuDDQaB1cD2eF3gH4iJ5-4e3b"
			live = "kepreq_4c6a-HP2TvGuf2Yg8altIbSU8YB7xY9zW8vU7tS6rQ5"
			path = "body.docs.msgs.0._id"
		)
		unrelated := append(
			oServed("mock-283", false, false, Request,
				oText("body.docs.msgs.0._id", "0a1b2c3d-5e6f-4e3b-9a8b-c7d6e5f4a3b2"),
				"11223344-5566-4777-8888-99aabbccddee", 3*time.Second),
			oServed("mock-284", false, false, Request,
				oText("body.docs.msgs.0.bindingId", "22334455-6677-4888-9999-aabbccddeeff"),
				"aa00bb11-cc22-4c6a-8d5e-3f4a5b6c7d8e", 2*time.Second)...,
		)
		in := oInput(path, rec, live, unrelated, nil)
		in.Mock = "mock-2341"
		ds := Decide(in)
		if len(ds) != 1 || ds[0].Outcome != OutcomeFresh || ds[0].At.Word != -1 || ds[0].Recorded != rec || ds[0].Full != live {
			t.Fatalf("paired prefixed token with short-chunk collision = %s; want 1 whole OutcomeFresh (%s -> %s)", oDescribe(ds), rec, live)
		}
		wantPrefixedTokenForm(t, ds[0], "kepreq_", len(rec))
	})

	t.Run("paired with moved separator offset is learned fresh whole", func(t *testing.T) {
		const (
			rec  = "kepreq_UOaxmw8VCH6nUTz7W2XuDDQ-aB1cD2eF3gH4iJ5kL6m"
			live = "kepreq_HP2TvGuf2Yg8-altIbSU8YB7xY9zW8vU7tS6rQ5pO4n"
			path = "body.docs.msgs.0._id"
		)
		ds := Decide(oInput(path, rec, live, nil, nil))
		if len(ds) != 1 || ds[0].Outcome != OutcomeFresh || ds[0].At.Word != -1 || ds[0].Recorded != rec || ds[0].Full != live {
			t.Fatalf("paired moved-offset token = %s; want 1 whole OutcomeFresh", oDescribe(ds))
		}
		wantPrefixedTokenForm(t, ds[0], "kepreq_", len(rec))
	})

	t.Run("paired with same separator offset and high-entropy halves is learned fresh whole", func(t *testing.T) {
		const (
			rec  = "kepreq_UOaxmw8VCH6nUTz7W2XuDDQ-aB1cD2eF3gH4iJ5kL6m"
			live = "kepreq_HP2TvGuf2Yg8altIbSU8YB7-xY9zW8vU7tS6rQ5pO4n"
			path = "body.docs.msgs.0._id"
		)
		ds := Decide(oInput(path, rec, live, nil, nil))
		if len(ds) != 1 || ds[0].Outcome != OutcomeFresh || ds[0].At.Word != -1 || ds[0].Recorded != rec || ds[0].Full != live {
			t.Fatalf("paired same-offset token = %s; want 1 whole OutcomeFresh", oDescribe(ds))
		}
		wantPrefixedTokenForm(t, ds[0], "kepreq_", len(rec))
	})

	t.Run("unpaired with different word counts across R and F is learned fresh whole", func(t *testing.T) {
		const (
			rec  = "kepreq_UOaxmw8VCH6nUTz7W2XuDDQ-aB1cD2eF3gH4iJ5k-4e"
			live = "kepreq_HP2TvGuf2Yg8_altIbSU8YB7-xY9zW8vU7tS-6rQ5pO"
			path = "body.docs.msgs.0._id"
		)
		unrelated := oServed("mock-283", false, false, Request,
			oText("body.note", "code-4e"), "code-9z", 2*time.Second)
		ds := Decide(oInput(path, rec, live, unrelated, nil))
		if len(ds) != 1 || ds[0].Outcome != OutcomeFresh || ds[0].At.Word != -1 || ds[0].Recorded != rec || ds[0].Full != live {
			t.Fatalf("unpaired prefixed token = %s; want 1 whole OutcomeFresh", oDescribe(ds))
		}
		wantPrefixedTokenForm(t, ds[0], "kepreq_", len(rec))
	})

	t.Run("one-run split (separator in R only) is learned fresh whole with TokenForm", func(t *testing.T) {
		const (
			rec  = "kepreq_UOaxmw8VCH6nUTz7W2XuDDQ-aB1cD2eF3gH4iJ5kL6m"
			live = "kepreq_HP2TvGuf2Yg8altIbSU8YB7xY9zW8vU7tS6rQ5pO4nM"
			path = "body.docs.msgs.0._id"
		)
		ds := Decide(oInput(path, rec, live, nil, nil))
		if len(ds) != 1 || ds[0].Outcome != OutcomeFresh || ds[0].At.Word != -1 || ds[0].Recorded != rec || ds[0].Full != live {
			t.Fatalf("one-run split prefixed token = %s; want 1 whole OutcomeFresh", oDescribe(ds))
		}
		wantPrefixedTokenForm(t, ds[0], "kepreq_", len(rec))
	})

	t.Run("different separator byte at same offset treats separator as random", func(t *testing.T) {
		const (
			rec  = "kepreq_Ab1-PnlPWeHYp6SxRRGMfFi0kUxyEdiumEmDVfOVZBrF68E"
			live = "kepreq_Cd2_q4XtRm8LwZ2vNc7KbJ0sYh5GdP3fEa9TnU1oVi6WxQk"
			path = "body.docs.msgs.0._id"
		)
		ds := Decide(oInput(path, rec, live, nil, nil))
		if len(ds) != 1 || ds[0].Outcome != OutcomeFresh || ds[0].At.Word != -1 || ds[0].Recorded != rec || ds[0].Full != live {
			t.Fatalf("dash vs underscore at same offset = %s; want 1 whole OutcomeFresh", oDescribe(ds))
		}
		wantPrefixedTokenForm(t, ds[0], "kepreq_", len(rec))
	})

	t.Run("chance-shared leading separator in random tail keeps constant prefix", func(t *testing.T) {
		rng := rand.New(rand.NewPCG(7, 11))
		genTok := func(prefix string) string {
			b := make([]byte, 32)
			for i := range b {
				b[i] = byte(rng.Uint32())
			}
			return prefix + base64.RawURLEncoding.EncodeToString(b)
		}
		for _, sep := range []string{"-", "_"} {
			var rec, live string
			for {
				rec, live = genTok("kepreq_"), genTok("kepreq_")
				rec = "kepreq_" + sep + rec[8:]
				live = "kepreq_" + sep + live[8:]
				if rec[8] != live[8] && (strings.ContainsAny(rec[8:], "-_") || strings.ContainsAny(live[8:], "-_")) {
					break
				}
			}
			ds := Decide(oInput("body.docs.msgs.0._id", rec, live, nil, nil))
			if len(ds) != 1 || ds[0].Outcome != OutcomeFresh || ds[0].At.Word != -1 {
				t.Fatalf("sep %q: got %s; want 1 whole OutcomeFresh", sep, oDescribe(ds))
			}
			wantPrefixedTokenForm(t, ds[0], "kepreq_", len(rec))
			for i := 0; i < 640; i++ {
				if tok := genTok("kepreq_"); !ds[0].TokenForm.Keeps(tok) {
					t.Fatalf("sep %q: learned TokenForm %+v refused fresh token %q", sep, *ds[0].TokenForm, tok)
				}
			}
		}
	})

	t.Run("multi-segment constant prefix resolves past unchanged prefix word", func(t *testing.T) {
		const (
			rec  = "sk_live_UOaxmw8VCH6nUTz7W2XuDDQ-aB1cD2eF3gH4iJ5kL6m"
			live = "sk_live_HP2TvGuf2Yg8-altIbSU8YB7xY9zW8vU7tS6rQ5pO4n"
			path = "body.docs.msgs.0._id"
		)
		ds := Decide(oInput(path, rec, live, nil, nil))
		if len(ds) != 1 || ds[0].Outcome != OutcomeFresh || ds[0].At.Word != -1 || ds[0].Recorded != rec || ds[0].Full != live {
			t.Fatalf("multi-segment constant prefix = %s; want 1 whole OutcomeFresh", oDescribe(ds))
		}
		wantPrefixedTokenForm(t, ds[0], "sk_live_", len(rec))
	})

	t.Run("hyphen-terminated prefix learns TokenForm with trailing hyphen", func(t *testing.T) {
		for _, tc := range []struct {
			name, rec, live string
		}{
			{
				"plain hyphen prefix",
				"tok-UOaxmw8VCH6nUTz7W2XuDDQ-aB1cD2eF3gH4iJ5kL6m",
				"tok-HP2TvGuf2Yg8_altIbSU8YB7xY9zW8vU7tS6rQ5pO4n",
			},
			{
				"chance-shared leading hyphen after hyphen prefix",
				"tok--Oaxmw8VCH6nUTz7W2XuDDQ-aB1cD2eF3gH4iJ5kL6m",
				"tok--P2TvGuf2Yg8_altIbSU8YB7xY9zW8vU7tS6rQ5pO4n",
			},
			{
				"chance-shared leading underscore after hyphen prefix",
				"tok-_Oaxmw8VCH6nUTz7W2XuDDQ-aB1cD2eF3gH4iJ5kL6m",
				"tok-_P2TvGuf2Yg8_altIbSU8YB7xY9zW8vU7tS6rQ5pO4n",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				ds := Decide(oInput("body.docs.msgs.0._id", tc.rec, tc.live, nil, nil))
				if len(ds) != 1 || ds[0].Outcome != OutcomeFresh || ds[0].At.Word != -1 || ds[0].Recorded != tc.rec || ds[0].Full != tc.live {
					t.Fatalf("%s: got %s; want 1 whole OutcomeFresh", tc.name, oDescribe(ds))
				}
				wantPrefixedTokenForm(t, ds[0], "tok-", len(tc.rec))
			})
		}
	})

	t.Run("short-segment prefixes learn TokenForm without refusal", func(t *testing.T) {
		const (
			tailR = "UOaxmw8VCH6nUTz7W2XuDDQ-aB1cD2eF3gH4iJ5kL6m"
			tailL = "HP2TvGuf2Yg8_altIbSU8YB7xY9zW8vU7tS6rQ5pO4n"
		)
		for _, prefix := range []string{"sk_", "pk_", "re_", "sk_v1_", "xoxb-1-"} {
			t.Run(prefix, func(t *testing.T) {
				rec, live := prefix+tailR, prefix+tailL
				ds := Decide(oInput("body.docs.msgs.0._id", rec, live, nil, nil))
				if len(ds) != 1 || ds[0].Outcome != OutcomeFresh || ds[0].At.Word != -1 || ds[0].Recorded != rec || ds[0].Full != live {
					t.Fatalf("prefix %q: got %s; want 1 whole OutcomeFresh", prefix, oDescribe(ds))
				}
				wantPrefixedTokenForm(t, ds[0], prefix, len(rec))
			})
		}
	})

	t.Run("fixed-seed generator pairs never learn a form refusing later fresh tokens", func(t *testing.T) {
		rng := rand.New(rand.NewPCG(1, 2))
		genTok := func() string {
			b := make([]byte, 32)
			for i := range b {
				b[i] = byte(rng.Uint32())
			}
			return "kepreq_" + base64.RawURLEncoding.EncodeToString(b)
		}
		n := 6000
		if testing.Short() {
			n = 600
		}
		for i := 0; i < n; i++ {
			rec, live := genTok(), genTok()
			ds := Decide(oInput("body.docs.msgs.0._id", rec, live, nil, nil))
			if len(ds) != 1 || ds[0].At.Word >= 0 || ds[0].TokenForm == nil {
				continue
			}
			for j := 0; j < 64; j++ {
				if next := genTok(); !ds[0].TokenForm.Keeps(next) {
					t.Fatalf("pair %d (%s -> %s) learned TokenForm %+v that refused later fresh token %q", i, rec, live, *ds[0].TokenForm, next)
				}
			}
		}
	})

	t.Run("minted in earlier insert and echoed in later delete binds whole", func(t *testing.T) {
		for _, tc := range []struct {
			name, rec, live string
		}{
			{
				"paired same offset",
				"kepreq_UOaxmw8VCH6nUTz7W2XuDDQ-aB1cD2eF3gH4iJ5kL6m",
				"kepreq_HP2TvGuf2Yg8altIbSU8YB7-xY9zW8vU7tS6rQ5pO4n",
			},
			{
				"paired moved offset",
				"kepreq_UOaxmw8VCH6nUTz7W2XuDDQ-aB1cD2eF3gH4iJ5kL6m",
				"kepreq_HP2TvGuf2Yg8-altIbSU8YB7xY9zW8vU7tS6rQ5pO4n",
			},
			{
				"unpaired different word counts",
				"kepreq_UOaxmw8VCH6nUTz7W2XuDDQ-aB1cD2eF3gH4iJ5kL6m",
				"kepreq_HP2TvGuf2Yg8_altIbSU8YB7-xY9zW8vU7tS6rQ5pO4",
			},
			{
				"unpaired separator in R only",
				"kepreq_UOaxmw8VCH6nUTz7W2XuDDQ-aB1cD2eF3gH4iJ5kL6m",
				"kepreq_HP2TvGuf2Yg8altIbSU8YB7xY9zW8vU7tS6rQ5pO4nM",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				insert := oServed("mock-2341", false, false, Request,
					oText("body.docs.msgs.0._id", tc.rec), tc.live, 2*time.Second)
				in := oInput("body.docs.msgs.0.q._id.$in.0", tc.rec, tc.live, insert, nil)
				in.Mock = "mock-2652"
				ds := Decide(in)
				if len(ds) != 1 {
					t.Fatalf("got %d decisions (%s); want 1 whole OutcomeValue", len(ds), oDescribe(ds))
				}
				d := ds[0]
				if d.Outcome != OutcomeValue || d.At.Word != -1 || d.Recorded != tc.rec || d.Full != tc.live {
					t.Fatalf("got %s; want whole OutcomeValue (%s -> %s)", oDescribe(ds), tc.rec, tc.live)
				}
				if d.TokenForm != nil {
					t.Fatalf("echoed OutcomeValue should not carry TokenForm, got %+v", d.TokenForm)
				}
				if d.From.Mock != "mock-2341" || d.From.Path != "body.docs.msgs.0._id" || d.FromAt.Word != -1 || len(d.FromAt.Steps) != 0 {
					t.Fatalf("bound at %s %s (%s); want mock-2341 body.docs.msgs.0._id whole", d.From.Mock, d.From.Path, d.FromAt.String())
				}
			})
		}
	})

	t.Run("same-call duplicate fields bind once whole and use first whole", func(t *testing.T) {
		const (
			rec  = "kepreq_UOaxmw8VCH6nUTz7W2XuDDQ-aB1cD2eF3gH4iJ5kL6m"
			live = "kepreq_HP2TvGuf2Yg8altIbSU8YB7-xY9zW8vU7tS6rQ5pO4n"
			f1   = "body.docs.msgs.0._id"
			f2   = "body.docs.msgs.0.request_id"
		)
		in := oInput(f1, rec, live, nil, nil)
		in.Mock = "mock-2341"
		in.Drift = []string{f1, f2}
		in.Rec.Leaves[f2] = oText(f2, rec)
		in.Live.Leaves[f2] = oText(f2, live)
		ds := Decide(in)
		if len(ds) != 2 || ds[0].Outcome != OutcomeFresh || ds[0].At.Word != -1 ||
			ds[1].Outcome != OutcomeValue || ds[1].At.Word != -1 || ds[1].From.Mock != "mock-2341" || ds[1].From.Path != f1 {
			t.Fatalf("same-call dup = %s; want whole Fresh at %s then whole Value at %s", oDescribe(ds), f1, f2)
		}
		wantPrefixedTokenForm(t, ds[0], "kepreq_", len(rec))
		if ds[1].TokenForm != nil {
			t.Fatalf("same-call duplicate use should not carry TokenForm, got %+v", ds[1].TokenForm)
		}

		// Diverging F values for the same recorded token -> RefusalTwoSources.
		inTwo := oInput(f1, rec, live, nil, nil)
		inTwo.Mock = "mock-2341"
		inTwo.Drift = []string{f1, f2}
		inTwo.Rec.Leaves[f2] = oText(f2, rec)
		inTwo.Live.Leaves[f2] = oText(f2, "kepreq_ZZ9yXw8VuT7sRq6PoN5mLk4-JiH3gFe2DcB1aZy0XwV")
		for _, d := range Decide(inTwo) {
			if d.Outcome != OutcomeRefused || d.Refusal == nil || d.Refusal.Kind != RefusalTwoSources {
				t.Fatalf("diverging same-call dup = %s; want RefusalTwoSources", oDescribe([]Decision{d}))
			}
		}
	})

	t.Run("paired with 1-char chunk also present inside unrelated random token stays fresh whole", func(t *testing.T) {
		const (
			// Moved separator positions so '-'/'_' are proven random base64url bytes.
			rec  = "kepreq_Qa7Lm2Zp9Rt4Vw8Yb3Nc6Hd1Fg5Jk0S-x_Ue7Io2PqW"
			live = "kepreq_Zp9Rt4Vw8Yb3Nc6Hd1-q_Fg5Jk0SQa7Lm2Te7Io2PqW"
		)
		unrelatedTok := oServed("mock-280", false, false, Request,
			oText("body.secret", "kepc_Hd1Fg5Jk0SbN3c-x_Wq8Er4Ty6Ui"),
			"kepc_Pz2Lk7Mj9NhB4v-q_Gf3Ds5Aq1We", 2*time.Second)
		ds := Decide(oInput("body.docs.msgs.0._id", rec, live, unrelatedTok, nil))
		if len(ds) != 1 || ds[0].Outcome != OutcomeFresh || ds[0].At.Word != -1 || ds[0].Recorded != rec || ds[0].Full != live {
			t.Fatalf("unrelated random token holding 1-char chunk = %s; want 1 whole OutcomeFresh", oDescribe(ds))
		}
		wantPrefixedTokenForm(t, ds[0], "kepreq_", len(rec))
	})

	t.Run("MergeVariable preserves TokenForm on matching Bind and skips mismatched Bind", func(t *testing.T) {
		form := &models.TokenForm{Prefix: "kepreq_", Length: 50, Charset: models.TokenCharsetBase64URL}
		a := models.MockVariable{Recorded: "kepreq_UOaxmw8VCH6nUTz7W2XuDDQ-aB1cD2eF3gH4iJ5kL6m", Use: []string{"body.ref"}}
		b := models.MockVariable{Recorded: a.Recorded, Bind: "body.id", TokenForm: form}
		merged := MergeVariable(a, b)
		if merged.TokenForm == nil || *merged.TokenForm != *form {
			t.Fatalf("MergeVariable dropped TokenForm: %+v", merged.TokenForm)
		}
		diffBind := MergeVariable(
			models.MockVariable{Recorded: a.Recorded, Bind: "body.other"},
			b,
		)
		if diffBind.TokenForm != nil {
			t.Fatalf("MergeVariable copied TokenForm across mismatched Bind places: %+v", diffBind.TokenForm)
		}
	})
}

// Fail-closed guards for whole-token learning of prefixed base64url tokens:
// plain slugs, repeated chars, counters, low distinct counts, changed
// multi-segment prefixes, changed prefixes, different lengths, hex/UUID tails,
// constant middle segments, empty prefixes, another-scope copies, conflicts,
// unknown/unstated/undeclared/unread places, and partial/copied-piece traps
// (including moved/asymmetric short pieces) must never be silently learned
// whole as fresh or bound across scope.
func TestPrefixedBase64URLTokenFailClosedGuards(t *testing.T) {
	const (
		rec  = "kepreq_UOaxmw8VCH6nUTz7W2XuDDQ-aB1cD2eF3gH4iJ5kL6m"
		live = "kepreq_HP2TvGuf2Yg8altIbSU8YB7-xY9zW8vU7tS6rQ5pO4n"
		alt  = "kepreq_ZZ9yXw8VuT7sRq6PoN5mLk4-JiH3gFe2DcB1aZy0XwV"
		path = "body.docs.msgs.0._id"
	)

	t.Run("plain slugs, repeated chars, counters, and low-entropy suffixes are not decided whole", func(t *testing.T) {
		for _, tc := range []struct{ name, r, f string }{
			{"short paired tail", "kepreq_a1-b2", "kepreq_c3-d4"},
			{"short order id", "order-17_x", "order-42_y"},
			{"plain lowercase English slugs", "project_billing-service", "project_account-manager"},
			{"repeated single letter", "a_ggggggggggggg-g", "a_hhhhhhhhhhhhh-h"},
			{"numeric counter plus letter", "id_100000000000-g", "id_200000000000-h"},
			{"long lowercase slug over 24 chars", "project_customer-billing-invoice-service", "project_merchant-account-payment-manager"},
			{"long lowercase slug with moved separator and >=16 distinct chars", "project_abcdefghij-klmnopqrstuvwx", "project_zyxwvutsrqponmlkj-ihgfedc"},
			{"low distinct char count with all classes and moved separator", "kepreq_Z9zZ9zZ9zZ9zZ9zZ9zZ9zZ9zZ9zZ9zZ9z-Z9zZ9zZ9z", "kepreq_W8wW8wW8w-W8wW8wW8wW8wW8wW8wW8wW8wW8wW8wW8w"},
			{"15 distinct chars boundary with all classes and moved separator", "kepreq_Z9zQ8qX7xW6wV5-Z9zQ8qX7xW6wV5Z9zQ8qX7xW6wV5", "kepreq_Y4yP3pK2kM1mN0Y4yP3p-K2kM1mN0Y4yP3pK2kM1mN0"},
			{"tail shorter than 24 chars", "kepreq_Ab1Cd2Ef3-Gh4Ij5Kl6M", "kepreq_Zy9Xw8Vu7-Ts6Rq5Po4N"},
			{"23-byte tail boundary with >=16 distinct chars and moved separator", "kepreq_Z9zQ8qX7xW6w-V5vU4uT3tS", "kepreq_Y4yP3pK2k-M1mN0nR9rL8lJ"},
			{"upper and lower without digits with >=16 distinct chars and moved separator", "kepreq_ZzQqXxWwVvUuTtSs-RrPpNnMmKkJjHhGgFfDdBbCc", "kepreq_YyOoLlIiEeAaZzQqWw-XxVvUuTtSsRrPpNnMmKkJj"},
		} {
			ds := Decide(oInput(path, tc.r, tc.f, nil, nil))
			for _, d := range ds {
				if d.At.Word < 0 {
					t.Errorf("FALSE PASS? %s (%q -> %q): decided whole (%s); want word-level", tc.name, tc.r, tc.f, oDescribe(ds))
				}
			}
		}
	})

	t.Run("changed multi-segment prefix with unsplit tail is not decided whole", func(t *testing.T) {
		for _, tc := range []struct{ name, r, f string }{
			{
				"version segment v1 vs v2 before unsplit 43-char tail",
				"acme_v1_PnlPWeHYp6SxRRGMfFi0kUxyEdiumEmDVfOVZBrF68E",
				"acme_v2_q4XtRm8LwZ2vNc7KbJ0sYh5GdP3fEa9TnU1oVi6WxQk",
			},
			{
				"tenant segment tenant1 vs tenant2 before unsplit 43-char tail",
				"acme_tenant1_PnlPWeHYp6SxRRGMfFi0kUxyEdiumEmDVfOVZBrF68E",
				"acme_tenant2_q4XtRm8LwZ2vNc7KbJ0sYh5GdP3fEa9TnU1oVi6WxQk",
			},
			{
				"mixed-class short segment Ab1 vs Cd2 before unsplit 43-char tail",
				"acme_Ab1_PnlPWeHYp6SxRRGMfFi0kUxyEdiumEmDVfOVZBrF68E",
				"acme_Cd2_q4XtRm8LwZ2vNc7KbJ0sYh5GdP3fEa9TnU1oVi6WxQk",
			},
			{
				"version suffix v1 vs v2 after unsplit 43-char body",
				"kepreq_PnlPWeHYp6SxRRGMfFi0kUxyEdiumEmDVfOVZBrF68E_v1",
				"kepreq_q4XtRm8LwZ2vNc7KbJ0sYh5GdP3fEa9TnU1oVi6WxQk_v2",
			},
		} {
			ds := Decide(oInput(path, tc.r, tc.f, nil, nil))
			if slices.ContainsFunc(ds, func(d Decision) bool { return d.At.Word < 0 }) {
				t.Errorf("FALSE PASS? %s: decided whole (%s); want word-level so changed segment is checked", tc.name, oDescribe(ds))
			}
		}
	})

	t.Run("changed prefix is not decided whole", func(t *testing.T) {
		ds := Decide(oInput(path,
			"kepreq_UOaxmw8VCH6nUTz7W2XuDDQ-aB1cD2eF3gH4iJ5kL6m",
			"othreq_HP2TvGuf2Yg8altIbSU8YB7-xY9zW8vU7tS6rQ5pO4n",
			nil, nil))
		if len(ds) < 3 || slices.ContainsFunc(ds, func(d Decision) bool { return d.At.Word < 0 }) {
			t.Fatalf("changed prefix = %s; want word-level decisions including prefix word 0, never whole", oDescribe(ds))
		}
	})

	t.Run("different length is not decided whole", func(t *testing.T) {
		ds := Decide(oInput(path,
			"kepreq_UOaxmw8VCH6nUTz7W2XuDDQ-aB1cD2eF3gH4iJ5kL6m",
			"kepreq_HP2TvGuf2Yg8altIbSU8YB7-xY9zW8vU7tS6rQ5p",
			nil, nil))
		if slices.ContainsFunc(ds, func(d Decision) bool { return d.At.Word < 0 && d.Outcome == OutcomeFresh }) {
			t.Fatalf("different length = %s; want no whole OutcomeFresh", oDescribe(ds))
		}
	})

	t.Run("prefixed hex/UUID tail (lower or mixed case) is not decided whole by prefixedRandomToken", func(t *testing.T) {
		for _, tc := range []struct{ name, r, f string }{
			{
				"lowercase UUID",
				"req_550e8400-e29b-41d4-a716-446655440000",
				"req_7a91c304-8b2d-4f19-9e01-2c4b8a7d6e5f",
			},
			{
				"mixed-case hex with moved separator",
				"req_550E8400aB12cD34eF56-7890aBcDeF123456",
				"req_7A91c304-8b2D4f199E012c4B8a7D6e5F0123",
			},
		} {
			ds := Decide(oInput(path, tc.r, tc.f, nil, nil))
			if slices.ContainsFunc(ds, func(d Decision) bool { return d.At.Word < 0 }) {
				t.Fatalf("%s = %s; want word-level, not prefixed base64url whole", tc.name, oDescribe(ds))
			}
		}
	})

	t.Run("constant unchanged middle word keeps word-level check", func(t *testing.T) {
		ds := Decide(oInput(path,
			"kepreq_UOaxmw8VCH6nUTz7W2XuDDQ-prod-aB1cD2eF3gH4iJ5k",
			"kepreq_HP2TvGuf2Yg8altIbSU8YB7-prod-xY9zW8vU7tS6rQ5p",
			nil, nil))
		if slices.ContainsFunc(ds, func(d Decision) bool { return d.At.Word < 0 }) {
			t.Fatalf("constant middle word = %s; want word-level so 'prod' stays checked", oDescribe(ds))
		}
	})

	t.Run("empty or separator-only prefix is not decided whole", func(t *testing.T) {
		for _, tc := range []struct{ name, r, f string }{
			{"leading underscore", "_UOaxmw8VCH6nUTz7W2XuDDQ-aB1cD2eF3gH4iJ5kL6m", "_HP2TvGuf2Yg8altIbSU8YB7-xY9zW8vU7tS6rQ5pO4n"},
			{"separator-only prefix", "--UOaxmw8VCH6nUTz7W2XuDDQ-aB1cD2eF3gH4iJ5kL6m", "--HP2TvGuf2Yg8altIbSU8YB7-xY9zW8vU7tS6rQ5pO4n"},
		} {
			ds := Decide(oInput(path, tc.r, tc.f, nil, nil))
			if slices.ContainsFunc(ds, func(d Decision) bool { return d.At.Word < 0 }) {
				t.Fatalf("%s = %s; want word-level", tc.name, oDescribe(ds))
			}
		}
	})

	t.Run("base64-encoded UTF-8 JSON behind prefix is refused", func(t *testing.T) {
		b64 := func(s string) string { return base64.RawURLEncoding.EncodeToString([]byte(s)) }
		r := "st_" + b64(`{"name":"Иван-Петров"}`) + "-x"
		f := "st_" + b64(`{"name":"Пётр-Сидоров"}`) + "-y"
		if len(r) != len(f) {
			r = "st_" + b64(`{"name":"Иван Петров"}`)
			f = "st_" + b64(`{"name":"Пётр Сидоров"}`)
		}
		ds := Decide(oInput(path, r, f, nil, nil))
		if slices.ContainsFunc(ds, func(d Decision) bool { return d.Outcome == OutcomeFresh && d.At.Word < 0 }) {
			t.Fatalf("base64 JSON = %s; want no whole OutcomeFresh", oDescribe(ds))
		}
	})

	t.Run("copied whole from another scope is RefusalAnotherScope", func(t *testing.T) {
		other := oServed("mock-other", true, false, Request, oText("body.id", rec), live, 2*time.Second)
		ds := Decide(oInput(path, rec, live, other, nil))
		if len(ds) != 1 || ds[0].Outcome != OutcomeRefused || ds[0].Refusal == nil || ds[0].Refusal.Kind != RefusalAnotherScope {
			t.Fatalf("another-scope copy = %s; want RefusalAnotherScope", oDescribe(ds))
		}

		otherURL := oServed("mock-other-url", true, false, Request, oText("url.path", "/oauth/requests/"+rec), "/oauth/requests/"+live, 2*time.Second)
		dsURL := Decide(oInput(path, rec, live, otherURL, nil))
		if len(dsURL) != 1 || dsURL[0].Outcome != OutcomeRefused || dsURL[0].Refusal == nil || dsURL[0].Refusal.Kind != RefusalAnotherScope {
			t.Fatalf("another-scope URL copy = %s; want whole RefusalAnotherScope", oDescribe(dsURL))
		}
	})

	t.Run("whole token conflict is RefusalConflict", func(t *testing.T) {
		conflict := oServed("mock-0", false, false, Request, oText("body.id", rec), alt, 2*time.Second)
		ds := Decide(oInput(path, rec, live, conflict, nil))
		if len(ds) == 0 || ds[0].Outcome != OutcomeRefused || ds[0].Refusal == nil || ds[0].Refusal.Kind != RefusalConflict {
			t.Fatalf("whole-token conflict = %s; want RefusalConflict", oDescribe(ds))
		}

		// Conflict when EVERY sub-word is < 32 bits (moved separator positions,
		// realistic mixed-case base64url tail): must still fail closed on whole token.
		const (
			shortChunkRec  = "kepreq_G1h2-I3j4_K5l6-M7n8_O9p0-Q1r2_S3t4-U5v6_W7x8"
			shortChunkLive = "kepreq_Z9y8_X7w6-V5u4_T3s2-R1q0_P9o8-N7m6_L5k4-J3i2"
			shortChunkAlt  = "kepreq_M1n2_O3p4-Q5r6_S7t8-U9v0_W1x2-Y3z4_G5h6-I7j8"
		)
		conflictShort := oServed("mock-0", false, false, Request, oText("body.id", shortChunkRec), shortChunkAlt, 2*time.Second)
		dsShort := Decide(oInput(path, shortChunkRec, shortChunkLive, conflictShort, nil))
		if len(dsShort) != 1 || dsShort[0].Outcome != OutcomeRefused || dsShort[0].Refusal == nil || dsShort[0].Refusal.Kind != RefusalConflict {
			t.Fatalf("short-chunk whole-token conflict = %s; want whole RefusalConflict", oDescribe(dsShort))
		}
	})

	t.Run("unknown earlier place holding whole token is RefusalUnknown", func(t *testing.T) {
		mAt := &models.Mock{Name: "mock-2341", Spec: models.MockSpec{ReqTimestampMock: oAt, ResTimestampMock: oAt}}
		sameInstant := []Earlier{{
			Mock: "mock-2341", At: oAt, Own: true,
			Payload: RawOf(mAt, true).ServedAs(3),
			Seen:    []Seen{{Side: Request, Leaf: oText("body.docs.msgs.0._id", rec), Live: live}},
		}}
		ds := Decide(oInput("body.docs.msgs.0.q._id.$in.0", rec, live, sameInstant, nil))
		if len(ds) != 1 || ds[0].At.Word != -1 || ds[0].Outcome != OutcomeRefused || ds[0].Refusal == nil || ds[0].Refusal.Kind != RefusalUnknown {
			t.Fatalf("same-instant earlier place = %s; want 1 whole RefusalUnknown", oDescribe(ds))
		}

		afterServe := oServed("mock-2341", false, false, Request, oText("body.docs.msgs.0._id", rec), live, time.Second)
		afterServe[0].Payload.servedAfter = true
		dsAfter := Decide(oInput("body.docs.msgs.0.q._id.$in.0", rec, live, afterServe, nil))
		if len(dsAfter) != 1 || dsAfter[0].At.Word != -1 || dsAfter[0].Outcome != OutcomeRefused || dsAfter[0].Refusal == nil || dsAfter[0].Refusal.Kind != RefusalUnknown {
			t.Fatalf("served-after earlier place = %s; want 1 whole RefusalUnknown", oDescribe(dsAfter))
		}

		unstated := oAnswer("mock-2341", time.Second, rec).ServedAs(1)
		dsRaw := Decide(oInput("body.docs.msgs.0.q._id.$in.0", rec, live, nil, []Raw{unstated}))
		if len(dsRaw) != 1 || dsRaw[0].At.Word != -1 || dsRaw[0].Outcome != OutcomeRefused || dsRaw[0].Refusal == nil || dsRaw[0].Refusal.Kind != RefusalUnknown {
			t.Fatalf("unstated raw place = %s; want 1 whole RefusalUnknown", oDescribe(dsRaw))
		}
	})

	t.Run("unread earlier place is RefusalUnread", func(t *testing.T) {
		unread := []Earlier{{Mock: "mock-bad", At: oAt.Add(-time.Second), Own: true, Unread: "truncated payload"}}
		ds := Decide(oInput(path, rec, live, unread, nil))
		if len(ds) != 1 || ds[0].Outcome != OutcomeRefused || ds[0].Refusal == nil || ds[0].Refusal.Kind != RefusalUnread {
			t.Fatalf("unread earlier place = %s; want RefusalUnread", oDescribe(ds))
		}
	})

	t.Run("partial copied-piece traps stay off whole fresh", func(t *testing.T) {
		// 1. Earlier place holds a >=32-bit sub-word in both runs (copied piece).
		copiedPiece := oSent("UOaxmw8VCH6nUTz7W2XuDDQ", "HP2TvGuf2Yg8altIbSU8YB7")
		ds := Decide(oInput(path, rec, live, copiedPiece, nil))
		if slices.ContainsFunc(ds, func(d Decision) bool { return d.Outcome == OutcomeFresh && d.At.Word < 0 }) {
			t.Fatalf("FALSE GREEN? copied >=32-bit piece = %s; want fallback to words", oDescribe(ds))
		}
		if w := oWord(t, ds, "UOaxmw8VCH6nUTz7W2XuDDQ", "HP2TvGuf2Yg8altIbSU8YB7"); w.Outcome != OutcomeValue || w.From.Mock != "mock-0" {
			t.Fatalf("copied >=32-bit piece word 1 = %s; want OutcomeValue bound at mock-0", oDescribe(ds))
		}

		// 2. Earlier place holds a >=32-bit sub-word in R only (conflict on piece).
		conflictPiece := oSent("UOaxmw8VCH6nUTz7W2XuDDQ", "ZZ9yXw8VuT7sRq6PoN5mLk4")
		dsConf := Decide(oInput(path, rec, live, conflictPiece, nil))
		if slices.ContainsFunc(dsConf, func(d Decision) bool { return d.Outcome == OutcomeFresh && d.At.Word < 0 }) {
			t.Fatalf("FALSE GREEN? conflicting >=32-bit piece = %s; want refused", oDescribe(dsConf))
		}
		if !slices.ContainsFunc(dsConf, func(d Decision) bool { return d.Outcome == OutcomeRefused }) {
			t.Fatalf("conflicting >=32-bit piece = %s; want refused", oDescribe(dsConf))
		}

		// 2b. Earlier place holds a >=32-bit sub-word ONLY in F's text (live-only conflict).
		conflictPieceLiveOnly := oSent("ZZ9yXw8VuT7sRq6PoN5mLk4", "HP2TvGuf2Yg8altIbSU8YB7")
		dsConfLive := Decide(oInput(path, rec, live, conflictPieceLiveOnly, nil))
		if slices.ContainsFunc(dsConfLive, func(d Decision) bool { return d.Outcome == OutcomeFresh && d.At.Word < 0 }) {
			t.Fatalf("FALSE GREEN? F-only >=32-bit piece at earlier place = %s; want fallback off whole fresh", oDescribe(dsConfLive))
		}

		// 2c. Earlier raw recording holds a >=32-bit sub-word ONLY in a served-changed view.
		longViewRecMock := &models.Mock{
			Name: "mock-long-view",
			Kind: models.HTTP,
			Spec: models.MockSpec{
				ReqTimestampMock: oAt.Add(-3 * time.Second),
				ResTimestampMock: oAt.Add(-2 * time.Second),
				HTTPResp:         &models.HTTPResp{Body: `{"part":"unrelated_rec_value"}`},
			},
		}
		longViewLiveMock := &models.Mock{
			Name: "mock-long-view",
			Kind: models.HTTP,
			Spec: models.MockSpec{
				ReqTimestampMock: oAt.Add(-3 * time.Second),
				ResTimestampMock: oAt.Add(-2 * time.Second),
				HTTPResp:         &models.HTTPResp{Body: `{"part":"HP2TvGuf2Yg8altIbSU8YB7"}`},
			},
		}
		longViewRaw := RawOf(longViewRecMock, true).ServedAs(1).ServedChanged(RawOf(longViewLiveMock, true))
		if dsLV := Decide(oInput(path, rec, live, nil, []Raw{longViewRaw})); slices.ContainsFunc(dsLV, func(d Decision) bool { return d.Outcome == OutcomeFresh && d.At.Word < 0 }) {
			t.Fatalf("FALSE GREEN? >=32-bit piece in served-changed view only = %s; want fallback off whole fresh", oDescribe(dsLV))
		}

		// 3. Outside recording holds a >=32-bit sub-word (R-only and F-only).
		outsideMock := &models.Mock{
			Name: "mock-outside",
			Kind: models.HTTP,
			Spec: models.MockSpec{
				ReqTimestampMock: oAt.Add(-3 * time.Second),
				ResTimestampMock: oAt.Add(-2 * time.Second),
				HTTPResp:         &models.HTTPResp{Body: `{"part":"UOaxmw8VCH6nUTz7W2XuDDQ"}`},
			},
		}
		inOut := oInput(path, rec, live, nil, nil)
		outsideRaw := inOut.Drifts.RawOf(outsideMock, false).ServedAs(1).ServedAsRecorded()
		inOut.Given = func() ([]GivenPlaces, error) { return []GivenPlaces{PlacesOf(outsideRaw)}, nil }
		dsOut := Decide(inOut)
		if slices.ContainsFunc(dsOut, func(d Decision) bool { return d.Outcome == OutcomeFresh && d.At.Word < 0 }) {
			t.Fatalf("FALSE GREEN? outside >=32-bit R piece = %s; want fallback off whole fresh", oDescribe(dsOut))
		}
		outsideLiveMock := &models.Mock{
			Name: "mock-outside-live",
			Kind: models.HTTP,
			Spec: models.MockSpec{
				ReqTimestampMock: oAt.Add(-3 * time.Second),
				ResTimestampMock: oAt.Add(-2 * time.Second),
				HTTPResp:         &models.HTTPResp{Body: `{"part":"HP2TvGuf2Yg8altIbSU8YB7"}`},
			},
		}
		inOutLive := oInput(path, rec, live, nil, nil)
		outsideLiveRaw := inOutLive.Drifts.RawOf(outsideLiveMock, false).ServedAs(1).ServedAsRecorded()
		inOutLive.Given = func() ([]GivenPlaces, error) { return []GivenPlaces{PlacesOf(outsideLiveRaw)}, nil }
		dsOutLive := Decide(inOutLive)
		if slices.ContainsFunc(dsOutLive, func(d Decision) bool { return d.Outcome == OutcomeFresh && d.At.Word < 0 }) {
			t.Fatalf("FALSE GREEN? outside >=32-bit F piece = %s; want fallback off whole fresh", oDescribe(dsOutLive))
		}

		// Moved/asymmetric short-piece tokens (both have 1 '-' at different
		// offsets: R puts short "4e3b" at the end, F puts short "4c6a" at the
		// start). This exercises moved/asymmetric short pieces across recShort
		// and liveShort independently, as well as every short-piece guard below.
		const (
			sRec  = "kepreq_UOaxmw8VCH6nUTz7W2XuDDQaB1cD2eF3gH4iJ5-4e3b"
			sLive = "kepreq_4c6a-HP2TvGuf2Yg8altIbSU8YB7xY9zW8vU7tS6rQ5"
		)

		// 4. Test given holds R's short sub-word (R-side) or F's short sub-word (F-side).
		givenR := []Earlier{{
			Mock: "test-given-r", Given: true, Gave: true, Own: true,
			Seen: []Seen{{Side: Request, Leaf: oText("given.code", "4e3b"), Live: "other", Place: "given.code"}},
		}}
		if dsG := Decide(oInput(path, sRec, sLive, givenR, nil)); slices.ContainsFunc(dsG, func(d Decision) bool { return d.Outcome == OutcomeFresh && d.At.Word < 0 }) {
			t.Fatalf("FALSE GREEN? test-given R short piece = %s; want fallback off whole fresh", oDescribe(dsG))
		}
		givenF := []Earlier{{
			Mock: "test-given-f", Given: true, Gave: true, Own: true,
			Seen: []Seen{{Side: Request, Leaf: oText("given.code", "other"), Live: "4c6a", Place: "given.code"}},
		}}
		if dsGF := Decide(oInput(path, sRec, sLive, givenF, nil)); slices.ContainsFunc(dsGF, func(d Decision) bool { return d.Outcome == OutcomeFresh && d.At.Word < 0 }) {
			t.Fatalf("FALSE GREEN? test-given F short piece = %s; want fallback off whole fresh", oDescribe(dsGF))
		}

		// 5. Undeclared body (p.undeclared) holds R's or F's short sub-word.
		undecR := oServed("mock-undec-r", false, false, Request, oText("body.raw", "4e3b"), "other", 2*time.Second)
		undecR[0].Seen[0].Undeclared = true
		if dsUR := Decide(oInput(path, sRec, sLive, undecR, nil)); slices.ContainsFunc(dsUR, func(d Decision) bool { return d.Outcome == OutcomeFresh && d.At.Word < 0 }) {
			t.Fatalf("FALSE GREEN? undeclared R short piece = %s; want fallback off whole fresh", oDescribe(dsUR))
		}
		undecF := oServed("mock-undec-f", false, false, Request, oText("body.raw", "other"), "4c6a", 2*time.Second)
		undecF[0].Seen[0].Undeclared = true
		if dsUF := Decide(oInput(path, sRec, sLive, undecF, nil)); slices.ContainsFunc(dsUF, func(d Decision) bool { return d.Outcome == OutcomeFresh && d.At.Word < 0 }) {
			t.Fatalf("FALSE GREEN? undeclared F short piece = %s; want fallback off whole fresh", oDescribe(dsUF))
		}

		// 6. Earlier place holds the moved short sub-words as standalone tokens in BOTH runs (derivation).
		derived := oSent("4e3b", "4c6a")
		if dsDer := Decide(oInput(path, sRec, sLive, derived, nil)); slices.ContainsFunc(dsDer, func(d Decision) bool { return d.Outcome == OutcomeFresh && d.At.Word < 0 }) {
			t.Fatalf("FALSE GREEN? both-runs standalone moved short piece = %s; want fallback off whole fresh", oDescribe(dsDer))
		}

		// 7. Unknown-state earlier place holds R's OR F's short sub-word as a standalone whole token.
		mUnkAt := &models.Mock{Name: "mock-unk-at", Spec: models.MockSpec{ReqTimestampMock: oAt, ResTimestampMock: oAt}}
		sameInstR := []Earlier{{
			Mock: "mock-unk-at", At: oAt, Own: true,
			Payload: RawOf(mUnkAt, true).ServedAs(3),
			Seen:    []Seen{{Side: Request, Leaf: oText("body.code", "4e3b"), Live: "other"}},
		}}
		if dsUnkR := Decide(oInput(path, sRec, sLive, sameInstR, nil)); len(dsUnkR) < 2 || !slices.ContainsFunc(dsUnkR, func(d Decision) bool {
			return d.Outcome == OutcomeRefused && d.Refusal != nil && d.Refusal.Kind == RefusalUnknown && d.At.Word >= 0
		}) {
			t.Fatalf("same-instant R standalone short piece = %s; want word-level RefusalUnknown", oDescribe(dsUnkR))
		}
		sameInstF := []Earlier{{
			Mock: "mock-unk-at", At: oAt, Own: true,
			Payload: RawOf(mUnkAt, true).ServedAs(3),
			Seen:    []Seen{{Side: Request, Leaf: oText("body.code", "other"), Live: "4c6a"}},
		}}
		if dsUnkF := Decide(oInput(path, sRec, sLive, sameInstF, nil)); len(dsUnkF) < 2 || !slices.ContainsFunc(dsUnkF, func(d Decision) bool {
			return d.Outcome == OutcomeRefused && d.Refusal != nil && d.Refusal.Kind == RefusalUnknown && d.At.Word >= 0
		}) {
			t.Fatalf("same-instant F standalone short piece = %s; want word-level RefusalUnknown", oDescribe(dsUnkF))
		}

		// 8. Unstated non-fMay raw recording (p.fUnstated && !p.fMay):
		//    a) Unserved raw recording holding R's >=unreadFloorBits short piece ("4e3b", 16 bits >= 11).
		unservedRaw := oAnswer("mock-unserved", time.Second, "4e3b") // Served == false -> fUnstated && !fMay
		if dsUns := Decide(oInput(path, sRec, sLive, nil, []Raw{unservedRaw})); slices.ContainsFunc(dsUns, func(d Decision) bool { return d.Outcome == OutcomeFresh && d.At.Word < 0 }) {
			t.Fatalf("FALSE GREEN? unserved raw holding >=unreadFloorBits R short piece = %s; want fallback off whole fresh", oDescribe(dsUns))
		}
		//    b) ServedChanged raw recording whose view holds F's >=unreadFloorBits short piece ("4c6a").
		scRecMock := &models.Mock{
			Name: "mock-sc",
			Kind: models.HTTP,
			Spec: models.MockSpec{
				ReqTimestampMock: oAt.Add(-3 * time.Second),
				ResTimestampMock: oAt.Add(-2 * time.Second),
				HTTPResp:         &models.HTTPResp{Body: `{"code":"other"}`},
			},
		}
		scViewMock := &models.Mock{
			Name: "mock-sc",
			Kind: models.HTTP,
			Spec: models.MockSpec{
				ReqTimestampMock: oAt.Add(-3 * time.Second),
				ResTimestampMock: oAt.Add(-2 * time.Second),
				HTTPResp:         &models.HTTPResp{Body: `{"code":"4c6a"}`},
			},
		}
		scRaw := RawOf(scRecMock, true).ServedAs(1).ServedChanged(RawOf(scViewMock, true))
		if dsSC := Decide(oInput(path, sRec, sLive, nil, []Raw{scRaw})); slices.ContainsFunc(dsSC, func(d Decision) bool { return d.Outcome == OutcomeFresh && d.At.Word < 0 }) {
			t.Fatalf("FALSE GREEN? ServedChanged view holding >=unreadFloorBits F short piece = %s; want fallback off whole fresh", oDescribe(dsSC))
		}

		// 9. Earlier non-random place embeds the moved short sub-words inside an
		//    idByte-joined token in both runs (rWhole is false because '-' is an idByte).
		embeddedDerived := oSent("item-4e3b", "item-4c6a")
		if dsEmb := Decide(oInput(path, sRec, sLive, embeddedDerived, nil)); slices.ContainsFunc(dsEmb, func(d Decision) bool { return d.Outcome == OutcomeFresh && d.At.Word < 0 }) {
			t.Fatalf("FALSE GREEN? embedded non-random short piece = %s; want fallback off whole fresh", oDescribe(dsEmb))
		}

		// 10. Outside recording holds both runs' moved short sub-words as standalone whole tokens.
		outShortMock := &models.Mock{
			Name: "mock-out-short",
			Kind: models.HTTP,
			Spec: models.MockSpec{
				ReqTimestampMock: oAt.Add(-3 * time.Second),
				ResTimestampMock: oAt.Add(-2 * time.Second),
				HTTPResp:         &models.HTTPResp{Body: `{"a":"4e3b","b":"4c6a"}`},
			},
		}
		inOutShort := oInput(path, sRec, sLive, nil, nil)
		outShortRaw := inOutShort.Drifts.RawOf(outShortMock, false).ServedAs(1).ServedAsRecorded()
		inOutShort.Given = func() ([]GivenPlaces, error) { return []GivenPlaces{PlacesOf(outShortRaw)}, nil }
		if dsOutShort := Decide(inOutShort); slices.ContainsFunc(dsOutShort, func(d Decision) bool { return d.Outcome == OutcomeFresh && d.At.Word < 0 }) {
			t.Fatalf("FALSE GREEN? outside both-runs standalone short piece = %s; want fallback off whole fresh", oDescribe(dsOutShort))
		}

		// 11. Raw recording served with a live view holding the short piece in the
		//     same field falls back off whole fresh (even if R also mentions F's
		//     piece in another field), while holding R's and F's pieces in unrelated
		//     fields stays fresh whole.
		rawRecMock := &models.Mock{
			Name: "mock-raw-short",
			Kind: models.HTTP,
			Spec: models.MockSpec{
				ReqTimestampMock: oAt.Add(-3 * time.Second),
				ResTimestampMock: oAt.Add(-2 * time.Second),
				HTTPResp:         &models.HTTPResp{Body: `{"code":"4e3b","other":"keep"}`},
			},
		}
		rawSameFieldLive := &models.Mock{
			Name: "mock-raw-short",
			Kind: models.HTTP,
			Spec: models.MockSpec{
				ReqTimestampMock: oAt.Add(-3 * time.Second),
				ResTimestampMock: oAt.Add(-2 * time.Second),
				HTTPResp:         &models.HTTPResp{Body: `{"code":"4c6a","other":"keep"}`},
			},
		}
		rawDiffFieldLive := &models.Mock{
			Name: "mock-raw-short",
			Kind: models.HTTP,
			Spec: models.MockSpec{
				ReqTimestampMock: oAt.Add(-3 * time.Second),
				ResTimestampMock: oAt.Add(-2 * time.Second),
				HTTPResp:         &models.HTTPResp{Body: `{"code":"9999","other":"4c6a"}`},
			},
		}
		rawSame := RawOf(rawRecMock, true).ServedAs(1).ServedLive(RawOf(rawSameFieldLive, true))
		if dsRawSame := Decide(oInput(path, sRec, sLive, nil, []Raw{rawSame})); slices.ContainsFunc(dsRawSame, func(d Decision) bool { return d.Outcome == OutcomeFresh && d.At.Word < 0 }) {
			t.Fatalf("FALSE GREEN? raw same-field short piece = %s; want fallback off whole fresh", oDescribe(dsRawSame))
		}
		rawAlsoFInR := &models.Mock{
			Name: "mock-raw-short",
			Kind: models.HTTP,
			Spec: models.MockSpec{
				ReqTimestampMock: oAt.Add(-3 * time.Second),
				ResTimestampMock: oAt.Add(-2 * time.Second),
				HTTPResp:         &models.HTTPResp{Body: `{"code":"4e3b","other":"4c6a"}`},
			},
		}
		rawSameAlsoF := RawOf(rawAlsoFInR, true).ServedAs(1).ServedLive(RawOf(rawSameFieldLive, true))
		if dsRawAlsoF := Decide(oInput(path, sRec, sLive, nil, []Raw{rawSameAlsoF})); slices.ContainsFunc(dsRawAlsoF, func(d Decision) bool { return d.Outcome == OutcomeFresh && d.At.Word < 0 }) {
			t.Fatalf("FALSE GREEN? raw same-field standalone short piece with F word also in R = %s; want fallback off whole fresh", oDescribe(dsRawAlsoF))
		}
		rawDiff := RawOf(rawRecMock, true).ServedAs(1).ServedLive(RawOf(rawDiffFieldLive, true))
		dsRawDiff := Decide(oInput(path, sRec, sLive, nil, []Raw{rawDiff}))
		if len(dsRawDiff) != 1 || dsRawDiff[0].Outcome != OutcomeFresh || dsRawDiff[0].At.Word != -1 {
			t.Fatalf("raw different-field short piece = %s; want 1 whole OutcomeFresh", oDescribe(dsRawDiff))
		}
		wantPrefixedTokenForm(t, dsRawDiff[0], "kepreq_", len(sRec))

		// 12. Very short (< unreadFloorBits) pieces derived across R and a
		//     served-changed view, or held only in an unknown-state place's view.
		const (
			tinyRec  = "kepreq_UOaxmw8VCH6nUTz7W2XuDDQaB1cD2eF3gH4iJ5kL-x9"
			tinyLive = "kepreq_y8-HP2TvGuf2Yg8altIbSU8YB7xY9zW8vU7tS6rQ5pO"
		)
		tinyDerRec := &models.Mock{
			Name: "mock-tiny-view-derived",
			Kind: models.HTTP,
			Spec: models.MockSpec{
				ReqTimestampMock: oAt.Add(-3 * time.Second),
				ResTimestampMock: oAt.Add(-2 * time.Second),
				HTTPResp:         &models.HTTPResp{Body: `{"code":"x9"}`},
			},
		}
		tinyDerView := &models.Mock{
			Name: "mock-tiny-view-derived",
			Kind: models.HTTP,
			Spec: models.MockSpec{
				ReqTimestampMock: oAt.Add(-3 * time.Second),
				ResTimestampMock: oAt.Add(-2 * time.Second),
				HTTPResp:         &models.HTTPResp{Body: `{"code":"y8"}`},
			},
		}
		tinyDerRaw := RawOf(tinyDerRec, true).ServedAs(1).ServedChanged(RawOf(tinyDerView, true))
		if dsTD := Decide(oInput(path, tinyRec, tinyLive, nil, []Raw{tinyDerRaw})); slices.ContainsFunc(dsTD, func(d Decision) bool { return d.Outcome == OutcomeFresh && d.At.Word < 0 }) {
			t.Fatalf("FALSE GREEN? short piece derived through served-changed view = %s; want fallback off whole fresh", oDescribe(dsTD))
		}

		tinyUnkRec := &models.Mock{
			Name: "mock-tiny-unk-view",
			Kind: models.HTTP,
			Spec: models.MockSpec{
				ReqTimestampMock: oAt,
				ResTimestampMock: oAt,
				HTTPResp:         &models.HTTPResp{Body: `{"code":"other"}`},
			},
		}
		tinyUnkView := &models.Mock{
			Name: "mock-tiny-unk-view",
			Kind: models.HTTP,
			Spec: models.MockSpec{
				ReqTimestampMock: oAt,
				ResTimestampMock: oAt,
				HTTPResp:         &models.HTTPResp{Body: `{"code":"y8"}`},
			},
		}
		tinyUnkRaw := RawOf(tinyUnkRec, true).ServedAs(1).ServedChanged(RawOf(tinyUnkView, true))
		if dsTU := Decide(oInput(path, tinyRec, tinyLive, nil, []Raw{tinyUnkRaw})); slices.ContainsFunc(dsTU, func(d Decision) bool { return d.Outcome == OutcomeFresh && d.At.Word < 0 }) {
			t.Fatalf("FALSE GREEN? F short piece in unknown-state view only = %s; want fallback off whole fresh", oDescribe(dsTU))
		}
	})
}

// Direct unit checks on prefixedTokenPieceHeld for fail-closed unreadable-text
// handling (wholeOrUnread and inOneOrUnread) and view-only short pieces at
// given/undeclared places.
func TestPrefixedTokenPieceHeldUnreadableAndViewGuards(t *testing.T) {
	const (
		sRec  = "kepreq_UOaxmw8VCH6nUTz7W2XuDDQaB1cD2eF3gH4iJ5-4e3b"
		sLive = "kepreq_4c6a-HP2TvGuf2Yg8altIbSU8YB7xY9zW8vU7tS6rQ5"
	)
	in := oInput("body.docs.msgs.0._id", sRec, sLive, nil, nil)
	rd := readText(sRec, sLive)
	unreadRaw := func(name string) *Raw {
		m := &models.Mock{
			Name: name,
			Kind: models.HTTP,
			Spec: models.MockSpec{
				ReqTimestampMock: oAt.Add(-2 * time.Second),
				ResTimestampMock: oAt.Add(-time.Second),
				HTTPResp:         &models.HTTPResp{Body: `{"code":"other"}`},
			},
		}
		r := in.Drifts.LazyRawOf(m, true, func() (*models.Mock, error) {
			return nil, errors.New("payload unavailable")
		})
		return &r
	}

	t.Run("unreadable text at unknown-state place fails closed", func(t *testing.T) {
		x := newReaderIndex(in.Drifts)
		ur := unreadRaw("mock-unread-unknown")
		dc := &decider{
			in: in,
			x:  x,
			ps: []evPlace{{
				name:  "mock-unread-unknown",
				mock:  "mock-unread-unknown",
				state: stateUnknown,
				raw:   1,
				t: &placeText{
					rec:  x.textOf(*ur),
					live: x.text(`{"code":"other"}`),
				},
			}},
		}
		if !dc.prefixedTokenPieceHeld(rd, len("kepreq_")) {
			t.Fatal("prefixedTokenPieceHeld returned false on unreadable unknown-state place; want fail closed (true)")
		}
	})

	t.Run("unreadable live text during same-field compare fails closed", func(t *testing.T) {
		x := newReaderIndex(in.Drifts)
		ur := unreadRaw("mock-unread-field")
		dc := &decider{
			in: in,
			x:  x,
			ps: []evPlace{{
				name:  "mock-unread-field",
				mock:  "mock-unread-field",
				state: stateBefore,
				raw:   1,
				t: &placeText{
					rec:  x.text(`{"code":"4e3b"}`),
					live: x.textOf(*ur),
				},
			}},
		}
		if !dc.prefixedTokenPieceHeld(rd, len("kepreq_")) {
			t.Fatal("prefixedTokenPieceHeld returned false on unreadable same-field comparison; want fail closed (true)")
		}
	})

	t.Run("given or undeclared place holding F short piece only in views fails closed", func(t *testing.T) {
		for _, tc := range []struct {
			name       string
			gave       bool
			undeclared bool
		}{
			{"given", true, false},
			{"undeclared", false, true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				x := newReaderIndex(in.Drifts)
				dc := &decider{
					in: in,
					x:  x,
					ps: []evPlace{{
						name:       "mock-" + tc.name,
						mock:       "mock-" + tc.name,
						state:      stateBefore,
						gave:       tc.gave,
						undeclared: tc.undeclared,
						t: &placeText{
							rec:   x.text(`{"code":"other"}`),
							live:  x.text(`{"code":"other"}`),
							views: []*readerText{x.text(`{"code":"4c6a"}`)},
						},
					}},
				}
				if !dc.prefixedTokenPieceHeld(rd, len("kepreq_")) {
					t.Fatalf("prefixedTokenPieceHeld returned false for %s place with F short piece in view; want fail closed (true)", tc.name)
				}
			})
		}
	})
}
