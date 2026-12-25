package mock

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	httpint "go.keploy.io/server/v3/pkg/agent/proxy/integrations/http"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/platform/yaml/mockdb"
	"go.keploy.io/server/v3/pkg/testutil/heapbound"
	"go.uber.org/zap"
)

// spyIndexMockDB wraps a real *mockdb.MockYaml and counts calls to
// IndexTestSetMocks vs GetTestSetMocks so tests can assert loadMocks and
// highestMockIndex take the bounded index path rather than materializing every
// mock payload in memory.
type spyIndexMockDB struct {
	*mockdb.MockYaml
	indexCalls int
	getCalls   int
}

func (s *spyIndexMockDB) IndexTestSetMocks(ctx context.Context, testSetID string, afterTime, beforeTime time.Time, have, need map[string]bool) (models.TestSetMocks, error) {
	s.indexCalls++
	return s.MockYaml.IndexTestSetMocks(ctx, testSetID, afterTime, beforeTime, have, need)
}

func (s *spyIndexMockDB) IndexTestSetMocksWithFallbackBudget(ctx context.Context, testSetID string, afterTime, beforeTime time.Time, have, need map[string]bool, fallbackBudgetBytes int64) (models.TestSetMocks, error) {
	s.indexCalls++
	return s.MockYaml.IndexTestSetMocksWithFallbackBudget(ctx, testSetID, afterTime, beforeTime, have, need, fallbackBudgetBytes)
}

func (s *spyIndexMockDB) GetTestSetMocks(ctx context.Context, testSetID string, afterTime, beforeTime time.Time, have, need map[string]bool) (models.TestSetMocks, error) {
	s.getCalls++
	return s.MockYaml.GetTestSetMocks(ctx, testSetID, afterTime, beforeTime, have, need)
}

func TestLoadMocksAndHighestMockIndexUseIndexTestSetMocks(t *testing.T) {
	dir := t.TempDir()
	set := "set-idx"
	setDir := filepath.Join(dir, set)
	require.NoError(t, os.MkdirAll(setDir, 0o755))

	// Include a GET mock, a POST mock, and a skipped unknown-kind mock-99 to
	// verify:
	//  1. loadMocks uses IndexTestSetMocks and leaves payloads on disk.
	//  2. readOnly still classifies HTTP GET vs POST on indexed mocks.
	//  3. highestMockIndex uses IndexTestSetMocks and still accounts for
	//     skipped documents (mock-99) so appended mocks never collide.
	at := time.Date(2026, 10, 12, 10, 0, 0, 0, time.UTC).Format(time.RFC3339Nano)
	mocksYAML := fmt.Sprintf(`version: api.keploy.io/v1beta1
kind: Http
name: mock-3
spec:
  metadata:
    type: mocks
  req:
    method: GET
    url: http://api.local/read
    timestamp: %s
  resp:
    status_code: 200
    body: hello
    timestamp: %s
  reqTimestampMock: %s
  resTimestampMock: %s
---
version: api.keploy.io/v1beta1
kind: Http
name: mock-7
spec:
  metadata:
    type: mocks
  req:
    method: POST
    url: http://api.local/write
    timestamp: %s
  resp:
    status_code: 201
    body: created
    timestamp: %s
  reqTimestampMock: %s
  resTimestampMock: %s
---
version: api.keploy.io/v1beta1
kind: FutureUnknownKind
name: mock-99
spec:
  metadata:
    type: mocks
`, at, at, at, at, at, at, at, at)

	require.NoError(t, os.WriteFile(filepath.Join(setDir, "mocks.yaml"), []byte(mocksYAML), 0o644))

	spy := &spyIndexMockDB{MockYaml: mockdb.New(zap.NewNop(), dir, "mocks")}
	spy.NoIndexCache = true
	svc := &mockService{logger: zap.NewNop(), mockDB: spy}

	ctx := context.Background()
	filtered, unfiltered, failedPool, err := svc.loadMocks(ctx, set, map[string]bool{})
	require.NoError(t, err)
	require.Empty(t, failedPool)
	require.Equal(t, 1, spy.indexCalls, "loadMocks should call IndexTestSetMocks")
	require.Equal(t, 0, spy.getCalls, "loadMocks must not fall back to GetTestSetMocks")

	all := append(append([]*models.Mock(nil), filtered...), unfiltered...)
	require.Len(t, all, 2)
	byName := map[string]*models.Mock{}
	for _, mk := range all {
		require.True(t, mk.PayloadOnDisk(), "mock %q should keep payload on disk", mk.Name)
		byName[mk.Name] = mk
	}
	require.True(t, readOnly(byName["mock-3"]), "indexed HTTP GET mock must remain readOnly")
	require.False(t, readOnly(byName["mock-7"]), "indexed HTTP POST mock must not be readOnly")

	highest, err := svc.highestMockIndex(ctx, set)
	require.NoError(t, err)
	require.Equal(t, int64(99), highest, "highestMockIndex must include skipped doc mock-99")
	require.Equal(t, 2, spy.indexCalls, "highestMockIndex should call IndexTestSetMocks")
	require.Equal(t, 0, spy.getCalls, "highestMockIndex must not fall back to GetTestSetMocks")
}

