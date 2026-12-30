package models

import "strings"

const (
	// PIIMetadataKey is written by enterprise/pkg/secret/pii.go on every mock
	// recorded while record.piiMasking.enabled is true ("v1:<hmac>").
	// Secret redaction (tokens, passwords) never writes this key.
	PIIMetadataKey = "keployPII"

	// PIIFieldsMetadataKey is written by enterprise/pkg/secret/pii.go only on
	// mocks where at least one personal-data value was actually masked
	// (comma-separated field paths; deleted when zero values changed).
	// Secret redaction (tokens, passwords) never writes this key.
	PIIFieldsMetadataKey = "keployPIIFields"

	// PIIMaskedStrictNotice is emitted once per test-set report when a test in
	// the set was served a dependency answer carrying masked personal-data
	// values; exact matching stays armed with bounded fake matching.
	PIIMaskedStrictNotice = "masked dependency answer served; exact matching kept armed with bounded fake matching"
)

// MockMadeWithPIIMasking reports whether m was recorded with PII masking
// enabled. Secret-redacted mocks without PII masking return
// false.
func MockMadeWithPIIMasking(m *Mock) bool {
	if m == nil || len(m.Spec.Metadata) == 0 {
		return false
	}
	v := strings.TrimSpace(m.Spec.Metadata[PIIMetadataKey])
	if strings.HasPrefix(v, "v1:") && len(strings.TrimSpace(v[len("v1:"):])) > 0 {
		return true
	}
	return MockHasPIIMaskedValues(m)
}

// MockHasPIIMaskedValues reports whether m carries personal-data values that
// were actually rewritten by PII masking.
//
// An unmasked recording from a PII-masked run (keployPII without
// keployPIIFields) returns false, and recordings with only redacted secrets
// (tokens, passwords) return false: neither alters app-steering personal data.
func MockHasPIIMaskedValues(m *Mock) bool {
	if m == nil || len(m.Spec.Metadata) == 0 {
		return false
	}
	raw := m.Spec.Metadata[PIIFieldsMetadataKey]
	if strings.TrimSpace(raw) == "" {
		return false
	}
	for _, field := range strings.Split(raw, ",") {
		if strings.TrimSpace(field) != "" {
			return true
		}
	}
	return false
}
