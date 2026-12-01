package replay

import (
	"bytes"
	"context"
	"strconv"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/utils"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

func kafkaProduceMock(name, topic, dest string, reqAt time.Time) *models.Mock {
	return &models.Mock{
		Version: "api.keploy.io/v1beta1",
		Name:    name,
		Kind:    models.KAFKA,
		Spec: models.MockSpec{
			Metadata: map[string]string{
				"type":           "mocks",
				"operation":      "Produce " + topic,
				"kafka_api_name": "Produce",
				"apiKey":         "Produce",
				"destAddr":       dest,
				"lifetime":       "perTest",
			},
			GenericRequests: []models.Payload{{
				Origin: models.FromClient,
				Message: []models.OutputBinary{{
					Type: "binary",
					Data: `{"header":{"apiKey":0,"apiVersion":10},"apiKeyName":"Produce","body":{"topics":[{"topic":"` + topic + `"}]}}`,
				}},
			}},
			ReqTimestampMock: reqAt,
			ResTimestampMock: reqAt.Add(2 * time.Millisecond),
		},
		TestModeInfo: models.TestModeInfo{IsFiltered: true, Lifetime: models.LifetimePerTest},
	}
}

func kafkaCoordMock(name, apiName string, apiKey int, topic, dest string, reqAt time.Time) *models.Mock {
	return &models.Mock{
		Version: "api.keploy.io/v1beta1",
		Name:    name,
		Kind:    models.KAFKA,
		Spec: models.MockSpec{
			Metadata: map[string]string{
				"type":           "mocks",
				"operation":      apiName + " " + topic,
				"kafka_api_name": apiName,
				"apiKey":         apiName,
				"destAddr":       dest,
				"lifetime":       "perTest",
			},
			GenericRequests: []models.Payload{{
				Origin: models.FromClient,
				Message: []models.OutputBinary{{
					Type: "binary",
					Data: `{"header":{"apiKey":` + strconv.Itoa(apiKey) + `,"apiVersion":5},"apiKeyName":"` + apiName + `","body":{"topics":[{"topic":"` + topic + `"}]}}`,
				}},
			}},
			ReqTimestampMock: reqAt,
			ResTimestampMock: reqAt.Add(2 * time.Millisecond),
		},
		TestModeInfo: models.TestModeInfo{IsFiltered: true, Lifetime: models.LifetimePerTest},
	}
}

// Default mode (KEPLOY_PROVEN=0) must surface an unmade recorded outgoing call
// (e.g. Kafka Produce in kafka-ecommerce auto-replay where dataMocksConsumed == 0)
// ONCE in the OUTGOING CALL DIFFS table with EXACTLY ONE WARN line across the
// entire run (no duplicate warnUnexercisedDependencies + run-end WARN), while
// keeping the test PASSED (exit 0) for both unmapped and mapped sets.
func TestDefaultModePrintsUnmadeRecordedOutgoingCallOnce(t *testing.T) {
	for _, mapped := range []bool{false, true} {
		label := "unmapped-auto-replay"
		if mapped {
			label = "mapped-replay"
		}
		t.Run(label, func(t *testing.T) {
			provenOn(t, false)
			h := newPartialRunHarness(t, 1, 0)
			h.cases[0].Name = "post-api-v1-orders-3"
			pinWindows(h)
			h.replayer.config.Command = "./app"
			h.replayer.config.CommandType = string(utils.Native)
			h.replayer.config.Test.MaxFlakyChecks = 1

			produce := kafkaProduceMock("mock-kafka-produce-3", "order-events", "kafka:9092", attrAt(1040))
			h.mocks.filtered = []*models.Mock{produce}
			if mapped {
				h.mappings.exists = true
				h.mappings.onDisk = map[string][]models.MockEntry{
					"post-api-v1-orders-3": {{Name: "mock-kafka-produce-3", Kind: string(models.KAFKA)}},
				}
			}
			// App returns matching HTTP 201, but NEVER produces to Kafka (0 consumed mocks).
			h.replayer.hookImpl = prHooks{}

			var consoleBuf bytes.Buffer
			h.replayer.console = &consoleBuf
			core, logs := observer.New(zapcore.InfoLevel)
			h.replayer.logger = zap.New(core)

			saved := utils.ErrCode
			utils.ErrCode = 0
			t.Cleanup(func() { utils.ErrCode = saved })

			ctx, cancel := context.WithTimeout(context.Background(), prTimeout)
			defer cancel()
			_ = h.replayer.Start(ctx)

			if utils.ErrCode != 0 {
				t.Fatalf("default mode unmade outgoing call must not fail run, got exit code %d", utils.ErrCode)
			}
			out := consoleBuf.String()
			for _, want := range []string{
				"OUTGOING CALL DIFFS",
				"test-set-0 / post-api-v1-orders-3",
				"[Kafka] Produce order-events -> kafka:9092",
				"x1",
				unmadeCallFieldsText,
			} {
				if !strings.Contains(out, want) {
					t.Errorf("console output missing %q:\n%s", want, out)
				}
			}
			if n := strings.Count(out, "[Kafka] Produce order-events -> kafka:9092"); n != 1 {
				t.Errorf("unmade Kafka Produce printed %d times, want 1:\n%s", n, out)
			}
			if strings.Contains(out, "-> kafka:9092 Produce") {
				t.Errorf("unmade CALL cell must not repeat operation in Destination:\n%s", out)
			}
			var warnHits []string
			for _, e := range logs.All() {
				if e.Level < zapcore.WarnLevel {
					continue
				}
				m := e.Message
				if strings.Contains(m, "did not exercise a dependency") || strings.Contains(m, "not seen in their test window") || strings.Contains(m, "not seen against") {
					warnHits = append(warnHits, m)
				}
			}
			if len(warnHits) != 1 {
				t.Fatalf("expected exactly 1 Warn line reporting the unmade dependency (mapped=%v), got %d: %q", mapped, len(warnHits), warnHits)
			}
		})
	}
}

// Kafka consumer-group and broker coordination calls (e.g. OffsetFetch,
// OffsetCommit, Heartbeat, JoinGroup, SyncGroup, Metadata) recorded inside a
// test's window purely by timing must NEVER produce a false unmade-call row
// in either unmapped or mapped default-mode replays.
func TestKafkaCoordinationCallsNeverTriggerFalseUnmadeRow(t *testing.T) {
	for _, mapped := range []bool{false, true} {
		label := "unmapped"
		if mapped {
			label = "mapped"
		}
		t.Run(label, func(t *testing.T) {
			provenOn(t, false)
			h := newPartialRunHarness(t, 1, 0)
			h.cases[0].Name = "post-api-v1-orders-3"
			pinWindows(h)
			h.replayer.config.Command = "./app"
			h.replayer.config.CommandType = string(utils.Native)
			h.replayer.config.Test.MaxFlakyChecks = 1

			offsetFetch := kafkaCoordMock("mock-kafka-offset-fetch", "OffsetFetch", 9, "order-events", "172.19.0.2:9092", attrAt(1040))
			h.mocks.filtered = []*models.Mock{offsetFetch}
			if mapped {
				h.mappings.exists = true
				h.mappings.onDisk = map[string][]models.MockEntry{
					"post-api-v1-orders-3": {{Name: "mock-kafka-offset-fetch", Kind: string(models.KAFKA)}},
				}
			}
			h.replayer.hookImpl = prHooks{}

			var consoleBuf bytes.Buffer
			h.replayer.console = &consoleBuf
			core, logs := observer.New(zapcore.InfoLevel)
			h.replayer.logger = zap.New(core)

			saved := utils.ErrCode
			utils.ErrCode = 0
			t.Cleanup(func() { utils.ErrCode = saved })

			ctx, cancel := context.WithTimeout(context.Background(), prTimeout)
			defer cancel()
			_ = h.replayer.Start(ctx)

			if out := consoleBuf.String(); strings.Contains(out, "OUTGOING CALL DIFFS") || strings.Contains(out, "OffsetFetch") {
				t.Fatalf("Kafka OffsetFetch must not produce an unmade OUTGOING CALL DIFFS row:\n%s", out)
			}
			for _, e := range logs.All() {
				if e.Level >= zapcore.WarnLevel && strings.Contains(e.Message, "not seen in their test window") {
					t.Fatalf("unexpected unmade-call Warn for Kafka OffsetFetch: %s", e.Message)
				}
			}
		})
	}

	t.Run("json GenericRequests fallback without metadata", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			data string
			want bool
		}{
			{name: "apiKeyName Produce", data: `{"apiKeyName":"Produce","header":{"apiKey":0}}`, want: true},
			{name: "header apiKey 0 only", data: `{"header":{"apiKey":0}}`, want: true},
			{name: "apiKeyName OffsetFetch", data: `{"apiKeyName":"OffsetFetch","header":{"apiKey":9}}`, want: false},
			{name: "header apiKey 9 only", data: `{"header":{"apiKey":9}}`, want: false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				mk := &models.Mock{
					Name: "kafka-json-" + tc.name,
					Kind: models.KAFKA,
					Spec: models.MockSpec{
						GenericRequests: []models.Payload{{Message: []models.OutputBinary{{Data: tc.data}}}},
					},
				}
				if got := isKafkaProduceMock(mk); got != tc.want {
					t.Fatalf("isKafkaProduceMock(%s) = %v, want %v", tc.name, got, tc.want)
				}
			})
		}
	})
}

