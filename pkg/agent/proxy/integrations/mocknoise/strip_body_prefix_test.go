package mocknoise

import (
	"reflect"
	"testing"
)

// The learn step's noise in a request's other parts is not body noise.
func TestStripBodyPrefixKeepsBodyNoise(t *testing.T) {
	stored := map[string][]string{"body.a": {}, "header.x-trace": {}, "url.query.at": {}, "url.path.2": {}}
	if got := StripBodyPrefix(stored); !reflect.DeepEqual(got, map[string][]string{"a": {}}) {
		t.Fatalf("StripBodyPrefix = %v, want map[a:[]]", got)
	}
}
