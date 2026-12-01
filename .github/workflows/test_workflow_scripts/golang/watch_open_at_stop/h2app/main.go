// Command h2app is the HTTP/2 application under test for the HTTP/2
// after-head open-at-stop legs in watch_open_at_stop.
//
// On boot it loads config from h2dep over HTTP/2 (GET /v1/buckets/app-config),
// opens a background HTTP/2 watch (GET /v1/buckets/app-config?watch=true) that
// asserts:
//   - HTTP/2.0 (never downgraded to HTTP/1.1),
//   - 200 status and recorded headers (X-Config-Bucket-Version, X-Watch-Mode)
//     received immediately,
//   - body Read() stays blocked (no early EOF / END_STREAM) until the client
//     cancels the stream or the app shuts down.
//
// When -verify-cancel-after > 0 (replay verification), the first watch stream
// holds its body Read() blocked for that duration, cancels its own context,
// verifies Read() unblocks promptly with a cancellation error (never io.EOF),
// and re-arms a second watch stream to verify the open-at-stop mock serves
// head-and-hold repeatedly without being exhausted.
//
// When -run-negatives is set (record negative suite), h2app also exercises:
//   - GET /v1/buckets/neg-204?watch=true (bodyless 204),
//   - GET /v1/buckets/neg-client-cancel?watch=true (head received, client
//     cancels stream before record stop),
//   - on SIGUSR1: GET /v1/buckets/neg-short-quiet?watch=true (head received
//     right before record stop, below the 2s quiet threshold) without adding
//     any extra HTTP test cases to keploy/test-set-0/tests.
package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"
)

type bucket struct {
	Version int               `json:"version"`
	Keys    map[string]string `json:"keys"`
}

var (
	cfgMu     sync.RWMutex
	cfg       bucket
	watchMu   sync.Mutex
	watchHead bool
	watchCh   = make(chan struct{})
	watchOnce sync.Once
)

func markWatchHeadReceived() {
	watchMu.Lock()
	watchHead = true
	watchMu.Unlock()
	watchOnce.Do(func() { close(watchCh) })
}

func newH2Client(mode, caCertPath string) *http.Client {
	protos := new(http.Protocols)
	protos.SetHTTP1(false)
	tr := &http.Transport{
		Protocols: protos,
	}
	switch mode {
	case "h2c":
		protos.SetUnencryptedHTTP2(true)
	case "tls":
		protos.SetHTTP2(true)
		pool, err := x509.SystemCertPool()
		if err != nil || pool == nil {
			pool = x509.NewCertPool()
		}
		if caCertPath != "" {
			pemBytes, err := os.ReadFile(caCertPath)
			if err != nil {
				log.Fatalf("FATAL: read -ca-cert %s: %v", caCertPath, err)
			}
			if !pool.AppendCertsFromPEM(pemBytes) {
				log.Fatalf("FATAL: parse PEM in -ca-cert %s", caCertPath)
			}
		}
		tr.TLSClientConfig = &tls.Config{
			MinVersion: tls.VersionTLS12,
			NextProtos: []string{"h2"},
			RootCAs:    pool,
		}
	default:
		log.Fatalf("FATAL: unsupported -dep-mode=%q (want h2c or tls)", mode)
	}
	return &http.Client{
		Transport: tr,
		Timeout:   30 * time.Minute,
	}
}

func load(client *http.Client, cfgURL string) {
	resp, err := client.Get(cfgURL)
	if err != nil {
		log.Fatalf("FATAL: h2 config fetch failed: %v", err)
	}
	defer resp.Body.Close()
	if resp.ProtoMajor != 2 {
		log.Fatalf("FATAL: h2 config fetch downgraded to %s", resp.Proto)
	}
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		log.Fatalf("FATAL: h2 config fetch failed: %d %q", resp.StatusCode, body)
	}
	var b bucket
	if err := json.NewDecoder(resp.Body).Decode(&b); err != nil {
		log.Fatalf("FATAL: h2 config decode failed: %v", err)
	}
	cfgMu.Lock()
	cfg = b
	cfgMu.Unlock()
	log.Printf("APP: h2 config loaded (%s): %+v", resp.Proto, b)
}

