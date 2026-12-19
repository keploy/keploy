package mockdb

import (
	"bytes"
	"reflect"
	"strings"
	"testing"

	"go.keploy.io/server/v3/pkg/models"
	pyaml "go.keploy.io/server/v3/pkg/platform/yaml"
	"go.uber.org/zap"
	yamlLib "gopkg.in/yaml.v3"
)

func TestPostgresV3CopyOut_EncodeAndDecodeMocksYAML(t *testing.T) {
	orig := &models.Mock{
		Version: "api.keploy.io/v1beta1",
		Name:    models.MockNamePostgresV3Query,
		Kind:    models.PostgresV3,
		Spec: models.MockSpec{
			Metadata: map[string]string{"type": "mocks", "class": "APP"},
			PostgresV3: &models.PostgresV3Spec{
				Type: models.PostgresV3TypeQuery,
				Query: &models.PostgresV3QuerySpec{
					Class:         "APP",
					Lifetime:      "perTest",
					SQLAstHash:    "sha256:copyout",
					SQLNormalized: "COPY items TO STDOUT",
					InvocationID:  "copyout:1",
					Response: &models.PostgresV3Response{
						CommandComplete: "COPY 3",
						CopyOut: &models.PostgresV3CopyOutPayload{
							OverallFormat:     1,
							ColumnFormatCodes: []uint16{0, 1},
							Data: [][]byte{
								[]byte("1\talpha\n"),
								{0x00, 0xFF, 0xFE, '\t', '\n', 'z'},
								{},
							},
						},
					},
				},
			},
		},
	}

	doc, err := EncodeMock(orig, zap.NewNop())
	if err != nil {
		t.Fatalf("EncodeMock: %v", err)
	}
	raw, err := yamlLib.Marshal(doc)
	if err != nil {
		t.Fatalf("yaml.Marshal doc: %v", err)
	}
	if !strings.Contains(string(raw), "!!binary") {
		t.Fatalf("expected !!binary in EncodeMock YAML output, got:\n%s", raw)
	}

	var parsed pyaml.NetworkTrafficDoc
	if err := yamlLib.Unmarshal(raw, &parsed); err != nil {
		t.Fatalf("yaml.Unmarshal doc: %v", err)
	}
	decoded, err := DecodeMocks([]*pyaml.NetworkTrafficDoc{&parsed}, zap.NewNop())
	if err != nil {
		t.Fatalf("DecodeMocks: %v", err)
	}
	if len(decoded) != 1 || decoded[0].Spec.PostgresV3 == nil || decoded[0].Spec.PostgresV3.Query == nil || decoded[0].Spec.PostgresV3.Query.Response == nil {
		t.Fatalf("unexpected decoded mock: %#v", decoded)
	}
	got := decoded[0].Spec.PostgresV3.Query.Response.CopyOut
	want := orig.Spec.PostgresV3.Query.Response.CopyOut
	if got == nil {
		t.Fatal("decoded CopyOut is nil")
	}
	if got.OverallFormat != want.OverallFormat || !reflect.DeepEqual(got.ColumnFormatCodes, want.ColumnFormatCodes) {
		t.Fatalf("header mismatch: got (%d, %v), want (%d, %v)", got.OverallFormat, got.ColumnFormatCodes, want.OverallFormat, want.ColumnFormatCodes)
	}
	if len(got.Data) != len(want.Data) {
		t.Fatalf("len(Data) = %d, want %d", len(got.Data), len(want.Data))
	}
	for i := range want.Data {
		if !bytes.Equal(got.Data[i], want.Data[i]) {
			t.Fatalf("Data[%d] = %x, want %x", i, got.Data[i], want.Data[i])
		}
	}
}
