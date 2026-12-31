package mockdb

import (
	"bytes"
	"context"
	"encoding/gob"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/platform/yaml"
	"go.uber.org/zap"
)

// asTheAgentGetsIt is m as the agent decodes it off the /storemocks stream.
func asTheAgentGetsIt(t *testing.T, m *models.Mock) *models.Mock {
	t.Helper()
	var buf bytes.Buffer
	if err := gob.NewEncoder(&buf).Encode(m); err != nil {
		t.Fatalf("encode %s: %v", m.Name, err)
	}
	var out models.Mock
	if err := gob.NewDecoder(&buf).Decode(&out); err != nil {
		t.Fatalf("decode %s: %v", m.Name, err)
	}
	return &out
}

// IndexTestSetMocks leaves every payload of a yaml or json file on disk, and
// the agent is sent, pool by pool and mock for mock, what GetTestSetMocks
// would have sent it; the reports describe each mock as they did. A gob file's
// mocks stay whole.
func TestIndexTestSetMocksSendsWhatGetTestSetMocksSends(t *testing.T) {
	t.Setenv("KEPLOY_MOCK_FORMAT", "")
	ctx := context.Background()
	for _, format := range []string{"yaml", "json", "gob"} {
		t.Run(format, func(t *testing.T) {
			ys := writeTestSetMocks(t, t.TempDir(), format)
			for _, c := range testSetMocksCases() {
				t.Run(c.window+"/"+c.maps, func(t *testing.T) {
					whole, err := ys.GetTestSetMocks(ctx, "set-0", c.after, c.before, c.mapped, c.needed)
					if err != nil {
						t.Fatal(err)
					}
					idx, err := ys.IndexTestSetMocks(ctx, "set-0", c.after, c.before, c.mapped, c.needed)
					if err != nil {
						t.Fatal(err)
					}
					if (idx.Payloads == nil) != (format == "gob") {
						t.Fatalf("Payloads is %v for a %s file", idx.Payloads, format)
					}
					for _, pool := range []struct {
						name        string
						got, want   []*models.Mock
						sentToAgent bool
					}{
						{"Filtered", idx.Filtered, whole.Filtered, true},
						{"Unfiltered", idx.Unfiltered, whole.Unfiltered, true},
						{"AllSession", idx.AllSession, whole.AllSession, false},
						{"AllPerTest", idx.AllPerTest, whole.AllPerTest, false},
					} {
						if g, w := poolString(pool.got), poolString(pool.want); g != w {
							t.Fatalf("%s is %s; GetTestSetMocks gives %s", pool.name, g, w)
						}
						for i, m := range pool.got {
							if m.PayloadOnDisk() != (format != "gob") {
								t.Fatalf("%s: mock %s has its payload on disk: %v", pool.name, m.Name, m.PayloadOnDisk())
							}
							if s, w := models.MockSummaryFromSpec(m), models.MockSummaryFromSpec(pool.want[i]); s != w {
								t.Errorf("%s: mock %s is summed up as %q; whole as %q", pool.name, m.Name, s, w)
							}
							if s, w := models.MockTargetFromSpec(m), models.MockTargetFromSpec(pool.want[i]); s != w {
								t.Errorf("%s: mock %s targets %q; whole %q", pool.name, m.Name, s, w)
							}
							if !pool.sentToAgent {
								continue
							}
							sent, err := m.WithPayload(ctx)
							if err != nil {
								t.Fatalf("%s: read back %s: %v", pool.name, m.Name, err)
							}
							if g, w := asTheAgentGetsIt(t, sent), asTheAgentGetsIt(t, pool.want[i]); !reflect.DeepEqual(g, w) {
								t.Fatalf("%s: the agent gets mock %s as\n%+v\nGetTestSetMocks sent it as\n%+v", pool.name, m.Name, g, w)
							}
						}
					}
				})
			}
		})
	}
}