type readResult struct {
	n   int
	err error
}

var partialWatchPayload = "{\"event\":\"init\"}\n"

func verifyWatchHeaders(attempt int, hdr http.Header, wantMode string, forbidDate bool) {
	ver := hdr.Get("X-Config-Bucket-Version")
	mode := hdr.Get("X-Watch-Mode")
	ct := hdr.Get("Content-Type")
	if ver != "1" || mode != wantMode || ct != "application/json" {
		log.Fatalf("FATAL: h2 watch #%d missing recorded headers (Content-Type=%q X-Config-Bucket-Version=%q X-Watch-Mode=%q wantMode=%q)",
			attempt, ct, ver, mode, wantMode)
	}
	if forbidDate && hdr.Get("Date") != "" {
		log.Fatalf("FATAL: h2 watch #%d synthesized unexpected Date header %q", attempt, hdr.Get("Date"))
	}
	for k := range hdr {
		switch strings.ToLower(k) {
		case "content-type", "date", "x-config-bucket-version", "x-watch-mode":
		default:
			log.Fatalf("FATAL: h2 watch #%d received unexpected response header %q=%v", attempt, k, hdr[k])
		}
	}
}

func watch(client *http.Client, cfgURL string, cancelAfter time.Duration, expectPartial bool, forbidDate bool) {
	wantMode := "h2-after-head"
	wantPartial := ""
	if expectPartial {
		wantMode = "h2-after-head-partial"
		wantPartial = partialWatchPayload
	}
	for attempt := 1; ; attempt++ {
		ctx, cancel := context.WithCancel(context.Background())
		start := time.Now()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, cfgURL+"?watch=true", nil)
		if err != nil {
			cancel()
			log.Fatalf("FATAL: build h2 watch request: %v", err)
		}
		resp, err := client.Do(req)
		if err != nil {
			cancel()
			log.Printf("APP: h2 watch #%d error after %s: %v", attempt, time.Since(start), err)
			time.Sleep(100 * time.Millisecond)
			continue
		}
		headDur := time.Since(start)
		if resp.ProtoMajor != 2 {
			body, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			cancel()
			log.Fatalf("FATAL: h2 watch #%d downgraded to %s (status=%d body=%q)", attempt, resp.Proto, resp.StatusCode, body)
		}
		if resp.StatusCode != http.StatusOK {
			body, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			cancel()
			log.Fatalf("FATAL: h2 config watch failed: %d %q", resp.StatusCode, body)
		}
		verifyWatchHeaders(attempt, resp.Header, wantMode, forbidDate)
		ver := resp.Header.Get("X-Config-Bucket-Version")
		mode := resp.Header.Get("X-Watch-Mode")
		if headDur > 2*time.Second {
			resp.Body.Close()
			cancel()
			log.Fatalf("FATAL: h2 watch #%d head arrived too slowly (%s > 2s)", attempt, headDur)
		}
		log.Printf("APP: h2 watch #%d head received in %s: proto=%s status=%d version=%s mode=%s",
			attempt, headDur, resp.Proto, resp.StatusCode, ver, mode)

		if attempt == 1 && wantPartial != "" {
			got := make([]byte, len(wantPartial))
			pDone := make(chan error, 1)
			go func(rc io.ReadCloser) {
				_, perr := io.ReadFull(rc, got)
				pDone <- perr
			}(resp.Body)
			select {
			case perr := <-pDone:
				if perr != nil {
					resp.Body.Close()
					cancel()
					log.Fatalf("FATAL: h2 watch #1 failed reading %d partial bytes: %v", len(wantPartial), perr)
				}
				if string(got) != wantPartial {
					resp.Body.Close()
					cancel()
					log.Fatalf("FATAL: h2 watch #1 partial body mismatch: got %q want %q", string(got), wantPartial)
				}
				log.Printf("APP: h2 watch #1 partial body received (%d bytes): %q", len(got), string(got))
			case <-time.After(5 * time.Second):
				resp.Body.Close()
				cancel()
				log.Fatalf("FATAL: h2 watch #1 timed out waiting for %d partial body bytes", len(wantPartial))
			}
		}
		markWatchHeadReceived()

		readDone := make(chan readResult, 1)
		go func(rc io.ReadCloser) {
			var buf [64]byte
			n, rerr := rc.Read(buf[:])
			readDone <- readResult{n: n, err: rerr}
		}(resp.Body)

		if attempt == 1 && cancelAfter > 0 {
			select {
			case r := <-readDone:
				resp.Body.Close()
				cancel()
				log.Fatalf("FATAL: h2 watch #1 body returned early before client cancel (n=%d err=%v)", r.n, r.err)
			case <-time.After(cancelAfter):
				cancel()
				select {
				case r := <-readDone:
					resp.Body.Close()
					if r.n != 0 || r.err == nil || errors.Is(r.err, io.EOF) {
						log.Fatalf("FATAL: h2 watch #1 after client cancel returned n=%d err=%v (want non-EOF cancel error)", r.n, r.err)
					}
					log.Printf("APP: h2 watch #1 body blocked %s then unblocked on client cancel: %v", cancelAfter, r.err)
				case <-time.After(3 * time.Second):
					resp.Body.Close()
					log.Fatalf("FATAL: h2 watch #1 body Read did not unblock within 3s after client cancel")
				}
			}
			// Re-arm on attempt #2 to prove the open-at-stop mock serves
			// head-and-hold again without being exhausted.
			continue
		}

		// Hold open until process shutdown; any unexpected return (EOF, error,
		// or stray body bytes) while uncancelled is a failure.
		r := <-readDone
		resp.Body.Close()
		cancel()
		log.Fatalf("FATAL: h2 watch #%d body returned unexpectedly while uncancelled (n=%d err=%v)", attempt, r.n, r.err)
	}
}