// A passing unmapped test that DID make its recorded call prints no unmade row,
// and an async/linger-batched Produce flushed during a later test in the same
// set is pruned at end-of-set rather than falsely reported as unmade.
func TestMadeAndAsyncConsumedCallsPrintNoUnmadeRow(t *testing.T) {
	t.Run("unmapped made call prints nothing", func(t *testing.T) {
		provenOn(t, false)
		h := newPartialRunHarness(t, 1, 0)
		h.cases[0].Name = "post-api-v1-orders-3"
		pinWindows(h)
		h.replayer.config.Command = "./app"
		h.replayer.config.CommandType = string(utils.Native)
		h.replayer.config.Test.MaxFlakyChecks = 1

		produce := kafkaProduceMock("mock-kafka-produce-3", "order-events", "kafka:9092", attrAt(1040))
		h.mocks.filtered = []*models.Mock{produce}
		h.replayer.hookImpl = prHooks{consumedFor: func() []models.MockState {
			return []models.MockState{{
				Name:             "mock-kafka-produce-3",
				Kind:             models.KAFKA,
				Usage:            models.Deleted,
				Lifetime:         models.LifetimePerTest,
				ReqTimestampMock: models.FormatMockTimestamp(attrAt(1040)),
				ResTimestampMock: models.FormatMockTimestamp(attrAt(1042)),
			}}
		}}

		var consoleBuf bytes.Buffer
		h.replayer.console = &consoleBuf
		core, _ := observer.New(zapcore.InfoLevel)
		h.replayer.logger = zap.New(core)

		saved := utils.ErrCode
		utils.ErrCode = 0
		t.Cleanup(func() { utils.ErrCode = saved })

		ctx, cancel := context.WithTimeout(context.Background(), prTimeout)
		defer cancel()
		_ = h.replayer.Start(ctx)

		if out := consoleBuf.String(); strings.Contains(out, unmadeCallFieldsText) || strings.Contains(out, "OUTGOING CALL DIFFS") {
			t.Fatalf("a made call must print no unmade row:\n%s", out)
		}
	})

	t.Run("async call consumed later in set is pruned", func(t *testing.T) {
		store := NewTestFailureStore()
		store.SetUnmadeOutgoingCalls("test-set-0", "test-1", []TestFailure{{
			TestSetID:     "test-set-0",
			TestID:        "test-1",
			FailureReason: unmadeCallReason,
			MismatchReport: &models.MockMismatchReport{
				Protocol:      "Kafka",
				ActualSummary: "Produce order-events",
				Destination:   "kafka:9092",
				ClosestMock:   "mock-kafka-async-1",
			},
		}})
		store.PruneConsumedUnmadeOutgoingCalls("test-set-0", map[string]models.MockState{
			"mock-kafka-async-1": {Name: "mock-kafka-async-1", Kind: models.KAFKA, Usage: models.Deleted},
		})
		if got := store.GetUnmadeOutgoingCalls(); len(got) != 0 {
			t.Fatalf("expected async-consumed mock to be pruned at end of set, got %+v", got)
		}
	})

	t.Run("async call consumed during a later test in set is pruned through Start", func(t *testing.T) {
		provenOn(t, false)
		h := newPartialRunHarness(t, 2, 0)
		h.cases[0].Name = "post-api-v1-orders-1"
		h.cases[1].Name = "get-api-v1-orders-2"
		pinWindows(h)
		h.replayer.config.Command = "./app"
		h.replayer.config.CommandType = string(utils.Native)
		h.replayer.config.Test.MaxFlakyChecks = 1

		asyncProduce := kafkaProduceMock("mock-kafka-async-1", "order-events", "kafka:9092", attrAt(1040))
		h.mocks.filtered = []*models.Mock{asyncProduce}
		h.mappings.exists = true
		h.mappings.onDisk = map[string][]models.MockEntry{
			"post-api-v1-orders-1": {{Name: "mock-kafka-async-1", Kind: string(models.KAFKA)}},
		}
		h.replayer.hookImpl = prHooks{consumedFor: consumedByWindow(h, map[string][]models.MockState{
			"get-api-v1-orders-2": {{Name: "mock-kafka-async-1", Kind: models.KAFKA, Usage: models.Deleted}},
		})}

		var consoleBuf bytes.Buffer
		h.replayer.console = &consoleBuf
		core, logs := observer.New(zapcore.InfoLevel)
		h.replayer.logger = zap.New(core)

		saved := utils.ErrCode
		utils.ErrCode = 0
		t.Cleanup(func() { utils.ErrCode = saved })

		ctx, cancel := context.WithTimeout(context.Background(), prTimeout)
		defer cancel()
		_ = h.replayer.Start(ctx)

		if out := consoleBuf.String(); strings.Contains(out, unmadeCallFieldsText) || strings.Contains(out, "OUTGOING CALL DIFFS") {
			t.Fatalf("async-consumed mock flushed during later test must be pruned through Start:\n%s", out)
		}
		for _, entry := range logs.FilterLevelExact(zapcore.WarnLevel).All() {
			if strings.Contains(entry.Message, "unmade") || strings.Contains(entry.Message, "unexercised") {
				t.Fatalf("unexpected WARN after async mock was pruned: %q", entry.Message)
			}
		}
	})
}

