// Command h2dep is the HTTP/2-only upstream dependency for the HTTP/2
// after-head open-at-stop legs in watch_open_at_stop.
//
// It supports both cleartext HTTP/2 (-mode=h2c) and TLS ALPN h2 (-mode=tls,
// minting an ephemeral P-256 CA + leaf cert and writing the CA PEM to -ca-out)
// using pure Go stdlib net/http.Protocols (no external dependencies) and
// rejects HTTP/1.x so accidental protocol downgrades fail loudly.
//
// Endpoints:
//   - GET /v1/buckets/app-config: plain answered HTTP/2 JSON response (200).
//   - GET /v1/buckets/app-config?watch=true: with -watch-sends-head (default
//     true), sends the 200 HEADERS frame (with X-Config-Bucket-Version and
//     X-Watch-Mode) with END_STREAM=false and holds the stream open until the
//     client cancels or disconnects.
//   - GET /v1/buckets/neg-client-cancel?watch=true: sends 200 head and holds
//     until the client cancels (negative: client cancels before record stop).
//   - GET /v1/buckets/neg-short-quiet?watch=true: sends 200 head and holds
//     until disconnect (negative: triggered < 2s before record stop).
//   - GET /v1/buckets/neg-204?watch=true: responds 204 No Content (negative:
//     bodyless status ends the stream immediately).
//   - GET /v1/buckets/neg-cl0?watch=true: responds 200 with Content-Length: 0
//     (negative: bodyless complete response).
package main

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/pem"
	"flag"
	"fmt"
	"log"
	"math/big"
	"net"
	"net/http"
	"os"
	"time"
)

func randomSerial() *big.Int {
	limit := new(big.Int).Lsh(big.NewInt(1), 128)
	n, err := rand.Int(rand.Reader, limit)
	if err != nil {
		log.Fatalf("h2dep: generate serial: %v", err)
	}
	return n
}

func mintTLSConfig(serverName, caOut string) *tls.Config {
	notBefore := time.Now().Add(-time.Hour)
	notAfter := time.Now().Add(24 * time.Hour)

	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		log.Fatalf("h2dep: generate CA key: %v", err)
	}
	caTmpl := &x509.Certificate{
		SerialNumber:          randomSerial(),
		Subject:               pkix.Name{CommonName: "keploy watch_open_at_stop h2 e2e CA"},
		NotBefore:             notBefore,
		NotAfter:              notAfter,
		IsCA:                  true,
		BasicConstraintsValid: true,
		MaxPathLenZero:        true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	if err != nil {
		log.Fatalf("h2dep: sign CA cert: %v", err)
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		log.Fatalf("h2dep: parse CA cert: %v", err)
	}

	leafKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		log.Fatalf("h2dep: generate leaf key: %v", err)
	}
	leafTmpl := &x509.Certificate{
		SerialNumber: randomSerial(),
		Subject:      pkix.Name{CommonName: serverName},
		NotBefore:    notBefore,
		NotAfter:     notAfter,
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:     []string{serverName},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, leafTmpl, caCert, &leafKey.PublicKey, caKey)
	if err != nil {
		log.Fatalf("h2dep: sign leaf cert: %v", err)
	}

	if caOut != "" {
		caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})
		tmp := caOut + ".tmp"
		if err := os.WriteFile(tmp, caPEM, 0o644); err != nil {
			log.Fatalf("h2dep: write CA cert %s: %v", tmp, err)
		}
		if err := os.Rename(tmp, caOut); err != nil {
			log.Fatalf("h2dep: rename CA cert %s: %v", caOut, err)
		}
	}

	return &tls.Config{
		MinVersion: tls.VersionTLS12,
		NextProtos: []string{"h2"},
		Certificates: []tls.Certificate{{
			Certificate: [][]byte{leafDER, caDER},
			PrivateKey:  leafKey,
		}},
	}
}

func requireHTTP2(w http.ResponseWriter, r *http.Request) bool {
	if r.ProtoMajor != 2 {
		log.Printf("h2dep: rejecting non-HTTP/2 request %s %s (proto=%s)", r.Method, r.URL.RequestURI(), r.Proto)
		http.Error(w, "HTTP/2 required", http.StatusHTTPVersionNotSupported)
		return false
	}
	return true
}

