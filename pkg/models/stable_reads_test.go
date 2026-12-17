package models

import (
	"testing"
	"time"
	"unsafe"
)

// stableTestKind is a kind only these tests declare reads for.
const stableTestKind Kind = "StableReadTest"

// stableAt is the base time of the stable-read tests' recordings.
var stableAt = time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)

// registerStableTestReads declares stableTestKind's reads for one test: a
// mock is a read when its HTTPReq (payload) is set; its URL is what it read,
// its body what it was answered, and a "stable" header the parser's verdict.
func registerStableTestReads(t *testing.T) {
	t.Helper()
	t.Setenv("KEPLOY_PROVEN", "")
	t.Cleanup(RegisterStableRead(stableTestKind, func(m *Mock) (StableRead, bool) {
		r := m.Spec.HTTPReq
		if r == nil {
			return StableRead{}, false
		}
		return StableRead{Read: r.URL, Answer: r.Body, Stable: r.Header["stable"] == "yes"}, true
	}))
}

// stableTestMock is a per-test recording of read, answered answer, at
// stableAt plus at, on connection conn.
func stableTestMock(name, read, answer string, stable bool, at time.Duration, conn string) *Mock {
	h := map[string]string{}
	if stable {
		h["stable"] = "yes"
	}
	return &Mock{
		Version: "api.keploy.io/v1beta1",
		Name:    name,
		Kind:    stableTestKind,
		Spec: MockSpec{
			Metadata:         map[string]string{"type": "mocks", MetadataLifetimeKey: "perTest", "connID": conn},
			HTTPReq:          &HTTPReq{URL: read, Body: answer, Header: h},
			ReqTimestampMock: stableAt.Add(at),
			ResTimestampMock: stableAt.Add(at + time.Millisecond),
		},
	}
}

// stableTestWindows are three test windows: [0s,10s], [20s,30s], [40s,50s].
func stableTestWindows() []TestWindow {
	var ws []TestWindow
	for i := 0; i < 3; i++ {
		start := stableAt.Add(time.Duration(i*20) * time.Second)
		ws = append(ws, TestWindow{TestCase: "test-" + string(rune('1'+i)), Start: start, End: start.Add(10 * time.Second)})
	}
	return ws
}

func names(ms []*Mock) map[string]bool {
	out := map[string]bool{}
	for _, m := range ms {
		out[m.Name] = true
	}
	return out
}

