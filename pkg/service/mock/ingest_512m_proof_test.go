package mock

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.keploy.io/server/v3/pkg/platform/yaml"
	"go.keploy.io/server/v3/pkg/platform/yaml/mockdb"
	"go.uber.org/zap"
)

const proofMapperKind models.Kind = "ProofMappedKV"

type proofMapperSpec struct {
	Metadata         map[string]string `yaml:"metadata"`
	Key              string            `yaml:"key"`
	Payload          string            `yaml:"payload"`
	ReqTimestampMock time.Time         `yaml:"reqTimestampMock"`
	ResTimestampMock time.Time         `yaml:"resTimestampMock"`
}

func newProofKVMapper() mockdb.MockYAMLMapper {
	return mockdb.MockYAMLMapper{
		Encode: func(mock *models.Mock, _ *yaml.NetworkTrafficDoc) error {
			return fmt.Errorf("encode not used for %s", mock.Name)
		},
		Decode: func(doc *yaml.NetworkTrafficDoc, mock *models.Mock) error {
			var spec proofMapperSpec
			if err := doc.Spec.Decode(&spec); err != nil {
				return err
			}
			mock.Spec = models.MockSpec{
				Metadata:         spec.Metadata,
				GenericRequests:  []models.Payload{{Origin: models.FromClient, Message: []models.OutputBinary{{Type: "string", Data: spec.Key}}}},
				GenericResponses: []models.Payload{{Origin: models.FromServer, Message: []models.OutputBinary{{Type: "string", Data: spec.Payload}}}},
				ReqTimestampMock: spec.ReqTimestampMock,
				ResTimestampMock: spec.ResTimestampMock,
			}
			return nil
		},
	}
}

var registerProofMapperOnce sync.Once

