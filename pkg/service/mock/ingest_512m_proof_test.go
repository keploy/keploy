package mock

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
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
// payload read-back proof harness supporting HTTP (parity/large), PostgresV3
// (parity-pgv3/large-pgv3), and a registered external MockYAMLMapper kind
// (parity-mapper/large-mapper). Guarded by RUN_MOCK_INGEST_512M_PROOF=1 so
// normal go test skips it in 0 ms.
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
	mocksPath := filepath.Join(setDir, "mocks.yaml")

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
		at := time.Date(2026, 10, 12, 10, 0, 0, 0, time.UTC)
		for i := 0; i < numMocks; i++ {
			if i > 0 {
				_, _ = bw.WriteString("---\n")
			}
			ts := at.Add(time.Duration(i) * time.Millisecond).Format(time.RFC3339Nano)
			switch kindMode {
			case "http":
				_, _ = fmt.Fprintf(bw,
					"version: api.keploy.io/v1beta1\nkind: Http\nname: mock-%d\nspec:\n  metadata:\n    type: mocks\n  req:\n    method: POST\n    proto_major: 1\n    proto_minor: 1\n    url: http://api.local/v1/orders/%d\n    header:\n      Content-Type: application/json\n      X-Trace-Id: trace-%05d\n    body: '{\"order_id\":%d}'\n    timestamp: %s\n  resp:\n    status_code: 200\n    header:\n      Content-Type: application/json\n    body: '[{\"seq\":%d},%s{\"end\":true}]'\n    timestamp: %s\n  reqTimestampMock: %s\n  resTimestampMock: %s\n",
					i, i, i, i, ts, i, baseBody, ts, ts, ts,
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
		db := mockdb.New(zap.NewNop(), dir, "mocks")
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
				case "http":
					if m.Spec.HTTPReq == nil || m.Spec.HTTPResp == nil {
						t.Fatalf("round %d mock %q missing HTTP payload after read-back", round, m.Name)
					}
					_, _ = fmt.Fprintf(replayHash, "%s|%s|%s|%s|%d|%s\n",
						m.Name, m.Spec.HTTPReq.Method, m.Spec.HTTPReq.URL, m.Spec.HTTPReq.Body,
						m.Spec.HTTPResp.StatusCode, m.Spec.HTTPResp.Body)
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