func main() {
	listenAddr := flag.String("listen", "127.0.0.1:9199", "address to listen on")
	mode := flag.String("mode", "h2c", "transport mode: h2c or tls")
	serverName := flag.String("server-name", "localhost", "TLS leaf certificate DNS name (tls mode)")
	caOut := flag.String("ca-out", "", "path to write the ephemeral CA PEM certificate (tls mode)")
	watchSendsHead := flag.Bool("watch-sends-head", true, "send the watch response head at once and hold the body")
	watchSendsPartial := flag.Bool("watch-sends-partial", false, "send the watch response head plus an initial body prefix, then hold the rest")
	payloadHex := flag.String("partial-payload-hex", "", "hex-encoded initial body bytes sent before the hold (defaults to 17-byte JSON line)")
	frames := flag.Int("partial-frames", 1, "split the partial payload over N flushed DATA frames, 150ms apart")
	flag.Parse()

	partial := "{\"event\":\"init\"}\n"
	if *payloadHex != "" {
		b, err := hex.DecodeString(*payloadHex)
		if err != nil {
			log.Fatalf("h2dep: bad -partial-payload-hex: %v", err)
		}
		partial = string(b)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/v1/buckets/app-config", func(w http.ResponseWriter, r *http.Request) {
		if !requireHTTP2(w, r) {
			return
		}
		if r.URL.Query().Get("watch") == "true" {
			if *watchSendsHead || *watchSendsPartial {
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("X-Config-Bucket-Version", "1")
				if *watchSendsPartial {
					w.Header().Set("X-Watch-Mode", "h2-after-head-partial")
				} else {
					w.Header().Set("X-Watch-Mode", "h2-after-head")
				}
				w.WriteHeader(http.StatusOK)
				f, hasFlusher := w.(http.Flusher)
				if *watchSendsPartial {
					n := *frames
					if n < 1 {
						n = 1
					}
					step := (len(partial) + n - 1) / n
					for i := 0; i < len(partial); i += step {
						j := i + step
						if j > len(partial) {
							j = len(partial)
						}
						_, _ = fmt.Fprint(w, partial[i:j])
						if hasFlusher {
							f.Flush()
						}
						log.Printf("h2dep: partial DATA frame %d..%d flushed", i, j)
						if j < len(partial) {
							time.Sleep(150 * time.Millisecond)
						}
					}
				} else if hasFlusher {
					f.Flush()
				}
				log.Printf("h2dep: watch head sent proto=%s to %s (partial=%v frames=%d bytes=%d)", r.Proto, r.RemoteAddr, *watchSendsPartial, *frames, len(partial))
			}
			log.Printf("h2dep: watch open proto=%s from %s", r.Proto, r.RemoteAddr)
			<-r.Context().Done()
			log.Printf("h2dep: watch ended by client (%s): %v", r.RemoteAddr, r.Context().Err())
			return
		}
		log.Printf("h2dep: plain fetch proto=%s from %s", r.Proto, r.RemoteAddr)
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"name":"app-config","version":1,"keys":{"baseURL":"http://docs.internal/v1"}}`)
	})

	mux.HandleFunc("/v1/buckets/neg-client-cancel", func(w http.ResponseWriter, r *http.Request) {
		if !requireHTTP2(w, r) {
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Watch-Mode", "neg-client-cancel")
		w.WriteHeader(http.StatusOK)
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		log.Printf("h2dep: neg-client-cancel head sent proto=%s to %s", r.Proto, r.RemoteAddr)
		<-r.Context().Done()
		log.Printf("h2dep: neg-client-cancel ended by client (%s): %v", r.RemoteAddr, r.Context().Err())
	})

	mux.HandleFunc("/v1/buckets/neg-short-quiet", func(w http.ResponseWriter, r *http.Request) {
		if !requireHTTP2(w, r) {
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Watch-Mode", "neg-short-quiet")
		w.WriteHeader(http.StatusOK)
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		log.Printf("h2dep: neg-short-quiet head sent proto=%s to %s", r.Proto, r.RemoteAddr)
		<-r.Context().Done()
		log.Printf("h2dep: neg-short-quiet ended by client (%s): %v", r.RemoteAddr, r.Context().Err())
	})

	mux.HandleFunc("/v1/buckets/neg-204", func(w http.ResponseWriter, r *http.Request) {
		if !requireHTTP2(w, r) {
			return
		}
		w.Header().Set("X-Watch-Mode", "neg-204")
		w.WriteHeader(http.StatusNoContent)
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		log.Printf("h2dep: neg-204 sent proto=%s to %s", r.Proto, r.RemoteAddr)
	})

	mux.HandleFunc("/v1/buckets/neg-cl0", func(w http.ResponseWriter, r *http.Request) {
		if !requireHTTP2(w, r) {
			return
		}
		w.Header().Set("Content-Length", "0")
		w.Header().Set("X-Watch-Mode", "neg-cl0")
		w.WriteHeader(http.StatusOK)
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		log.Printf("h2dep: neg-cl0 sent proto=%s to %s", r.Proto, r.RemoteAddr)
	})

	protos := new(http.Protocols)
	protos.SetHTTP1(false)
	srv := &http.Server{
		Addr:              *listenAddr,
		Handler:           mux,
		Protocols:         protos,
		ReadHeaderTimeout: 10 * time.Second,
	}

	switch *mode {
	case "h2c":
		protos.SetUnencryptedHTTP2(true)
		ln, err := net.Listen("tcp", *listenAddr)
		if err != nil {
			log.Fatalf("h2dep: listen %s: %v", *listenAddr, err)
		}
		log.Printf("h2dep: listening h2c on %s (watch-sends-head=%v)", ln.Addr(), *watchSendsHead)
		log.Fatal(srv.Serve(ln))
	case "tls":
		protos.SetHTTP2(true)
		tlsCfg := mintTLSConfig(*serverName, *caOut)
		srv.TLSConfig = tlsCfg
		rawLn, err := net.Listen("tcp", *listenAddr)
		if err != nil {
			log.Fatalf("h2dep: listen %s: %v", *listenAddr, err)
		}
		ln := tls.NewListener(rawLn, tlsCfg)
		log.Printf("h2dep: listening tls h2 on %s (server-name=%s, watch-sends-head=%v)", rawLn.Addr(), *serverName, *watchSendsHead)
		log.Fatal(srv.Serve(ln))
	default:
		log.Fatalf("h2dep: unsupported -mode=%q (want h2c or tls)", *mode)
	}
}
