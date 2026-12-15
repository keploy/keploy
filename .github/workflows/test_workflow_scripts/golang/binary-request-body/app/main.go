// Command binary-app is the app of the binary-request-body e2e. It reads
// request bodies that are not text and answers what it read, so a replay
// passes only when keploy sends the bytes the client sent while recording:
//
//   - PUT /packs/<name> takes a gzip file sent as application/gzip with no
//     Content-Encoding, as the enterprise CLI uploads an e2e pack, and answers
//     201 with the size and sha256 of what it unzipped; 400 "pack body is not
//     valid gzip" when the body is not one.
//   - POST /traces takes binary bytes under Content-Encoding: gzip, as an OTLP
//     exporter sends a protobuf, and answers 200 with the size and sha256 of
//     the decoded payload.
//   - GET /healthz answers ok.
package main

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"strings"
)

func gunzip(b []byte) ([]byte, error) {
	r, err := gzip.NewReader(bytes.NewReader(b))
	if err != nil {
		return nil, err
	}
	defer r.Close()
	return io.ReadAll(r)
}

func answer(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func digest(b []byte) map[string]any {
	sum := sha256.Sum256(b)
	return map[string]any{"bytes": len(b), "sha256": hex.EncodeToString(sum[:])}
}

func main() {
	port := os.Getenv("PORT")
	if port == "" {
		port = "8096"
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, "ok")
	})
	mux.HandleFunc("/packs/", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPut {
			answer(w, http.StatusMethodNotAllowed, map[string]string{"error": "PUT only"})
			return
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			answer(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		pack, err := gunzip(body)
		if err != nil {
			answer(w, http.StatusBadRequest, map[string]string{"error": "pack body is not valid gzip"})
			return
		}
		answer(w, http.StatusCreated, digest(pack))
	})
	mux.HandleFunc("/traces", func(w http.ResponseWriter, r *http.Request) {
		if !strings.EqualFold(r.Header.Get("Content-Encoding"), "gzip") {
			answer(w, http.StatusUnsupportedMediaType, map[string]string{"error": "send the traces gzip-encoded"})
			return
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			answer(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		payload, err := gunzip(body)
		if err != nil {
			answer(w, http.StatusBadRequest, map[string]string{"error": "traces body is not valid gzip"})
			return
		}
		answer(w, http.StatusOK, digest(payload))
	})
	log.Fatal(http.ListenAndServe("127.0.0.1:"+port, mux))
}
