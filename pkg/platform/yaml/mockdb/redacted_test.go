package mockdb

import (
	"bytes"
	"context"
	"encoding/gob"
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/platform/yaml"
	"go.uber.org/zap"
	yamlLib "gopkg.in/yaml.v3"
)

func TestMockRedactedRoundTripYAMLJSONGobAndOmitEmpty(t *testing.T) {
	want := []string{
		"body.password",
		"header.authorization",
		"rotating.header.x-amz-security-token",
		"url.path",
		"url.query.token",
	}

	makeMock := func(redacted []string) *models.Mock {
		m := &models.Mock{
			Version: models.GetVersion(),
			Name:    "mock-redacted-1",
			Kind:    models.HTTP,
			Spec: models.MockSpec{
				HTTPReq: &models.HTTPReq{
					Method: models.Method("POST"),
					URL:    "http://api.example/v1/login?token=redacted",
					Header: map[string]string{
						"Authorization":        "Bearer red",
						"X-Amz-Security-Token": "tok",
						"Content-Type":         "application/json",
					},
					Body: `{"password":"red"}`,
				},
				HTTPResp: &models.HTTPResp{
					StatusCode: 200,
					Body:       `{"ok":true}`,
				},
				ReqTimestampMock: time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC),
				ResTimestampMock: time.Date(2026, 12, 1, 10, 0, 1, 0, time.UTC),
			},
		}
		m.SetRedacted(redacted)
		return m
	}

	// 1. Marked mock round-trips through YAML (EncodeMock + encodeMockInPlace),
	// JSON (EncodeMockJSON + DocToJSON), and gob.
	m := makeMock(want)

	doc, err := EncodeMock(m, zap.NewNop())
	if err != nil {
		t.Fatalf("EncodeMock: %v", err)
	}
	var yamlBuf bytes.Buffer
	enc := yamlLib.NewEncoder(&yamlBuf)
	if err := enc.Encode(doc); err != nil {
		t.Fatalf("yaml.Encode: %v", err)
	}
	_ = enc.Close()

	if !strings.Contains(yamlBuf.String(), "\nredacted:\n") {
		t.Fatalf("YAML output missing redacted block:\n%s", yamlBuf.String())
	}

	// In-place encoder must produce byte-identical YAML.
	inPlace, ok, err := encodeMockInPlace(m)
	if err != nil || !ok {
		t.Fatalf("encodeMockInPlace: ok=%v err=%v", ok, err)
	}
	var inPlaceBuf bytes.Buffer
	enc2 := yamlLib.NewEncoder(&inPlaceBuf)
	if err := enc2.Encode(inPlace); err != nil {
		t.Fatalf("inPlace yaml.Encode: %v", err)
	}
	_ = enc2.Close()
	if inPlaceBuf.String() != yamlBuf.String() {
		t.Fatalf("encodeMockInPlace YAML differs from EncodeMock:\ngot:\n%s\nwant:\n%s", inPlaceBuf.String(), yamlBuf.String())
	}

	readYAMLDoc, err := yaml.UnmarshalDoc(yaml.FormatYAML, yamlBuf.Bytes())
	if err != nil {
		t.Fatalf("UnmarshalDoc YAML: %v", err)
	}
	decodedYAML, err := DecodeMocks([]*yaml.NetworkTrafficDoc{readYAMLDoc}, zap.NewNop())
	if err != nil || len(decodedYAML) != 1 {
		t.Fatalf("DecodeMocks: len=%d err=%v", len(decodedYAML), err)
	}
	if !reflect.DeepEqual(decodedYAML[0].RedactedList(), want) {
		t.Fatalf("YAML decoded Redacted = %v, want %v", decodedYAML[0].RedactedList(), want)
	}

	// JSON direct + via DocToJSON.
	jsonDirect, ok, err := EncodeMockJSON(m, zap.NewNop())
	if err != nil || !ok {
		t.Fatalf("EncodeMockJSON: ok=%v err=%v", ok, err)
	}
	jsonViaDoc, err := yaml.DocToJSON(doc)
	if err != nil {
		t.Fatalf("DocToJSON: %v", err)
	}
	for name, jd := range map[string]*yaml.NetworkTrafficDocJSON{"direct": jsonDirect, "viaYAML": jsonViaDoc} {
		jb, err := json.Marshal(jd)
		if err != nil {
			t.Fatalf("json.Marshal (%s): %v", name, err)
		}
		if !strings.Contains(string(jb), `"redacted":[`) {
			t.Fatalf("JSON (%s) missing redacted array: %s", name, jb)
		}
		var readJSON yaml.NetworkTrafficDocJSON
		if err := json.Unmarshal(jb, &readJSON); err != nil {
			t.Fatalf("json.Unmarshal (%s): %v", name, err)
		}
		decodedJSON, err := DecodeMocksJSON([]*yaml.NetworkTrafficDocJSON{&readJSON}, zap.NewNop())
		if err != nil || len(decodedJSON) != 1 {
			t.Fatalf("DecodeMocksJSON (%s): len=%d err=%v", name, len(decodedJSON), err)
		}
		if !reflect.DeepEqual(decodedJSON[0].RedactedList(), want) {
			t.Fatalf("JSON (%s) decoded Redacted = %v, want %v", name, decodedJSON[0].RedactedList(), want)
		}
	}

	// Gob round-trip via clearRuntimeOnly.
	cp := m.DeepCopy()
	clearRuntimeOnly(cp)
	var gobBuf bytes.Buffer
	if err := gob.NewEncoder(&gobBuf).Encode(cp); err != nil {
		t.Fatalf("gob.Encode: %v", err)
	}
	var fromGob models.Mock
	if err := gob.NewDecoder(&gobBuf).Decode(&fromGob); err != nil {
		t.Fatalf("gob.Decode: %v", err)
	}
	clearRuntimeOnly(&fromGob)
	if !reflect.DeepEqual(fromGob.RedactedList(), want) {
		t.Fatalf("gob decoded Redacted = %v, want %v", fromGob.RedactedList(), want)
	}

	// 2. Unredacted mock emits zero redacted bytes in YAML and JSON.
	plain := makeMock(nil)
	plainDoc, err := EncodeMock(plain, zap.NewNop())
	if err != nil {
		t.Fatalf("EncodeMock plain: %v", err)
	}
	plainYAML, err := yaml.MarshalDoc(yaml.FormatYAML, plainDoc)
	if err != nil {
		t.Fatalf("MarshalDoc YAML plain: %v", err)
	}
	if strings.Contains(string(plainYAML), "redacted:") {
		t.Fatalf("unredacted mock emitted redacted key in YAML:\n%s", plainYAML)
	}
	plainJSON, err := yaml.MarshalDoc(yaml.FormatJSON, plainDoc)
	if err != nil {
		t.Fatalf("MarshalDoc JSON plain: %v", err)
	}
	if strings.Contains(string(plainJSON), `"redacted"`) {
		t.Fatalf("unredacted mock emitted redacted key in JSON:\n%s", plainJSON)
	}

	// 3. IndexTestSetMocks + WithPayload preserves Mock.Redacted from disk.
	dir := t.TempDir()
	db := New(zap.NewNop(), dir, "mocks")
	if err := db.InsertMock(context.Background(), m, "ts-1"); err != nil {
		t.Fatalf("InsertMock: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	indexed, err := db.IndexTestSetMocks(context.Background(), "ts-1", models.BaseTime, time.Now().Add(time.Hour), nil, nil)
	if err != nil {
		t.Fatalf("IndexTestSetMocks: %v", err)
	}
	all := append(indexed.Filtered, indexed.Unfiltered...)
	if len(all) != 1 {
		t.Fatalf("indexed %d mocks, want 1", len(all))
	}
	loaded, err := all[0].WithPayload(context.Background())
	if err != nil {
		t.Fatalf("WithPayload: %v", err)
	}
	if !reflect.DeepEqual(loaded.RedactedList(), want) {
		t.Fatalf("WithPayload Redacted = %v, want %v", loaded.RedactedList(), want)
	}
}
