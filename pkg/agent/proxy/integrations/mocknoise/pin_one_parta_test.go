package mocknoise

import (
	"testing"

	"go.keploy.io/server/v3/pkg/models"
)

// TestPinOne_PartA_S1_ConcreteRootArrayIsolation verifies that concrete
// root-array PII entries (e.g. body[0][1], body[0].email, [0][1].email) never
// suffix-match unrelated named arrays or deeper nested arrays while keeping
// exact root-array matches, 1D root-array bare-leaf lookups, and named-path
// suffix matches intact.
func TestPinOne_PartA_S1_ConcreteRootArrayIsolation(t *testing.T) {
	rows := []struct {
		name     string
		meta     string
		path     string
		val      string
		wantMask bool
	}{
		// Breaking runs: concrete root-array entries must NOT leak into named arrays.
		{"body_0_id_vs_orders_0_id", "custom: body[0].id", "orders[0].id", "cust-A", false},
		{"body_0_1_vs_orders_0_1", "email: body[0][1]", "orders[0][1]", "cust-A", false},
		{"body_0_1_email_vs_orders_0_1_email", "email: body[0][1].email", "orders[0][1].email", "cust-A", false},
		{"bracket_0_1_email_vs_orders_0_1_email", "email: [0][1].email", "orders[0][1].email", "cust-A", false},
		{"body_0_email_vs_orders_0_email", "email: body[0].email", "orders[0].email", "cust-A", false},
		{"body_0_items_1_email_vs_other_0_items_1_email", "email: body[0].items[1].email", "other[0].items[1].email", "cust-A", false},
		{"bracket_0_email_vs_items_0_email", "email: [0].email", "items[0].email", "cust-A", false},
		{"bracket_0_1_vs_orders_0_1", "email: [0][1]", "orders[0][1]", "cust-A", false},

		// Breaking runs: concrete root-array entries must NOT leak into deeper dimensions.
		{"body_0_1_vs_body_0_0_1", "email: body[0][1]", "body[0][0][1]", "cust-A", false},
		{"body_0_1_email_vs_body_2_0_1_email", "email: body[0][1].email", "body[2][0][1].email", "cust-A", false},
		{"body_0_items_1_email_vs_body_9_0_items_1_email", "email: body[0].items[1].email", "body[9][0].items[1].email", "cust-A", false},

		// Controls: exact matches, 1D root-array bare leaf, wildcard, and named suffix stay intact.
		{"ctrl_body_0_1_self", "email: body[0][1]", "body[0][1]", "x", true},
		{"ctrl_body_0_email_bare_leaf", "email: body[0].email", "email", "x", true},
		{"ctrl_0_email_bare_leaf", "email: 0.email", "email", "x", true},
		{"ctrl_wildcard_vs_body_0_email", "email: [].email", "body[0].email", "x", true},
		{"ctrl_named_user_0_email_suffix", "email: user[0].email", "request.body.user[0].email", "x", true},
		{"ctrl_named_outer_user_0_email_suffix", "email: user[0].email", "outer.user[0].email", "x", true},
		{"ctrl_body_0_items_1_email_self", "email: body[0].items[1].email", "body[0].items[1].email", "x", true},
		{"ctrl_body_0_items_1_vs_body_1_items_1", "email: body[0].items[1].email", "body[1].items[1].email", "x", false},
	}

	for _, tc := range rows {
		t.Run(tc.name, func(t *testing.T) {
			m := &models.Mock{
				Kind: models.HTTP,
				Spec: models.MockSpec{
					Metadata: map[string]string{
						"keployPII":       "v1:test",
						"keployPIIFields": tc.meta,
					},
				},
			}
			rpm := NewRequestPlaceMatcher(m)
			if got := rpm.IsPlaceMasked(tc.path, tc.val); got != tc.wantMask {
				t.Fatalf("IsPlaceMasked(%q, %q) with meta %q = %v, want %v", tc.path, tc.val, tc.meta, got, tc.wantMask)
			}
			mm := NewMaskedValueMatcher(m)
			if got := mm.IsFieldListed(tc.path, tc.val); got != tc.wantMask {
				t.Fatalf("IsFieldListed(%q, %q) with meta %q = %v, want %v", tc.path, tc.val, tc.meta, got, tc.wantMask)
			}
		})
	}
}