// TestMockIngest512MFiveRoundProof is the auditable 5-round replay-loading and
// payload read-back proof harness supporting:
//   - HTTP YAML (parity/large)
//   - PostgresV3 YAML (parity-pgv3/large-pgv3)
//   - Registered external MockYAMLMapper YAML (parity-mapper/large-mapper)
//   - HTTP NDJSON --storage-format json (parity-json/large-json)
//   - 50,000 tiny HTTP YAML mocks (tiny-50k)
//   - 57 MiB streamed HTTP SSE bodies in YAML (parity-stream-http)
//   - 57 MiB MySQL TextResultSet rows with plain dates in YAML (parity-mysql-dates)
//
// Guarded by RUN_MOCK_INGEST_512M_PROOF=1 so normal go test skips it in 0 ms.
func TestMockIngest512MFiveRoundProof(t *testing.T) {
	if os.Getenv("RUN_MOCK_INGEST_512M_PROOF") != "1" {
		t.Skip("set RUN_MOCK_INGEST_512M_PROOF=1 to run the 512M 5-round ingest proof")
	}

	mode := os.Getenv("MOCK_INGEST_PROOF_MODE")
	if mode == "" {
		mode = "parity"
	}
	arm := os.Getenv("MOCK_INGEST_PROOF_ARM")
	if arm == "" {
		arm = "branch"
	}

	kindMode := "http"
	numMocks := 600
	storageFormat := yaml.FormatYAML
	switch mode {
	case "parity":
		kindMode, numMocks = "http", 600
	case "large":
		kindMode, numMocks = "http", 2800
	case "parity-pgv3":
		kindMode, numMocks = "pgv3", 600
	case "large-pgv3":
		kindMode, numMocks = "pgv3", 2800
	case "parity-mapper":
		kindMode, numMocks = "mapper", 600
	case "large-mapper":
		kindMode, numMocks = "mapper", 2800
	case "parity-json":
		kindMode, numMocks, storageFormat = "json-http", 600, yaml.FormatJSON
	case "large-json":
		kindMode, numMocks, storageFormat = "json-http", 2800, yaml.FormatJSON
	case "tiny-50k":
		kindMode, numMocks = "tiny-http", 50000
	case "parity-stream-http":
		kindMode, numMocks = "stream-http", 600
	case "parity-mysql-dates":
		kindMode, numMocks = "mysql-dates", 600
	default:
		t.Fatalf("unknown MOCK_INGEST_PROOF_MODE %q", mode)
	}

	if kindMode == "mapper" {
		registerProofMapperOnce.Do(func() {
			mockdb.RegisterMockYAMLMapper(proofMapperKind, newProofKVMapper())
		})
	}

	const bodySize = 96 << 10 // ~96 KiB payload per mock

	dir := os.Getenv("MOCK_INGEST_PROOF_DIR")
	if dir == "" {
		dir = t.TempDir()
	}
	set := "set-" + mode
	setDir := filepath.Join(dir, set)
	ext := "yaml"
	if storageFormat == yaml.FormatJSON {
		ext = "json"
	}
	mocksPath := filepath.Join(setDir, "mocks."+ext)

	if _, err := os.Stat(mocksPath); os.IsNotExist(err) {
		if err := os.MkdirAll(setDir, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", setDir, err)
		}
		f, err := os.Create(mocksPath)
		if err != nil {
			t.Fatalf("create %s: %v", mocksPath, err)
		}
		bw := bufio.NewWriterSize(f, 256<<10)
		baseBody := strings.Repeat(`{"item":"widget","status":"ok","count":42,"note":"payload-data"},`, bodySize/64)
		jsonBaseBody := strings.Repeat("item-widget-status-ok-count-42-note-payload-data-0123456789abcd-", bodySize/64)
		streamChunkPayload := strings.Repeat(`{"event":"tick","status":"ok","v":12345},`, 72)
		mysqlRowPayload := strings.Repeat("row-payload-data-0123456789abcdef-", 40)
		at := time.Date(2026, 10, 12, 10, 0, 0, 0, time.UTC)
		jsonEnc := json.NewEncoder(bw)
		jsonEnc.SetEscapeHTML(false)

		for i := 0; i < numMocks; i++ {
			if i > 0 && storageFormat == yaml.FormatYAML {
				_, _ = bw.WriteString("---\n")
			}
			tsTime := at.Add(time.Duration(i) * time.Millisecond)
			ts := tsTime.Format(time.RFC3339Nano)
			switch kindMode {
			case "http":
				_, _ = fmt.Fprintf(bw,
					"version: api.keploy.io/v1beta1\nkind: Http\nname: mock-%d\nspec:\n  metadata:\n    type: mocks\n  req:\n    method: POST\n    proto_major: 1\n    proto_minor: 1\n    url: http://api.local/v1/orders/%d\n    header:\n      Content-Type: application/json\n      X-Trace-Id: trace-%05d\n    body: '{\"order_id\":%d}'\n    timestamp: %s\n  resp:\n    status_code: 200\n    header:\n      Content-Type: application/json\n    body: '[{\"seq\":%d},%s{\"end\":true}]'\n    timestamp: %s\n  reqTimestampMock: %s\n  resTimestampMock: %s\n",
					i, i, i, i, ts, i, baseBody, ts, ts, ts,
				)
			case "tiny-http":
				_, _ = fmt.Fprintf(bw,
					"version: api.keploy.io/v1beta1\nkind: Http\nname: mock-%d\nspec:\n  metadata:\n    type: mocks\n  req:\n    method: GET\n    proto_major: 1\n    proto_minor: 1\n    url: http://api.local/v1/items/%d\n    header:\n      Accept: application/json\n    body: ''\n    timestamp: %s\n  resp:\n    status_code: 200\n    header:\n      Content-Type: application/json\n    body: '{\"id\":%d}'\n    timestamp: %s\n  reqTimestampMock: %s\n  resTimestampMock: %s\n",
					i, i, ts, i, ts, ts, ts,
				)
			case "json-http":
				m := &models.Mock{
					Version: models.GetVersion(),
					Kind:    models.HTTP,
					Name:    fmt.Sprintf("mock-%d", i),
					Spec: models.MockSpec{
						Metadata: map[string]string{"type": "mocks"},
						HTTPReq: &models.HTTPReq{
							Method:     models.Method("POST"),
							ProtoMajor: 1,
							ProtoMinor: 1,
							URL:        fmt.Sprintf("http://api.local/v1/orders/%d", i),
							Header: map[string]string{
								"Content-Type": "application/json",
								"X-Trace-Id":   fmt.Sprintf("trace-%05d", i),
							},
							Body:      fmt.Sprintf(`{"order_id":%d}`, i),
							Timestamp: tsTime,
						},
						HTTPResp: &models.HTTPResp{
							StatusCode: 200,
							Header:     map[string]string{"Content-Type": "application/json"},
							Body:       fmt.Sprintf(`[{"seq":%d},"%s",{"end":true}]`, i, jsonBaseBody),
							Timestamp:  tsTime,
						},
						ReqTimestampMock: tsTime,
						ResTimestampMock: tsTime,
					},
				}
				jdoc, ok, err := mockdb.EncodeMockJSON(m, zap.NewNop())
				if err != nil || !ok {
					_ = f.Close()
					t.Fatalf("EncodeMockJSON(%d): ok=%v err=%v", i, ok, err)
				}
				if err := jsonEnc.Encode(jdoc); err != nil {
					_ = f.Close()
					t.Fatalf("json encode(%d): %v", i, err)
				}
			case "stream-http":
				_, _ = fmt.Fprintf(bw,
					"version: api.keploy.io/v1beta1\nkind: Http\nname: mock-%d\nspec:\n  metadata:\n    type: mocks\n  req:\n    method: GET\n    proto_major: 1\n    proto_minor: 1\n    url: http://api.local/v1/stream/%d\n    header:\n      Accept: text/event-stream\n    body: ''\n    timestamp: %s\n  resp:\n    status_code: 200\n    header:\n      Content-Type: text/event-stream\n    body:\n",
					i, i, ts,
				)
				for c := 0; c < 32; c++ {
					cts := tsTime.Add(time.Duration(c) * time.Microsecond).Format(time.RFC3339Nano)
					_, _ = fmt.Fprintf(bw,
						"      - ts: %s\n        data:\n          event: update\n          id: '%d-%d'\n          data: '[{\"seq\":%d,\"chunk\":%d},%s{\"end\":true}]'\n",
						cts, i, c, i, c, streamChunkPayload,
					)
				}
				_, _ = fmt.Fprintf(bw,
					"    timestamp: %s\n  reqTimestampMock: %s\n  resTimestampMock: %s\n",
					ts, ts, ts,
				)
			case "mysql-dates":
				_, _ = fmt.Fprintf(bw,
					"version: api.keploy.io/v1beta1\nkind: MySQL\nname: mock-%d\nspec:\n  metadata:\n    type: mocks\n    operation: COM_QUERY\n  requests:\n    - header:\n        header:\n          payload_length: 42\n          sequence_id: 0\n        packet_type: COM_QUERY\n      message:\n        command: 3\n        query: SELECT id, payload, event_date, updated_at FROM events WHERE batch = %d\n  responses:\n    - header:\n        header:\n          payload_length: 1\n          sequence_id: 1\n        packet_type: TextResultSet\n      message:\n        columnCount: 4\n        rows:\n",
					i, i,
				)
				for r := 0; r < 56; r++ {
					_, _ = fmt.Fprintf(bw,
						"          - header:\n              payload_length: 1600\n              sequence_id: %d\n            values:\n              - type: 3\n                name: id\n                value: %d\n              - type: 253\n                name: payload\n                value: '%d-%d-%s'\n              - type: 10\n                name: event_date\n                value: 2026-10-%02d\n              - type: 12\n                name: updated_at\n                value: 2026-10-%02d 10:%02d:30\n",
						r+2, i*100+r, i, r, mysqlRowPayload, (r%28)+1, (r%28)+1, r%60,
					)
				}
				_, _ = fmt.Fprintf(bw,
					"  reqtimestampmock: %s\n  restimestampmock: %s\n",
					ts, ts,
				)
			case "pgv3":
				_, _ = fmt.Fprintf(bw,
					"version: api.keploy.io/v1beta1\nkind: PostgresV3\nname: mock-%d\nspec:\n  metadata:\n    type: mocks\n  postgresV3:\n    type: query\n    query:\n      sqlAstHash: sha256:orders\n      sqlNormalized: SELECT id, payload FROM orders WHERE id = $1\n      invocationId: '0:%d'\n      bindValues:\n        - %d\n      response:\n        rowDescription:\n          - name: id\n            typeOID: 20\n            typeSize: 8\n            typeMod: -1\n          - name: payload\n            typeOID: 25\n            typeSize: -1\n            typeMod: -1\n        rows:\n          - - %d\n            - '[{\"seq\":%d},%s{\"end\":true}]'\n        commandComplete: SELECT 1\n  reqTimestampMock: %s\n  resTimestampMock: %s\n",
					i, i, i, i, i, baseBody, ts, ts,
				)
			case "mapper":
				_, _ = fmt.Fprintf(bw,
					"version: api.keploy.io/v1beta1\nkind: %s\nname: mock-%d\nspec:\n  metadata:\n    type: mocks\n  key: order:%d\n  payload: '[{\"seq\":%d},%s{\"end\":true}]'\n  reqTimestampMock: %s\n  resTimestampMock: %s\n",
					proofMapperKind, i, i, i, baseBody, ts, ts,
				)
			}
		}
		if err := bw.Flush(); err != nil {
			_ = f.Close()
			t.Fatalf("flush %s: %v", mocksPath, err)
		}
		if err := f.Close(); err != nil {
			t.Fatalf("close %s: %v", mocksPath, err)
		}
	}

	fi, err := os.Stat(mocksPath)
	if err != nil {
		t.Fatalf("stat %s: %v", mocksPath, err)
	}
	fmt.Printf("PROOF_START arm=%s mode=%s corpus_bytes=%d (%.2f MiB) GOMEMLIMIT=%q\n",
		arm, mode, fi.Size(), float64(fi.Size())/(1024*1024), os.Getenv("GOMEMLIMIT"))

	readProcStatusMiB := func(key string) float64 {
		data, err := os.ReadFile("/proc/self/status")
		if err != nil {
			return 0
		}
		for _, line := range strings.Split(string(data), "\n") {
			if strings.HasPrefix(line, key) {
				fields := strings.Fields(line)
				if len(fields) >= 2 {
					if kb, err := strconv.ParseFloat(fields[1], 64); err == nil {
						return kb / 1024.0
					}
				}
			}
		}
		return 0
	}

	ctx := context.Background()
	var lastIdxHash, lastReplayHash string
	const batchSize = 64

	runRound := func(round int) (onDisk int, ih, rh string, loadDur, replayDur, totalDur time.Duration) {
		db := mockdb.NewWithFormat(zap.NewNop(), dir, "mocks", storageFormat)
		db.NoIndexCache = true
		svc := &mockService{logger: zap.NewNop(), mockDB: db}

		t0 := time.Now()
		filtered, unfiltered, failedPool, err := svc.loadMocks(ctx, set, map[string]bool{})
		if err != nil {
			t.Fatalf("round %d loadMocks (%s): %v", round, failedPool, err)
		}
		loadDur = time.Since(t0)

		all := make([]*models.Mock, 0, len(filtered)+len(unfiltered))
		all = append(all, filtered...)
		all = append(all, unfiltered...)
		if len(all) != numMocks {
			t.Fatalf("round %d loaded %d mocks, want %d", round, len(all), numMocks)
		}

		// Hash indexed metadata and stream full payloads in fixed batches
		// (matching StoreMocks streaming delivery to the agent).
		idxHash := sha256.New()
		replayHash := sha256.New()
		t1 := time.Now()
		for start := 0; start < len(all); start += batchSize {
			end := start + batchSize
			if end > len(all) {
				end = len(all)
			}
			chunk := all[start:end]
			for _, m := range chunk {
				if m.PayloadOnDisk() {
					onDisk++
				}
				_, _ = fmt.Fprintf(idxHash, "%s|%s|%d|%d\n", m.Name, m.Kind, m.Spec.ReqTimestampMock.UnixNano(), m.Spec.ResTimestampMock.UnixNano())
			}
			resolved, _, err := models.WithPayloads(ctx, chunk)
			if err != nil {
				t.Fatalf("round %d WithPayloads[%d:%d]: %v", round, start, end, err)
			}
			for _, m := range resolved {
				switch kindMode {
				case "http", "json-http", "tiny-http":
					if m.Spec.HTTPReq == nil || m.Spec.HTTPResp == nil {
						t.Fatalf("round %d mock %q missing HTTP payload after read-back", round, m.Name)
					}
					_, _ = fmt.Fprintf(replayHash, "%s|%s|%s|%s|%d|%s\n",
						m.Name, m.Spec.HTTPReq.Method, m.Spec.HTTPReq.URL, m.Spec.HTTPReq.Body,
						m.Spec.HTTPResp.StatusCode, m.Spec.HTTPResp.Body)
				case "stream-http":
					if m.Spec.HTTPReq == nil || m.Spec.HTTPResp == nil || len(m.Spec.HTTPResp.StreamBody) == 0 {
						t.Fatalf("round %d mock %q missing streamed HTTP payload after read-back", round, m.Name)
					}
					_, _ = fmt.Fprintf(replayHash, "%s|%s|%s|%d|%d|%s\n",
						m.Name, m.Spec.HTTPReq.Method, m.Spec.HTTPReq.URL,
						m.Spec.HTTPResp.StatusCode, len(m.Spec.HTTPResp.StreamBody), m.Spec.HTTPResp.Body)
				case "mysql-dates":
					if len(m.Spec.MySQLResponses) == 0 {
						t.Fatalf("round %d mock %q missing MySQL response after read-back", round, m.Name)
					}
					rs, ok := m.Spec.MySQLResponses[0].Message.(*mysql.TextResultSet)
					if !ok || rs == nil || len(rs.Rows) == 0 {
						t.Fatalf("round %d mock %q unexpected MySQL response type %T", round, m.Name, m.Spec.MySQLResponses[0].Message)
					}
					last := rs.Rows[len(rs.Rows)-1]
					if _, isTime := last.Values[2].Value.(time.Time); !isTime {
						t.Fatalf("round %d mock %q event_date decoded as %T, want time.Time", round, m.Name, last.Values[2].Value)
					}
					_, _ = fmt.Fprintf(replayHash, "%s|%d|%v|%v|%v|%v\n",
						m.Name, len(rs.Rows), rs.Rows[0].Values[0].Value, rs.Rows[0].Values[1].Value,
						last.Values[2].Value, last.Values[3].Value)
				case "pgv3":
					if m.Spec.PostgresV3 == nil || m.Spec.PostgresV3.Query == nil || m.Spec.PostgresV3.Query.Response == nil || len(m.Spec.PostgresV3.Query.Response.Rows) == 0 {
						t.Fatalf("round %d mock %q missing PostgresV3 query payload after read-back", round, m.Name)
					}
					q := m.Spec.PostgresV3.Query
					row := q.Response.Rows[0]
					_, _ = fmt.Fprintf(replayHash, "%s|%s|%s|%v|%v|%v\n", m.Name, q.SQLNormalized, q.Response.CommandComplete, q.BindValues, row[0].Value, row[1].Value)
				case "mapper":
					if len(m.Spec.GenericRequests) == 0 || len(m.Spec.GenericResponses) == 0 {
						t.Fatalf("round %d mock %q missing mapped payload after read-back", round, m.Name)
					}
					_, _ = fmt.Fprintf(replayHash, "%s|%s|%s\n", m.Name,
						m.Spec.GenericRequests[0].Message[0].Data,
						m.Spec.GenericResponses[0].Message[0].Data)
				}
			}
		}
		replayDur = time.Since(t1)
		totalDur = time.Since(t0)
		return onDisk, hex.EncodeToString(idxHash.Sum(nil)), hex.EncodeToString(replayHash.Sum(nil)), loadDur, replayDur, totalDur
	}

	for round := 1; round <= 5; round++ {
		onDisk, ih, rh, loadDur, replayDur, totalDur := runRound(round)
		if round > 1 && (ih != lastIdxHash || rh != lastReplayHash) {
			t.Fatalf("round %d hash drift: idx=%s/%s replay=%s/%s", round, ih, lastIdxHash, rh, lastReplayHash)
		}
		lastIdxHash, lastReplayHash = ih, rh

		runtime.GC()
		var ms runtime.MemStats
		runtime.ReadMemStats(&ms)
		vmhwm := readProcStatusMiB("VmHWM:")
		vmrss := readProcStatusMiB("VmRSS:")

		fmt.Printf("ROUND=%d arm=%s mode=%s count=%d on_disk=%d idx_sha256=%s replay_sha256=%s vmhwm_mib=%.2f vmrss_mib=%.2f heap_alloc_mib=%.2f heap_sys_mib=%.2f load_ms=%d replay_ms=%d dur_ms=%d\n",
			round, arm, mode, numMocks, onDisk, ih, rh, vmhwm, vmrss,
			float64(ms.HeapAlloc)/(1024*1024), float64(ms.HeapSys)/(1024*1024),
			loadDur.Milliseconds(), replayDur.Milliseconds(), totalDur.Milliseconds())
	}

	fmt.Printf("PROOF_DONE arm=%s mode=%s idx_sha256=%s replay_sha256=%s final_vmhwm_mib=%.2f\n",
		arm, mode, lastIdxHash, lastReplayHash, readProcStatusMiB("VmHWM:"))
}
