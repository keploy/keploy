package yaml

import "testing"

// fuzzDocMax bounds a mock document. The alias-bomb limits upstream
// yaml.v3 carries (unchanged in Keploy's fork) reject alias bombs; the
// cap keeps a fuzz input from allocating a huge document.
const fuzzDocMax = 4 << 10

// fuzzCheckDocRoundTrip re-encodes a decoded document and decodes it again,
// requiring the version, kind and name to survive. UnmarshalDoc returns a
// non-nil doc on every success, so the identity worth asserting is the
// round trip, not non-nilness.
func fuzzCheckDocRoundTrip(t *testing.T, format Format, data []byte, doc *NetworkTrafficDoc) {
	t.Helper()
	out, err := MarshalDoc(format, doc)
	if err != nil {
		t.Fatalf("marshal the doc decoded from %q: %v", data, err)
	}
	again, err := UnmarshalDoc(format, out)
	if err != nil {
		t.Fatalf("round trip %q -> %q: %v", data, out, err)
	}
	if again.Version != doc.Version || again.Kind != doc.Kind || again.Name != doc.Name {
		t.Fatalf("round trip %q -> %q: got version/kind/name %q/%q/%q, want %q/%q/%q",
			data, out, again.Version, again.Kind, again.Name, doc.Version, doc.Kind, doc.Name)
	}
}

// FuzzUnmarshalDocYAML: no YAML body panics the mock reader, and a decoded
// doc re-encodes to a doc with the same version, kind and name.
func FuzzUnmarshalDocYAML(f *testing.F) {
	f.Add([]byte("version: api.keploy.io/v1beta1\nkind: Http\nname: t\n"))
	f.Add([]byte("null\n"))
	f.Add([]byte("{\n"))
	f.Add([]byte(""))
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > fuzzDocMax {
			return
		}
		doc, err := UnmarshalDoc(FormatYAML, data)
		if err != nil {
			return
		}
		fuzzCheckDocRoundTrip(t, FormatYAML, data, doc)
	})
}

// FuzzUnmarshalDocJSON: no JSON body panics the mock reader, and a decoded
// doc re-encodes to a doc with the same version, kind and name.
func FuzzUnmarshalDocJSON(f *testing.F) {
	f.Add([]byte(`{"version":"api.keploy.io/v1beta1","kind":"Http","name":"t","spec":{"method":"GET"}}`))
	f.Add([]byte(`{`))
	f.Add([]byte(`null`))
	f.Add([]byte(""))
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > fuzzDocMax {
			return
		}
		doc, err := UnmarshalDoc(FormatJSON, data)
		if err != nil {
			return
		}
		fuzzCheckDocRoundTrip(t, FormatJSON, data, doc)
	})
}