func runNegatives(client *http.Client, depBase string) {
	// Open the negative streams only after the watch response head is received,
	// so every negative stream deterministically starts after the open-at-stop
	// watch on the multiplexed HTTP/2 connection.
	select {
	case <-watchCh:
	case <-time.After(5 * time.Second):
		log.Fatalf("FATAL: watch head not received before negatives")
	}
	log.Printf("APP: negatives start after watch head")
	// Negative 1: bodyless 204 No Content response.
	resp204, err := client.Get(depBase + "/v1/buckets/neg-204?watch=true")
	if err != nil {
		log.Fatalf("FATAL: neg-204 request failed: %v", err)
	}
	_, _ = io.Copy(io.Discard, resp204.Body)
	resp204.Body.Close()
	if resp204.ProtoMajor != 2 || resp204.StatusCode != http.StatusNoContent {
		log.Fatalf("FATAL: neg-204 unexpected response proto=%s status=%d", resp204.Proto, resp204.StatusCode)
	}
	log.Printf("APP: neg-204 completed (proto=%s status=%d)", resp204.Proto, resp204.StatusCode)

	// Negative 2: 200 with Content-Length: 0 (bodyless complete response).
	respCL0, err := client.Get(depBase + "/v1/buckets/neg-cl0?watch=true")
	if err != nil {
		log.Fatalf("FATAL: neg-cl0 request failed: %v", err)
	}
	_, _ = io.Copy(io.Discard, respCL0.Body)
	respCL0.Body.Close()
	if respCL0.ProtoMajor != 2 || respCL0.StatusCode != http.StatusOK {
		log.Fatalf("FATAL: neg-cl0 unexpected response proto=%s status=%d", respCL0.Proto, respCL0.StatusCode)
	}
	log.Printf("APP: neg-cl0 completed (proto=%s status=%d)", respCL0.Proto, respCL0.StatusCode)

	// Negative 3: client receives 200 head, holds 300ms, then cancels stream
	// well before record stop (RST_STREAM from client).
	cctx, ccancel := context.WithCancel(context.Background())
	creq, err := http.NewRequestWithContext(cctx, http.MethodGet, depBase+"/v1/buckets/neg-client-cancel?watch=true", nil)
	if err != nil {
		ccancel()
		log.Fatalf("FATAL: build neg-client-cancel: %v", err)
	}
	cresp, err := client.Do(creq)
	if err != nil {
		ccancel()
		log.Fatalf("FATAL: neg-client-cancel request failed: %v", err)
	}
	if cresp.ProtoMajor != 2 || cresp.StatusCode != http.StatusOK {
		cresp.Body.Close()
		ccancel()
		log.Fatalf("FATAL: neg-client-cancel unexpected response proto=%s status=%d", cresp.Proto, cresp.StatusCode)
	}
	time.Sleep(300 * time.Millisecond)
	ccancel()
	_, _ = io.ReadAll(cresp.Body)
	cresp.Body.Close()
	log.Printf("APP: neg-client-cancel cancelled by client before stop")

	// Negative 4: on SIGUSR1, open neg-short-quiet right before record stop so
	// its head arrives < 2s before SIGINT (below the quiet threshold).
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGUSR1)
	go func() {
		<-sigCh
		sresp, serr := client.Get(depBase + "/v1/buckets/neg-short-quiet?watch=true")
		if serr != nil {
			log.Printf("APP: neg-short-quiet error: %v", serr)
			return
		}
		log.Printf("APP: neg-short-quiet head received (proto=%s status=%d)", sresp.Proto, sresp.StatusCode)
		_, _ = io.Copy(io.Discard, sresp.Body)
		sresp.Body.Close()
	}()
}

