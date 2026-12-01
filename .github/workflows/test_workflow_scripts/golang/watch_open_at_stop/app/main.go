// Command app is the application under test for the watch_open_at_stop E2E lane.
// On boot it loads config from dep (GET /v1/buckets/app-config), opens a
// background long-poll watch (GET /v1/buckets/app-config?watch=true) that exits
// with FATAL on any non-200 or empty body, and serves GET /hello. With
// -status-poll enabled (E7), it also polls GET /status every 200ms and logs
// every answered poll.
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"sync"
	"time"
)

type bucket struct {
	Version int               `json:"version"`
	Keys    map[string]string `json:"keys"`
}

var (
	cfgMu sync.RWMutex
	cfg   bucket
)

func load(cfgURL string) {
	resp, err := http.Get(cfgURL)
	if err != nil {
		log.Fatalf("FATAL: config fetch failed: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		body, _ := io.ReadAll(resp.Body)
		log.Fatalf("FATAL: config fetch failed: %d %q", resp.StatusCode, body)
	}
	var b bucket
	if err := json.NewDecoder(resp.Body).Decode(&b); err != nil {
		log.Fatalf("FATAL: config decode failed: %v", err)
	}
	cfgMu.Lock()
	cfg = b
	cfgMu.Unlock()
	log.Printf("APP: config loaded: %+v", b)
}

func watch(cfgURL string) {
	client := &http.Client{Timeout: 30 * time.Minute} // longer than the recording
	for {
		start := time.Now()
		resp, err := client.Get(cfgURL + "?watch=true")
		if err != nil {
			log.Printf("APP: watch error after %s: %v", time.Since(start), err)
			time.Sleep(100 * time.Millisecond)
			continue // timeout: re-arm the watch, as a real SDK does
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		log.Printf("APP: watch answered after %s: %s %q body_len=%d", time.Since(start), resp.Proto, resp.Status, len(body))
		if resp.StatusCode != 200 {
			log.Fatalf("FATAL: config watch failed: %d %q", resp.StatusCode, body)
		}
		var b bucket
		if err := json.Unmarshal(body, &b); err != nil {
			log.Fatalf("FATAL: config watch returned no value: %v", err) // the 204 case
		}
		cfgMu.Lock()
		cfg = b
		cfgMu.Unlock()
	}
}

func pollStatus(statusURL string) {
	client := &http.Client{Timeout: 30 * time.Minute}
	for i := 1; ; i++ {
		start := time.Now()
		resp, err := client.Get(statusURL)
		if err != nil {
			log.Printf("APP: status poll #%d error after %s: %v", i, time.Since(start), err)
			time.Sleep(200 * time.Millisecond)
			continue
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != 200 {
			log.Fatalf("FATAL: status poll #%d failed: %d %q", i, resp.StatusCode, body)
		}
		log.Printf("APP: status poll #%d answered %d in %s", i, resp.StatusCode, time.Since(start))
		time.Sleep(200 * time.Millisecond)
	}
}

func main() {
	listenAddr := flag.String("listen", "127.0.0.1:8099", "address to listen on")
	depBase := flag.String("dep", "http://127.0.0.1:9099", "base URL of dep")
	statusPoll := flag.Bool("status-poll", false, "poll GET /status every 200ms (E7)")
	flag.Parse()

	cfgURL := *depBase + "/v1/buckets/app-config"
	load(cfgURL)
	go watch(cfgURL)
	if *statusPoll {
		go pollStatus(*depBase + "/status")
	}

	http.HandleFunc("/hello", func(w http.ResponseWriter, _ *http.Request) {
		cfgMu.RLock()
		base := cfg.Keys["baseURL"]
		cfgMu.RUnlock()
		fmt.Fprintf(w, "docs at %s\n", base)
	})
	log.Fatal(http.ListenAndServe(*listenAddr, nil))
}