// TestPinOne_PartA_S2_BareKindFiveKindsAndRedactionMarkers verifies that
// bare-kind compound PII matching recognizes pan, aadhaar, passport, dob, and
// upi compound values, repository redaction markers and partial masks, and
// trailing *_no exact leaves without leaking unrelated clear sibling fields.
func TestPinOne_PartA_S2_BareKindFiveKindsAndRedactionMarkers(t *testing.T) {
	rows := []struct {
		name     string
		meta     string
		path     string
		val      string
		wantMask bool
	}{
		// Five missing kinds in bareKindCompoundValueHasKindForm.
		{"pan_compound_value", "pan: mysql", "body.primary_pan", "ABCDE1234F", true},
		{"aadhaar_compound_12_digits", "aadhaar: mysql", "body.user_aadhaar", "234567890123", true},
		{"aadhaar_compound_spaced", "aadhaar: mysql", "body.user_aadhaar", "2345 6789 0123", true},
		{"aadhar_compound_dashed", "aadhar: mysql", "body.user_aadhar", "2345-6789-0123", true},
		{"passport_compound_alnum", "passport: mysql", "body.holder_passport", "A1234567", true},
		{"dob_compound_iso_date", "dob: mysql", "body.customer_dob", "1990-01-01", true},
		{"dob_compound_slash_date", "date_of_birth: mysql", "body.customer_birth_date", "01/15/1985", true},
		{"upi_compound_handle", "upi: mysql", "body.payer_upi", "alice@upi", true},
		{"vpa_compound_handle", "vpa: mysql", "body.payer_vpa", "user.name@okhdfcbank", true},

		// Repo redaction markers and partial masks.
		{"phone_stars_redacted", "phone: mysql", "body.work_phone", "***REDACTED***", true},
		{"phone_partial_mask", "phone: mysql", "body.work_phone", "***-***-1234", true},
		{"card_partial_mask", "card: mysql", "body.billing_card", "****-****-****-4242", true},
		{"ssn_partial_mask", "ssn: mysql", "body.tax_ssn", "***-**-6789", true},
		{"email_keploy_redacted", "email: mysql", "body.user_email", "KEPLOY_REDACTED", true},

		// Trailing *_no exact leaves with redaction markers.
		{"card_no_redacted", "card: mysql", "body.billing_card_no", "REDACTED", true},
		{"mobile_no_redacted", "phone: mysql", "body.work_mobile_no", "REDACTED", true},
		{"aadhaar_no_redacted", "aadhaar: mysql", "body.user_aadhaar_no", "REDACTED", true},
		{"passport_no_redacted", "passport: mysql", "body.holder_passport_no", "REDACTED", true},
		{"pan_no_redacted", "pan: mysql", "body.primary_pan_no", "REDACTED", true},
		{"passport_no_compound_val", "passport: mysql", "body.holder_passport_no", "A1234567", true},
		{"date_of_birth_compound_val", "dob: mysql", "body.customer_date_of_birth", "1990-01-01T00:00:00Z", true},

		// Negative controls: clear sibling metadata fields must stay UNMASKED.
		{"clear_pan_verified", "pan: mysql", "body.pan_verified", "true", false},
		{"clear_pan_status", "pan: mysql", "body.pan_status", "active", false},
		{"clear_aadhaar_verified", "aadhaar: mysql", "body.aadhaar_verified", "true", false},
		{"clear_passport_country", "passport: mysql", "body.passport_country", "IN", false},
		{"clear_passport_status", "passport: mysql", "body.passport_status", "valid", false},
		{"clear_passport_id_numeric", "passport: mysql", "body.passport_id", "100234", false},
		{"clear_passport_expiry_numeric", "passport: mysql", "body.passport_expiry", "20301231", false},
		{"clear_passport_version_numeric", "passport: mysql", "body.passport_version", "202601", false},
		{"clear_dob_verified", "dob: mysql", "body.dob_verified", "true", false},
		{"clear_dob_verified_at_ts", "dob: mysql", "body.dob_verified_at", "2026-12-30T10:00:00Z", false},
		{"clear_dob_updated_at_date", "dob: mysql", "body.dob_updated_at", "2026-12-30", false},
		{"clear_dob_created_at_ts", "dob: mysql", "body.dob_created_at", "2026-12-30T08:15:00Z", false},
		{"clear_date_of_birth_verified_at_ts", "dob: mysql", "body.date_of_birth_verified_at", "2026-12-30T10:00:00Z", false},
		{"clear_birth_date_updated_at_date", "date_of_birth: mysql", "body.birth_date_updated_at", "2026-12-30", false},
		{"clear_upi_enabled", "upi: mysql", "body.upi_enabled", "true", false},
		{"clear_phone_verified_redacted", "phone: mysql", "body.phone_verified", "REDACTED", false},
		{"clear_card_brand_keploy_redacted", "card: mysql", "body.card_brand", "KEPLOY_REDACTED", false},
		{"clear_card_id_cust_val", "card: mysql", "body.card_id", "cust-1234", false},
		{"clear_work_phone_cust_val", "phone: mysql", "body.work_phone", "cust-1234", false},
	}

	for _, tc := range rows {
		t.Run(tc.name, func(t *testing.T) {
			m := &models.Mock{
				Kind: models.MySQL,
				Spec: models.MockSpec{
					Metadata: map[string]string{
						"keployPII":       "v1:test",
						"keployPIIFields": tc.meta,
					},
				},
			}
			rpm := NewRequestPlaceMatcher(m)
			if got := rpm.IsPlaceMasked(tc.path, tc.val); got != tc.wantMask {
				t.Fatalf("IsPlaceMasked(%q, %q) with meta %q = %v, want %v", tc.path, tc.val, tc.meta, got, tc.wantMask)
			}
			mm := NewMaskedValueMatcher(m)
			if got := mm.IsFieldListed(tc.path, tc.val); got != tc.wantMask {
				t.Fatalf("IsFieldListed(%q, %q) with meta %q = %v, want %v", tc.path, tc.val, tc.meta, got, tc.wantMask)
			}
		})
	}

	t.Run("eval_place_clear_dob_and_passport_siblings_not_masked", func(t *testing.T) {
		evalRows := []struct {
			name string
			meta string
			path string
			rec  string
			live string
		}{
			{"dob_verified_at_diff", "dob: mysql", "body.dob_verified_at", "2026-12-30T10:00:00Z", "2026-12-30T11:30:00Z"},
			{"dob_updated_at_diff", "dob: mysql", "body.dob_updated_at", "2026-12-30", "2027-01-15"},
			{"passport_id_diff", "passport: mysql", "body.passport_id", "100234", "100235"},
			{"passport_expiry_diff", "passport: mysql", "body.passport_expiry", "20301231", "20310115"},
		}
		for _, tc := range evalRows {
			t.Run(tc.name, func(t *testing.T) {
				m := &models.Mock{
					Kind: models.MySQL,
					Spec: models.MockSpec{
						Metadata: map[string]string{
							"keployPII":       "v1:test",
							"keployPIIFields": tc.meta,
						},
					},
				}
				ev := NewRequestPlaceMatcher(m).EvalPlace(tc.path, tc.rec, tc.live)
				if ev.Verdict == PlaceMasked {
					t.Fatalf("EvalPlace(%q, %q, %q) with meta %q = PlaceMasked (kind=%q), want clear (not PlaceMasked)", tc.path, tc.rec, tc.live, tc.meta, ev.Kind)
				}
			})
		}
	})
}

