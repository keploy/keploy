package matcher

import (
	"encoding/base64"
	"testing"
)

func TestDecodePostPolicy_TrailingData(t *testing.T) {
	enc := base64.StdEncoding.EncodeToString

	valid := `{"expiration":"2026-10-28T12:15:00.000Z","conditions":[]} ` + "\n"
	if _, ok := decodePostPolicy(enc([]byte(valid))); !ok {
		t.Fatal("decodePostPolicy rejected valid policy with trailing whitespace")
	}

	for _, raw := range []string{
		`{"expiration":"2026-10-28T12:15:00.000Z","conditions":[]}}`,
		`{"expiration":"2026-10-28T12:15:00.000Z","conditions":[]}]`,
		`{"expiration":"2026-10-28T12:15:00.000Z","conditions":[]}{}`,
		`{"expiration":"2026-10-28T12:15:00.000Z","conditions":[]} garbage`,
	} {
		if _, ok := decodePostPolicy(enc([]byte(raw))); ok {
			t.Errorf("decodePostPolicy accepted trailing data: %q", raw)
		}
	}
}
