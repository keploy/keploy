package protobuf

import (
	"testing"
)

// Every scalar protoscope writes with no schema has its wire type.
func TestScalarKind(t *testing.T) {
	for _, r := range []struct{ rest, kind string }{
		{"7", kindVarint}, {"-7", kindVarint}, {"long-form:1 7", kindVarint},
		{"7i32", kindI32}, {"1.5i32", kindI32}, {"inf32", kindI32}, {"-inf32", kindI32},
		{"7i64", kindI64}, {"1.5  # 0x3ff8000000000000i64", kindI64}, {"0x7ff8000000000001i64", kindI64},
		{"inf64", kindI64}, {"-inf64", kindI64}, {"1.0e10", kindI64}, {"-0.0", kindI64},
		{"EGROUP", ""}, {"-", ""}, {"z", ""}, {"inf", ""}, {"nan", ""}, {"long-form:x 7", ""},
	} {
		kind, ok := scalarKind(r.rest)
		if kind != r.kind || ok != (r.kind != "") {
			t.Errorf("scalarKind(%q) = %q %v, want %q", r.rest, kind, ok, r.kind)
		}
	}
}

// sameLow32 compares only the low 32 bits a 32-bit field reads: a value
// that differs only above bit 31 reads as the same field value, and a
// negative value reads as its unsigned low-32 form.
func TestSameLow32(t *testing.T) {
	cases := []struct {
		a, b string
		want bool
	}{
		{"7", "7", true},
		{"1", "2", false},
		{"4294967297", "1", true},            // 2^32+1 and 1: same low 32 bits
		{"18446744073709551615", "-1", true}, // max uint64 and -1
		{"-1", "4294967295", true},           // sign-extended -1 reads as 0xFFFFFFFF
		{"long-form:2 5", "5", true},
		{"4294967296", "1", false},
		{"x", "1", false},
	}
	for _, c := range cases {
		if got := sameLow32(c.a, c.b); got != c.want {
			t.Errorf("sameLow32(%q, %q) = %v, want %v", c.a, c.b, got, c.want)
		}
	}
}