// TestPinOne_PartA_AllKinds_LastWordRequired_1823 verifies that for EVERY bare
// PII kind, compound field names require the trailing word to be a PII noun of
// that kind: <noun>_id, <noun>_txn_id, <noun>_verified_at, and
// <noun>_updated_at stay clear (including through EvalPlace), while
// user_<noun>, <noun>_number (where a noun), and Step 2 self-proving values on
// any name stay masked.
func TestPinOne_PartA_AllKinds_LastWordRequired_1823(t *testing.T) {
	type kindSpec struct {
		kind       string
		noun       string
		sampleRec  string
		sampleLive string
		clearRec   string
		clearLive  string
		hasNumber  bool
		skipBareID bool // upi_id is itself an exact UPI address noun
	}

	kinds := []kindSpec{
		{kind: "email", noun: "email", sampleRec: "alice@example.com", sampleLive: "bob@example.com", clearRec: "em-12345678", clearLive: "em-87654321"},
		{kind: "phone", noun: "phone", sampleRec: "9876543210", sampleLive: "9876543211", clearRec: "1735560000", clearLive: "1735560999", hasNumber: true},
		{kind: "mobile", noun: "mobile", sampleRec: "9876543210", sampleLive: "9876543211", clearRec: "1735560000", clearLive: "1735560999", hasNumber: true},
		{kind: "ssn", noun: "ssn", sampleRec: "123456789", sampleLive: "987654321", clearRec: "173556000", clearLive: "173556001", hasNumber: true},
		{kind: "card", noun: "card", sampleRec: "4111111111111111", sampleLive: "4222222222222222", clearRec: "1735560000000", clearLive: "1735560000999", hasNumber: true},
		{kind: "ip", noun: "ip", sampleRec: "192.0.2.15", sampleLive: "198.51.100.7", clearRec: "ip-12345678", clearLive: "ip-87654321"},
		{kind: "iban", noun: "iban", sampleRec: "DE89370400440532013000", sampleLive: "GB29NWBK60161331926819", clearRec: "ib-12345678", clearLive: "ib-87654321"},
		{kind: "pan", noun: "pan", sampleRec: "ABCDE1234F", sampleLive: "FGHIJ5678K", clearRec: "ABCDE1234F", clearLive: "FGHIJ5678K", hasNumber: true},
		{kind: "aadhaar", noun: "aadhaar", sampleRec: "412345678901", sampleLive: "412345678902", clearRec: "412345678901", clearLive: "412345678902", hasNumber: true},
		{kind: "aadhar", noun: "aadhar", sampleRec: "412345678901", sampleLive: "412345678902", clearRec: "412345678901", clearLive: "412345678902", hasNumber: true},
		{kind: "passport", noun: "passport", sampleRec: "A1234567", sampleLive: "B7654321", clearRec: "100234", clearLive: "100235", hasNumber: true},
		{kind: "dob", noun: "dob", sampleRec: "1990-01-01", sampleLive: "1991-02-02", clearRec: "2026-12-30T10:00:00Z", clearLive: "2026-12-30T11:30:00Z"},
		{kind: "date_of_birth", noun: "date_of_birth", sampleRec: "1990-01-01", sampleLive: "1991-02-02", clearRec: "2026-12-30T10:00:00Z", clearLive: "2026-12-30T11:30:00Z"},
		{kind: "upi", noun: "upi", sampleRec: "alice@upi", sampleLive: "bob@upi", clearRec: "alice@upi", clearLive: "bob@upi", skipBareID: true},
		{kind: "vpa", noun: "vpa", sampleRec: "alice@okhdfcbank", sampleLive: "bob@okhdfcbank", clearRec: "alice@okhdfcbank", clearLive: "bob@okhdfcbank"},
	}

	makeMock := func(kind string) *models.Mock {
		return &models.Mock{
			Kind: models.GENERIC,
			Spec: models.MockSpec{
				Metadata: map[string]string{
					"keployPII":       "v1:test",
					"keployPIIFields": kind + ": generic",
				},
			},
		}
	}

	for _, ks := range kinds {
		t.Run(ks.kind, func(t *testing.T) {
			m := makeMock(ks.kind)
			rpm := NewRequestPlaceMatcher(m)
			mm := NewMaskedValueMatcher(m)

			// Prefix-word clear sibling metadata must stay UNMASKED across IsPlaceMasked, IsFieldListed, and EvalPlace.
			clearSuffixes := []string{"_id", "_txn_id", "_verified_at", "_updated_at"}
			for _, suf := range clearSuffixes {
				if suf == "_id" && ks.skipBareID {
					continue
				}
				path := "body." + ks.noun + suf
				t.Run("clear_"+ks.noun+suf, func(t *testing.T) {
					if got := rpm.IsPlaceMasked(path, ks.clearRec); got {
						t.Fatalf("IsPlaceMasked(%q, %q) = true, want false", path, ks.clearRec)
					}
					if got := mm.IsFieldListed(path, ks.clearRec); got {
						t.Fatalf("IsFieldListed(%q, %q) = true, want false", path, ks.clearRec)
					}
					if ev := rpm.EvalPlace(path, ks.clearRec, ks.clearLive); ev.Verdict == PlaceMasked {
						t.Fatalf("EvalPlace(%q, %q, %q) = PlaceMasked (kind=%q), want clear", path, ks.clearRec, ks.clearLive, ev.Kind)
					}
				})
			}

			// Trailing-noun compound leaf user_<noun> must be MASKED.
			userPath := "body.user_" + ks.noun
			t.Run("masked_user_"+ks.noun, func(t *testing.T) {
				if got := rpm.IsPlaceMasked(userPath, ks.sampleRec); !got {
					t.Fatalf("IsPlaceMasked(%q, %q) = false, want true", userPath, ks.sampleRec)
				}
				if got := mm.IsFieldListed(userPath, ks.sampleRec); !got {
					t.Fatalf("IsFieldListed(%q, %q) = false, want true", userPath, ks.sampleRec)
				}
				if ev := rpm.EvalPlace(userPath, ks.sampleRec, ks.sampleLive); ev.Verdict != PlaceMasked {
					t.Fatalf("EvalPlace(%q, %q, %q) verdict=%v, want PlaceMasked", userPath, ks.sampleRec, ks.sampleLive, ev.Verdict)
				}
			})

			// <noun>_number and user_<noun>_number where that is a noun must be MASKED.
			if ks.hasNumber {
				for _, p := range []string{"body." + ks.noun + "_number", "body.user_" + ks.noun + "_number"} {
					t.Run("masked_"+p, func(t *testing.T) {
						if got := rpm.IsPlaceMasked(p, ks.sampleRec); !got {
							t.Fatalf("IsPlaceMasked(%q, %q) = false, want true", p, ks.sampleRec)
						}
						if got := mm.IsFieldListed(p, ks.sampleRec); !got {
							t.Fatalf("IsFieldListed(%q, %q) = false, want true", p, ks.sampleRec)
						}
						if ev := rpm.EvalPlace(p, ks.sampleRec, ks.sampleLive); ev.Verdict != PlaceMasked {
							t.Fatalf("EvalPlace(%q, %q, %q) verdict=%v, want PlaceMasked", p, ks.sampleRec, ks.sampleLive, ev.Verdict)
						}
					})
				}
			}
		})
	}

	// Step 2 self-proving values stay masked on ANY field name (including noun-in-front names).
	t.Run("step2_self_proving_values_on_any_name", func(t *testing.T) {
		selfProving := []struct {
			name string
			kind string
			path string
			val  string
		}{
			{"email_primary", "email", "body.email_primary", "alice@example.com"},
			{"phone_primary_formatted", "phone", "body.phone_primary", "+1-555-0100"},
			{"ip_primary", "ip", "body.ip_primary", "192.0.2.15"},
			{"iban_primary", "iban", "body.iban_primary", "DE89370400440532013000"},
			{"card_primary_formatted", "card", "body.card_primary", "4111-1111-1111-1111"},
			{"ssn_primary_formatted", "ssn", "body.ssn_primary", "123-45-6789"},
		}
		for _, tc := range selfProving {
			t.Run(tc.name, func(t *testing.T) {
				m := makeMock(tc.kind)
				if !NewRequestPlaceMatcher(m).IsPlaceMasked(tc.path, tc.val) {
					t.Fatalf("IsPlaceMasked(%q, %q) = false, want true (Step 2 self-proving)", tc.path, tc.val)
				}
			})
		}
	})
}

