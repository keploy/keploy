package models

import "testing"

func TestTokenFormCheckAndKeeps(t *testing.T) {
	valid := TokenForm{Prefix: "kepreq_", Length: 50, Charset: TokenCharsetBase64URL}
	if err := valid.Check(); err != nil {
		t.Fatalf("valid TokenForm.Check() = %v; want nil", err)
	}
	if !valid.Keeps("kepreq_UOaxmw8VCH6nUTz7W2XuDDQ-aB1cD2eF3gH4iJ5kL6m") {
		t.Fatal("valid TokenForm rejected a valid 50-char kepreq_ base64url token")
	}
	if !valid.Keeps("kepreq_HP2TvGuf2Yg8_altIbSU8YB7xY9zW8vU7tS6rQ5pO4n") {
		t.Fatal("valid TokenForm rejected a valid 50-char kepreq_ base64url token with '_'")
	}

	for _, tc := range []struct {
		name string
		val  string
	}{
		{"wrong prefix other_", "other__UOaxmw8VCH6nUTz7W2XuDDQ-aB1cD2eF3gH4iJ5kL6m"},
		{"wrong prefix kepusr_", "kepusr_UOaxmw8VCH6nUTz7W2XuDDQ-aB1cD2eF3gH4iJ5kL6m"},
		{"single char x", "x"},
		{"too short", "kepreq_UOaxmw8VCH6nUTz7W2XuDDQ-aB1cD2eF3gH4iJ5kL6"},
		{"too long", "kepreq_UOaxmw8VCH6nUTz7W2XuDDQ-aB1cD2eF3gH4iJ5kL6mZ"},
		{"standard base64 plus", "kepreq_UOaxmw8VCH6nUTz7W2XuDDQ+aB1cD2eF3gH4iJ5kL6m"},
		{"standard base64 slash", "kepreq_UOaxmw8VCH6nUTz7W2XuDDQ/aB1cD2eF3gH4iJ5kL6m"},
		{"padding equals", "kepreq_UOaxmw8VCH6nUTz7W2XuDDQ=aB1cD2eF3gH4iJ5kL6m"},
		{"space in tail", "kepreq_UOaxmw8VCH6nUTz7W2XuDDQ aB1cD2eF3gH4iJ5kL6m"},
		{"non-base64 dollar", "kepreq_UOaxmw8VCH6nUTz7W2XuDDQ$aB1cD2eF3gH4iJ5kL6m"},
	} {
		if valid.Keeps(tc.val) {
			t.Errorf("FALSE PASS: TokenForm.Keeps(%q) [%s] = true; want false", tc.val, tc.name)
		}
	}

	for _, tc := range []struct {
		name string
		form TokenForm
	}{
		{"empty prefix", TokenForm{Prefix: "", Length: 50, Charset: TokenCharsetBase64URL}},
		{"1-byte prefix", TokenForm{Prefix: "_", Length: 50, Charset: TokenCharsetBase64URL}},
		{"prefix without separator", TokenForm{Prefix: "kepreq", Length: 50, Charset: TokenCharsetBase64URL}},
		{"separator-only prefix", TokenForm{Prefix: "--", Length: 50, Charset: TokenCharsetBase64URL}},
		{"whitespace in prefix", TokenForm{Prefix: "kep req_", Length: 50, Charset: TokenCharsetBase64URL}},
		{"length leaves no tail", TokenForm{Prefix: "kepreq_", Length: 7, Charset: TokenCharsetBase64URL}},
		{"empty charset", TokenForm{Prefix: "kepreq_", Length: 50, Charset: ""}},
		{"unknown charset", TokenForm{Prefix: "kepreq_", Length: 50, Charset: "hex"}},
	} {
		if tc.form.Check() == nil {
			t.Errorf("invalid TokenForm [%s] passed Check()", tc.name)
		}
		if tc.form.Keeps("kepreq_UOaxmw8VCH6nUTz7W2XuDDQ-aB1cD2eF3gH4iJ5kL6m") {
			t.Errorf("invalid TokenForm [%s] returned Keeps=true; want fail closed", tc.name)
		}
	}

	// Clone and MergeVariables preserve TokenForm without sharing pointers.
	mv := MockVariables{
		"reqId": {
			Recorded:  "kepreq_UOaxmw8VCH6nUTz7W2XuDDQ-aB1cD2eF3gH4iJ5kL6m",
			Bind:      "body.id",
			TokenForm: &valid,
		},
	}
	cloned := mv.Clone()
	if cloned["reqId"].TokenForm == nil || *cloned["reqId"].TokenForm != valid {
		t.Fatalf("Clone() dropped TokenForm: %+v", cloned["reqId"].TokenForm)
	}
	cloned["reqId"].TokenForm.Prefix = "mutated_"
	if mv["reqId"].TokenForm.Prefix != "kepreq_" {
		t.Fatal("Clone() shared TokenForm pointer with original")
	}

	merged := MergeVariables(
		MockVariables{"reqId": {Recorded: mv["reqId"].Recorded, Use: []string{"body.ref"}}},
		mv,
	)
	if merged["reqId"].TokenForm == nil || *merged["reqId"].TokenForm != valid {
		t.Fatalf("MergeVariables() dropped TokenForm: %+v", merged["reqId"].TokenForm)
	}

	// MergeVariables must not carry TokenForm onto a different Bind place.
	diffBind := MergeVariables(
		MockVariables{"reqId": {Recorded: mv["reqId"].Recorded, Bind: "body.other"}},
		mv,
	)
	if diffBind["reqId"].TokenForm != nil {
		t.Fatalf("MergeVariables() copied TokenForm across mismatched Bind places: %+v", diffBind["reqId"].TokenForm)
	}
}
