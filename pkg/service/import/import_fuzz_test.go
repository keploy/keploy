package postmanimport

import "testing"

// fuzzPostmanMax bounds a Postman items array. encoding/json already rejects
// a document nested past its limit; the cap keeps a fuzz input small.
const fuzzPostmanMax = 8 << 10

// FuzzItemsContainerUnmarshalJSON: no items array panics the Postman import.
// A folder (an element with "item") stays a folder, and a request stays a
// request. go test runs the seeds; go test -fuzz explores from them.
func FuzzItemsContainerUnmarshalJSON(f *testing.F) {
	f.Add([]byte(`[{"name":"List","request":{"method":"GET","url":"https://example.test"}}]`))
	f.Add([]byte(`[{"name":"Users","item":[{"name":"List","request":{"method":"GET"}}]}]`))
	f.Add([]byte(`[]`))
	f.Add([]byte(`{}`))
	f.Add([]byte(""))
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > fuzzPostmanMax {
			return
		}
		var ic ItemsContainer
		if err := ic.UnmarshalJSON(data); err != nil {
			return
		}
		// An empty decode marshals as JSON null, which is not an items array.
		// Anything that decoded to a folder or a request must survive a
		// marshal/unmarshal with the same split.
		if len(ic.PostmanItems)+len(ic.TestDataItems) == 0 {
			return
		}
		out, err := ic.MarshalJSON()
		if err != nil {
			t.Fatalf("marshal %q: %v", data, err)
		}
		var again ItemsContainer
		if err := again.UnmarshalJSON(out); err != nil {
			t.Fatalf("round trip %q -> %s: %v", data, out, err)
		}
		if len(again.PostmanItems) != len(ic.PostmanItems) || len(again.TestDataItems) != len(ic.TestDataItems) {
			t.Fatalf("round trip counts folders %d->%d requests %d->%d for %s",
				len(ic.PostmanItems), len(again.PostmanItems),
				len(ic.TestDataItems), len(again.TestDataItems), out)
		}
	})
}
