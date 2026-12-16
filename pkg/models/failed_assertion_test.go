package models

import "testing"

// A failed assertion is named by its type, and a header assertion with its
// header; each assertion type checks the status, a header or the body, or
// none of them (noise, or a type keploy does not support).
func TestFailedAssertionNamesAndWhatEachTypeChecks(t *testing.T) {
	if got := (FailedAssertion{Type: HeaderEqual, Key: "X-Version"}).String(); got != "header_equal on header X-Version" {
		t.Errorf("String() = %q", got)
	}
	if got := (FailedAssertion{Type: StatusCodeIn}).String(); got != "status_code_in" {
		t.Errorf("String() = %q", got)
	}
	for _, c := range []struct {
		t                    AssertionType
		status, header, body bool
	}{
		{StatusCode, true, false, false},
		{StatusCodeClass, true, false, false},
		{StatusCodeIn, true, false, false},
		{HeaderEqual, false, true, false},
		{HeaderContains, false, true, false},
		{HeaderExists, false, true, false},
		{HeaderMatches, false, true, false},
		{JsonEqual, false, false, true},
		{JsonContains, false, false, true},
		{NoiseAssertion, false, false, false},
		{"custom_check", false, false, false},
	} {
		if c.t.ChecksStatus() != c.status || c.t.ChecksHeader() != c.header || c.t.ChecksBody() != c.body {
			t.Errorf("%s: ChecksStatus %v ChecksHeader %v ChecksBody %v, want %v %v %v",
				c.t, c.t.ChecksStatus(), c.t.ChecksHeader(), c.t.ChecksBody(), c.status, c.header, c.body)
		}
	}
}
