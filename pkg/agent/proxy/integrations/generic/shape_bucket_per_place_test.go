package generic

import (
	"encoding/base64"
	"encoding/binary"
	"testing"
	"time"
	"unicode/utf16"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mocknoise"
	"go.keploy.io/server/v3/pkg/models"
)

func mkPerPlaceTDSBatchMock(name, sql string, meta map[string]string, noise []string) *models.Mock {
	u16 := utf16.Encode([]rune(sql))
	body := make([]byte, 4+len(u16)*2)
	binary.LittleEndian.PutUint32(body[:4], 4)
	for i, c := range u16 {
		binary.LittleEndian.PutUint16(body[4+i*2:], c)
	}
	pkt := make([]byte, 8+len(body))
	pkt[0] = 0x01
	pkt[1] = 0x01
	binary.BigEndian.PutUint16(pkt[2:4], uint16(len(pkt)))
	copy(pkt[8:], body)
	now := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	return &models.Mock{
		Version: models.GetVersion(),
		Name:    name,
		Kind:    models.GENERIC,
		Noise:   noise,
		Spec: models.MockSpec{
			ReqTimestampMock: now,
			ResTimestampMock: now.Add(time.Millisecond),
			Metadata:         meta,
			GenericRequests: []models.Payload{{
				Origin:  models.FromClient,
				Message: []models.OutputBinary{{Type: "binary", Data: base64.StdEncoding.EncodeToString(pkt)}},
			}},
			GenericResponses: []models.Payload{{
				Origin:  models.FromServer,
				Message: []models.OutputBinary{{Type: "utf-8", Data: "ok"}},
			}},
		},
	}
}

func mkPerPlaceGenericJSONMock(name, body string, meta map[string]string, noise []string) *models.Mock {
	now := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	return &models.Mock{
		Version: models.GetVersion(),
		Name:    name,
		Kind:    models.GENERIC,
		Noise:   noise,
		Spec: models.MockSpec{
			ReqTimestampMock: now,
			ResTimestampMock: now.Add(time.Millisecond),
			Metadata:         meta,
			GenericRequests: []models.Payload{{
				Origin:  models.FromClient,
				Message: []models.OutputBinary{{Type: models.String, Data: body}},
			}},
			GenericResponses: []models.Payload{{
				Origin:  models.FromServer,
				Message: []models.OutputBinary{{Type: models.String, Data: "ok"}},
			}},
		},
	}
}

