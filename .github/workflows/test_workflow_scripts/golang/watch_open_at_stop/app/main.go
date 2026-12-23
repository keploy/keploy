// Command app is the application under test for the watch_open_at_stop E2E lane.
// On boot it loads config from dep (GET /v1/buckets/app-config), opens a
// background long-poll watch (GET /v1/buckets/app-config?watch=true) that exits
// with FATAL on any non-200 or empty body, and serves GET /hello. With
// -status-poll enabled (E7), it also polls GET /status every 200ms and logs
// every answered poll. With -rearm-on-hello (E8e), each GET /hello closes the
// open watch and opens a new one, as an SDK that reconnects its watch does, and
// logs how many body bytes each closed watch had read; with -fetch-on-hello it
// also loads the config again, so each test has recordings of its own.
package main

import (
	"context"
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

var (
	watchMu     sync.Mutex
	watchCancel context.CancelFunc
)

// rearmWatch closes the open watch; watch's loop opens a new one.
func rearmWatch() {
	watchMu.Lock()
	defer watchMu.Unlock()
	if watchCancel != nil {
		watchCancel()
	}
}

func watch(cfgURL string) {
	client := &http.Client{Timeout: 30 * time.Minute} // longer than the recording
	for n := 1; ; n++ {
		start := time.Now()
		ctx, cancel := context.WithCancel(context.Background())
		watchMu.Lock()
		watchCancel = cancel
		watchMu.Unlock()
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, cfgURL+"?watch=true", nil)
		resp, err := client.Do(req)
		if err != nil {
			cancel()
			if ctx.Err() != nil {
				log.Printf("APP: watch#%d re-armed before its head", n)
				continue
			}
			log.Printf("APP: watch error after %s: %v", time.Since(start), err)
			time.Sleep(100 * time.Millisecond)
			continue // timeout: re-arm the watch, as a real SDK does
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if ctx.Err() != nil {
			log.Printf("APP: watch#%d re-armed after %s: %s %q, read %d body bytes", n, time.Since(start), resp.Proto, resp.Status, len(body))
			continue
		}
		cancel()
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
	rearmOnHello := flag.Bool("rearm-on-hello", false, "each GET /hello closes the open watch and opens a new one (E8e)")
	fetchOnHello := flag.Bool("fetch-on-hello", false, "each GET /hello loads the config again (E8e: every test window has its own recordings, so replay stages each window's mocks anew)")
	flag.Parse()

	cfgURL := *depBase + "/v1/buckets/app-config"
	load(cfgURL)
	go watch(cfgURL)
	if *statusPoll {
		go pollStatus(*depBase + "/status")
	}

	http.HandleFunc("/hello", func(w http.ResponseWriter, _ *http.Request) {
		if *rearmOnHello {
			rearmWatch()
			time.Sleep(500 * time.Millisecond) // the new watch is served within this test
		}
		if *fetchOnHello {
			load(cfgURL)
		}
		cfgMu.RLock()
		base := cfg.Keys["baseURL"]
		cfgMu.RUnlock()
		fmt.Fprintf(w, "docs at %s\n", base)
	})
	log.Fatal(http.ListenAndServe(*listenAddr, nil))
}
