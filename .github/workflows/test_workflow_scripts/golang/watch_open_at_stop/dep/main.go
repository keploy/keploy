// Command dep is the upstream dependency for the watch_open_at_stop E2E lane.
// It runs outside keploy and serves:
//
//   - GET /v1/buckets/app-config: plain JSON config response (200).
//   - GET /v1/buckets/app-config?watch=true: long-poll watch held open until
//     the client disconnects. With -watch-sends-head (E8) the watch sends its
//     response head at once (200, chunked) and holds the body, as config
//     services that answer a watch's head before the value changes do.
//   - GET /status: answered immediately with 200 {"status":"ok"} until
//     GET /status-hold is called, after which subsequent /status calls are held
//     open until the client disconnects (so E7 records both answered and
//     open-at-stop mocks with the identical request).
//   - GET /status-hold: switches /status into hold mode.
//   - GET /status-stats: returns "answered=<n> held=<m>" for event-driven waits.
package main

import (
	"flag"
	"fmt"
	"log"
	"net/http"
	"sync/atomic"
)

func main() {
	listenAddr := flag.String("listen", "127.0.0.1:9099", "address to listen on")
	watchSendsHead := flag.Bool("watch-sends-head", false, "send the watch's response head at once and hold its body (E8)")
	watchSendsPartialChunk := flag.Bool("watch-sends-partial-chunk", false, "send the watch's response head and a first body chunk, then hold the rest (E8e)")
	flag.Parse()

	var (
		holdStatus     atomic.Bool
		statusAnswered atomic.Int64
		statusHeld     atomic.Int64
	)

	http.HandleFunc("/v1/buckets/app-config", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("watch") == "true" {
			if *watchSendsHead || *watchSendsPartialChunk {
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("X-Config-Bucket-Version", "1")
				w.WriteHeader(http.StatusOK)
				if *watchSendsPartialChunk {
					_, _ = fmt.Fprint(w, `{"event":"init"}`+"\n")
				}
				if f, ok := w.(http.Flusher); ok {
					f.Flush() // the head (and optional initial chunk) now; the rest never comes
				}
				log.Printf("dep: watch head sent to %s", r.RemoteAddr)
			}
			log.Printf("dep: watch open from %s", r.RemoteAddr)
			// Long-poll: the value never changes during the recording,
			// so the server holds the request until the client goes away.
			<-r.Context().Done()
			log.Printf("dep: watch from %s ended by the client: %v", r.RemoteAddr, r.Context().Err())
			return
		}
		log.Printf("dep: plain fetch from %s", r.RemoteAddr)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"name":"app-config","version":1,"keys":{"baseURL":"http://docs.internal/v1"}}`)
	})

	http.HandleFunc("/status", func(w http.ResponseWriter, r *http.Request) {
		if holdStatus.Load() {
			statusHeld.Add(1)
			log.Printf("dep: status held open from %s", r.RemoteAddr)
			<-r.Context().Done()
			log.Printf("dep: status from %s ended by the client: %v", r.RemoteAddr, r.Context().Err())
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"status":"ok"}`)
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		statusAnswered.Add(1)
	})

	http.HandleFunc("/status-hold", func(w http.ResponseWriter, _ *http.Request) {
		holdStatus.Store(true)
		fmt.Fprint(w, "holding\n")
	})

	http.HandleFunc("/status-stats", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprintf(w, "answered=%d held=%d\n", statusAnswered.Load(), statusHeld.Load())
	})

	log.Printf("dep: listening on %s", *listenAddr)
	log.Fatal(http.ListenAndServe(*listenAddr, nil))
}