// Edge-case coverage for unmade-call reporting:
//  1. A call that WAS made with a drifted body (ClosestMock matches) is NOT
//     also printed as "not seen in this test's window".
//  2. A retry cycle that recovers clears the unmade row so nothing is printed.
//  3. Strict mode (KEPLOY_PROVEN=1) still fails the test with non-zero exit.
func TestUnmadeRecordedOutgoingCallEdgeCases(t *testing.T) {
	t.Run("drifted call with ClosestMock is not duplicated as unmade", func(t *testing.T) {
		provenOn(t, false)
		h := newPartialRunHarness(t, 1, 0)
		h.cases[0].Name = "post-api-v1-orders-3"
		pinWindows(h)
		h.replayer.config.Command = "./app"
		h.replayer.config.CommandType = string(utils.Native)
		h.replayer.config.Test.MaxFlakyChecks = 1

		produce := kafkaProduceMock("mock-kafka-produce-3", "order-events", "kafka:9092", attrAt(1040))
		h.mocks.filtered = []*models.Mock{produce}
		h.mappings.exists = true
		h.mappings.onDisk = map[string][]models.MockEntry{
			"post-api-v1-orders-3": {{Name: "mock-kafka-produce-3", Kind: string(models.KAFKA)}},
		}
		recorded := false
		h.replayer.hookImpl = prHooks{
			consumedFor: func() []models.MockState {
				if !recorded {
					recorded = true
					h.replayer.mockMismatchFailures.AddUnmatchedCallForTest(
						"test-set-0",
						"post-api-v1-orders-3",
						models.UnmatchedCall{
							Protocol:      "Kafka",
							ActualSummary: "Produce order-events",
							Destination:   "kafka:9092",
							ClosestMock:   "mock-kafka-produce-3",
							MatchPhase:    models.MatchPhaseBody,
						},
					)
				}
				return nil
			},
		}

		var consoleBuf bytes.Buffer
		h.replayer.console = &consoleBuf
		core, _ := observer.New(zapcore.InfoLevel)
		h.replayer.logger = zap.New(core)

		saved := utils.ErrCode
		utils.ErrCode = 0
		t.Cleanup(func() { utils.ErrCode = saved })

		ctx, cancel := context.WithTimeout(context.Background(), prTimeout)
		defer cancel()
		_ = h.replayer.Start(ctx)

		out := consoleBuf.String()
		if strings.Contains(out, unmadeCallFieldsText) {
			t.Fatalf("drifted call with ClosestMock must not also be printed as %q:\n%s", unmadeCallFieldsText, out)
		}
		if !strings.Contains(out, "[Kafka] Produce order-events -> kafka:9092") {
			t.Fatalf("expected drifted call row in OUTGOING CALL DIFFS table:\n%s", out)
		}
	})

	t.Run("retry recovery clears unmade row", func(t *testing.T) {
		store := NewTestFailureStore()
		store.SetUnmadeOutgoingCalls("test-set-0", "tc-1", []TestFailure{{
			TestSetID:     "test-set-0",
			TestID:        "tc-1",
			FailureReason: unmadeCallReason,
			MismatchReport: &models.MockMismatchReport{
				Protocol:      "Kafka",
				ActualSummary: "Produce order-events",
				Destination:   "kafka:9092",
				ClosestMock:   "mock-kafka-1",
			},
		}})
		store.SetUnmadeOutgoingCalls("test-set-0", "tc-1", nil)
		if got := store.GetUnmadeOutgoingCalls(); len(got) != 0 {
			t.Fatalf("expected 0 unmade rows after clean retry, got %+v", got)
		}
	})

	t.Run("strict mode KEPLOY_PROVEN=1 still fails on unmade Kafka Produce", func(t *testing.T) {
		provenOn(t, true)
		h := newPartialRunHarness(t, 1, 0)
		h.cases[0].Name = "post-api-v1-orders-3"
		pinWindows(h)
		h.replayer.config.Command = "./app"
		h.replayer.config.CommandType = string(utils.Native)
		h.replayer.config.Test.MaxFlakyChecks = 1
		produce := kafkaProduceMock("mock-kafka-produce-3", "order-events", "kafka:9092", attrAt(1040))
		h.mocks.filtered = []*models.Mock{produce}
		h.mappings.exists = true
		h.mappings.onDisk = map[string][]models.MockEntry{
			"post-api-v1-orders-3": {{Name: "mock-kafka-produce-3", Kind: string(models.KAFKA)}},
		}
		h.replayer.hookImpl = prHooks{}

		saved := utils.ErrCode
		utils.ErrCode = 0
		t.Cleanup(func() { utils.ErrCode = saved })

		ctx, cancel := context.WithTimeout(context.Background(), prTimeout)
		defer cancel()
		_ = h.replayer.Start(ctx)

		if utils.ErrCode == 0 {
			t.Fatal("strict mode (KEPLOY_PROVEN=1) must fail when recorded Kafka Produce is not made")
		}
	})
}

