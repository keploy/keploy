package models

import (
	"testing"
	"time"
)

func TestDeclaredSourceJWTClaimCheck(t *testing.T) {
	const sec = time.Second
	clockAt := func(rule, field string) DeclaredSource {
		return DeclaredSource{
			Rule:  rule,
			Kind:  DeclaredSourceClock,
			Field: field,
			Clock: &ClockOffset{Min: -sec, Max: 0, Res: sec},
		}
	}
	mintedAt := func(rule, field string) DeclaredSource {
		return DeclaredSource{
			Rule:   rule,
			Kind:   DeclaredSourceMinted,
			Field:  field,
			Minted: &MintedForm{MinLen: 1, MaxLen: 64},
		}
	}

	for _, tc := range []struct {
		name string
		s    DeclaredSource
		ok   bool
	}{
		{"valid top-level body JWT claim", clockAt("r1@11111111", "body.token|jwt.exp"), true},
		{"valid nested body JWT claim", clockAt("r2@22222222", "body.docs.msgs.0.token|jwt.exp"), true},
		{"empty claim name", clockAt("r3@33333333", "body.token|jwt."), false},
		{"missing parent leaf", clockAt("r4@44444444", "|jwt.exp"), false},
		{"word index on claim", clockAt("r5@55555555", "body.token|jwt.exp#0"), false},
		{"chained JWT steps", clockAt("r6@66666666", "body.token|jwt.exp|jwt.iat"), false},
		{"non-jwt step", clockAt("r7@77777777", "body.token|json.exp"), false},
		{"backslash in claim", clockAt("r8@88888888", `body.token|jwt.a\b`), false},
		{"pipe in parent", clockAt("r9@99999999", "body.a|b|jwt.exp"), false},
		{"header parent rejected", clockAt("r10@10101010", "header.Authorization|jwt.exp"), false},
		{"query parent rejected", clockAt("r11@11111110", "url.query.t|jwt.exp"), false},
		{"path parent rejected", clockAt("r12@12121212", "url.path[0]|jwt.exp"), false},
		{"empty body path rejected", clockAt("r13@13131313", "body.|jwt.exp"), false},
		{"word index in parent rejected", clockAt("r14@14141414", "body.token#0|jwt.exp"), false},
		{"root array parent rejected", clockAt("r15@15151515", "body[0].token|jwt.exp"), false},
		{"root quoted key parent rejected", clockAt("r16@16161616", `body["a.b"].token|jwt.exp`), false},
		{"root quoted hash key parent rejected", clockAt("r17@17171717", `body["a#b"].token|jwt.exp`), false},
		{"nested quoted hash key parent rejected", clockAt("r18@18181818", `body.a["#"]|jwt.exp`), false},
		{"minted rule on JWT claim rejected", mintedAt("m1@aaaaaaaa", "body.token|jwt.jti"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.s.Check()
			if tc.ok && err != nil {
				t.Fatalf("Check(%+v) = %v; want nil", tc.s, err)
			}
			if !tc.ok && err == nil {
				t.Fatalf("Check(%+v) = nil; want error", tc.s)
			}
		})
	}

	// Multiple distinct JWT claims on the same leaf are allowed.
	expSrc := clockAt("exp@11111111", "body.token|jwt.exp")
	iatSrc := clockAt("iat@22222222", "body.token|jwt.iat")
	if err := CheckSources([]DeclaredSource{expSrc, iatSrc}); err != nil {
		t.Fatalf("CheckSources(distinct claims) = %v; want nil", err)
	}

	// Duplicate same claim is rejected.
	expDup := clockAt("exp2@33333333", "body.token|jwt.exp")
	if err := CheckSources([]DeclaredSource{expSrc, expDup}); err == nil {
		t.Fatal("CheckSources(duplicate claim) = nil; want error")
	}

	// Whole leaf + JWT claim on the same leaf is rejected in either order.
	wholeClock := clockAt("whole@44444444", "body.token")
	wholeMinted := mintedAt("wholem@55555555", "body.token")
	for _, pair := range [][]DeclaredSource{
		{wholeClock, expSrc},
		{expSrc, wholeClock},
		{wholeMinted, expSrc},
		{expSrc, wholeMinted},
	} {
		if err := CheckSources(pair); err == nil {
			t.Fatalf("CheckSources(%+v) = nil; want whole+claim conflict error", pair)
		}
	}
}