func TestLoadMocksAndHighestMockIndexHeapBound(t *testing.T) {
	dir := t.TempDir()
	set := "set-heap"
	setDir := filepath.Join(dir, set)
	require.NoError(t, os.MkdirAll(setDir, 0o755))

	const (
		numMocks = 400
		bodySize = 48 << 10 // ~19 MiB YAML file
	)
	body := strings.Repeat("0123456789abcdef", bodySize/16)
	at := time.Date(2026, 10, 12, 10, 0, 0, 0, time.UTC)

	var buf bytes.Buffer
	for i := 0; i < numMocks; i++ {
		if i > 0 {
			buf.WriteString("---\n")
		}
		ts := at.Add(time.Duration(i) * time.Millisecond).Format(time.RFC3339Nano)
		fmt.Fprintf(&buf, "version: api.keploy.io/v1beta1\nkind: Http\nname: mock-%d\nspec:\n  metadata:\n    type: mocks\n  req:\n    method: GET\n    url: http://api.local/r/%d\n    timestamp: %s\n  resp:\n    status_code: 200\n    body: %q\n    timestamp: %s\n  reqTimestampMock: %s\n  resTimestampMock: %s\n",
			i, i, ts, body, ts, ts, ts)
	}
	require.NoError(t, os.WriteFile(filepath.Join(setDir, "mocks.yaml"), buf.Bytes(), 0o644))
	buf = bytes.Buffer{}

	db := mockdb.New(zap.NewNop(), dir, "mocks")
	db.NoIndexCache = true
	svc := &mockService{logger: zap.NewNop(), mockDB: db}

	before := heapbound.Sample()
	filtered, unfiltered, _, err := svc.loadMocks(context.Background(), set, map[string]bool{})
	require.NoError(t, err)
	require.Len(t, append(append([]*models.Mock(nil), filtered...), unfiltered...), numMocks)
	afterLoad := heapbound.Sample()
	t.Logf("mockService.loadMocks 19MiB YAML: live_delta=%s large_delta=%s",
		heapbound.FormatBytes(heapbound.Delta(before.LiveBytes, afterLoad.LiveBytes)),
		heapbound.FormatBytes(heapbound.Delta(before.LargeLiveBytes, afterLoad.LargeLiveBytes)))
	heapbound.AssertDelta(t, "mockService.loadMocks 19MiB YAML", before.LiveBytes, afterLoad.LiveBytes, 10<<20)

	highest, err := svc.highestMockIndex(context.Background(), set)
	require.NoError(t, err)
	require.Equal(t, int64(numMocks-1), highest)
	afterIdx := heapbound.Sample()
	t.Logf("mockService.highestMockIndex 19MiB YAML: live_delta=%s large_delta=%s",
		heapbound.FormatBytes(heapbound.Delta(before.LiveBytes, afterIdx.LiveBytes)),
		heapbound.FormatBytes(heapbound.Delta(before.LargeLiveBytes, afterIdx.LargeLiveBytes)))
	heapbound.AssertDelta(t, "mockService.highestMockIndex 19MiB YAML", before.LiveBytes, afterIdx.LiveBytes, 10<<20)
}

