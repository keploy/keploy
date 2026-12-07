package yaml

import "testing"

// fuzzDocMax bounds a mock document. Keploy's yaml fork rejects an alias
// bomb; the cap keeps a fuzz input from allocating a huge document.
const fuzzDocMax = 4 << 10

// FuzzUnmarshalDocYAML: no YAML body panics the mock reader.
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
		if doc == nil {
			t.Fatalf("nil doc for %q", data)
		}
	})
}

// FuzzUnmarshalDocJSON: no JSON body panics the mock reader.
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
		if doc == nil {
			t.Fatalf("nil doc for %q", data)
		}
	})
}