// TestPinOne_PartA_R4_KebabCasePIINouns_S1 verifies that kebab-case PII header
// and field leaves (e.g. header.x-phone-number, card-number, ssn-number,
// aadhaar-number, upi-id, date-of-birth, pan-number, passport-number,
// email-address, ip-address) resolve to PlaceMasked under bare-kind metadata
// while kebab-case noun-in-front clear siblings (x-phone-id, aadhaar-txn-id,
// card-verified-at, email-template, ssn-issuer) remain PlaceDifferent.
func TestPinOne_PartA_R4_KebabCasePIINouns_S1(t *testing.T) {
	makeMock := func(kind string) *models.Mock {
		return &models.Mock{
			Kind: models.HTTP,
			Name: "kebab-" + kind,
			Spec: models.MockSpec{
				Metadata: map[string]string{
					PIIMetadataKey:       "v1:test",
					PIIFieldsMetadataKey: kind + ": http",
				},
			},
		}
	}

	maskedCases := []struct {
		name string
		kind string
		path string
		rec  string
		live string
	}{
		{"x_phone_number", "phone", "header.x-phone-number", "9876543210", "9123456780"},
		{"phone_number", "phone", "header.phone-number", "9876543210", "9123456780"},
		{"x_mobile_no", "phone", "header.x-mobile-no", "9876543210", "9123456780"},
		{"card_number", "card", "header.card-number", "4111111111111111", "4222222222222222"},
		{"x_card_no", "card", "header.x-card-no", "4111111111111111", "4222222222222222"},
		{"credit_card", "card", "header.x-credit-card", "4111111111111111", "4222222222222222"},
		{"ssn_number", "ssn", "header.ssn-number", "123456789", "987654321"},
		{"x_ssn_no", "ssn", "header.x-ssn-no", "123456789", "987654321"},
		{"social_security_number", "ssn", "header.social-security-number", "123456789", "987654321"},
		{"aadhaar_number", "aadhaar", "header.aadhaar-number", "234567890123", "987654321098"},
		{"x_aadhaar_no", "aadhaar", "header.x-aadhaar-no", "234567890123", "987654321098"},
		{"upi_id", "upi", "header.upi-id", "alice@okicici", "bob@okhdfcbank"},
		{"x_upi_id", "upi", "header.x-upi-id", "alice@okicici", "bob@okhdfcbank"},
		{"date_of_birth", "dob", "header.date-of-birth", "1990-05-14", "1991-06-15"},
		{"x_date_of_birth", "dob", "header.x-date-of-birth", "1990-05-14", "1991-06-15"},
		{"x_birth_date", "dob", "header.x-birth-date", "1990-05-14", "1991-06-15"},
		{"pan_number", "pan", "header.pan-number", "ABCDE1234F", "FGHIJ5678K"},
		{"passport_number", "passport", "header.passport-number", "P1234567", "P7654321"},
		{"email_address", "email", "header.x-email-address", "***REDACTED***", "alice@example.com"},
		{"ip_address", "ip", "header.x-ip-address", "***REDACTED***", "198.51.100.7"},
		{"custom_hyphen_kind", "tax-id", "header.x-tax-id", "***REDACTED***", "TX-222"},
	}

	for _, tc := range maskedCases {
		t.Run("masked/"+tc.name, func(t *testing.T) {
			m := makeMock(tc.kind)
			rpm := NewRequestPlaceMatcher(m)
			mm := NewMaskedValueMatcher(m)
			if !rpm.IsPlaceMasked(tc.path, tc.rec) {
				t.Fatalf("IsPlaceMasked(%q, %q) = false, want true", tc.path, tc.rec)
			}
			if !mm.IsFieldListed(tc.path, tc.rec) {
				t.Fatalf("IsFieldListed(%q, %q) = false, want true", tc.path, tc.rec)
			}
			if ev := rpm.EvalPlace(tc.path, tc.rec, tc.live); ev.Verdict != PlaceMasked {
				t.Fatalf("EvalPlace(%q, %q, %q) verdict=%v, want PlaceMasked", tc.path, tc.rec, tc.live, ev.Verdict)
			}
		})
	}

	clearCases := []struct {
		name string
		kind string
		path string
		rec  string
		live string
	}{
		{"x_phone_id", "phone", "header.x-phone-id", "cust-a", "cust-b"},
		{"aadhaar_txn_id", "aadhaar", "header.aadhaar-txn-id", "txn-a", "txn-b"},
		{"card_verified_at", "card", "header.card-verified-at", "2026-01-01", "2026-01-02"},
		{"email_template", "email", "header.email-template", "welcome", "reset"},
		{"ssn_issuer", "ssn", "header.ssn-issuer", "ssa-west", "ssa-east"},
		{"upi_status", "upi", "header.upi-status", "active", "blocked"},
		{"dob_verified", "dob", "header.dob-verified", "yes", "no"},
	}

	for _, tc := range clearCases {
		t.Run("clear/"+tc.name, func(t *testing.T) {
			m := makeMock(tc.kind)
			rpm := NewRequestPlaceMatcher(m)
			mm := NewMaskedValueMatcher(m)
			if rpm.IsPlaceMasked(tc.path, tc.rec) {
				t.Fatalf("IsPlaceMasked(%q, %q) = true, want false", tc.path, tc.rec)
			}
			if mm.IsFieldListed(tc.path, tc.rec) {
				t.Fatalf("IsFieldListed(%q, %q) = true, want false", tc.path, tc.rec)
			}
			if ev := rpm.EvalPlace(tc.path, tc.rec, tc.live); ev.Verdict != PlaceDifferent {
				t.Fatalf("EvalPlace(%q, %q, %q) verdict=%v, want PlaceDifferent", tc.path, tc.rec, tc.live, ev.Verdict)
			}
		})
	}
}