func TestServeStableReadsAsSession(t *testing.T) {
	registerStableTestReads(t)
	ws := stableTestWindows()
	cases := []struct {
		name     string
		filtered []*Mock
		session  []*Mock
		want     []string // promoted
	}{
		{
			name: "same read, two windows, alike answers: session",
			filtered: []*Mock{
				stableTestMock("a1", "q", "x", false, 1*time.Second, "1"),
				stableTestMock("a2", "q", "x", false, 21*time.Second, "1"),
			},
			want: []string{"a1", "a2"},
		},
		{
			name: "same read, one window, two connections, alike answers: session",
			filtered: []*Mock{
				stableTestMock("c1", "q", "x", false, 1*time.Second, "1"),
				stableTestMock("c2", "q", "x", false, 2*time.Second, "2"),
			},
			want: []string{"c1", "c2"},
		},
		{
			name: "same read, two windows, answers differ: per test",
			filtered: []*Mock{
				stableTestMock("d1", "q", "x", false, 1*time.Second, "1"),
				stableTestMock("d2", "q", "y", false, 21*time.Second, "2"),
			},
		},
		{
			name: "answers differ, the parser says stable: still per test",
			filtered: []*Mock{
				stableTestMock("e1", "q", "x", true, 1*time.Second, "1"),
				stableTestMock("e2", "q", "y", true, 21*time.Second, "1"),
			},
		},
		{
			name:     "recorded once, the parser says stable: session",
			filtered: []*Mock{stableTestMock("s1", "q", "x", true, 1*time.Second, "1")},
			want:     []string{"s1"},
		},
		{
			name:     "recorded once, not stable by itself: per test",
			filtered: []*Mock{stableTestMock("o1", "q", "x", false, 1*time.Second, "1")},
		},
		{
			name: "twice in one window on one connection, not stable by itself: per test",
			filtered: []*Mock{
				stableTestMock("w1", "q", "x", false, 1*time.Second, "1"),
				stableTestMock("w2", "q", "x", false, 2*time.Second, "1"),
			},
		},
		{
			name: "twice in one window on one connection, stable by one recording only: per test",
			filtered: []*Mock{
				stableTestMock("m1", "q", "x", true, 1*time.Second, "1"),
				stableTestMock("m2", "q", "x", false, 2*time.Second, "1"),
			},
		},
		{
			name: "before every window and in one: two windows",
			filtered: []*Mock{
				stableTestMock("b1", "q", "x", false, -5*time.Second, "1"),
				stableTestMock("b2", "q", "x", false, 1*time.Second, "1"),
			},
			want: []string{"b1", "b2"},
		},
		{
			name: "other reads are other groups",
			filtered: []*Mock{
				stableTestMock("g1", "q1", "x", false, 1*time.Second, "1"),
				stableTestMock("g2", "q2", "x", false, 21*time.Second, "2"),
			},
		},
		{
			name: "the session pool answered it otherwise: per test",
			filtered: []*Mock{
				stableTestMock("p1", "q", "x", false, 1*time.Second, "1"),
				stableTestMock("p2", "q", "x", false, 21*time.Second, "2"),
			},
			session: []*Mock{func() *Mock {
				m := stableTestMock("p0", "q", "z", false, 0, "0")
				m.Spec.Metadata["type"] = "config"
				m.Spec.Metadata[MetadataLifetimeKey] = "session"
				return m
			}()},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			before := map[*Mock]Lifetime{}
			for _, m := range tc.filtered {
				m.DeriveLifetime()
				before[m] = m.TestModeInfo.Lifetime
			}
			f, u := ServeStableReadsAsSession(tc.filtered, tc.session, nil, nil, ws)
			gotF, gotU := names(f), names(u)
			for _, m := range tc.filtered {
				promoted := false
				for _, w := range tc.want {
					promoted = promoted || w == m.Name
				}
				if promoted == gotF[m.Name] || promoted != gotU[m.Name] {
					t.Errorf("%s: per-test %v, session %v; want promoted=%v", m.Name, gotF[m.Name], gotU[m.Name], promoted)
				}
				if m.TestModeInfo.Lifetime != before[m] {
					t.Errorf("%s: the stored mock's lifetime changed to %v", m.Name, m.TestModeInfo.Lifetime)
				}
			}
			for _, m := range u {
				if gotF[m.Name] {
					continue
				}
				if _, recorded := before[m]; recorded {
					t.Errorf("%s: the session pool holds the stored mock, not a copy", m.Name)
				}
				if !names(tc.session)[m.Name] && (m.TestModeInfo.Lifetime != LifetimeSession || !m.TestModeInfo.LifetimeDerived || m.TestModeInfo.IsFiltered) {
					t.Errorf("%s: served with lifetime %v derived %v filtered %v; want a derived session mock",
						m.Name, m.TestModeInfo.Lifetime, m.TestModeInfo.LifetimeDerived, m.TestModeInfo.IsFiltered)
				}
			}
		})
	}
}

// A read the mapping prune left out of the run's per-test pool is proven by
// the whole set's recordings and served all the same.
func TestServeStableReadsAsSessionServesAPrunedProvenRead(t *testing.T) {
	registerStableTestReads(t)
	a := stableTestMock("a1", "q", "x", false, 1*time.Second, "1")
	b := stableTestMock("a2", "q", "x", false, 21*time.Second, "2")
	other := stableTestMock("o", "q2", "x", false, 41*time.Second, "3")
	f, u := ServeStableReadsAsSession([]*Mock{other}, nil, []*Mock{a, b, other}, nil, stableTestWindows())
	if got := names(f); len(got) != 1 || !got["o"] {
		t.Fatalf("per-test pool %v; want only o", got)
	}
	if got := names(u); len(got) != 2 || !got["a1"] || !got["a2"] {
		t.Fatalf("session pool %v; want the pruned proven reads a1, a2", got)
	}
}