func replayNegatives(client *http.Client, depBase string) {
	// Negative 1: 204 No Content must replay cleanly as recorded (status 204, 0 bytes).
	resp204, err := client.Get(depBase + "/v1/buckets/neg-204?watch=true")
	if err != nil {
		log.Fatalf("FATAL: replay neg-204 failed: %v", err)
	}
	b204, _ := io.ReadAll(resp204.Body)
	resp204.Body.Close()
	if resp204.ProtoMajor != 2 || resp204.StatusCode != http.StatusNoContent || len(b204) != 0 {
		log.Fatalf("FATAL: replay neg-204 unexpected response proto=%s status=%d bytes=%d", resp204.Proto, resp204.StatusCode, len(b204))
	}
	log.Printf("APP: replay neg-204 OK (proto=%s status=%d bytes=0)", resp204.Proto, resp204.StatusCode)

	// Negative 2: 200 Content-Length: 0 must replay cleanly as recorded (status 200, 0 bytes).
	respCL0, err := client.Get(depBase + "/v1/buckets/neg-cl0?watch=true")
	if err != nil {
		log.Fatalf("FATAL: replay neg-cl0 failed: %v", err)
	}
	bCL0, _ := io.ReadAll(respCL0.Body)
	respCL0.Body.Close()
	if respCL0.ProtoMajor != 2 || respCL0.StatusCode != http.StatusOK || len(bCL0) != 0 {
		log.Fatalf("FATAL: replay neg-cl0 unexpected response proto=%s status=%d cl=%d bytes=%d", respCL0.Proto, respCL0.StatusCode, respCL0.ContentLength, len(bCL0))
	}
	log.Printf("APP: replay neg-cl0 OK (proto=%s status=%d cl=%d bytes=0)", respCL0.Proto, respCL0.StatusCode, respCL0.ContentLength)

	// Negatives 3 & 4: client-cancelled and <2s short-quiet streams were NOT
	// recorded as open-at-stop, so replay must NOT hold them and must return a
	// clear miss/502 promptly.
	for _, name := range []string{"neg-client-cancel", "neg-short-quiet"} {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, depBase+"/v1/buckets/"+name+"?watch=true", nil)
		if err != nil {
			cancel()
			log.Fatalf("FATAL: replay %s build req: %v", name, err)
		}
		resp, err := client.Do(req)
		if err != nil {
			cancel()
			log.Fatalf("FATAL: replay %s timed out or errored (want prompt 502 miss, not hold): %v", name, err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		cancel()
		if resp.StatusCode != http.StatusBadGateway {
			log.Fatalf("FATAL: replay %s returned status=%d body=%q (want 502 miss)", name, resp.StatusCode, body)
		}
		log.Printf("APP: replay %s miss as expected (status=%d)", name, resp.StatusCode)
	}
}

func main() {
	listenAddr := flag.String("listen", "127.0.0.1:8199", "address to listen on")
	depBase := flag.String("dep", "http://127.0.0.1:9199", "base URL of h2dep")
	depMode := flag.String("dep-mode", "h2c", "dependency transport mode: h2c or tls")
	caCert := flag.String("ca-cert", "", "CA PEM file to trust in tls mode (added to system roots)")
	verifyCancelAfter := flag.Duration("verify-cancel-after", 0, "if > 0, verify watch #1 body stays blocked for this duration then unblocks on client cancel and re-arms")
	expectPartial := flag.Bool("watch-expect-partial", false, "expect watch #1 to deliver the exact initial body prefix before holding, and watch #2 to deliver 0 body bytes")
	payloadHex := flag.String("partial-payload-hex", "", "hex-encoded expected partial body prefix on watch #1")
	forbidDate := flag.Bool("forbid-date-header", false, "fail if the watch response contains a synthesized Date header")
	negatives := flag.Bool("run-negatives", false, "run negative HTTP/2 streams during recording")
	verifyNegatives := flag.Bool("replay-negatives", false, "verify negative HTTP/2 streams during replay")
	pidFile := flag.String("pid-file", "", "if set, write this process PID to the given file before starting")
	flag.Parse()

	if *payloadHex != "" {
		b, err := hex.DecodeString(*payloadHex)
		if err != nil {
			log.Fatalf("FATAL: bad -partial-payload-hex: %v", err)
		}
		partialWatchPayload = string(b)
	}
	if *pidFile != "" {
		if err := os.WriteFile(*pidFile, []byte(fmt.Sprintf("%d\n", os.Getpid())), 0o644); err != nil {
			log.Fatalf("FATAL: write pid file %s: %v", *pidFile, err)
		}
	}

	client := newH2Client(*depMode, *caCert)
	cfgURL := *depBase + "/v1/buckets/app-config"
	load(client, cfgURL)
	go watch(client, cfgURL, *verifyCancelAfter, *expectPartial, *forbidDate)
	if *negatives {
		runNegatives(client, *depBase)
	}
	if *verifyNegatives {
		replayNegatives(client, *depBase)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/hello", func(w http.ResponseWriter, _ *http.Request) {
		select {
		case <-watchCh:
		case <-time.After(3 * time.Second):
			http.Error(w, "h2 watch head not received", http.StatusServiceUnavailable)
			return
		}
		cfgMu.RLock()
		base := cfg.Keys["baseURL"]
		cfgMu.RUnlock()
		watchMu.Lock()
		ok := watchHead
		watchMu.Unlock()
		if !ok {
			http.Error(w, "h2 watch head not received", http.StatusServiceUnavailable)
			return
		}
		fmt.Fprintf(w, "docs at %s (h2-watch=head-open)\n", base)
	})
	log.Fatal(http.ListenAndServe(*listenAddr, mux))
}