func TestNamedRepeatReadsOnlyHydratesHTTPWhenTwoOrMore(t *testing.T) {
	dir := t.TempDir()
	set := "set-repeat-stubs"
	setDir := filepath.Join(dir, set)
	require.NoError(t, os.MkdirAll(setDir, 0o755))

	at := time.Date(2026, 10, 12, 10, 0, 0, 0, time.UTC).Format(time.RFC3339Nano)
	mocksYAML := fmt.Sprintf(`version: api.keploy.io/v1beta1
kind: Http
name: http-1
spec:
  metadata:
    type: mocks
  req:
    method: GET
    url: http://api.local/a
    timestamp: %s
  resp:
    status_code: 200
    body: body-http-1
    timestamp: %s
  reqTimestampMock: %s
  resTimestampMock: %s
---
version: api.keploy.io/v1beta1
kind: Http
name: http-2
spec:
  metadata:
    type: mocks
  req:
    method: GET
    url: http://api.local/a
    timestamp: %s
  resp:
    status_code: 200
    body: body-http-2
    timestamp: %s
  reqTimestampMock: %s
  resTimestampMock: %s
---
version: api.keploy.io/v1beta1
kind: MySQL
name: mysql-1
spec:
  metadata:
    type: mocks
  requests:
    - header:
        header:
          payload_length: 10
          sequence_id: 0
        packet_type: COM_QUERY
      message:
        command: 3
        query: SELECT 1
  responses:
    - header:
        header:
          payload_length: 7
          sequence_id: 1
        packet_type: OK
      message:
        header: 0
        affected_rows: 1
  reqTimestampMock: %s
  resTimestampMock: %s
---
version: api.keploy.io/v1beta1
kind: Http
name: http-single
spec:
  metadata:
    type: mocks
  req:
    method: GET
    url: http://api.local/b
    timestamp: %s
  resp:
    status_code: 200
    body: body-http-single
    timestamp: %s
  reqTimestampMock: %s
  resTimestampMock: %s
---
version: api.keploy.io/v1beta1
kind: MySQL
name: mysql-2
spec:
  metadata:
    type: mocks
  requests:
    - header:
        header:
          payload_length: 10
          sequence_id: 0
        packet_type: COM_QUERY
      message:
        command: 3
        query: SELECT 2
  responses:
    - header:
        header:
          payload_length: 7
          sequence_id: 1
        packet_type: OK
      message:
        header: 0
        affected_rows: 1
  reqTimestampMock: %s
  resTimestampMock: %s
`, at, at, at, at, at, at, at, at, at, at, at, at, at, at, at, at)

	require.NoError(t, os.WriteFile(filepath.Join(setDir, "mocks.yaml"), []byte(mocksYAML), 0o644))

	db := mockdb.New(zap.NewNop(), dir, "mocks")
	db.NoIndexCache = true
	svc := &mockService{logger: zap.NewNop(), mockDB: db}

	filtered, unfiltered, _, err := svc.loadMocks(context.Background(), set, map[string]bool{})
	require.NoError(t, err)
	loaded := append(append([]*models.Mock(nil), filtered...), unfiltered...)
	require.Len(t, loaded, 5)
	for _, mk := range loaded {
		require.True(t, mk.PayloadOnDisk(), "indexed mock %q should start on disk", mk.Name)
	}

	table := map[string][]string{
		"pkg::TestTwoHTTP": {"http-1", "http-2", "mysql-1"},
		"pkg::TestOneHTTP": {"http-single", "mysql-2"},
	}

	origBudget := repeatReadHydrateBudget
	repeatReadHydrateBudget = 1
	t.Cleanup(func() { repeatReadHydrateBudget = origBudget })

	seenOwned := map[string][]*models.Mock{}
	namerCalls := 0
	unregister := RegisterRepeatReadNamer(func(_ string, _ httpint.RepeatReadNoise, owned map[string][]*models.Mock) map[string][]models.RepeatRead {
		namerCalls++
		require.Len(t, owned, 2, "compacted on-disk hydration should invoke namer once with the full set")
		for k, v := range owned {
			seenOwned[k] = v
		}
		if _, ok := owned["pkg::TestTwoHTTP"]; ok {
			return map[string][]models.RepeatRead{
				"pkg::TestTwoHTTP": {{Name: "GET /a", Mocks: []string{"http-1", "http-2"}}},
			}
		}
		return nil
	})
	defer unregister()

	got, err := namedRepeatReads(context.Background(), set, httpint.RepeatReadNoise{}, table, loaded)
	require.NoError(t, err)
	require.Equal(t, 1, namerCalls, "namer should be called once per set even when hydrating one mock at a time")
	require.Equal(t, map[string][]models.RepeatRead{
		"pkg::TestTwoHTTP": {{Name: "GET /a", Mocks: []string{"http-1", "http-2"}}},
	}, got)

	byNameTwo := map[string]*models.Mock{}
	for _, mk := range seenOwned["pkg::TestTwoHTTP"] {
		byNameTwo[mk.Name] = mk
	}
	require.False(t, byNameTwo["http-1"].PayloadOnDisk(), "http-1 should be hydrated")
	require.Equal(t, "body-http-1", byNameTwo["http-1"].Spec.HTTPResp.Body)
	require.False(t, byNameTwo["http-2"].PayloadOnDisk(), "http-2 should be hydrated")
	require.Equal(t, "body-http-2", byNameTwo["http-2"].Spec.HTTPResp.Body)
	require.True(t, byNameTwo["mysql-1"].PayloadOnDisk(), "non-HTTP mock mysql-1 must remain an on-disk stub")
	require.Empty(t, byNameTwo["mysql-1"].Spec.MySQLResponses)

	byNameOne := map[string]*models.Mock{}
	for _, mk := range seenOwned["pkg::TestOneHTTP"] {
		byNameOne[mk.Name] = mk
	}
	require.True(t, byNameOne["http-single"].PayloadOnDisk(), "single HTTP mock in a test must remain on disk")
	require.True(t, byNameOne["mysql-2"].PayloadOnDisk(), "non-HTTP mock mysql-2 must remain on disk")

	// Cancelled caller context must return an error rather than silently
	// passing on-disk stubs to the namer.
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	got, err = namedRepeatReads(canceledCtx, set, httpint.RepeatReadNoise{}, table, loaded)
	require.ErrorIs(t, err, context.Canceled)
	require.Nil(t, got)

	// Replacing or removing mocks.yaml between indexing and repeat-read naming
	// must return a read-back error rather than silently dropping repeat reads.
	require.NoError(t, os.Remove(filepath.Join(setDir, "mocks.yaml")))
	got, err = namedRepeatReads(context.Background(), set, httpint.RepeatReadNoise{}, table, loaded)
	require.ErrorIs(t, err, models.ErrPayloadFileReplaced)
	require.Nil(t, got)
}

