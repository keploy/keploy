package mockdb

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func http2FaultMock(name string, f *models.Fault) *models.Mock {
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	return &models.Mock{
		Version: models.GetVersion(),
		Name:    name,
		Kind:    models.HTTP2,
		Spec: models.MockSpec{
			Metadata: map[string]string{"type": "config"},
			HTTP2Req: &models.HTTP2Req{
				Method:    models.Method("GET"),
				URL:       "/api/v1/buckets/app/values?watch=true",
				Authority: "config.internal:443",
				Scheme:    "https",
				Headers:   map[string]string{":method": "GET"},
			},
			HTTP2Resp:        &models.HTTP2Resp{},
			Fault:            f,
			ReqTimestampMock: at,
			ResTimestampMock: at,
		},
	}
}

// TestAnHTTP2MocksFaultRoundTrips verifies that an HTTP/2 OpenAtStop fault mock
// writes under kind Http2Fault and reads back as Kind=HTTP2 with its Fault intact
// across yaml, json, and gob mock formats.
func TestAnHTTP2MocksFaultRoundTrips(t *testing.T) {
	models.RegisterFaultEnactor(models.HTTP2)
	want := models.Fault{
		Kind:       models.FaultTimeout,
		OpenAtStop: true,
		Observed:   "no answer by the recording's end",
	}
	for _, format := range []string{"yaml", "json", "gob"} {
		t.Run(format, func(t *testing.T) {
			t.Setenv("KEPLOY_MOCK_FORMAT", format)
			dir := t.TempDir()
			ys := New(zap.NewNop(), dir, "mocks")
			f := want
			if err := ys.InsertMock(context.Background(), http2FaultMock("h2-watch-1", &f), pruneSet); err != nil {
				t.Fatal(err)
			}
			if err := ys.Close(); err != nil {
				t.Fatal(err)
			}
			got := readSet(t, zap.NewNop(), dir, format)
			if len(got) != 1 || got[0].Kind != models.HTTP2 || got[0].FaultOf() == nil || *got[0].FaultOf() != want {
				t.Fatalf("read back %+v; want the HTTP/2 mock with %+v", got, want)
			}
			if format == "gob" {
				return
			}
			var raw []byte
			files, _ := filepath.Glob(filepath.Join(dir, pruneSet, "mocks*"))
			for _, p := range files {
				b, err := os.ReadFile(p)
				if err != nil {
					t.Fatal(err)
				}
				raw = append(raw, b...)
			}
			if !strings.Contains(string(raw), string(models.HTTP2Fault)) || strings.Contains(string(raw), "kind: Http2\n") || strings.Contains(string(raw), `"kind":"Http2"`) {
				t.Fatalf("written as:\n%s\nwant kind %s", raw, models.HTTP2Fault)
			}
		})
	}
}

// TestAnHTTP2MocksFaultPersistsWithoutEnactorAndRoundTrips proves that a
// persistence-only writer (such as k8s-proxy or api-server, which does not
// link integrations/pkg/http2) can persist both no-head and after-head
// HTTP/2 open_at_stop mocks across yaml, json, and gob, and that a replay
// reader with the enactors registered decodes them back intact.
func TestAnHTTP2MocksFaultPersistsWithoutEnactorAndRoundTrips(t *testing.T) {
	t.Cleanup(func() {
		models.UnregisterFaultEnactor(models.HTTP2)
		models.UnregisterHTTP2AfterHeadFaultEnactor()
	})
	cases := []struct {
		name string
		mock func() *models.Mock
		want models.Fault
	}{
		{
			name: "no_head",
			mock: func() *models.Mock {
				f := models.Fault{
					Kind:       models.FaultTimeout,
					OpenAtStop: true,
					Observed:   "no answer by the recording's end",
				}
				return http2FaultMock("h2-no-head", &f)
			},
			want: models.Fault{
				Kind:       models.FaultTimeout,
				OpenAtStop: true,
				Observed:   "no answer by the recording's end",
			},
		},
		{
			name: "after_head_head_only",
			mock: func() *models.Mock {
				f := models.Fault{
					Kind:       models.FaultTimeout,
					OpenAtStop: true,
					AfterHead:  true,
					Observed:   "no answer by the recording's end",
				}
				m := http2FaultMock("h2-after-head", &f)
				m.Spec.HTTP2Resp = &models.HTTP2Resp{
					StatusCode: 200,
					Headers:    map[string]string{"content-type": "text/event-stream"},
				}
				return m
			},
			want: models.Fault{
				Kind:       models.FaultTimeout,
				OpenAtStop: true,
				AfterHead:  true,
				Observed:   "no answer by the recording's end",
			},
		},
		{
			name: "after_head_partial_body",
			mock: func() *models.Mock {
				f := models.Fault{
					Kind:       models.FaultTimeout,
					OpenAtStop: true,
					AfterHead:  true,
					BodyBytes:  15,
					Observed:   "no answer by the recording's end",
				}
				m := http2FaultMock("h2-after-head-body", &f)
				m.Spec.HTTP2Resp = &models.HTTP2Resp{
					StatusCode: 200,
					Headers:    map[string]string{"content-type": "text/event-stream", "content-length": "100"},
					Body:       "data: initial\n\n",
				}
				return m
			},
			want: models.Fault{
				Kind:       models.FaultTimeout,
				OpenAtStop: true,
				AfterHead:  true,
				BodyBytes:  15,
				Observed:   "no answer by the recording's end",
			},
		},
	}

	for _, tc := range cases {
		for _, format := range []string{"yaml", "json", "gob"} {
			t.Run(tc.name+"/"+format, func(t *testing.T) {
				t.Setenv("KEPLOY_MOCK_FORMAT", format)
				dir := t.TempDir()

				// Write with NO HTTP/2 fault enactors registered (persistence-only caller).
				models.UnregisterFaultEnactor(models.HTTP2)
				models.UnregisterHTTP2AfterHeadFaultEnactor()
				ys := New(zap.NewNop(), dir, "mocks")
				if err := ys.InsertMock(context.Background(), tc.mock(), pruneSet); err != nil {
					t.Fatalf("InsertMock(%s, %s) without enactor: %v", tc.name, format, err)
				}
				if err := ys.Close(); err != nil {
					t.Fatal(err)
				}

				// Replay reader with enactors registered reads the mock back intact.
				models.RegisterFaultEnactor(models.HTTP2)
				models.RegisterHTTP2AfterHeadFaultEnactor()
				got := readSet(t, zap.NewNop(), dir, format)
				if len(got) != 1 || got[0].Kind != models.HTTP2 || got[0].FaultOf() == nil || *got[0].FaultOf() != tc.want {
					t.Fatalf("read back %+v; want HTTP/2 mock with %+v", got, tc.want)
				}
			})
		}
	}
}
