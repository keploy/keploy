package http

import (
	"encoding/base64"
	"encoding/json"
	"math"
	"strings"
	"testing"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/authid"
)

func TestHTTP_CodeQL5864_FormatJavaDateArray_BoundsBeforeIntCast(t *testing.T) {
	t.Run("valid_local_date_and_datetime", func(t *testing.T) {
		iso, kind, ok := formatJavaDateArray([]interface{}{json.Number("2026"), json.Number("12"), json.Number("30")})
		if !ok || kind != 1 || iso != "2026-12-30" {
			t.Fatalf("LocalDate: got (%q, %d, %v), want (2026-12-30, 1, true)", iso, kind, ok)
		}
		iso, kind, ok = formatJavaDateArray([]interface{}{
			json.Number("2026"), json.Number("12"), json.Number("30"),
			json.Number("4"), json.Number("55"), json.Number("9"), json.Number("123456789"),
		})
		if !ok || kind != 2 || iso != "2026-12-30T04:55:09.123456789" {
			t.Fatalf("LocalDateTime: got (%q, %d, %v), want (2026-12-30T04:55:09.123456789, 2, true)", iso, kind, ok)
		}
	})

	t.Run("out_of_range_int64_rejected_before_int_cast", func(t *testing.T) {
		// 1<<32 + 2026 would truncate to 2026 on a 32-bit int cast if bounds
		// were checked after casting int64 -> int.
		wrappedYear := json.Number("4294969322") // (1 << 32) + 2026
		cases := []struct {
			name string
			arr  []interface{}
		}{
			{"wrapped_year_int32", []interface{}{wrappedYear, json.Number("12"), json.Number("30")}},
			{"max_int64_year", []interface{}{json.Number("9223372036854775807"), json.Number("12"), json.Number("30")}},
			{"min_int64_year", []interface{}{json.Number("-9223372036854775808"), json.Number("12"), json.Number("30")}},
			{"year_above_2200", []interface{}{json.Number("2201"), json.Number("1"), json.Number("1")}},
			{"month_overflow", []interface{}{json.Number("2026"), json.Number("4294967308"), json.Number("1")}},
			{"day_overflow", []interface{}{json.Number("2026"), json.Number("12"), json.Number("4294967310")}},
			{"hour_overflow", []interface{}{json.Number("2026"), json.Number("12"), json.Number("30"), json.Number("4294967300"), json.Number("0")}},
			{"min_overflow", []interface{}{json.Number("2026"), json.Number("12"), json.Number("30"), json.Number("12"), json.Number("4294967300")}},
			{"sec_overflow", []interface{}{json.Number("2026"), json.Number("12"), json.Number("30"), json.Number("12"), json.Number("30"), json.Number("4294967300")}},
			{"nano_overflow", []interface{}{json.Number("2026"), json.Number("12"), json.Number("30"), json.Number("12"), json.Number("30"), json.Number("0"), json.Number("9223372036854775807")}},
			{"nano_negative", []interface{}{json.Number("2026"), json.Number("12"), json.Number("30"), json.Number("12"), json.Number("30"), json.Number("0"), json.Number("-1")}},
			{"float_out_of_range", []interface{}{float64(math.MaxInt32) + 2026, float64(12), float64(30)}},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				if iso, kind, ok := formatJavaDateArray(tc.arr); ok || iso != "" || kind != 0 {
					t.Fatalf("%s: got (%q, %d, %v), want rejected (\"\", 0, false)", tc.name, iso, kind, ok)
				}
			})
		}
	})
}

func TestHTTP_CodeQL5864_SafeLoginLabel_BasicAuthHashesUser(t *testing.T) {
	aliceAuth := "Basic " + base64.StdEncoding.EncodeToString([]byte("alice:s3cr3t-alice-pw"))
	bobAuth := "Basic " + base64.StdEncoding.EncodeToString([]byte("bob:s3cr3t-bob-pw"))

	idA, kindA, labelA := safeLoginLabel(aliceAuth, nil)
	idB, kindB, labelB := safeLoginLabel(bobAuth, nil)

	if kindA != authid.KindBasic || kindB != authid.KindBasic {
		t.Fatalf("expected KindBasic for both; got %v and %v", kindA, kindB)
	}
	if idA == "" || idB == "" || idA == idB {
		t.Fatalf("expected non-empty distinct auth IDs; got %q and %q", idA, idB)
	}
	if !strings.HasPrefix(labelA, "basic:") || !strings.HasPrefix(labelB, "basic:") {
		t.Fatalf("expected basic: prefix on labels; got %q and %q", labelA, labelB)
	}
	if labelA == labelB {
		t.Fatalf("distinct Basic users must produce distinct hashed labels; both=%q", labelA)
	}
	for _, secret := range []string{"alice", "bob", "s3cr3t"} {
		if strings.Contains(labelA, secret) || strings.Contains(labelB, secret) {
			t.Fatalf("safeLoginLabel leaked clear-text credential %q: labelA=%q labelB=%q", secret, labelA, labelB)
		}
	}
	if wantShort := "basic:" + idA[:12]; len(idA) >= 12 && labelA != wantShort {
		t.Fatalf("labelA=%q, want hashed prefix %q", labelA, wantShort)
	}

	// API key as Basic username with empty password (e.g. Stripe-style Basic base64("sk_live_secret:"))
	// must also be hashed and never logged in clear text.
	apiKeyAuth := "Basic " + base64.StdEncoding.EncodeToString([]byte("sk_live_secret:"))
	idKey, kindKey, labelKey := safeLoginLabel(apiKeyAuth, nil)
	if kindKey != authid.KindBasic || idKey == "" || !strings.HasPrefix(labelKey, "basic:") {
		t.Fatalf("API-key Basic auth: got (%q, %v, %q), want hashed basic: label", idKey, kindKey, labelKey)
	}
	if strings.Contains(labelKey, "sk_live_secret") {
		t.Fatalf("safeLoginLabel leaked API key Basic username: %q", labelKey)
	}
}
