package proxy

import (
	"cmp"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"

	"go.keploy.io/server/v3/pkg/agent/containerkey"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
)

// What the proxy learns of a test set's recorded destinations is read from
// the mocks it is staged with: the MySQL ports it routes to the MySQL parser
// (deriveMysqlPorts), whether a built-in default MySQL port held another
// dependency, which a replay then serves on its client's bytes
// (recordedNotMysql), and which destinations were recorded speaking HTTP/2 or
// HTTP/1 (replayOffersH2 / replayTargetHasHTTP2Mock, for the ALPN a TLS client
// is offered across the set). Since a set's staging reads only what was
// recorded before its first test (keploy #4819), a destination whose mocks are
// all per-test and recorded inside tests would otherwise be unknown while the
// app starts and during unrelated test windows.
//
// So the agent keeps, as it stores the set (from resident mocks and from its
// on-disk store), the first mock it holds of each recorded destination those
// rules read (destinationKey, http1DestinationKey), and seeds them on the
// proxy when the store is published (SeedRecordedDestinations,
// SeedRecordedHTTP1Destinations). The proxy keeps them, and every staging
// derives from them as from the mocks it stages: what the recording says of
// its destinations is known across the whole set, read from the whole
// recording, bounded by its distinct destinations.
//
// The ports a recording reached, which keploy mock's loopback rules read
// (recordedPorts), are seeded the same way under the proven switch, where
// keploy mock replay stages as keploy test does (keploy #4970): a local
// dependency the recording reached only inside tests is a recorded port while
// the app starts and while each test runs, whose own mocks reach the proxy
// through the exact view, never staged. The store keeps the first mock of
// each port (reachedPortKey) beside the destinations' (LoadDestinations).
// Without the switch a set's ports are, as before, what its stagings stage.

// destinationKey identifies a recorded destination as the proxy's seeded
// rules read it: a MySQL mock's address (destAddr) with the recorded
// container it ran in and whether the test command started it (one key for
// every MySQL mock that names no address, which may be any default port's),
// an HTTP/2 mock's scheme and authority, which the h2 preference matches on,
// or, for any other dependency reached at a built-in default MySQL port
// (3306, 4000), that port, which decides how a replay serves a connection
// there (mysqlPortRegistry.recordedNotMysql). "" for any other mock.
func destinationKey(m *models.Mock) string {
	if m == nil {
		return ""
	}
	switch m.Kind {
	case models.MySQL:
		addr := m.Spec.Metadata["destAddr"]
		if addr == "" {
			return string(m.Kind)
		}
		key, _ := containerkey.Recorded(m)
		return strings.Join([]string{
			string(m.Kind), addr,
			m.Spec.Metadata["startedByTests"],
			key, m.Spec.Metadata[containerkey.InstanceKey],
		}, "\x00")
	case models.HTTP2:
		if m.Spec.HTTP2Req != nil && m.Spec.HTTP2Req.Authority != "" {
			return string(m.Kind) + "\x00" + m.Spec.HTTP2Req.Scheme + "://" + m.Spec.HTTP2Req.Authority
		}
	}
	if port, ok := defaultPortReached(m); ok {
		return "port\x00" + strconv.FormatUint(uint64(port), 10)
	}
	return ""
}

// defaultPortReached is the built-in default MySQL port (3306, 4000) a
// recorded mock of a dependency other than MySQL reached (otherDependencyPort),
// if it reached one.
func defaultPortReached(m *models.Mock) (uint32, bool) {
	port, ok := otherDependencyPort(m)
	return port, ok && isMysqlPort(port, nil)
}

// http1MockPort returns the concrete TCP port an HTTP/1 mock recorded
// reaching. An explicit port in authority or the scheme default of HTTPReq.URL
// wins; when neither names a port (the normal http.ReadRequest shape: Host
// http1MockPort returns the concrete TCP port an HTTP/1 mock recorded
// reaching, or 0 when the recording names neither a port/scheme nor
// Metadata["tls"] == "true" (legacy HTTPS or plaintext recordings whose Host
// header omits the port and whose URL is path-only, matching httpMockCalled's
// pt == 0 handling across default ports 80 and 443).
func http1MockPort(mk *models.Mock, authority string) int {
	if pt := httpMockPort(authority, mk.Spec.HTTPReq.URL); pt > 0 {
		return pt
	}
	if mk.Spec.Metadata != nil && strings.EqualFold(mk.Spec.Metadata["tls"], "true") {
		return 443
	}
	return 0
}

// http1DestinationKey identifies a recorded HTTP/1 destination (host and port)
// so the replay ALPN decision knows which hosts spoke HTTP/1 across the whole
// test set without changing destinationKey or DiskMocks.LoadDestinations.
func http1DestinationKey(m *models.Mock) string {
	if m == nil || m.Kind != models.HTTP || m.Spec.HTTPReq == nil {
		return ""
	}
	authority, ok := m.RecordedDestination()
	if !ok {
		return ""
	}
	host := strings.ToLower(strings.TrimSuffix(authorityHost(authority), "."))
	if host == "" {
		return ""
	}
	return host + "\x00" + strconv.Itoa(http1MockPort(m, authority))
}

