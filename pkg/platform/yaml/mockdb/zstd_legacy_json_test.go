package mockdb

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/platform/yaml"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

// TestDecodeMocksJSON_LegacyCorruptedZstdWarnsReRecord verifies that loading a
// legacy JSON HTTP mock whose request or response body carries the U+FFFD-corrupted
// zstd frame magic under Content-Encoding: zstd logs a WARN advising re-record.
func TestDecodeMocksJSON_LegacyCorruptedZstdWarnsReRecord(t *testing.T) {
	const corruptedZstd = "\x28\xef\xbf\xbd\x2f\xef\xbf\xbdcorrupt-payload"

	cases := []struct {
		name string
		spec models.HTTPSchema
	}{
		{
			name: "corrupted response body",
			spec: models.HTTPSchema{
				Request: models.HTTPReq{
					Method: models.Method("GET"),
					URL:    "http://api.example/legacy",
					Header: map[string]string{"Accept-Encoding": "zstd"},
				},
				Response: models.HTTPResp{
					StatusCode: 200,
					Header: map[string]string{
						"Content-Type":     "application/json",
						"Content-Encoding": "zstd",
					},
					Body: corruptedZstd,
				},
			},
		},
		{
			name: "corrupted request body",
			spec: models.HTTPSchema{
				Request: models.HTTPReq{
					Method: models.Method("POST"),
					URL:    "http://api.example/legacy",
					Header: map[string]string{
						"Content-Type":     "application/json",
						"Content-Encoding": "zstd",
					},
					Body: corruptedZstd,
				},
				Response: models.HTTPResp{
					StatusCode: 200,
					Header:     map[string]string{"Content-Type": "application/json"},
					Body:       `{"ok":true}`,
				},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			specBytes, err := json.Marshal(tc.spec)
			require.NoError(t, err)
			doc := &yaml.NetworkTrafficDocJSON{
				Version: models.GetVersion(),
				Kind:    models.HTTP,
				Name:    "legacy-json-zstd-mock",
				Spec:    specBytes,
			}

			core, logs := observer.New(zapcore.WarnLevel)
			mocks, err := DecodeMocksJSON([]*yaml.NetworkTrafficDocJSON{doc}, zap.New(core))
			require.NoError(t, err)
			require.Len(t, mocks, 1)

			warns := logs.FilterLevelExact(zapcore.WarnLevel).All()
			require.Len(t, warns, 1, "expected one WARN on legacy U+FFFD-corrupted zstd JSON mock")
			assert.Contains(t, warns[0].Message, "re-record")
		})
	}
}