// Session and connection mocks, and kinds that declare no reads, are left as
// they are.
func TestServeStableReadsAsSessionLeavesOthers(t *testing.T) {
	registerStableTestReads(t)
	sess := stableTestMock("sess", "q", "x", true, 1*time.Second, "1")
	sess.Spec.Metadata["type"] = "config"
	sess.Spec.Metadata[MetadataLifetimeKey] = "session"
	undeclared := stableTestMock("http", "q", "x", true, 1*time.Second, "1")
	undeclared.Kind = HTTP
	f, u := ServeStableReadsAsSession([]*Mock{undeclared}, []*Mock{sess}, nil, nil, stableTestWindows())
	if len(f) != 1 || f[0] != undeclared || len(u) != 1 || u[0] != sess {
		t.Fatalf("pools changed: per-test %v, session %v", names(f), names(u))
	}
}

// A mock whose payload is left on disk keeps its read as worked out before.
func TestStableReadOfKeptWithThePayloadOnDisk(t *testing.T) {
	registerStableTestReads(t)
	m := stableTestMock("a", "q", "x", true, time.Second, "1")
	m.DeriveLifetime()
	want, ok := StableReadOf(m)
	if !ok {
		t.Fatal("no read before the payload was left on disk")
	}
	m.LeavePayloadOnDisk(&fileSource{}, PayloadAt{Name: "a"})
	if m.Spec.HTTPReq != nil {
		t.Fatal("the payload is still in memory")
	}
	got, ok := StableReadOf(m)
	if !ok || got != want {
		t.Fatalf("on disk: %+v %v; want %+v", got, ok, want)
	}
	nr := stableTestMock("b", "q", "x", true, time.Second, "1")
	nr.Spec.HTTPReq = nil
	nr.Spec.HTTPResp = &HTTPResp{}
	nr.LeavePayloadOnDisk(&fileSource{}, PayloadAt{Name: "b"})
	if _, ok := StableReadOf(nr); ok {
		t.Fatal("a mock that is no read has a read on disk")
	}
}

// filtered may hold copies of the set's mocks (a mock file's window filter
// copies them): a mock is the same mock by name, moved once, never served
// from both pools.
func TestServeStableReadsAsSessionMovesCopiesByName(t *testing.T) {
	registerStableTestReads(t)
	a := stableTestMock("a1", "q", "x", false, 1*time.Second, "1")
	b := stableTestMock("a2", "q", "x", false, 21*time.Second, "2")
	f, u := ServeStableReadsAsSession([]*Mock{a.DeepCopy(), b.DeepCopy()}, nil, []*Mock{a, b}, nil, stableTestWindows())
	if len(f) != 0 {
		t.Fatalf("per-test pool %v; want the proven reads moved out", names(f))
	}
	if len(u) != 2 || !names(u)["a1"] || !names(u)["a2"] {
		t.Fatalf("session pool %v; want a1 and a2 once each", names(u))
	}
}

// A mock the session pool already serves by name (a worker-rule mock
// ServeAsSession moved there) is not served a second time.
func TestServeStableReadsAsSessionServesAMockOnce(t *testing.T) {
	registerStableTestReads(t)
	a := stableTestMock("a1", "q", "x", false, 1*time.Second, "1")
	b := stableTestMock("a2", "q", "x", false, 21*time.Second, "2")
	worker := servedStable(a)
	f, u := ServeStableReadsAsSession([]*Mock{a, b}, []*Mock{worker}, []*Mock{a, b}, nil, stableTestWindows())
	if len(f) != 0 {
		t.Fatalf("per-test pool %v; want a1 and a2 moved out", names(f))
	}
	if len(u) != 2 || u[0] != worker || u[1].Name != "a2" {
		t.Fatalf("session pool %v; want the worker copy of a1 once, and a2", names(u))
	}
}

// Under the proven switch a test is answered only from what it owns: no
// read is served session-wide.
func TestServeStableReadsAsSessionNotUnderTheProvenSwitch(t *testing.T) {
	registerStableTestReads(t)
	t.Setenv("KEPLOY_PROVEN", "1")
	a := stableTestMock("a1", "q", "x", true, 1*time.Second, "1")
	b := stableTestMock("a2", "q", "x", true, 21*time.Second, "2")
	f, u := ServeStableReadsAsSession([]*Mock{a, b}, nil, nil, nil, stableTestWindows())
	if len(f) != 2 || len(u) != 0 {
		t.Fatalf("per-test pool %v, session pool %v; want both per test", names(f), names(u))
	}
}