// Genuine pre-test-1 boot deliveries (recorded strictly before firstTestStart)
// remain in STARTUP, while test-window deliveries consumed early during boot
// (recorded at or after firstTestStart, or without a pre-test timestamp) are
// excluded from mappings.yaml's STARTUP section.
func TestWithoutMessageDeliveriesExcludesDeliveriesFromStartupMapping(t *testing.T) {
	firstStart := attrAt(1000)
	lookup := map[string]mockDisplayInfo{
		"mock-handshake":      {protocol: "Mongo", messageDelivery: false, recordedAt: attrAt(400)},
		"mock-boot-delivery":  {protocol: "HTTP", messageDelivery: true, recordedAt: attrAt(500)},
		"mock-test1-delivery": {protocol: "HTTP", messageDelivery: true, recordedAt: attrAt(1050)},
		"mock-zero-delivery":  {protocol: "HTTP", messageDelivery: true},
	}
	in := []models.MockState{
		{Name: "mock-handshake", Kind: models.Mongo, Usage: models.Updated},
		{Name: "mock-boot-delivery", Kind: models.HTTP, Usage: models.Deleted, CarryOver: true},
		{Name: "mock-test1-delivery", Kind: models.HTTP, Usage: models.Deleted, CarryOver: true},
		{Name: "mock-zero-delivery", Kind: models.HTTP, Usage: models.Deleted, CarryOver: true},
	}
	got := withoutMessageDeliveries(in, lookup, firstStart)
	if len(got) != 2 || got[0].Name != "mock-handshake" || got[1].Name != "mock-boot-delivery" {
		t.Fatalf("withoutMessageDeliveries = %+v, want [mock-handshake, mock-boot-delivery]", got)
	}
}

// A mapped passing test that misses its Produce AND a Kafka group-coordination
// call recorded in its window by timing (OffsetFetch, OffsetCommit: per-test
// mocks a mapping can hold, never test-driven) is reported ONCE: the unmade
// row and the run-end WARN, with no set-level "did not exercise a dependency"
// WARN for the same test. The coordination call is never printed.
func TestMappedUnmadeProduceWithUnexercisedCoordinationWarnsOnce(t *testing.T) {
	for _, c := range []struct {
		api string
		key int
	}{{"OffsetFetch", 9}, {"OffsetCommit", 8}} {
		t.Run(c.api, func(t *testing.T) {
			provenOn(t, false)
			h := newPartialRunHarness(t, 1, 0)
			h.cases[0].Name = "post-api-v1-orders-3"
			pinWindows(h)
			h.replayer.config.Command = "./app"
			h.replayer.config.CommandType = string(utils.Native)
			h.replayer.config.Test.MaxFlakyChecks = 1
			produce := kafkaProduceMock("mock-kafka-produce-3", "order-events", "kafka:9092", attrAt(1040))
			coord := kafkaCoordMock("mock-kafka-coord-4", c.api, c.key, "order-events", "kafka:9092", attrAt(1050))
			h.mocks.filtered = []*models.Mock{produce, coord}
			h.mappings.exists = true
			h.mappings.onDisk = map[string][]models.MockEntry{"post-api-v1-orders-3": {
				{Name: "mock-kafka-produce-3", Kind: string(models.KAFKA)},
				{Name: "mock-kafka-coord-4", Kind: string(models.KAFKA)},
			}}
			h.replayer.hookImpl = prHooks{}
			var consoleBuf bytes.Buffer
			h.replayer.console = &consoleBuf
			core, logs := observer.New(zapcore.InfoLevel)
			h.replayer.logger = zap.New(core)
			saved := utils.ErrCode
			utils.ErrCode = 0
			t.Cleanup(func() { utils.ErrCode = saved })
			ctx, cancel := context.WithTimeout(context.Background(), prTimeout)
			defer cancel()
			_ = h.replayer.Start(ctx)
			if utils.ErrCode != 0 {
				t.Fatalf("default mode must not fail the run, exit code %d", utils.ErrCode)
			}
			out := consoleBuf.String()
			if n := strings.Count(out, "[Kafka] Produce order-events -> kafka:9092"); n != 1 {
				t.Fatalf("unmade Produce printed %d times, want 1:\n%s", n, out)
			}
			if strings.Contains(out, "-> kafka:9092 Produce") {
				t.Fatalf("unmade CALL cell repeated operation in Destination:\n%s", out)
			}
			if strings.Contains(out, c.api) {
				t.Fatalf("%s coordination call printed as unmade:\n%s", c.api, out)
			}
			var warns []string
			for _, e := range logs.All() {
				if e.Level < zapcore.WarnLevel {
					continue
				}
				if strings.Contains(e.Message, "did not exercise a dependency") || strings.Contains(e.Message, "not seen in their test window") {
					warns = append(warns, e.Message)
				}
			}
			if len(warns) != 1 {
				t.Fatalf("one test's unmade Produce reported in %d WARN lines, want 1: %q", len(warns), warns)
			}
		})
	}
}

