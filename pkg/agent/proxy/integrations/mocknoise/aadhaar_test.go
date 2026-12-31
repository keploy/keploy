package mocknoise

import (
	"testing"

	"go.keploy.io/server/v3/pkg/models"
)

// TestBareKindCompoundAllKinds_ClearSiblingsNotMasked verifies that a bare PII
// kind label only masks compound field names whose trailing word is a PII noun
// of that kind (user_<noun>, <noun>_number, <noun>_no), leaving clear sibling
// metadata/ID fields (<noun>_id, <noun>_txn_id, <noun>_verified_at,
// <noun>_updated_at) unmasked across all kinds, including through EvalPlace.
func TestBareKindCompoundAllKinds_ClearSiblingsNotMasked(t *testing.T) {
	newMock := func(meta string) *models.Mock {
		return &models.Mock{
			Kind: models.GENERIC,
			Spec: models.MockSpec{
				Metadata: map[string]string{
					"keployPII":       "v1:test",
					"keployPIIFields": meta,
				},
			},
		}
	}

	clearSiblings := []struct {
		name string
		meta string
		path string
		rec  string
		live string
	}{
		// Aadhaar / Aadhar 12-digit clear sibling IDs and timestamps (RED on 44834710).
		{"aadhaar_txn_id", "aadhaar: generic", "body.aadhaar_txn_id", "412345678901", "412345678902"},
		{"aadhaar_id", "aadhaar: generic", "body.aadhaar_id", "412345678901", "412345678902"},
		{"aadhaar_verified_at", "aadhaar: generic", "body.aadhaar_verified_at", "173555280001", "173555280002"},
		{"aadhaar_updated_at", "aadhaar: generic", "body.aadhaar_updated_at", "173555280001", "173555280002"},
		{"aadhar_txn_id", "aadhar: generic", "body.aadhar_txn_id", "412345678901", "412345678902"},
		{"aadhar_id", "aadhar: generic", "body.aadhar_id", "412345678901", "412345678902"},

		// Phone 8..15 digit clear sibling IDs and Unix timestamps (RED on 44834710).
		{"phone_id", "phone: generic", "body.phone_id", "1234567890", "1234567891"},
		{"phone_txn_id", "phone: generic", "body.phone_txn_id", "9876543210", "9876543211"},
		{"phone_verified_at_unix", "phone: generic", "body.phone_verified_at", "1735552800", "1735552801"},
		{"phone_updated_at_unix", "phone: generic", "body.phone_updated_at", "1735552800", "1735552801"},

		// Card 12..19 digit non-Luhn clear sibling IDs and ms timestamps (RED on 44834710).
		{"card_txn_id", "card: generic", "body.card_txn_id", "1000200030004000", "1000200030004001"},
		{"card_id", "card: generic", "body.card_id", "100020003000", "100020003001"},
		{"card_verified_at_ms", "card: generic", "body.card_verified_at", "1735552800000", "1735552800001"},
		{"card_updated_at_ms", "card: generic", "body.card_updated_at", "1735552800000", "1735552800001"},

		// SSN 9-digit clear sibling IDs (RED on 44834710).
		{"ssn_id", "ssn: generic", "body.ssn_id", "123456789", "123456790"},
		{"ssn_txn_id", "ssn: generic", "body.ssn_txn_id", "987654321", "987654322"},

		// PAN and UPI clear sibling IDs (RED on 44834710).
		{"pan_txn_id", "pan: generic", "body.pan_txn_id", "ABCDE1234F", "ABCDE1234G"},
		{"upi_txn_id", "upi: generic", "body.upi_txn_id", "alice@okaxis", "bob@okaxis"},

		// DOB / Passport / Email / IP / IBAN clear sibling controls.
		{"dob_verified_at", "dob: generic", "body.dob_verified_at", "2026-12-30T10:00:00Z", "2026-12-30T11:00:00Z"},
		{"dob_updated_at", "dob: generic", "body.dob_updated_at", "2026-12-30", "2026-12-31"},
		{"passport_id", "passport: generic", "body.passport_id", "100234", "100235"},
		{"passport_txn_id", "passport: generic", "body.passport_txn_id", "A1234567", "A1234568"},
		{"email_id", "email: generic", "body.email_id", "email_ref_1001", "email_ref_1002"},
		{"email_verified_at", "email: generic", "body.email_verified_at", "1735552800", "1735552801"},
		{"ip_id", "ip: generic", "body.ip_id", "ip_ref_1001", "ip_ref_1002"},
		{"ip_updated_at", "ip: generic", "body.ip_updated_at", "1735552800", "1735552801"},
		{"iban_id", "iban: generic", "body.iban_id", "iban_ref_1001", "iban_ref_1002"},
		{"iban_txn_id", "iban: generic", "body.iban_txn_id", "iban_txn_1001", "iban_txn_1002"},
	}

	for _, tc := range clearSiblings {
		t.Run("clear_"+tc.name, func(t *testing.T) {
			m := newMock(tc.meta)
			rpm := NewRequestPlaceMatcher(m)
			if rpm.IsPlaceMasked(tc.path, tc.rec) {
				t.Errorf("IsPlaceMasked(%q, %q) with meta %q = true, want false", tc.path, tc.rec, tc.meta)
			}
			mm := NewMaskedValueMatcher(m)
			if mm.IsFieldListed(tc.path, tc.rec) {
				t.Errorf("IsFieldListed(%q, %q) with meta %q = true, want false", tc.path, tc.rec, tc.meta)
			}
			ev := rpm.EvalPlace(tc.path, tc.rec, tc.live)
			if ev.Verdict == PlaceMasked {
				t.Errorf("EvalPlace(%q, %q, %q) with meta %q = PlaceMasked (kind=%q), want clear (not PlaceMasked)", tc.path, tc.rec, tc.live, tc.meta, ev.Kind)
			}
		})
	}

	maskedControls := []struct {
		name string
		meta string
		path string
		rec  string
		live string
	}{
		{"user_aadhaar", "aadhaar: generic", "body.user_aadhaar", "412345678901", "412345678902"},
		{"user_aadhar", "aadhar: generic", "body.user_aadhar", "412345678901", "412345678902"},
		{"user_aadhaar_no", "aadhaar: generic", "body.user_aadhaar_no", "412345678901", "412345678902"},
		{"user_phone", "phone: generic", "body.user_phone", "1234567890", "1234567891"},
		{"user_phone_number", "phone: generic", "body.user_phone_number", "1234567890", "1234567891"},
		{"user_card", "card: generic", "body.user_card", "1000200030004000", "1000200030004001"},
		{"user_card_number", "card: generic", "body.user_card_number", "1000200030004000", "1000200030004001"},
		{"user_ssn", "ssn: generic", "body.user_ssn", "123456789", "123456790"},
		{"user_passport", "passport: generic", "body.user_passport", "A1234567", "A1234568"},
		{"user_passport_no", "passport: generic", "body.user_passport_no", "A1234567", "A1234568"},
		{"user_dob", "dob: generic", "body.user_dob", "1990-01-01", "1991-02-02"},
		{"user_date_of_birth", "date_of_birth: generic", "body.user_date_of_birth", "1990-01-01", "1991-02-02"},
		{"user_pan", "pan: generic", "body.user_pan", "ABCDE1234F", "ABCDE1234G"},
		{"user_upi", "upi: generic", "body.user_upi", "alice@okaxis", "bob@okaxis"},
		{"user_email", "email: generic", "body.user_email", "alice@example.com", "bob@example.com"},
		{"user_ip", "ip: generic", "body.user_ip", "10.0.0.1", "10.0.0.2"},
		{"user_iban", "iban: generic", "body.user_iban", "DE89370400440532013000", "DE89370400440532013001"},
	}

	for _, tc := range maskedControls {
		t.Run("masked_"+tc.name, func(t *testing.T) {
			m := newMock(tc.meta)
			rpm := NewRequestPlaceMatcher(m)
			if !rpm.IsPlaceMasked(tc.path, tc.rec) {
				t.Fatalf("IsPlaceMasked(%q, %q) with meta %q = false, want true", tc.path, tc.rec, tc.meta)
			}
			ev := rpm.EvalPlace(tc.path, tc.rec, tc.live)
			if ev.Verdict != PlaceMasked {
				t.Fatalf("EvalPlace(%q, %q, %q) with meta %q = %v, want PlaceMasked", tc.path, tc.rec, tc.live, tc.meta, ev.Verdict)
			}
		})
	}
}
