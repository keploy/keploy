package mockdb

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/platform/yaml"
	"go.uber.org/zap"
)

type mergeKeyMapperSchema struct {
	Metadata map[string]string `yaml:"metadata"`
	Fields   map[string]string `yaml:"fields"`
	Value    string            `yaml:"value"`
}

// TestInsertAndRewriteMapperMockWithMergeAndValueKeys verifies that a custom
// MockYAMLMapper (which builds doc.Spec via doc.Spec.Encode, matching
// enterprise Redis/Kafka/Pulsar/Memcached mappers) never emits !!merge << or
// unquoted "=" in either InsertMock or UpdateMocks (rewrite.go).
func TestInsertAndRewriteMapperMockWithMergeAndValueKeys(t *testing.T) {
	const kind models.Kind = "TestMergeKeyMapperKind"
	RegisterMockYAMLMapper(kind, MockYAMLMapper{
		Encode: func(m *models.Mock, doc *yaml.NetworkTrafficDoc) error {
			return doc.Spec.Encode(mergeKeyMapperSchema{
				Metadata: m.Spec.Metadata,
				Fields:   map[string]string{"<<": "v", "=": "w"},
				Value:    "<<",
			})
		},
		Decode: func(doc *yaml.NetworkTrafficDoc, m *models.Mock) error {
			var s mergeKeyMapperSchema
			if err := doc.Spec.Decode(&s); err != nil {
				return err
			}
			m.Spec.Metadata = s.Metadata
			return nil
		},
	})

	dir := t.TempDir()
	ys := New(zap.NewNop(), dir, "mocks")
	now := time.Now().Add(-time.Minute)
	m := &models.Mock{
		Version: models.GetVersion(),
		Kind:    kind,
		Name:    "mock-0",
		Spec: models.MockSpec{
			Metadata:         map[string]string{"type": "mocks"},
			ReqTimestampMock: now,
			ResTimestampMock: now.Add(time.Millisecond),
		},
	}
	if err := ys.InsertMock(context.Background(), m, "test-set-0"); err != nil {
		t.Fatalf("InsertMock: %v", err)
	}
	if err := ys.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	mocksPath := filepath.Join(dir, "test-set-0", "mocks.yaml")
	raw, err := os.ReadFile(mocksPath)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if bytes.Contains(raw, []byte("!!merge")) {
		t.Fatalf("InsertMock wrote !!merge in mapper mock:\n%s", raw)
	}
	if !bytes.Contains(raw, []byte(`"="`)) {
		t.Fatalf("InsertMock left '=' unquoted in mapper mock:\n%s", raw)
	}

	reader := New(zap.NewNop(), dir, "mocks")
	set, err := reader.GetTestSetMocks(context.Background(), "test-set-0", models.BaseTime, time.Now(), nil, nil)
	if err != nil || len(set.AllPerTest)+len(set.AllSession) != 1 {
		t.Fatalf("GetTestSetMocks after InsertMock: perTest=%d session=%d err=%v\n%s", len(set.AllPerTest), len(set.AllSession), err, raw)
	}

	// Exercise mockFileRewriter.writeMock (rewrite.go) on the same mapper mock.
	rwPath := filepath.Join(dir, "test-set-0", "rewritten.yaml")
	rw := newMockFileRewriter(zap.NewNop(), dir, filepath.Join(dir, "test-set-0"), "rewritten", yaml.FormatYAML)
	if err := rw.write(m); err != nil {
		rw.discard()
		t.Fatalf("write: %v", err)
	}
	if err := rw.commit(); err != nil {
		t.Fatalf("commit: %v", err)
	}
	rewritten, err := os.ReadFile(rwPath)
	if err != nil {
		t.Fatalf("ReadFile rewritten: %v", err)
	}
	if bytes.Contains(rewritten, []byte("!!merge")) {
		t.Fatalf("rewrite.go wrote !!merge in mapper mock:\n%s", rewritten)
	}
	if !bytes.Contains(rewritten, []byte(`"="`)) {
		t.Fatalf("rewrite.go left '=' unquoted in mapper mock:\n%s", rewritten)
	}
}

// TestInsertMock_HTTPMockWithMergeAndValueKeys verifies OSS HTTP mocks carrying
// "<<" and "=" across request/response headers, URL params, and bodies never
// emit !!merge and round-trip losslessly.
func TestInsertMock_HTTPMockWithMergeAndValueKeys(t *testing.T) {
	dir := t.TempDir()
	ys := New(zap.NewNop(), dir, "mocks")
	now := time.Now().Add(-time.Minute)
	m := &models.Mock{
		Version: models.GetVersion(),
		Kind:    models.HTTP,
		Name:    "mock-0",
		Spec: models.MockSpec{
			Metadata:         map[string]string{"type": "mocks"},
			ReqTimestampMock: now,
			ResTimestampMock: now.Add(time.Millisecond),
			HTTPReq: &models.HTTPReq{
				Method:     "GET",
				URL:        "http://x/y?%3C%3C=1",
				ProtoMajor: 1,
				ProtoMinor: 1,
				Header:     map[string]string{"<<": "v", "X": "<<", "=": "w", "Eq": "="},
				URLParams:  map[string]string{"<<": "1", "=": "2"},
				Body:       "<<",
			},
			HTTPResp: &models.HTTPResp{
				StatusCode: 200,
				Header:     map[string]string{"<<": "r", "Y": "<<", "=": "z"},
				Body:       "<<",
			},
		},
	}
	if err := ys.InsertMock(context.Background(), m, "test-set-0"); err != nil {
		t.Fatalf("InsertMock: %v", err)
	}
	if err := ys.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	raw, err := os.ReadFile(filepath.Join(dir, "test-set-0", "mocks.yaml"))
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if bytes.Contains(raw, []byte("!!merge")) {
		t.Fatalf("HTTP mock written with !!merge:\n%s", raw)
	}

	set, err := New(zap.NewNop(), dir, "mocks").GetTestSetMocks(context.Background(), "test-set-0", models.BaseTime, time.Now(), nil, nil)
	all := append(set.AllPerTest, set.AllSession...)
	if err != nil || len(all) != 1 {
		t.Fatalf("read back HTTP mock: count=%d err=%v\n%s", len(all), err, raw)
	}
	got := all[0]
	if got.Spec.HTTPReq.Header["<<"] != "v" || got.Spec.HTTPReq.Header["X"] != "<<" ||
		got.Spec.HTTPReq.Header["="] != "w" || got.Spec.HTTPReq.Header["Eq"] != "=" ||
		got.Spec.HTTPReq.URLParams["<<"] != "1" || got.Spec.HTTPReq.URLParams["="] != "2" ||
		got.Spec.HTTPReq.Body != "<<" ||
		got.Spec.HTTPResp.Header["<<"] != "r" || got.Spec.HTTPResp.Header["Y"] != "<<" ||
		got.Spec.HTTPResp.Header["="] != "z" || got.Spec.HTTPResp.Body != "<<" {
		t.Fatalf("HTTP mock round-trip mismatch: req=%+v resp=%+v", got.Spec.HTTPReq, got.Spec.HTTPResp)
	}
}