// Destination on an unmade HTTP outgoing-call row must carry only host[:port]
// (like ErrMockNotFound rows), never repeating the HTTP method and path.
func TestUnmadeHTTPDestinationUsesHostOnly(t *testing.T) {
	fullURLMock := &models.Mock{
		Version: "api.keploy.io/v1beta1",
		Name:    "mock-http-charge",
		Kind:    models.HTTP,
		Spec: models.MockSpec{
			Metadata: map[string]string{"type": "HTTP_CLIENT", "lifetime": models.MetadataLifetimePerTest},
			HTTPReq: &models.HTTPReq{
				Method: models.Method("POST"),
				URL:    "http://payments:8080/charge",
				Header: map[string]string{"Host": "payments:8080"},
			},
			HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: `{"ok":true}`},
			ReqTimestampMock: attrAt(1040),
			ResTimestampMock: attrAt(1045),
		},
	}
	pathOnlyMock := &models.Mock{
		Version: "api.keploy.io/v1beta1",
		Name:    "mock-http-charge-path",
		Kind:    models.HTTP,
		Spec: models.MockSpec{
			Metadata: map[string]string{"type": "HTTP_CLIENT", "lifetime": models.MetadataLifetimePerTest},
			HTTPReq: &models.HTTPReq{
				Method: models.Method("POST"),
				URL:    "/charge",
				Header: map[string]string{"Host": "payments:8080"},
			},
			HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: `{"ok":true}`},
			ReqTimestampMock: attrAt(1050),
			ResTimestampMock: attrAt(1055),
		},
	}
	fullURLMock.DeriveLifetime()
	pathOnlyMock.DeriveLifetime()
	lookup := map[string]mockDisplayInfo{}
	addMockDisplayInfo(lookup, []*models.Mock{fullURLMock, pathOnlyMock})

	rows := buildUnmadeOutgoingCallRows("ts-1", "test-1", []models.UnconsumedMock{
		{Name: fullURLMock.Name, Kind: string(models.HTTP)},
		{Name: pathOnlyMock.Name, Kind: string(models.HTTP)},
	}, lookup)
	if len(rows) != 2 || rows[0].MismatchReport == nil || rows[1].MismatchReport == nil {
		t.Fatalf("expected 2 unmade rows with MismatchReport, got %+v", rows)
	}
	if got := rows[0].MismatchReport.Destination; got != "payments:8080" {
		t.Fatalf("unmade full-URL HTTP Destination = %q, want %q", got, "payments:8080")
	}
	fullCall, _ := formatOutgoingCallText(rows[0].MismatchReport)
	if strings.Contains(fullCall, "-> POST ") || fullCall != "[Http] POST /{} -> payments:8080" {
		t.Fatalf("unmade full-URL HTTP CALL cell = %q, want %q (shaped path + host only)", fullCall, "[Http] POST /{} -> payments:8080")
	}
	if got := rows[1].MismatchReport.Destination; got != "payments:8080" {
		t.Fatalf("unmade path-only HTTP Destination = %q, want %q", got, "payments:8080")
	}
	pathCall, _ := formatOutgoingCallText(rows[1].MismatchReport)
	if strings.Contains(pathCall, "-> POST ") || pathCall != "[Http] POST /{} -> payments:8080" {
		t.Fatalf("unmade path-only HTTP CALL cell = %q, want %q", pathCall, "[Http] POST /{} -> payments:8080")
	}

	// Edge cases for on-disk / fallback target parsing:
	// 1. Path-only HTTP target without host must not leak "/charge" as Destination.
	if got := unmadeDestination(mockDisplayInfo{protocol: string(models.HTTP), target: "POST /charge"}); got != "" {
		t.Fatalf("path-only HTTP fallback Destination = %q, want empty", got)
	}
	// 2. Non-HTTP uppercase verb target ("SELECT * FROM orders", "GET mykey") must not leak operand as Destination.
	if got := unmadeDestination(mockDisplayInfo{protocol: string(models.MySQL), target: "SELECT * FROM orders"}); got != "" {
		t.Fatalf("MySQL fallback Destination = %q, want empty", got)
	}
	if got := unmadeDestination(mockDisplayInfo{protocol: string(models.REDIS), target: "GET mykey"}); got != "" {
		t.Fatalf("Redis fallback Destination = %q, want empty", got)
	}
	// 3. HTTP target with host+path extracts host:port only.
	if got := unmadeDestination(mockDisplayInfo{protocol: string(models.HTTP), target: "POST payments:8080/charge"}); got != "payments:8080" {
		t.Fatalf("HTTP target fallback Destination = %q, want %q", got, "payments:8080")
	}
	// 4. A target whose first word holds a colon but is not an address (an
	// HTTP mock with no method, a bare operation token) never becomes the
	// Destination: it would print the path, query or operand after "->".
	for _, info := range []mockDisplayInfo{
		{protocol: string(models.HTTP), target: "payments:8080/charge?token=secret"},
		{protocol: string(models.REDIS), target: "session:abc:secret"},
		{protocol: string(models.GENERIC), target: "user:secret@db query"},
	} {
		if got := unmadeDestination(info); got != "" {
			t.Fatalf("fallback Destination for %s target %q = %q, want empty", info.protocol, info.target, got)
		}
	}
	// 5. Unparseable, relative, or non-host HTTP fallback targets (spaces in
	// URL, relative queries, bare dotted tokens/JWTs, '=', '_', IPv6 zones,
	// invalid %-escapes) must return empty rather than junk or leaks.
	for _, target := range []string{
		"POST http://bad host/charge",
		"POST charge?token=secret",
		"POST charge.php?token=SECRET",
		"POST %zz",
		"POST token=SECRET.1/charge",
		"POST eyJhbGciOi.eyJzdWIiOi.SflKxw",
		"POST secret_key=val:8080/x",
		"POST http://[fe80::1%25SECRETZONE]:8080/x",
	} {
		if got := unmadeDestination(mockDisplayInfo{protocol: string(models.HTTP), target: target}); got != "" {
			t.Fatalf("HTTP fallback Destination for %q = %q, want empty", target, got)
		}
	}
	// 6. Malformed Host header / destAddr metadata carrying credentials, paths,
	// queries, or IPv6 zones must be rejected by mockDestinationHost.
	for _, badHost := range []string{
		"user:SECRET@payments:8080/charge?token=SECRETQ",
		"[fe80::1%SECRETZONE]:443",
		"payments:notaport",
	} {
		badMock := &models.Mock{
			Name: "mock-bad-host",
			Kind: models.HTTP,
			Spec: models.MockSpec{
				Metadata: map[string]string{"destAddr": badHost},
				HTTPReq:  &models.HTTPReq{Method: models.Method("POST"), URL: "/charge", Header: map[string]string{"Host": badHost}},
			},
		}
		if got := mockDestinationHost(badMock); got != "" {
			t.Fatalf("mockDestinationHost(%q) = %q, want empty", badHost, got)
		}
	}
}

