package models

// AssertionType defines a custom type for supported assertion keys.
type AssertionType string

const (
	NoiseAssertion  AssertionType = "noise"
	StatusCode      AssertionType = "status_code"
	StatusCodeClass AssertionType = "status_code_class"
	StatusCodeIn    AssertionType = "status_code_in"
	HeaderEqual     AssertionType = "header_equal"
	HeaderContains  AssertionType = "header_contains"
	HeaderExists    AssertionType = "header_exists"
	HeaderMatches   AssertionType = "header_matches"
	JsonEqual       AssertionType = "json_equal"
	JsonContains    AssertionType = "json_contains"
)

// ChecksStatus reports whether an assertion of type t checks the status code
// (status_code, status_code_class, status_code_in): AssertionMatch fails the
// status row when one fails.
func (t AssertionType) ChecksStatus() bool {
	return t == StatusCode || t == StatusCodeClass || t == StatusCodeIn
}

// ChecksHeader reports whether an assertion of type t checks a header
// (header_equal, header_contains, header_exists, header_matches):
// AssertionMatch writes no header row, so only FailedAssertions names one
// that failed.
func (t AssertionType) ChecksHeader() bool {
	return t == HeaderEqual || t == HeaderContains || t == HeaderExists || t == HeaderMatches
}

// ChecksBody reports whether an assertion of type t checks the body
// (json_equal, json_contains): AssertionMatch fails the body row only when
// one of these fails.
func (t AssertionType) ChecksBody() bool {
	return t == JsonEqual || t == JsonContains
}