// A recording belongs to the window the replay gives it to: one inside two
// overlapping windows (concurrent tests) to the earliest-starting, one just
// past a window's end (within MockWindowEdgeSkew) to that window. Neither
// makes a second window of the test's own recordings.
func TestStableReadsCountTheWindowsTheReplayGivesRecordingsTo(t *testing.T) {
	registerStableTestReads(t)
	long := TestWindow{TestCase: "long", Start: stableAt, End: stableAt.Add(100 * time.Second)}
	short := TestWindow{TestCase: "short", Start: stableAt.Add(10 * time.Second), End: stableAt.Add(20 * time.Second)}
	for _, tc := range []struct {
		name    string
		windows []TestWindow
		at      [2]time.Duration
	}{
		{"inside the short window and after it, both inside the long one", []TestWindow{long, short}, [2]time.Duration{15 * time.Second, 50 * time.Second}},
		{"inside a window and just past its end", []TestWindow{short}, [2]time.Duration{15 * time.Second, 20*time.Second + MockWindowEdgeSkew/2}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := stableTestMock("a1", "q", "x", false, tc.at[0], "1")
			b := stableTestMock("a2", "q", "x", false, tc.at[1], "1")
			b.Spec.ResTimestampMock = b.Spec.ReqTimestampMock
			if got := StableReads([]*Mock{a, b}, nil, tc.windows); len(got) != 0 {
				t.Fatalf("promoted %d recordings of one test's read; want none (one window, one connection)", len(got))
			}
		})
	}
}

// The read a mock whose payload is on disk keeps is counted in its index
// entry's cost.
func TestStableReadCountedInTheIndexEntry(t *testing.T) {
	registerStableTestReads(t)
	read := stableTestMock("a", "q", "x", true, time.Second, "1")
	read.LeavePayloadOnDisk(&fileSource{}, PayloadAt{Name: "a"})
	none := stableTestMock("a", "q", "x", true, time.Second, "1")
	none.Spec.HTTPReq = nil
	none.Spec.HTTPResp = &HTTPResp{}
	none.LeavePayloadOnDisk(&fileSource{}, PayloadAt{Name: "a"})
	sr, _ := StableReadOf(read)
	if got, least := read.IndexEntryBytes()-none.IndexEntryBytes(), int64(unsafe.Sizeof(sr))+int64(len(sr.Read)+len(sr.Answer)); got < least {
		t.Fatalf("the kept read adds %d bytes to the index entry's cost, want at least %d", got, least)
	}
}

// A name two of the set's mocks share names no one mock: a proven read that
// shares its name with another mock is not moved, nor is the other.
func TestServeStableReadsAsSessionSkipsASharedName(t *testing.T) {
	registerStableTestReads(t)
	a := stableTestMock("a1", "q", "x", false, 1*time.Second, "1")
	b := stableTestMock("a2", "q", "x", false, 21*time.Second, "2")
	twin := stableTestMock("a1", "other", "y", false, 41*time.Second, "3")
	f, u := ServeStableReadsAsSession([]*Mock{a.DeepCopy(), b.DeepCopy(), twin.DeepCopy()}, nil, []*Mock{a, b, twin}, nil, stableTestWindows())
	if len(f) != 2 || f[0].Name != "a1" || f[1].Name != "a1" {
		t.Fatalf("per-test pool %v; want both mocks named a1 kept", names(f))
	}
	if len(u) != 1 || u[0].Name != "a2" {
		t.Fatalf("session pool %v; want only a2", names(u))
	}
}

// The read is worked out with the payload left on disk whatever the proven
// switch says then: an index kept across runs may serve a run without it.
func TestStableReadKeptOnDiskUnderTheProvenSwitch(t *testing.T) {
	registerStableTestReads(t)
	t.Setenv("KEPLOY_PROVEN", "1")
	m := stableTestMock("a", "q", "x", true, time.Second, "1")
	m.LeavePayloadOnDisk(&fileSource{}, PayloadAt{Name: "a"})
	t.Setenv("KEPLOY_PROVEN", "")
	if _, ok := StableReadOf(m); !ok {
		t.Fatal("a mock left on disk under the proven switch has no read without it")
	}
}