// Unmade outgoing-call rows must shape their CALL cell in BOTH the console
// OUTGOING CALL DIFFS table and the WARN log's unmade_calls field across every
// protocol so URL userinfo, query parameters (including SQS MessageBody), SQL
// literals, MongoDB document values, Redis keys/values, DNS tenant names, and
// opaque Generic operations never leak into console output or logs.
func TestUnmadeCallCellShapesCredentialsAcrossProtocols(t *testing.T) {
	httpSecret := &models.Mock{
		Version: "api.keploy.io/v1beta1",
		Name:    "mock-http-secret",
		Kind:    models.HTTP,
		Spec: models.MockSpec{
			Metadata: map[string]string{"type": "HTTP_CLIENT", "lifetime": models.MetadataLifetimePerTest},
			HTTPReq: &models.HTTPReq{
				Method: models.Method("POST"),
				URL:    "http://user:s3cretpw@payments:8080/charge/tok_99?token=SECRETQ",
				Header: map[string]string{"Host": "payments:8080"},
			},
			HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: `{"ok":true}`},
			ReqTimestampMock: attrAt(1040),
			ResTimestampMock: attrAt(1045),
		},
	}
	sqsSecret := &models.Mock{
		Version: "api.keploy.io/v1beta1",
		Name:    "mock-sqs-secret",
		Kind:    models.HTTP,
		Spec: models.MockSpec{
			Metadata: map[string]string{"type": "HTTP_CLIENT", "lifetime": models.MetadataLifetimePerTest},
			HTTPReq: &models.HTTPReq{
				Method: models.Method("POST"),
				URL:    "http://sqs:4566/000000000000/orders-q?Action=SendMessage&MessageBody=SECRETBODY",
				Header: map[string]string{"Host": "sqs:4566"},
			},
			HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: `<SendMessageResponse/>`},
			ReqTimestampMock: attrAt(1041),
			ResTimestampMock: attrAt(1046),
		},
	}
	http2Secret := &models.Mock{
		Version: "api.keploy.io/v1beta1",
		Name:    "mock-http2-secret",
		Kind:    models.HTTP2,
		Spec: models.MockSpec{
			Metadata: map[string]string{
				"type":      "HTTP2_CLIENT",
				"lifetime":  models.MetadataLifetimePerTest,
				"operation": "POST https://h2user:h2s3cret@api.internal:8443/v1/pay?api_key=SECRETH2",
				"destAddr":  "api.internal:8443",
			},
			ReqTimestampMock: attrAt(1042),
			ResTimestampMock: attrAt(1047),
		},
	}
	grpcSecret := &models.Mock{
		Version: "api.keploy.io/v1beta1",
		Name:    "mock-grpc-secret",
		Kind:    models.GRPC_EXPORT,
		Spec: models.MockSpec{
			Metadata: map[string]string{
				"type":      "mocks",
				"lifetime":  models.MetadataLifetimePerTest,
				"operation": "/orders.v1.OrderService/CreateOrder?auth=SECRETGRPC",
				"destAddr":  "orders-grpc:9090",
			},
			GRPCReq:          &models.GrpcReq{},
			ReqTimestampMock: attrAt(1043),
			ResTimestampMock: attrAt(1048),
		},
	}
	mysqlSecret := &models.Mock{
		Version: "api.keploy.io/v1beta1",
		Name:    "mock-mysql-secret",
		Kind:    models.MySQL,
		Spec: models.MockSpec{
			Metadata: map[string]string{
				"type":      "mocks",
				"lifetime":  models.MetadataLifetimePerTest,
				"operation": "COM_QUERY SELECT * FROM users WHERE password = 'SECRETSQL' AND id = 42 params=[SECRETPARAM]",
				"destAddr":  "mysql:3306",
			},
			ReqTimestampMock: attrAt(1044),
			ResTimestampMock: attrAt(1049),
		},
	}
	pgSecret := &models.Mock{
		Version: "api.keploy.io/v1beta1",
		Name:    "mock-pg-secret",
		Kind:    models.PostgresV2,
		Spec: models.MockSpec{
			Metadata: map[string]string{
				"type":      "mocks",
				"lifetime":  models.MetadataLifetimePerTest,
				"operation": "SELECT * FROM sessions WHERE token = 'SECRETPG'",
				"destAddr":  "postgres:5432",
			},
			ReqTimestampMock: attrAt(1045),
			ResTimestampMock: attrAt(1050),
		},
	}
	mongoSecret := &models.Mock{
		Version: "api.keploy.io/v1beta1",
		Name:    "mock-mongo-secret",
		Kind:    models.Mongo,
		Spec: models.MockSpec{
			Metadata: map[string]string{
				"type":      "mocks",
				"lifetime":  models.MetadataLifetimePerTest,
				"operation": `createUser on admin.SECRETMONGO {"pwd":"SECRETMONGOPWD"}`,
				"destAddr":  "mongo:27017",
			},
			MongoRequests:    []models.MongoRequest{{}},
			ReqTimestampMock: attrAt(1046),
			ResTimestampMock: attrAt(1051),
		},
	}
	kafkaSecret := kafkaProduceMock("mock-kafka-secret", "order-events", "kafka:9092", attrAt(1047))
	kafkaSecret.Spec.Metadata["operation"] = "Produce order-events payload=SECRETKAFKA"
	kafkaCredTopic := kafkaProduceMock("mock-kafka-cred-topic", "user:s3cret@kafka/orders?token=SECRETKAFKA2", "kafka:9092", attrAt(1047))
	redisSecret := &models.Mock{
		Version: "api.keploy.io/v1beta1",
		Name:    "mock-redis-secret",
		Kind:    models.REDIS,
		Spec: models.MockSpec{
			Metadata: map[string]string{
				"type":      "mocks",
				"lifetime":  models.MetadataLifetimePerTest,
				"operation": "SET session:abc:SECRETREDIS SECRETREDISVAL",
				"destAddr":  "redis:6379",
			},
			ReqTimestampMock: attrAt(1048),
			ResTimestampMock: attrAt(1053),
		},
	}
	genericSecret := &models.Mock{
		Version: "api.keploy.io/v1beta1",
		Name:    "mock-generic-secret",
		Kind:    models.GENERIC,
		Spec: models.MockSpec{
			Metadata: map[string]string{
				"type":      "mocks",
				"lifetime":  models.MetadataLifetimePerTest,
				"operation": "user:SECRETGEN@db opaque payload",
				"destAddr":  "db:5432",
			},
			ReqTimestampMock: attrAt(1049),
			ResTimestampMock: attrAt(1054),
		},
	}
	dnsSecret := &models.Mock{
		Version: "api.keploy.io/v1beta1",
		Name:    "mock-dns-secret",
		Kind:    models.DNS,
		Spec: models.MockSpec{
			Metadata: map[string]string{
				"type":     "mocks",
				"lifetime": models.MetadataLifetimePerTest,
			},
			DNSReq:           &models.DNSReq{Name: "tenant-secretdns.internal."},
			ReqTimestampMock: attrAt(1050),
			ResTimestampMock: attrAt(1055),
		},
	}

	mocks := []*models.Mock{
		httpSecret, sqsSecret, http2Secret, grpcSecret,
		mysqlSecret, pgSecret, mongoSecret, kafkaSecret, kafkaCredTopic,
		redisSecret, genericSecret, dnsSecret,
	}
	missing := make([]models.UnconsumedMock, 0, len(mocks))
	for _, mk := range mocks {
		mk.DeriveLifetime()
		missing = append(missing, models.UnconsumedMock{Name: mk.Name, Kind: string(mk.Kind)})
	}
	lookup := map[string]mockDisplayInfo{}
	addMockDisplayInfo(lookup, mocks)
	// Force testDriven=true for kinds that lax-mode DeriveLifetime treats as
	// session-tier (PostgresV2, Generic, DNS) so this test exercises CALL-cell
	// shaping across every protocol in both KEPLOY_PROVEN modes.
	for _, name := range []string{pgSecret.Name, genericSecret.Name, dnsSecret.Name} {
		info := lookup[name]
		info.testDriven = true
		lookup[name] = info
	}

	rows := buildUnmadeOutgoingCallRows("ts-sec", "tc-sec", missing, lookup)
	if len(rows) != len(mocks) {
		t.Fatalf("expected %d shaped unmade rows, got %d", len(mocks), len(rows))
	}

	wantCallByMock := map[string]string{
		httpSecret.Name:     "[Http] POST /{}/{} -> payments:8080",
		sqsSecret.Name:      "[Http] POST /{}/{} -> sqs:4566",
		http2Secret.Name:    "[Http2] POST /{}/{} -> api.internal:8443",
		grpcSecret.Name:     "[gRPC] /orders.v1.OrderService/CreateOrder?auth={} -> orders-grpc:9090",
		mysqlSecret.Name:    "[MySQL] COM_QUERY SELECT * FROM users WHERE password = ? AND id = ? -> mysql:3306",
		pgSecret.Name:       "[PostgresV2] SELECT * FROM sessions WHERE token = ? -> postgres:5432",
		mongoSecret.Name:    "[Mongo] createUser on admin -> mongo:27017",
		kafkaSecret.Name:    "[Kafka] Produce order-events -> kafka:9092",
		kafkaCredTopic.Name: "[Kafka] Produce {} -> kafka:9092",
		redisSecret.Name:    "[Redis] SET -> redis:6379",
		genericSecret.Name:  "[Generic] mock-generic-secret -> db:5432",
		dnsSecret.Name:      "[DNS] {}.{}.",
	}
	for _, row := range rows {
		gotCall, _ := formatOutgoingCallText(row.MismatchReport)
		want := wantCallByMock[row.MismatchReport.ClosestMock]
		if gotCall != want {
			t.Errorf("unmade CALL cell for %s = %q, want %q", row.MismatchReport.ClosestMock, gotCall, want)
		}
	}
	// Verify MockSummaryFromSpec's "PostgreSQL " prefix is stripped for PostgresV2 too.
	if got := shapeUnmadeSummary(string(models.PostgresV2), "PostgreSQL SELECT * FROM t WHERE pw = 'SECRETPG2'", "mock-pg2"); got != "SELECT * FROM t WHERE pw = ?" {
		t.Errorf("shapeUnmadeSummary(PostgresV2, PostgreSQL prefix) = %q, want %q", got, "SELECT * FROM t WHERE pw = ?")
	}
	// Verify methodless HTTP mock falls back to mock name without leaking URL userinfo/query.
	if got := shapeUnmadeSummary(string(models.HTTP), "http://user:s3cretpw@payments:8080/charge?token=SECRETQ", "mock-http-nomethod"); got != "mock-http-nomethod" {
		t.Errorf("shapeUnmadeSummary(methodless HTTP) = %q, want %q", got, "mock-http-nomethod")
	}
	// Verify DNS summary with lowercase leading secret token does not leak.
	if got := shapeUnmadeSummary(string(models.DNS), "mysecret tenant.internal.", "mock-dns-bad"); got != "mock-dns-bad" {
		t.Errorf("shapeUnmadeSummary(DNS lowercase token) = %q, want %q", got, "mock-dns-bad")
	}

	// Verify LeavePayloadOnDisk (including >256B SQS URL) shapes cleanly and
	// keeps no credentials in either console table or WARN unmade_calls.
	longSQS := &models.Mock{
		Version: "api.keploy.io/v1beta1",
		Name:    "mock-sqs-ondisk",
		Kind:    models.HTTP,
		Spec: models.MockSpec{
			Metadata: map[string]string{"type": "HTTP_CLIENT", "lifetime": models.MetadataLifetimePerTest},
			HTTPReq: &models.HTTPReq{
				Method: models.Method("POST"),
				URL:    "http://user:ONDISKPW@tenant-ondisk.sqs.internal:4566/000000000000/orders-q?Action=SendMessage&MessageBody=" + strings.Repeat("ONDISKSECRET", 30),
				Header: map[string]string{"Host": "tenant-ondisk.sqs.internal:4566"},
			},
			HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: `<SendMessageResponse/>`},
			ReqTimestampMock: attrAt(1051),
			ResTimestampMock: attrAt(1056),
		},
	}
	longSQS.DeriveLifetime()
	longSQS.LeavePayloadOnDisk(noopUnmadePayloadSource{}, models.PayloadAt{Name: longSQS.Name})
	onDiskLookup := map[string]mockDisplayInfo{}
	addMockDisplayInfo(onDiskLookup, []*models.Mock{longSQS})
	onDiskRows := buildUnmadeOutgoingCallRows("ts-sec", "tc-sec", []models.UnconsumedMock{{Name: longSQS.Name, Kind: string(models.HTTP)}}, onDiskLookup)
	if len(onDiskRows) != 1 {
		t.Fatalf("expected 1 on-disk unmade row, got %d", len(onDiskRows))
	}
	rows = append(rows, onDiskRows...)

	// Render BOTH sinks: console OUTGOING CALL DIFFS table AND WARN unmade_calls.
	var tableBuf bytes.Buffer
	NewTestFailureStore().PrintOutgoingDiffTable(&tableBuf, rows)
	tableOut := tableBuf.String()
	warnJoined := strings.Join(unmadeCallDescriptions(rows), "\n")

	// Console table keeps destination hostnames whole for operator triage, while
	// WARN unmade_calls shapes DNS hostnames via models.HostShape so tenant
	// subdomains never reach structured log sinks.
	if !strings.Contains(tableOut, "tenant-ondisk.sqs.internal:4566") {
		t.Errorf("console table should preserve destination hostname for operator triage:\n%s", tableOut)
	}
	if strings.Contains(warnJoined, "tenant-ondisk") || strings.Contains(warnJoined, "payments:8080") || strings.Contains(warnJoined, "api.internal:8443") {
		t.Errorf("WARN unmade_calls must shape DNS destination hostnames via HostShape:\n%s", warnJoined)
	}
	if !strings.Contains(warnJoined, "{}.{}.{}:4566") {
		t.Errorf("WARN unmade_calls missing shaped destination host {}.{}.{}:4566:\n%s", warnJoined)
	}

	forbidden := []string{
		"s3cretpw", "user:", "SECRETQ", "tok_99",
		"MessageBody", "SECRETBODY", "000000000000",
		"h2user", "h2s3cret", "SECRETH2",
		"SECRETGRPC",
		"SECRETSQL", "SECRETPARAM",
		"SECRETPG",
		"SECRETMONGO", "SECRETMONGOPWD",
		"SECRETKAFKA", "SECRETKAFKA2",
		"SECRETREDIS", "SECRETREDISVAL", "session:abc",
		"SECRETGEN",
		"tenant-secretdns",
		"ONDISKPW", "ONDISKSECRET",
	}
	for _, secret := range forbidden {
		if strings.Contains(tableOut, secret) {
			t.Errorf("console OUTGOING CALL DIFFS table leaked %q:\n%s", secret, tableOut)
		}
		if strings.Contains(warnJoined, secret) {
			t.Errorf("WARN unmade_calls field leaked %q:\n%s", secret, warnJoined)
		}
	}
}