// SelectRecordedDestinations returns, in recorded order, the earliest mock from
// lists for each recorded destination (destinationKey) and, under the proven
// switch, each port reached (reachedPortKey). Used to seed resident mock sets
// alongside DiskMocks.LoadDestinations. Returns nil when none match.
func SelectRecordedDestinations(lists ...[]*models.Mock) []*models.Mock {
	proven := provenswitch.ExactMatching()
	firstByKey := map[string]*models.Mock{}
	for _, list := range lists {
		for _, m := range list {
			if m == nil {
				continue
			}
			keys := [2]string{destinationKey(m), ""}
			n := 1
			if proven {
				keys[1] = reachedPortKey(m)
				n = 2
			}
			reqTs := placeNano(m.Spec.ReqTimestampMock)
			for i := 0; i < n; i++ {
				k := keys[i]
				if k == "" {
					continue
				}
				if prev, ok := firstByKey[k]; !ok || reqTs < placeNano(prev.Spec.ReqTimestampMock) {
					firstByKey[k] = m
				}
			}
		}
	}
	return uniqueSortedMocks(firstByKey)
}

// SelectRecordedHTTP1Destinations returns, in recorded order, the earliest
// HTTP/1 mock from lists for each HTTP/1 destination (http1DestinationKey).
// Used to seed resident mock sets alongside DiskMocks.LoadHTTP1Destinations.
// Returns nil when none match.
func SelectRecordedHTTP1Destinations(lists ...[]*models.Mock) []*models.Mock {
	firstByKey := map[string]*models.Mock{}
	for _, list := range lists {
		for _, m := range list {
			k := http1DestinationKey(m)
			if k == "" {
				continue
			}
			reqTs := placeNano(m.Spec.ReqTimestampMock)
			if prev, ok := firstByKey[k]; !ok || reqTs < placeNano(prev.Spec.ReqTimestampMock) {
				firstByKey[k] = m
			}
		}
	}
	return uniqueSortedMocks(firstByKey)
}

func uniqueSortedMocks(byKey map[string]*models.Mock) []*models.Mock {
	if len(byKey) == 0 {
		return nil
	}
	seen := make(map[*models.Mock]struct{}, len(byKey))
	out := make([]*models.Mock, 0, len(byKey))
	for _, m := range byKey {
		if _, dup := seen[m]; dup {
			continue
		}
		seen[m] = struct{}{}
		out = append(out, m)
	}
	slices.SortFunc(out, func(a, b *models.Mock) int {
		if c := cmp.Compare(placeNano(a.Spec.ReqTimestampMock), placeNano(b.Spec.ReqTimestampMock)); c != 0 {
			return c
		}
		return cmp.Compare(a.Name, b.Name)
	})
	return out
}

// recordedH1 is one destination a recording reached speaking HTTP/1: its
// recorded host (lower case, trailing dot trimmed) and concrete port (> 0).
type recordedH1 struct {
	host string
	port int
}

// recordedHTTP1 holds the HTTP/1 destinations of the stored set's recording
// (SeedRecordedHTTP1Destinations), replaced whole with each store.
type recordedHTTP1 struct {
	dests atomic.Pointer[[]recordedH1]
}

func (r *recordedHTTP1) seed(mocks []*models.Mock) {
	var out []recordedH1
	seen := map[recordedH1]struct{}{}
	for _, mk := range mocks {
		if mk == nil || mk.Kind != models.HTTP || mk.Spec.HTTPReq == nil {
			continue
		}
		authority, ok := mk.RecordedDestination()
		if !ok {
			continue
		}
		host := strings.ToLower(strings.TrimSuffix(authorityHost(authority), "."))
		if host == "" {
			continue
		}
		entry := recordedH1{host: host, port: http1MockPort(mk, authority)}
		if _, dup := seen[entry]; dup {
			continue
		}
		seen[entry] = struct{}{}
		out = append(out, entry)
	}
	r.dests.Store(&out)
}

// lookup reports whether the HTTP/1 destination index has been seeded (seeded)
// and whether the stored set's recording reached host:port speaking HTTP/1
// (matched). Explicit ports and tls="true" entries match exact port; portless
// recordings without tls metadata (port == 0) match default ports 80 and 443
// (matching httpMockCalled's pt == 0 handling for legacy HTTPS recordings)
// without wildcarding non-default ports such as 8443.
func (r *recordedHTTP1) lookup(host string, port uint32) (seeded, matched bool) {
	d := r.dests.Load()
	if d == nil {
		return false, false
	}
	if host == "" {
		return true, false
	}
	for _, h := range *d {
		if sameHostName(h.host, host) && (int64(h.port) == int64(port) || (h.port == 0 && (port == 80 || port == 443))) {
			return true, true
		}
	}
	return true, false
}

// has reports whether the stored set's recording reached host:port speaking
// HTTP/1.
func (r *recordedHTTP1) has(host string, port uint32) bool {
	_, matched := r.lookup(host, port)
	return matched
}