// heapHeld is how much more heap holding what read returns takes.
func heapHeld(t *testing.T, read func() any) uint64 {
	t.Helper()
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	held := read()
	runtime.GC()
	runtime.ReadMemStats(&after)
	runtime.KeepAlive(held)
	if after.HeapAlloc < before.HeapAlloc {
		return 0
	}
	return after.HeapAlloc - before.HeapAlloc
}

// What the index read holds is a small entry per mock, not the set: the
// payloads, almost all of a recording's bytes, stay in the file.
func TestIndexTestSetMocksHoldsTheSetWithoutItsPayloads(t *testing.T) {
	t.Setenv("KEPLOY_MOCK_FORMAT", "")
	ctx := context.Background()
	dir := t.TempDir()
	ys := New(zap.NewNop(), dir, "mocks")
	base := time.Date(2024, 1, 2, 10, 0, 0, 0, time.UTC)
	body := strings.Repeat(`{"doc":"`+strings.Repeat("x", 120)+`"},`, 400) // ~50 KB
	for i := 0; i < 300; i++ {
		typ := "mocks"
		if i%3 == 0 {
			typ = "config"
		}
		m := &models.Mock{Version: models.GetVersion(), Kind: models.HTTP, Spec: models.MockSpec{
			Metadata:         map[string]string{"type": typ, "operation": "GET"},
			HTTPReq:          &models.HTTPReq{Method: "GET", URL: fmt.Sprintf("http://svc/items/%d", i), ProtoMajor: 1, ProtoMinor: 1},
			HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: body},
			ReqTimestampMock: base.Add(time.Duration(i) * time.Second),
			ResTimestampMock: base.Add(time.Duration(i)*time.Second + time.Millisecond),
		}}
		if err := ys.InsertMock(ctx, m, "set-0"); err != nil {
			t.Fatal(err)
		}
	}
	if err := ys.Close(); err != nil {
		t.Fatal(err)
	}
	whole := heapHeld(t, func() any {
		set, err := ys.GetTestSetMocks(ctx, "set-0", models.BaseTime, time.Now(), nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		return set
	})
	index := heapHeld(t, func() any {
		set, err := ys.IndexTestSetMocks(ctx, "set-0", models.BaseTime, time.Now(), nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		return set
	})
	t.Logf("held: whole %d bytes, index %d bytes", whole, index)
	if whole < 10<<20 {
		t.Fatalf("precondition: the whole set holds %d bytes; want the ~15 MB of payloads", whole)
	}
	if index*20 > whole {
		t.Fatalf("the index read holds %d bytes, more than a twentieth of the whole set's %d", index, whole)
	}
}

// indexOne writes mocks.<ext> holding content into a new set and indexes it,
// returning the per-test pool, every mock of which is per-test.
func indexOne(t *testing.T, format yaml.Format, content string) (*MockYaml, string, []*models.Mock) {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "set-0", "mocks."+format.FileExtension())
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	ys := NewWithFormat(zap.NewNop(), dir, "mocks", format)
	set, err := ys.IndexTestSetMocks(context.Background(), "set-0", models.BaseTime, time.Now(), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	return ys, path, set.Filtered
}

func grpcDoc(name, op string) string {
	return "version: api.keploy.io/v1beta1\nkind: gRPC\nname: " + name + "\nspec:\n    metadata:\n        type: mocks\n        operation: " + op +
		"\n    grpcReq:\n        headers: {}\n    grpcResponse:\n        headers: {}\n" +
		"    reqTimestampMock: 2024-01-02T10:00:00Z\n    resTimestampMock: 2024-01-02T10:00:01Z\n"
}

// The payload is read back from the mock file the mocks were read from, and
// from no other: a file put in its place (the prune's and the noise
// write-back's rewrite), a removed one, and one changed in place are refused.
// A file only appended to since (a live recording's) is read as before.
func TestPayloadSourceReadsBackOnlyTheFileItRead(t *testing.T) {
	ctx := context.Background()
	content := grpcDoc("mock-0", "/a.A/One") + "---\n" + grpcDoc("mock-1", "/a.A/Two")
	sent := func(m *models.Mock) (string, error) {
		w, err := m.WithPayload(ctx)
		if err != nil {
			return "", err
		}
		// The operation is the one metadata value a mock whose payload is
		// on disk does not keep: only the file's document has it.
		return w.Spec.Metadata["operation"], nil
	}

	t.Run("appended to", func(t *testing.T) {
		_, path, mocks := indexOne(t, yaml.FormatYAML, content)
		f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.WriteString("---\n" + grpcDoc("mock-2", "/a.A/Three")); err != nil {
			t.Fatal(err)
		}
		_ = f.Close()
		for i, want := range []string{"/a.A/One", "/a.A/Two"} {
			if got, err := sent(mocks[i]); err != nil || got != want {
				t.Fatalf("mock-%d read back as %q, %v; want %q", i, got, err, want)
			}
		}
	})
	t.Run("replaced", func(t *testing.T) {
		_, path, mocks := indexOne(t, yaml.FormatYAML, content)
		tmp := path + ".tmp"
		if err := os.WriteFile(tmp, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(tmp, path); err != nil {
			t.Fatal(err)
		}
		if _, err := sent(mocks[0]); !errors.Is(err, models.ErrPayloadFileReplaced) {
			t.Fatalf("a replaced file read back with %v; want ErrPayloadFileReplaced", err)
		}
	})
	t.Run("removed", func(t *testing.T) {
		_, path, mocks := indexOne(t, yaml.FormatYAML, content)
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		if _, err := sent(mocks[1]); !errors.Is(err, models.ErrPayloadFileReplaced) {
			t.Fatalf("a removed file read back with %v; want ErrPayloadFileReplaced", err)
		}
	})
	t.Run("changed in place", func(t *testing.T) {
		_, path, mocks := indexOne(t, yaml.FormatYAML, content)
		f, err := os.OpenFile(path, os.O_WRONLY, 0)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.WriteAt([]byte(strings.Replace(content, "mock-0", "mock-9", 1)), 0); err != nil {
			t.Fatal(err)
		}
		_ = f.Close()
		if _, err := sent(mocks[0]); err == nil || !strings.Contains(err.Error(), "changed in place") {
			t.Fatalf("a file changed in place read back with %v; want it refused", err)
		}
	})
}

// The mock before an unfinished separator at the end of the file (a write
// cut off between documents) is read, and is read back from the same lines.
// So is the last NDJSON line, with no newline.
func TestPayloadSourceReadsBackTheLastDocument(t *testing.T) {
	ctx := context.Background()
	_, _, mocks := indexOne(t, yaml.FormatYAML, grpcDoc("mock-0", "/a.A/One")+"---\n"+grpcDoc("mock-1", "/a.A/Two")+"--")
	if len(mocks) != 2 {
		t.Fatalf("read %d mocks; want 2", len(mocks))
	}
	w, err := mocks[1].WithPayload(ctx)
	if err != nil || w.Spec.Metadata["operation"] != "/a.A/Two" || w.Spec.GRPCReq == nil {
		t.Fatalf("the document before the unfinished separator read back as %+v, %v", w, err)
	}

	jys := NewWithFormat(zap.NewNop(), t.TempDir(), "mocks", yaml.FormatJSON)
	for _, op := range []string{"/a.A/One", "/a.A/Two"} {
		m := &models.Mock{Version: models.GetVersion(), Kind: models.HTTP, Spec: models.MockSpec{
			Metadata: map[string]string{"type": "mocks"},
			HTTPReq:  &models.HTTPReq{Method: "GET", URL: "http://svc" + op, ProtoMajor: 1, ProtoMinor: 1},
			HTTPResp: &models.HTTPResp{StatusCode: 200, Body: op},
		}}
		if err := jys.InsertMock(ctx, m, "set-0"); err != nil {
			t.Fatal(err)
		}
	}
	if err := jys.Close(); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(jys.MockPath, "set-0", "mocks.json")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, bytes.TrimRight(data, "\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	set, err := jys.IndexTestSetMocks(ctx, "set-0", models.BaseTime, time.Now(), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	all := append(append([]*models.Mock(nil), set.Filtered...), set.Unfiltered...)
	if len(all) != 2 {
		t.Fatalf("read %d json mocks; want 2", len(all))
	}
	for _, m := range all {
		w, err := m.WithPayload(ctx)
		if err != nil || !strings.HasSuffix(w.Spec.HTTPReq.URL, w.Spec.HTTPResp.Body) {
			t.Fatalf("json mock %s read back as %+v, %v", m.Name, w, err)
		}
	}
}

// RecordedDocument hands back an index entry's document as the file holds
// it, in the file's format, while the entry is as read; an entry whose
// metadata or async block changed since is not, and a replaced file is an
// error, as WithPayload's.
func TestRecordedDocument(t *testing.T) {
	ctx := context.Background()
	content := grpcDoc("mock-0", "/a.A/One") + "---\n" + grpcDoc("mock-1", "/a.A/Two")
	_, path, mocks := indexOne(t, yaml.FormatYAML, content)
	for i, m := range mocks {
		doc, format, ok, err := m.RecordedDocument(ctx)
		if err != nil || !ok || format != "yaml" {
			t.Fatalf("mock-%d: ok=%v format=%q err=%v", i, ok, format, err)
		}
		if !strings.Contains(content, strings.TrimSpace(string(doc))) || !strings.Contains(string(doc), m.Name) {
			t.Fatalf("mock-%d's document is not the file's:\n%s", i, doc)
		}
	}
	changed := mocks[0].DeepCopy()
	changed.Spec.Metadata["type"] = "changed"
	if _, _, ok, err := changed.RecordedDocument(ctx); ok || err != nil {
		t.Fatalf("an entry whose metadata changed: ok=%v err=%v, want not as recorded", ok, err)
	}
	moved := mocks[1].DeepCopy()
	moved.Spec.Async = &models.AsyncMeta{Lane: "l", AnchorPos: 3}
	if _, _, ok, _ := moved.RecordedDocument(ctx); ok {
		t.Fatal("an entry whose async block changed is as recorded")
	}
	if _, _, ok, _ := mocks[0].DeepCopy().RecordedDocument(ctx); !ok {
		t.Fatal("an unchanged copy of an entry is not as recorded")
	}

	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, path); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := mocks[0].RecordedDocument(ctx); !errors.Is(err, models.ErrPayloadFileReplaced) {
		t.Fatalf("a replaced file: %v, want ErrPayloadFileReplaced", err)
	}
}

// RecordedDocument refuses a document changed in place to one whose name only
// contains the mock's (mock-1 -> mock-10): the name is compared exactly, as
// WithPayload's decode does, so another mock's bytes are never handed back.
func TestRecordedDocumentComparesTheNameExactly(t *testing.T) {
	ctx := context.Background()
	content := grpcDoc("mock-1", "/a.A/One") + "---\n" + grpcDoc("mock-2", "/a.A/Two")
	_, path, mocks := indexOne(t, yaml.FormatYAML, content)
	f, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	changed := strings.Replace(content, "name: mock-1\n", "name: mock-10\n", 1)
	if _, err := f.WriteAt([]byte(changed), 0); err != nil {
		t.Fatal(err)
	}
	_ = f.Close()
	if _, err := mocks[0].WithPayload(ctx); err == nil {
		t.Fatal("precondition: WithPayload read the changed document back")
	}
	if doc, _, ok, err := mocks[0].RecordedDocument(ctx); err == nil || ok {
		t.Fatalf("RecordedDocument handed back %q (ok=%v), want the changed-in-place error", doc, ok)
	}
}

// A document whose layout mockDocHeader does not answer for (here the text
// "fault:" after spec:, which a rewrite treats as a hazard) is decoded to
// check its name: it is still handed back as recorded, and one changed in
// place is still refused.
func TestRecordedDocumentDecodesALayoutTheHeaderScanDoesNotRead(t *testing.T) {
	ctx := context.Background()
	odd := grpcDoc("mock-1", "/a.A/One") + "# no fault: here\n"
	if _, _, ok := mockDocHeader([]byte(odd), yaml.FormatYAML); ok {
		t.Skip("mockDocHeader reads this layout; the decode path is not reached")
	}
	content := odd + "---\n" + grpcDoc("mock-2", "/a.A/Two")
	_, path, mocks := indexOne(t, yaml.FormatYAML, content)
	if _, _, ok, err := mocks[0].RecordedDocument(ctx); err != nil || !ok {
		t.Fatalf("unchanged document: ok=%v err=%v, want it handed back", ok, err)
	}
	f, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteAt([]byte(strings.Replace(content, "name: mock-1\n", "name: mock-10\n", 1)), 0); err != nil {
		t.Fatal(err)
	}
	_ = f.Close()
	if _, _, ok, err := mocks[0].RecordedDocument(ctx); err == nil || ok {
		t.Fatalf("changed in place: ok=%v err=%v, want refused", ok, err)
	}
}

// IndexTestSetMocksObserving returns what IndexTestSetMocks returns and hands
// the observer every mock whole (its payload still in memory), once each; it
// leaves the index cache as it was.
func TestIndexTestSetMocksObserving(t *testing.T) {
	t.Setenv("KEPLOY_MOCK_FORMAT", "")
	ctx := context.Background()
	ys := writeTestSetMocks(t, t.TempDir(), "yaml")
	SetIndexCacheBudget(0)
	want, err := ys.IndexTestSetMocks(ctx, "set-0", time.Time{}, time.Time{}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	withIndexCache(t, 64<<20)
	before := MockIndexCacheStats()
	var seen []string
	got, err := ys.IndexTestSetMocksObserving(ctx, "set-0", func(m *models.Mock) {
		if m.PayloadOnDisk() {
			t.Errorf("observed %s with its payload already on disk", m.Name)
		}
		seen = append(seen, m.Name)
	})
	if err != nil {
		t.Fatal(err)
	}
	sameAsRead(t, got, want)
	all := len(want.AllPerTest) + len(want.AllSession)
	if len(seen) < all || all == 0 {
		t.Fatalf("observed %d mocks, want at least the %d the read returns", len(seen), all)
	}
	if after := MockIndexCacheStats(); after.Misses != before.Misses || after.SameFileHits != before.SameFileHits || after.Bytes != before.Bytes {
		t.Fatalf("the observing read used the cache: before %+v, after %+v", before, after)
	}
}

// TestIndexTestSetMocksPreservesWriteKindFromMocksYAML verifies that reading a
// real mocks.yaml through the shipped IndexTestSetMocks path (which drops
// payloads via LeavePayloadOnDisk) preserves models.WriteKindOf and
// models.NewWindowedMock.WriteKind on both first read and cached IndexEntryFrom
// reads.
func TestIndexTestSetMocksPreservesWriteKindFromMocksYAML(t *testing.T) {
	t.Setenv("KEPLOY_MOCK_FORMAT", "")
	unreg := models.RegisterWriteKind(models.HTTP, func(m *models.Mock) (string, bool) {
		if m == nil || m.Spec.HTTPReq == nil {
			return "", false
		}
		if m.Spec.HTTPReq.Method == "POST" {
			return "HTTP POST " + m.Spec.HTTPReq.URL, true
		}
		return "", false
	})
	t.Cleanup(unreg)

	dir := t.TempDir()
	setDir := filepath.Join(dir, "set-wk")
	if err := os.MkdirAll(setDir, 0o755); err != nil {
		t.Fatal(err)
	}
	base := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	ys := NewWithFormat(zap.NewNop(), dir, "mocks", yaml.FormatYAML)
	writeMock := &models.Mock{
		Version: models.GetVersion(),
		Name:    "http-write-1",
		Kind:    models.HTTP,
		Origin:  &models.Origin{Clock: "proxy:run-1", Comm: "app"},
		Spec: models.MockSpec{
			Metadata:         map[string]string{"type": "mocks", "role": "write"},
			ReqTimestampMock: base.Add(1 * time.Second),
			ResTimestampMock: base.Add(1*time.Second + 5*time.Millisecond),
			HTTPReq: &models.HTTPReq{
				Method: "POST",
				URL:    "http://api.example/orders",
				Body:   `{"item":"book"}`,
			},
			HTTPResp: &models.HTTPResp{StatusCode: 201, Body: `{"id":1}`},
		},
	}
	readMock := &models.Mock{
		Version: models.GetVersion(),
		Name:    "http-read-1",
		Kind:    models.HTTP,
		Origin:  &models.Origin{Clock: "proxy:run-1", Comm: "app"},
		Spec: models.MockSpec{
			Metadata:         map[string]string{"type": "mocks", "role": "read"},
			ReqTimestampMock: base.Add(2 * time.Second),
			ResTimestampMock: base.Add(2*time.Second + 5*time.Millisecond),
			HTTPReq: &models.HTTPReq{
				Method: "GET",
				URL:    "http://api.example/orders/1",
			},
			HTTPResp: &models.HTTPResp{StatusCode: 200, Body: `{"id":1}`},
		},
	}
	ctx := context.Background()
	if err := ys.InsertMock(ctx, writeMock, "set-wk"); err != nil {
		t.Fatalf("InsertMock write: %v", err)
	}
	if err := ys.InsertMock(ctx, readMock, "set-wk"); err != nil {
		t.Fatalf("InsertMock read: %v", err)
	}
	if err := ys.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	withIndexCache(t, 64<<20)
	wantKind := "HTTP POST http://api.example/orders"
	for pass, label := range []string{"first_read", "cached_read"} {
		idx, err := ys.IndexTestSetMocks(ctx, "set-wk", time.Time{}, time.Time{}, nil, nil)
		if err != nil {
			t.Fatalf("%s IndexTestSetMocks: %v", label, err)
		}
		if idx.Payloads == nil {
			t.Fatalf("%s: expected on-disk payloads from mocks.yaml", label)
		}
		all := append(append([]*models.Mock(nil), idx.AllPerTest...), idx.AllSession...)
		if len(all) != 2 {
			t.Fatalf("%s: got %d mocks, want 2", label, len(all))
		}
		byRole := map[string]*models.Mock{}
		for _, m := range all {
			if !m.PayloadOnDisk() {
				t.Fatalf("%s: mock %s must have PayloadOnDisk=true", label, m.Name)
			}
			byRole[m.Spec.Metadata["role"]] = m
		}
		wm := byRole["write"]
		if wm == nil {
			t.Fatalf("%s: missing write mock", label)
		}
		if got, ok := models.WriteKindOf(wm); !ok || got != wantKind {
			t.Fatalf("%s (pass %d): WriteKindOf(slim write) = (%q, %v), want (%q, true)", label, pass, got, ok, wantKind)
		}
		if got := models.NewWindowedMock(wm).WriteKind; got != wantKind {
			t.Fatalf("%s (pass %d): NewWindowedMock(slim write).WriteKind = %q, want %q", label, pass, got, wantKind)
		}
		rm := byRole["read"]
		if rm == nil {
			t.Fatalf("%s: missing read mock", label)
		}
		if got, ok := models.WriteKindOf(rm); ok || got != "" {
			t.Fatalf("%s (pass %d): WriteKindOf(slim read) = (%q, %v), want (\"\", false)", label, pass, got, ok)
		}
	}
}