// A test case whose response fails (TestStatusFailed) must NOT receive an
// unmade outgoing-call row in default mode: the test already failed on its own
// response diff.
func TestFailedTestGetsNoUnmadeOutgoingCallRow(t *testing.T) {
	provenOn(t, false)
	h := newPartialRunHarness(t, 1, 0)
	h.cases[0].Name = "post-api-v1-orders-fail"
	pinWindows(h)
	h.replayer.config.Command = "./app"
	h.replayer.config.CommandType = string(utils.Native)
	h.replayer.config.Test.MaxFlakyChecks = 1
	produce := kafkaProduceMock("mock-kafka-produce-fail", "order-events", "kafka:9092", attrAt(1040))
	h.mocks.filtered = []*models.Mock{produce}
	h.mappings.exists = true
	h.mappings.onDisk = map[string][]models.MockEntry{
		"post-api-v1-orders-fail": {{Name: "mock-kafka-produce-fail", Kind: string(models.KAFKA)}},
	}
	h.replayer.hookImpl = prHooks{wrongBody: map[string]bool{"post-api-v1-orders-fail": true}}
	var consoleBuf bytes.Buffer
	h.replayer.console = &consoleBuf
	saved := utils.ErrCode
	utils.ErrCode = 0
	t.Cleanup(func() { utils.ErrCode = saved })

	ctx, cancel := context.WithTimeout(context.Background(), prTimeout)
	defer cancel()
	_ = h.replayer.Start(ctx)

	if utils.ErrCode == 0 {
		t.Fatal("expected response-mismatched test to fail the run")
	}
	if got := h.replayer.mockMismatchFailures.GetUnmadeOutgoingCalls(); len(got) != 0 {
		t.Fatalf("failed test must produce 0 unmade outgoing-call rows, got %+v", got)
	}
	if strings.Contains(consoleBuf.String(), unmadeCallFieldsText) {
		t.Fatalf("failed test must not print an unmade-call row:\n%s", consoleBuf.String())
	}
}

type noopUnmadePayloadSource struct{}

func (noopUnmadePayloadSource) LoadPayload(context.Context, models.PayloadAt) (*models.Mock, error) {
	return nil, models.ErrPayloadFileReplaced
}
func (noopUnmadePayloadSource) SetPayloadMutator(models.PayloadMutator) {}
func (noopUnmadePayloadSource) PayloadMutator() models.PayloadMutator   { return nil }
