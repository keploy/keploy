package http

import (
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// TestCapturedCorpusFraming replays every captured request/response
// pair in testdata/corpus through the same oracles the framing
// fuzzers assert against net/http: keploy's framing must agree
// with net/http's on real client bytes (curl-generated), which
// the hand-built oracle rows alone cannot prove. See
// testdata/corpus/README.md for capture provenance.
func TestCapturedCorpusFraming(t *testing.T) {
	entries, err := os.ReadDir("testdata/corpus")
	if err != nil {
		t.Fatal(err)
	}
	var pairs []string
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "req-") && strings.HasSuffix(e.Name(), ".bin") {
			pairs = append(pairs, strings.TrimSuffix(strings.TrimPrefix(e.Name(), "req-"), ".bin"))
		}
	}
	sort.Strings(pairs)
	if len(pairs) == 0 {
		t.Fatal("no corpus pairs found — testdata/corpus is missing its captures")
	}
	for _, name := range pairs {
		t.Run(name, func(t *testing.T) {
			req, err := os.ReadFile(filepath.Join("testdata", "corpus", "req-"+name+".bin"))
			if err != nil {
				t.Fatal(err)
			}
			resp, err := os.ReadFile(filepath.Join("testdata", "corpus", "resp-"+name+".bin"))
			if err != nil {
				t.Fatal(err)
			}

			checkSectionEnd(t, req)
			wantReq, refusesReq := netHTTPRequestFraming(req)
			checkFraming(t, req, keployRequestFraming(req), wantReq, refusesReq)

			method := http.MethodGet
			if name == "head" {
				method = http.MethodHead
			}
			checkSectionEnd(t, resp)
			wantResp, refusesResp := netHTTPResponseFraming(resp, method)
			checkFraming(t, resp, keployResponseFraming(resp, method), wantResp, refusesResp)
		})
	}
}