// hasAnyOnPort reports whether the stored set's recording reached any HTTP/1
// destination at port. Portless HTTP/1 mocks resolve to port 443 when tagged
// with tls="true" (or https://) and port 80 otherwise, rather than matching
// every port.
func (r *recordedHTTP1) hasAnyOnPort(port uint32) bool {
	d := r.dests.Load()
	if d == nil {
		return false
	}
	for _, h := range *d {
		p := h.port
		if p == 0 {
			p = 80
		}
		if int64(p) == int64(port) {
			return true
		}
	}
	return false
}

// recordedH2 is one destination a recording reached speaking HTTP/2: its
// authority's host (lower case) and port.
type recordedH2 struct {
	host string
	port int
}

// recordedHTTP2 holds the HTTP/2 destinations of the stored set's recording
// (SeedRecordedDestinations), replaced whole with each store.
type recordedHTTP2 struct {
	dests atomic.Pointer[[]recordedH2]
}

func (r *recordedHTTP2) seed(mocks []*models.Mock) {
	var out []recordedH2
	for _, mk := range mocks {
		if mk == nil || mk.Kind != models.HTTP2 || mk.Spec.HTTP2Req == nil {
			continue
		}
		h, pt := hostPortFromAuthority(mk.Spec.HTTP2Req.Authority, mk.Spec.HTTP2Req.Scheme)
		out = append(out, recordedH2{host: strings.ToLower(h), port: pt})
	}
	r.dests.Store(&out)
}

// has reports whether the stored set's recording reached sniHost:port
// speaking HTTP/2, by the rule replayTargetHasHTTP2Mock applies to the mocks
// it is staged with (http2DestMatches).
func (r *recordedHTTP2) has(sniHost string, port uint32) bool {
	d := r.dests.Load()
	if d == nil {
		return false
	}
	for _, h := range *d {
		if http2DestMatches(h.host, h.port, sniHost, port) {
			return true
		}
	}
	return false
}

// SeedRecordedDestinations tells the proxy the stored set's recorded
// destinations, the first mock of each from the agent's resident mocks and
// on-disk store (SelectRecordedDestinations, DiskMocks.LoadDestinations). Each
// store's seed replaces the previous store's, and an empty store clears it.
// Nothing is derived here: every staging derives the MySQL ports, and what the
// default ports held, from the seed beside what it stages
// (seededDestinations), so a session's reset of what was derived (Mock marks
// the MySQL ports stale) never loses it, whichever comes first. The HTTP/2
// destinations are read across every phase of the set alongside
// SeedRecordedHTTP1Destinations (replayOffersH2 / replayTargetHasHTTP2Mock).
// Satisfies the agent's optional RecordedDestinationsSeeder.
func (p *Proxy) SeedRecordedDestinations(mocks []*models.Mock) {
	// Kept is what a staging's derivation reads of each mock, not the mock,
	// so nothing recorded stays resident: a MySQL mock's kind and metadata,
	// and, of another dependency reached at a built-in default MySQL port,
	// its kind and the address it reached there (otherDependencyAddr), which
	// tells a replay that port held something other than MySQL. Under the
	// proven switch the store also keeps the first mock of each port reached
	// (reachedPortKey): one of no recorded destination (destinationKey "")
	// feeds none of these rules, being no MySQL mock, at no default MySQL
	// port, and of no HTTP/2 authority.
	var seeded []*models.Mock
	for _, mk := range mocks {
		switch {
		case mk == nil:
		case mk.Kind == models.MySQL:
			seeded = append(seeded, &models.Mock{Kind: mk.Kind, Spec: models.MockSpec{Metadata: mk.Spec.Metadata}})
		default:
			if _, ok := defaultPortReached(mk); ok {
				seeded = append(seeded, &models.Mock{Kind: mk.Kind, Spec: models.MockSpec{
					Metadata: map[string]string{"destAddr": otherDependencyAddr(mk)},
				}})
			}
		}
	}
	p.seededDests.Store(&seeded)
	p.recordedH2.seed(mocks)
	// The ports, of the mocks the store keeps of each (reachedPortKey), and
	// none without the proven switch, where a set's ports are what its
	// stagings stage.
	if provenswitch.ExactMatching() {
		recorded.seed(mocks)
	} else {
		recorded.seed(nil)
	}
}

// SeedRecordedHTTP1Destinations tells the proxy the stored set's recorded
// HTTP/1 destinations across the whole recording so an HTTP/1-only host on a
// port shared with HTTP/2 mocks stays on HTTP/1 across every test window. Each
// store's seed replaces the previous store's.
// Satisfies the agent's optional RecordedHTTP1DestinationsSeeder.
func (p *Proxy) SeedRecordedHTTP1Destinations(mocks []*models.Mock) {
	p.recordedH1.seed(mocks)
}

// seededDestinations is the stored set's seeded recorded destinations
// (SeedRecordedDestinations), nil before any.
func (p *Proxy) seededDestinations() []*models.Mock {
	if s := p.seededDests.Load(); s != nil {
		return *s
	}
	return nil
}
