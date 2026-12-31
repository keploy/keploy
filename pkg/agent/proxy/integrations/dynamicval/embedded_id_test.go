package dynamicval

import "testing"

func TestExtractSingleEmbeddedStructuredID(t *testing.T) {
	uA := "550e8400-e29b-41d4-a716-446655440000"
	uB := "6ba7b810-9dad-41d1-80b4-00c04fd430c8"

	cases := []struct {
		name       string
		in         string
		wantPrefix string
		wantID     string
		wantSuffix string
		wantOK     bool
	}{
		{name: "prefixed_key", in: "own-" + uA, wantPrefix: "own-", wantID: uA, wantSuffix: "", wantOK: true},
		{name: "suffixed_key", in: uA + "_v2", wantPrefix: "", wantID: uA, wantSuffix: "_v2", wantOK: true},
		{name: "path_segment", in: "/orders/" + uA + "/items", wantPrefix: "/orders/", wantID: uA, wantSuffix: "/items", wantOK: true},
		{name: "auth_header", in: "Bearer " + uA, wantPrefix: "Bearer ", wantID: uA, wantSuffix: "", wantOK: true},
		{name: "bare_uuid_rejected", in: uA, wantOK: false},
		{name: "two_uuids_rejected", in: "own-" + uA + ":" + uB, wantOK: false},
		{name: "two_uuids_dash_joined_rejected", in: uA + "-" + uB, wantOK: false},
		{name: "two_uuids_underscore_joined_rejected", in: uA + "_" + uB, wantOK: false},
		{name: "two_uuids_prefixed_mid_rejected", in: "own-" + uA + "-x-" + uB, wantOK: false},
		{name: "two_uuids_mid_suffixed_rejected", in: uA + "-x-" + uB + "-end", wantOK: false},
		{name: "prefixed_and_suffixed_single_uuid", in: "pre-" + uA + "-mid", wantPrefix: "pre-", wantID: uA, wantSuffix: "-mid", wantOK: true},
		{name: "k8s_pod_suffix_rejected", in: "api-6b8d2f4g9h-z7w4n", wantOK: false},
		{name: "plain_word_rejected", in: "own-customer-alpha", wantOK: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p, id, s, ok := ExtractSingleEmbeddedStructuredID(tc.in)
			if ok != tc.wantOK || p != tc.wantPrefix || id != tc.wantID || s != tc.wantSuffix {
				t.Fatalf("ExtractSingleEmbeddedStructuredID(%q) = (%q,%q,%q,%v); want (%q,%q,%q,%v)",
					tc.in, p, id, s, ok, tc.wantPrefix, tc.wantID, tc.wantSuffix, tc.wantOK)
			}
		})
	}

	// IsWrappedOrBareStructuredID and StripStructuredIDsClassified keep their
	// existing behavior for dual-ID joined strings.
	for _, s := range []string{uA + "-" + uB, uA + "_" + uB} {
		if !IsWrappedOrBareStructuredID(s) {
			t.Fatalf("IsWrappedOrBareStructuredID(%q) = false; want true", s)
		}
		if _, hadID, hadNonPod := StripStructuredIDsClassified(s); !hadID || !hadNonPod {
			t.Fatalf("StripStructuredIDsClassified(%q) = hadID:%v hadNonPod:%v; want true,true", s, hadID, hadNonPod)
		}
	}
}