func TestIndexTestSetMocksWithFallbackBudgetKeepsModestAndSpillsLarge(t *testing.T) {
	dir := t.TempDir()
	set := "set-budget"
	setDir := filepath.Join(dir, set)
	require.NoError(t, os.MkdirAll(setDir, 0o755))

	at := time.Date(2026, 10, 12, 10, 0, 0, 0, time.UTC).Format(time.RFC3339Nano)
	payload := strings.Repeat("x", 2048)
	mocksYAML := fmt.Sprintf(`version: api.keploy.io/v1beta1
kind: Http
name: http-0
spec:
  metadata:
    type: mocks
  req:
    method: GET
    url: http://api.local/a
    timestamp: %s
  resp:
    status_code: 200
    body: %q
    timestamp: %s
  reqTimestampMock: %s
  resTimestampMock: %s
---
version: api.keploy.io/v1beta1
kind: PostgresV3
name: pg-1
spec:
  metadata:
    type: mocks
  postgresV3:
    type: query
    query:
      sqlAstHash: sha256:pg1
      sqlNormalized: SELECT 1
      invocationId: "0:1"
      response:
        rows:
          - - %q
        commandComplete: SELECT 1
  reqTimestampMock: %s
  resTimestampMock: %s
---
version: api.keploy.io/v1beta1
kind: PostgresV3
name: pg-2
spec:
  metadata:
    type: mocks
  postgresV3:
    type: query
    query:
      sqlAstHash: sha256:pg2
      sqlNormalized: SELECT 2
      invocationId: "0:2"
      response:
        rows:
          - - %q
        commandComplete: SELECT 1
  reqTimestampMock: %s
  resTimestampMock: %s
`, at, payload, at, at, at, payload, at, at, payload, at, at)

	require.NoError(t, os.WriteFile(filepath.Join(setDir, "mocks.yaml"), []byte(mocksYAML), 0o644))

	db := mockdb.New(zap.NewNop(), dir, "mocks")
	db.NoIndexCache = true

	// Budget holds one ~2.4 KiB PostgresV3 doc in memory, forcing the second
	// PostgresV3 doc onto disk, while the in-place HTTP doc always stays on disk.
	setMocks, err := db.IndexTestSetMocksWithFallbackBudget(context.Background(), set, models.BaseTime, time.Now(), nil, nil, 3000)
	require.NoError(t, err)
	all := append(append([]*models.Mock(nil), setMocks.Filtered...), setMocks.Unfiltered...)
	byName := map[string]*models.Mock{}
	for _, mk := range all {
		byName[mk.Name] = mk
	}
	require.Len(t, byName, 3)
	require.True(t, byName["http-0"].PayloadOnDisk(), "in-place HTTP mock must remain on disk")
	require.False(t, byName["pg-1"].PayloadOnDisk(), "first fallback PostgresV3 mock within budget stays in memory")
	require.True(t, byName["pg-2"].PayloadOnDisk(), "second fallback PostgresV3 mock over budget spills to disk")

	// Mixed slice resolves identically via WithPayloads.
	resolved, readBack, err := models.WithPayloads(context.Background(), []*models.Mock{byName["http-0"], byName["pg-1"], byName["pg-2"]})
	require.NoError(t, err)
	require.Equal(t, int64(2), readBack, "only on-disk mocks (http-0 and pg-2) should be read back")
	require.Equal(t, payload, resolved[0].Spec.HTTPResp.Body)
	require.Equal(t, payload, resolved[1].Spec.PostgresV3.Query.Response.Rows[0][0].Value)
	require.Equal(t, payload, resolved[2].Spec.PostgresV3.Query.Response.Rows[0][0].Value)
}