// TestGenericAndTDS_PerPlaceMaskedExtractor_OnlyMaskedSlotUnsafe verifies
// per-place masking for both Generic and SQL Server (TDS): only masked
// slots become ShapeBucketSlotUnsafe while clear sibling IDs remain indexed,
// truncated/blanked/bare-envelope/redaction+PII/positional masks fail closed
// to Undecided=true, and answer-only keployPIIFields keep clear request slots
// indexed and Marked=false in BodyKey.
func TestGenericAndTDS_PerPlaceMaskedExtractor_OnlyMaskedSlotUnsafe(t *testing.T) {
	t.Run("generic_json_only_email_unsafe_customer_stays_clear", func(t *testing.T) {
		m := mkPerPlaceGenericJSONMock(
			"gen-json-masked",
			`{"customer":"cust-1042","email":"fake-1042@shop.test"}`,
			map[string]string{
				mocknoise.PIIMetadataKey:    "v1:test",
				models.PIIFieldsMetadataKey: "email: generic.email",
			},
			[]string{"fake-1042@shop.test"},
		)
		ext := ExtractGenericShapeBucketMock(m, "")
		if ext.Undecided {
			t.Fatalf("expected Undecided=false for per-place masked JSON, got Undecided=true")
		}
		var sawClearCust, sawUnsafeEmail bool
		for _, sl := range ext.Slots {
			switch sl.FieldName {
			case "customer":
				if sl.Class == integrations.ShapeBucketSlotUnsafe || sl.Value != "cust-1042" {
					t.Fatalf("clear sibling customer must stay indexed, got %+v", sl)
				}
				sawClearCust = true
			case "email":
				if sl.Class != integrations.ShapeBucketSlotUnsafe || sl.Value != "" {
					t.Fatalf("masked email must become Unsafe with empty value, got %+v", sl)
				}
				sawUnsafeEmail = true
			}
		}
		if !sawClearCust || !sawUnsafeEmail {
			t.Fatalf("missing expected slots: sawClearCust=%v sawUnsafeEmail=%v slots=%+v", sawClearCust, sawUnsafeEmail, ext.Slots)
		}
	})

	t.Run("tds_sqlbatch_only_email_unsafe_customer_stays_clear", func(t *testing.T) {
		m := mkPerPlaceTDSBatchMock(
			"tds-masked-1",
			"SELECT id, name FROM users WHERE customer_id = 'cust-7788' AND email = 'fake-7788@shop.test'",
			map[string]string{
				mocknoise.PIIMetadataKey:    "v1:test",
				models.PIIFieldsMetadataKey: "email: tds.email",
			},
			[]string{"fake-7788@shop.test"},
		)
		ext := ExtractGenericShapeBucketMock(m, "")
		if ext.Undecided {
			t.Fatalf("expected Undecided=false for per-place masked TDS SQLBatch, got Undecided=true")
		}
		var sawClearCust, sawUnsafeEmail bool
		for _, sl := range ext.Slots {
			if sl.Value == "cust-7788" && sl.Class != integrations.ShapeBucketSlotUnsafe {
				sawClearCust = true
			}
			if sl.Class == integrations.ShapeBucketSlotUnsafe {
				sawUnsafeEmail = true
			}
		}
		if !sawClearCust || !sawUnsafeEmail {
			t.Fatalf("TDS per-place mask mismatch: sawClearCust=%v sawUnsafeEmail=%v slots=%+v", sawClearCust, sawUnsafeEmail, ext.Slots)
		}
	})

	t.Run("truncated_blanked_bare_envelope_and_redaction_pii_fail_closed", func(t *testing.T) {
		cases := []struct {
			name  string
			body  string
			meta  map[string]string
			noise []string
		}{
			{
				name: "truncated",
				body: `{"customer":"cust-1","email":"fake@shop.test"}`,
				meta: map[string]string{
					mocknoise.PIIMetadataKey:    "v1:test",
					models.PIIFieldsMetadataKey: "email: generic.email and more",
				},
			},
			{
				name: "unicode_ellipsis_truncated",
				body: `{"customer":"cust-1","email":"fake@shop.test"}`,
				meta: map[string]string{
					mocknoise.PIIMetadataKey:    "v1:test",
					models.PIIFieldsMetadataKey: "email: user.\u2026",
				},
			},
			{
				name: "generic_a_field_placeholder",
				body: `{"customer":"cust-1","email":"fake@shop.test"}`,
				meta: map[string]string{
					mocknoise.PIIMetadataKey:    "v1:test",
					models.PIIFieldsMetadataKey: "email: a field",
				},
			},
			{
				name: "bare_response_envelope_untyped",
				body: `{"customer":"cust-1","full_name":"Jane Doe"}`,
				meta: map[string]string{
					mocknoise.PIIMetadataKey:    "v1:test",
					models.PIIFieldsMetadataKey: "name: response",
				},
			},
			{
				name: "protocol_response_envelope_untyped",
				body: `{"customer":"cust-1","full_name":"Jane Doe"}`,
				meta: map[string]string{
					mocknoise.PIIMetadataKey:    "v1:test",
					models.PIIFieldsMetadataKey: "name: generic.response",
				},
			},
			{
				name: "blanked",
				body: `{"customer":"cust-1"}`,
				meta: map[string]string{
					mocknoise.PIIMetadataKey: mocknoise.PIIBlankedStamp,
				},
			},
			{
				name: "bare_kind_only",
				body: `{"customer":"cust-1","email":"fake@shop.test"}`,
				meta: map[string]string{
					mocknoise.PIIMetadataKey:    "v1:test",
					models.PIIFieldsMetadataKey: "email",
				},
			},
			{
				name: "bare_protocol_untyped_kind",
				body: `{"customer":"cust-1","full_name":"Jane Doe"}`,
				meta: map[string]string{
					mocknoise.PIIMetadataKey:    "v1:test",
					models.PIIFieldsMetadataKey: "name: generic",
				},
			},
			{
				name: "bare_request_body_untyped_kind",
				body: `{"customer":"cust-1","note":"secret-note"}`,
				meta: map[string]string{
					mocknoise.PIIMetadataKey:    "v1:test",
					models.PIIFieldsMetadataKey: "custom: request.body",
				},
			},
			{
				name: "redaction_plus_pii_only_noise",
				body: `{"customer":"cust-1","email":"fake@shop.test","api_key":"secret-fake"}`,
				meta: map[string]string{
					mocknoise.RedactionMetadataKey: "v1",
					mocknoise.PIIMetadataKey:       "v1:test",
					models.PIIFieldsMetadataKey:    "email: generic.email",
				},
				noise: []string{"^fake@shop\\.test$"},
			},
			{
				name: "positional_text_without_noise",
				body: "LOOKUP cust-1 fake-name-xyz\n",
				meta: map[string]string{
					mocknoise.PIIMetadataKey:    "v1:test",
					models.PIIFieldsMetadataKey: "name: generic.full_name",
				},
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				m := mkPerPlaceGenericJSONMock("gen-"+tc.name, tc.body, tc.meta, tc.noise)
				if ext := ExtractGenericShapeBucketMock(m, ""); !ext.Undecided {
					t.Fatalf("%s must fail closed to Undecided=true, got %+v", tc.name, ext)
				}
			})
		}
	})

	t.Run("strict_value_kind_bare_protocol_marks_only_matching_values_unsafe", func(t *testing.T) {
		mText := mkPerPlaceGenericJSONMock(
			"gen-answer-only-email",
			"READ own 1500001 2026-12-29\n",
			map[string]string{
				mocknoise.PIIMetadataKey:    "v1:test",
				models.PIIFieldsMetadataKey: "email: generic",
			},
			nil,
		)
		extT := ExtractGenericShapeBucketMock(mText, "")
		if extT.Undecided || genericExtractedHasUnsafeSlot(extT) {
			t.Fatalf("answer-only email:generic on numeric ID must stay indexed with 0 unsafe slots, got %+v", extT)
		}

		mJSON := mkPerPlaceGenericJSONMock(
			"gen-bare-email-req",
			`{"customer":"cust-1","email":"fake@shop.test"}`,
			map[string]string{
				mocknoise.PIIMetadataKey:    "v1:test",
				models.PIIFieldsMetadataKey: "email: generic",
			},
			nil,
		)
		extJ := ExtractGenericShapeBucketMock(mJSON, "")
		if extJ.Undecided {
			t.Fatalf("strict email:generic on JSON must stay Undecided=false, got %+v", extJ)
		}
		var sawClearCust, sawUnsafeEmail bool
		for _, sl := range extJ.Slots {
			switch sl.FieldName {
			case "customer":
				if sl.Class != integrations.ShapeBucketSlotUnsafe && sl.Value == "cust-1" {
					sawClearCust = true
				}
			case "email":
				if sl.Class == integrations.ShapeBucketSlotUnsafe && sl.Value == "" {
					sawUnsafeEmail = true
				}
			}
		}
		if !sawClearCust || !sawUnsafeEmail {
			t.Fatalf("strict email:generic must keep customer clear and mark email Unsafe, got %+v", extJ.Slots)
		}
	})

	t.Run("response_named_request_body_not_skipped_as_answer_only", func(t *testing.T) {
		mAns := mkPerPlaceGenericJSONMock(
			"gen-ans-only",
			`{"customer":"cust-9901","kind":"read"}`,
			map[string]string{
				mocknoise.PIIMetadataKey:    "v1:test",
				models.PIIFieldsMetadataKey: "email: generic.email",
			},
			nil,
		)
		ext := ExtractGenericShapeBucketMock(mAns, "")
		if ext.Undecided || genericExtractedHasUnsafeSlot(ext) {
			t.Fatalf("answer-only keployPIIFields must keep Undecided=false and 0 unsafe slots, got %+v", ext)
		}
		bk := extractGenericMockBodyKey(mAns, false)
		if bk.Marked || bk.Unindexed || bk.Skip {
			t.Fatalf("answer-only keployPIIFields must stay indexed (Marked=false) in BodyKeyIndex, got %+v", bk)
		}

		// In non-HTTP kinds (Generic/TDS), even bare "response.email" or
		// "generic.response.email" can name a masked REQUEST body field
		// {"response":{"email":...}} (with or without response-side Noise);
		// never skip it as answer-only.
		for _, tc := range []struct {
			name     string
			piiField string
			noise    []string
		}{
			{name: "bare_response_email", piiField: "email: response.email"},
			{name: "bare_response_email_with_resp_noise", piiField: "email: response.email", noise: []string{"^resp-only-secret$"}},
			{name: "generic_response_email", piiField: "email: generic.response.email"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				mReqResp := mkPerPlaceGenericJSONMock(
					"gen-req-response-field",
					`{"customer":"cust-9902","response":{"email":"fake@shop.test"}}`,
					map[string]string{
						mocknoise.PIIMetadataKey:    "v1:test",
						models.PIIFieldsMetadataKey: tc.piiField,
					},
					tc.noise,
				)
				extR := ExtractGenericShapeBucketMock(mReqResp, "")
				if extR.Undecided {
					t.Fatalf("%s: expected Undecided=false with clear customer + unsafe response.email, got %+v", tc.name, extR)
				}
				var sawClearCust, sawUnsafeRespEmail bool
				for _, sl := range extR.Slots {
					switch sl.FieldName {
					case "customer":
						if sl.Class != integrations.ShapeBucketSlotUnsafe && sl.Value == "cust-9902" {
							sawClearCust = true
						}
					case "response.email":
						if sl.Class == integrations.ShapeBucketSlotUnsafe && sl.Value == "" {
							sawUnsafeRespEmail = true
						}
					}
				}
				if !sawClearCust || !sawUnsafeRespEmail {
					t.Fatalf("%s: response.email must be Unsafe and customer clear, got %+v", tc.name, extR.Slots)
				}
			})
		}
	})
}
