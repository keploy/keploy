package replay

import (
	"bytes"
	"context"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mismatch"
	"go.keploy.io/server/v3/pkg/matcher"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/utils"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

func TestFailTestsWithMisses_RecordedCounterpartRule(t *testing.T) {
	// Real value diff on same recorded counterpart (non-query body field): fails.
	httpBodyValueDiff := models.UnmatchedCall{
		Protocol:      "HTTP",
		ActualSummary: "POST /orders",
		ClosestMock:   "mock-1",
		MatchPhase:    models.MatchPhaseBody,
		FieldDiffs: []models.MockFieldDiff{
			{Path: "body.amount", Kind: models.DiffKindValueChanged, Expected: "100", Actual: "200"},
		},
		Kind: models.MissInTest,
	}
	// MongoDB update on company asking for a different document (q._id, q.company_id):
	// filter asks for another entity -> no recorded counterpart -> stays PASSED.
	mongoDifferentFilterValues := models.UnmatchedCall{
		Protocol:      "MongoDB",
		ActualSummary: "update on company",
		ClosestMock:   "mock-mongo-company",
		MatchPhase:    models.MatchPhaseBody,
		FieldDiffs: []models.MockFieldDiff{
			{Path: "body.docs.msgs.0.q._id", Kind: models.DiffKindValueChanged, Expected: "6570a1b2c3d4e5f60718293a", Actual: "6570a1b2c3d4e5f60718293b"},
			{Path: "body.docs.msgs.0.q.company_id", Kind: models.DiffKindValueChanged, Expected: "comp-1", Actual: "comp-2"},
			{Path: "body.docs.msgs.0.q.selfHostedSeenAt", Kind: models.DiffKindValueChanged, Expected: "2026-12-23T01:00:00Z", Actual: "2026-12-24T01:00:00Z"},
			{Path: "body.docs.msgs.0.u.$set.selfHostedSeenAt", Kind: models.DiffKindValueChanged, Expected: "2026-12-23T01:00:00Z", Actual: "2026-12-24T01:00:00Z"},
		},
		Kind: models.MissInTest,
	}
	// Same MongoDB different-entity filter reported via sanitized Differs only (no values): stays PASSED.
	mongoDifferentFilterDiffersOnly := models.UnmatchedCall{
		Protocol:      "MongoDB",
		ActualSummary: "update on company",
		ClosestMock:   "mock-mongo-company",
		MatchPhase:    models.MatchPhaseBody,
		Differs: []string{
			"body.docs.msgs.0.q._id",
			"body.docs.msgs.0.q.company_id",
			"body.docs.msgs.0.q.selfHostedSeenAt",
			"body.docs.msgs.0.u.$set.selfHostedSeenAt",
		},
		Kind: models.MissInTest,
	}
	// MongoDB update where query part differs ONLY in a changing timestamp, while
	// update payload differs in a real value (u.$set.plan): counterpart exists -> fails.
	mongoClockFilterRealUpdateDiff := models.UnmatchedCall{
		Protocol:      "MongoDB",
		ActualSummary: "update on company",
		ClosestMock:   "mock-mongo-company",
		MatchPhase:    models.MatchPhaseBody,
		FieldDiffs: []models.MockFieldDiff{
			{Path: "body.docs.msgs.0.q.selfHostedSeenAt", Kind: models.DiffKindValueChanged, Expected: "2026-12-23T01:00:00Z", Actual: "2026-12-24T01:00:00Z"},
			{Path: "body.docs.msgs.0.u.$set.plan", Kind: models.DiffKindValueChanged, Expected: "pro", Actual: "enterprise"},
		},
		Kind: models.MissInTest,
	}
	// MongoDB filter key missing in live (structural filter difference): stays PASSED.
	mongoMissingFilterKey := models.UnmatchedCall{
		Protocol:      "MongoDB",
		ActualSummary: "find on apps",
		ClosestMock:   "mock-mongo-apps",
		MatchPhase:    models.MatchPhaseBody,
		FieldDiffs: []models.MockFieldDiff{
			{Path: "body.cmd.filter.company_id", Kind: models.DiffKindMissingInLive, Expected: "comp-1"},
		},
		Kind: models.MissInTest,
	}
	// HTTP query parameter asking for another entity (non-timestamp): stays PASSED.
	httpDifferentQueryEntity := models.UnmatchedCall{
		Protocol:      "HTTP",
		ActualSummary: "GET /accounts",
		ClosestMock:   "mock-http-acct",
		MatchPhase:    models.MatchPhaseBody,
		FieldDiffs: []models.MockFieldDiff{
			{Path: "query.company_id", Kind: models.DiffKindValueChanged, Expected: "acme", Actual: "globex"},
		},
		Kind: models.MissInTest,
	}
	// HTTP query timestamp + body real value diff: counterpart exists -> fails.
	httpClockQueryBodyDiff := models.UnmatchedCall{
		Protocol:      "HTTP",
		ActualSummary: "POST /events",
		ClosestMock:   "mock-http-events",
		MatchPhase:    models.MatchPhaseBody,
		FieldDiffs: []models.MockFieldDiff{
			{Path: "query.since", Kind: models.DiffKindValueChanged, Expected: "1766534400", Actual: "1766538000"},
			{Path: "body.status", Kind: models.DiffKindValueChanged, Expected: "open", Actual: "closed"},
		},
		Kind: models.MissInTest,
	}
	// Redis different cache key: stays PASSED.
	redisDifferentKey := models.UnmatchedCall{
		Protocol:      "Redis",
		ActualSummary: "GET session:user-2",
		ClosestMock:   "mock-redis-1",
		MatchPhase:    models.MatchPhaseBody,
		FieldDiffs: []models.MockFieldDiff{
			{Path: "key", Kind: models.DiffKindValueChanged, Expected: "session:user-1", Actual: "session:user-2"},
		},
		Kind: models.MissInTest,
	}
	// MySQL inline literal diff (body.query.literals.0 is an SQL value, not a Mongo filter): fails.
	mysqlInlineLiteralDiff := models.UnmatchedCall{
		Protocol:      "MySQL",
		ActualSummary: "INSERT INTO orders (amount) VALUES (200)",
		ClosestMock:   "mock-mysql-1",
		MatchPhase:    models.MatchPhaseBody,
		FieldDiffs: []models.MockFieldDiff{
			{Path: "body.query.literals.0", Kind: models.DiffKindValueChanged, Expected: "100", Actual: "200"},
		},
		Kind: models.MissInTest,
	}
	// Unrecorded counterparts: no mocks, another route, no_schema_candidates, out of scope.
	unrecordedNoMocks := models.UnmatchedCall{
		Protocol:      "HTTP",
		ActualSummary: "POST /telemetry",
		MatchPhase:    models.MatchPhaseNoMocks,
		Kind:          models.MissInTest,
	}
	unrecordedOtherRoute := models.UnmatchedCall{
		Protocol:              "HTTP",
		ActualSummary:         "GET /metrics",
		ClosestMock:           "mock-2",
		ClosestOnAnotherRoute: true,
		MatchPhase:            models.MatchPhaseSchema,
		Kind:                  models.MissInTest,
	}
	unrecordedNoSchema := models.UnmatchedCall{
		Protocol:      "MongoDB",
		ActualSummary: "listIndexes on audits",
		ClosestMock:   "mock-4",
		MatchPhase:    models.MatchPhaseSchema,
		Kind:          models.MissInTest,
	}
	unrecordedOutOfScope := models.UnmatchedCall{
		Protocol:         "HTTP",
		ActualSummary:    "GET /health",
		ClosestMock:      "mock-3",
		DestinationScope: models.DestinationScopeNotInComparedSet,
		MatchPhase:       models.MatchPhaseBody,
		Kind:             models.MissInTest,
	}

	cases := []struct {
		id       string
		call     models.UnmatchedCall
		wantFail bool
	}{
		{"http-body-value-diff", httpBodyValueDiff, true},
		{"mongo-different-filter-values", mongoDifferentFilterValues, false},
		{"mongo-different-filter-differs-only", mongoDifferentFilterDiffersOnly, false},
		{"mongo-clock-filter-real-update-diff", mongoClockFilterRealUpdateDiff, true},
		{"mongo-missing-filter-key", mongoMissingFilterKey, false},
		{"http-different-query-entity", httpDifferentQueryEntity, false},
		{"http-clock-query-body-diff", httpClockQueryBodyDiff, true},
		{"redis-different-key", redisDifferentKey, false},
		{"mysql-inline-literal-diff", mysqlInlineLiteralDiff, true},
		{"unrecorded-no-mocks", unrecordedNoMocks, false},
		{"unrecorded-other-route", unrecordedOtherRoute, false},
		{"unrecorded-no-schema", unrecordedNoSchema, false},
		{"unrecorded-out-of-scope", unrecordedOutOfScope, false},
		// Real mongo/v2/report.go output shape: wrapped FieldDiffs + unwrapped Differs
		// on a non-suffix date field (cutoff) with a real update regression must FAIL.
		{"mongo-wrapped-fielddiffs-unwrapped-differs-cutoff", models.UnmatchedCall{
			Protocol:      "Mongo",
			ActualSummary: "OP_MSG update companies",
			ClosestMock:   "mock-mongo-cutoff",
			MatchPhase:    models.MatchPhaseBody,
			FieldDiffs: []models.MockFieldDiff{
				{Path: "body.docs.msgs.0.q.cutoff.$date.$numberLong", Kind: models.DiffKindValueChanged, Expected: "1766538000000", Actual: "1766541600000"},
				{Path: "body.docs.msgs.0.u.$set.plan", Kind: models.DiffKindValueChanged, Expected: "pro", Actual: "free"},
			},
			Differs: []string{"body.docs.msgs.0.q.cutoff", "body.docs.msgs.0.u.$set.plan"},
			Kind:    models.MissInTest,
		}, true},
		// Mongo query operator ($lt) on timestamp with unwrapped Differs + real update must FAIL.
		{"mongo-operator-lt-date-unwrapped-differs", models.UnmatchedCall{
			Protocol:      "Mongo",
			ActualSummary: "OP_MSG update companies",
			ClosestMock:   "mock-mongo-lt",
			MatchPhase:    models.MatchPhaseBody,
			FieldDiffs: []models.MockFieldDiff{
				{Path: "body.docs.msgs.0.q.selfHostedSeenAt.$lt.$date.$numberLong", Kind: models.DiffKindValueChanged, Expected: "1766538000000", Actual: "1766541600000"},
				{Path: "body.docs.msgs.0.u.$set.status", Kind: models.DiffKindValueChanged, Expected: "active", Actual: "disabled"},
			},
			Differs: []string{"body.docs.msgs.0.q.selfHostedSeenAt.$lt", "body.docs.msgs.0.u.$set.status"},
			Kind:    models.MissInTest,
		}, true},
		// Value-free / older-agent FieldDiffs with $date.$numberLong & $timestamp.t must recognize date.
		{"mongo-sanitized-value-free-extjson-date", models.UnmatchedCall{
			Protocol:      "Mongo",
			ActualSummary: "OP_MSG update companies",
			ClosestMock:   "mock-mongo-sanitized-date",
			MatchPhase:    models.MatchPhaseBody,
			FieldDiffs: []models.MockFieldDiff{
				{Path: "body.docs.msgs.0.q.selfHostedSeenAt.$date.$numberLong", Kind: models.DiffKindValueChanged},
				{Path: "body.docs.msgs.0.q.watermark.$timestamp.t", Kind: models.DiffKindValueChanged},
				{Path: "body.docs.msgs.0.u.$set.plan", Kind: models.DiffKindValueChanged},
			},
			Kind: models.MissInTest,
		}, true},
		// Mongo write payloads named "filter" or "query" inside u.$set / documents must FAIL.
		{"mongo-write-payload-u-set-filter", models.UnmatchedCall{
			Protocol:      "Mongo",
			ActualSummary: "OP_MSG update alerts",
			ClosestMock:   "mock-mongo-u-filter",
			MatchPhase:    models.MatchPhaseBody,
			FieldDiffs: []models.MockFieldDiff{
				{Path: "body.docs.msgs.0.u.$set.filter", Kind: models.DiffKindValueChanged, Expected: "old", Actual: "new"},
			},
			Kind: models.MissInTest,
		}, true},
		{"mongo-insert-document-filter", models.UnmatchedCall{
			Protocol:      "Mongo",
			ActualSummary: "OP_MSG insert alerts",
			ClosestMock:   "mock-mongo-doc-filter",
			MatchPhase:    models.MatchPhaseBody,
			FieldDiffs: []models.MockFieldDiff{
				{Path: "body.cmd.documents.0.filter", Kind: models.DiffKindValueChanged, Expected: "a", Actual: "b"},
			},
			Kind: models.MissInTest,
		}, true},
		// Mongo aggregate pipeline $match entity diff stays a notice.
		{"mongo-aggregate-pipeline-match-entity", models.UnmatchedCall{
			Protocol:      "Mongo",
			ActualSummary: "OP_MSG aggregate companies",
			ClosestMock:   "mock-mongo-agg",
			MatchPhase:    models.MatchPhaseBody,
			FieldDiffs: []models.MockFieldDiff{
				{Path: "body.cmd.pipeline.0.$match.company_id", Kind: models.DiffKindValueChanged, Expected: "c-1", Actual: "c-2"},
			},
			Kind: models.MissInTest,
		}, false},
		// HTTP body fields named key/filter/query/q are request payloads, NOT query parts: must FAIL.
		{"http-body-key-filter-query-q", models.UnmatchedCall{
			Protocol:      "HTTP",
			ActualSummary: "POST /api/alerts",
			ClosestMock:   "mock-http-body",
			MatchPhase:    models.MatchPhaseBody,
			FieldDiffs: []models.MockFieldDiff{
				{Path: "body.key", Kind: models.DiffKindValueChanged, Expected: "feature_a", Actual: "feature_b"},
				{Path: "body.filter.severity", Kind: models.DiffKindValueChanged, Expected: "low", Actual: "high"},
				{Path: "body.query", Kind: models.DiffKindValueChanged, Expected: "mutation A", Actual: "mutation B"},
				{Path: "body.q", Kind: models.DiffKindValueChanged, Expected: "10", Actual: "20"},
			},
			Kind: models.MissInTest,
		}, true},
		// HTTP bracketed url.path[1] entity diff stays notice; variable diff fails.
		{"http-bracketed-url-path-entity", models.UnmatchedCall{
			Protocol:      "HTTP",
			ActualSummary: "GET /orders/999",
			ClosestMock:   "mock-http-path",
			MatchPhase:    models.MatchPhaseBody,
			FieldDiffs: []models.MockFieldDiff{
				{Path: "url.path[1]", Kind: models.DiffKindValueChanged, Expected: "123", Actual: "999"},
			},
			Kind: models.MissInTest,
		}, false},
		{"http-bracketed-url-path-variable", models.UnmatchedCall{
			Protocol:      "HTTP",
			ActualSummary: "GET /orders/999",
			ClosestMock:   "mock-http-path-var",
			MatchPhase:    models.MatchPhaseBody,
			FieldDiffs: []models.MockFieldDiff{
				{Path: "url.path[1]", Kind: models.DiffKindVariable, Expected: "123", Actual: "999"},
				{Path: "body.amount", Kind: models.DiffKindValueChanged, Expected: "10", Actual: "20"},
			},
			Kind: models.MissInTest,
		}, true},
		// HTTP redacted query timestamp + real body diff must FAIL.
		{"http-redacted-query-timestamp-body-diff", models.UnmatchedCall{
			Protocol:      "HTTP",
			ActualSummary: "POST /orders?updated_at=...",
			ClosestMock:   "mock-http-redacted",
			MatchPhase:    models.MatchPhaseBody,
			FieldDiffs: []models.MockFieldDiff{
				{Path: "query.updated_at", Kind: models.DiffKindValueChanged, Expected: "<redacted>", Actual: "<redacted>"},
				{Path: "body.amount", Kind: models.DiffKindValueChanged, Expected: "100", Actual: "200"},
			},
			Kind: models.MissInTest,
		}, true},
		// Time-default FieldReasons ("was learned as a time") + real update must FAIL.
		{"time-default-field-reason-real-update", models.UnmatchedCall{
			Protocol:      "Mongo",
			ActualSummary: "OP_MSG update companies",
			ClosestMock:   "mock-mongo-time-default",
			MatchPhase:    models.MatchPhaseBody,
			FieldDiffs: []models.MockFieldDiff{
				{Path: "body.docs.msgs.0.q.windowCursor", Kind: models.DiffKindValueChanged, Expected: "2026-10-05", Actual: "2026-12-24"},
				{Path: "body.docs.msgs.0.u.$set.count", Kind: models.DiffKindValueChanged, Expected: "1", Actual: "2"},
			},
			FieldReasons: []models.FieldReason{
				{Field: "body.docs.msgs.0.q.windowCursor", Why: "body.docs.msgs.0.q.windowCursor was learned as a time written as date"},
			},
			Kind: models.MissInTest,
		}, true},
		// Non-date JSON object with epoch-shaped value is NOT a timestamp: entity diff stays notice.
		{"non-date-json-object-entity-diff", models.UnmatchedCall{
			Protocol:      "Mongo",
			ActualSummary: "OP_MSG find companies",
			ClosestMock:   "mock-mongo-json-obj",
			MatchPhase:    models.MatchPhaseBody,
			FieldDiffs: []models.MockFieldDiff{
				{Path: "body.cmd.filter.ref", Kind: models.DiffKindValueChanged, Expected: `{"company_id":"1766538000"}`, Actual: `{"company_id":"1766541600"}`},
			},
			Kind: models.MissInTest,
		}, false},
		// Real matcher.JSONFieldDiffs [] array shapes for Mongo aggregate/$match, updates[].q, deletes[].q.
		{"mongo-real-jsonfielddiffs-pipeline-match-entity", models.UnmatchedCall{
			Protocol:      "MongoDB",
			ActualSummary: "OP_MSG aggregate companies",
			ClosestMock:   "mock-mongo-agg-real",
			MatchPhase:    models.MatchPhaseBody,
			FieldDiffs: matcher.JSONFieldDiffs(
				`{"cmd":{"pipeline":[{"$match":{"company_id":"c-1"}}]}}`,
				`{"cmd":{"pipeline":[{"$match":{"company_id":"c-2"}}]}}`,
				nil, "body.", 64,
			),
			Kind: models.MissInTest,
		}, false},
		{"mongo-real-jsonfielddiffs-updates-q-entity", models.UnmatchedCall{
			Protocol:      "MongoDB",
			ActualSummary: "OP_MSG update companies",
			ClosestMock:   "mock-mongo-upd-real",
			MatchPhase:    models.MatchPhaseBody,
			FieldDiffs: matcher.JSONFieldDiffs(
				`{"cmd":{"updates":[{"q":{"_id":"id-1"},"u":{"$set":{"plan":"pro"}}}]}}`,
				`{"cmd":{"updates":[{"q":{"_id":"id-2"},"u":{"$set":{"plan":"pro"}}}]}}`,
				nil, "body.", 64,
			),
			Kind: models.MissInTest,
		}, false},
		{"mongo-real-jsonfielddiffs-deletes-q-entity", models.UnmatchedCall{
			Protocol:      "MongoDB",
			ActualSummary: "OP_MSG delete companies",
			ClosestMock:   "mock-mongo-del-real",
			MatchPhase:    models.MatchPhaseBody,
			FieldDiffs: matcher.JSONFieldDiffs(
				`{"cmd":{"deletes":[{"q":{"company_id":"c-1"}}]}}`,
				`{"cmd":{"deletes":[{"q":{"company_id":"c-2"}}]}}`,
				nil, "body.", 64,
			),
			Kind: models.MissInTest,
		}, false},
		// Multi-frame MongoDB batch under body.frames.<idx>.*.
		{"mongo-multiframe-filter-entity", models.UnmatchedCall{
			Protocol:      "MongoDB",
			ActualSummary: "OP_MSG find companies",
			ClosestMock:   "mock-mongo-frame",
			MatchPhase:    models.MatchPhaseBody,
			FieldDiffs: []models.MockFieldDiff{
				{Path: "body.frames.0.cmd.filter.company_id", Kind: models.DiffKindValueChanged, Expected: "c-1", Actual: "c-2"},
			},
			Kind: models.MissInTest,
		}, false},
		// Canonical mismatch.ValueRedacted "(redacted)" and typed "string: (redacted)" on query timestamp must FAIL when body differs.
		{"http-canonical-value-redacted-query-timestamp-body-diff", models.UnmatchedCall{
			Protocol:      "HTTP",
			ActualSummary: "POST /orders?updated_at=...",
			ClosestMock:   "mock-http-redacted-canonical",
			MatchPhase:    models.MatchPhaseBody,
			FieldDiffs: []models.MockFieldDiff{
				{Path: "query.updated_at", Kind: models.DiffKindValueChanged, Expected: mismatch.ValueRedacted, Actual: mismatch.ValueRedacted},
				{Path: "query.seen_at", Kind: models.DiffKindTypeChanged, Expected: "string: " + mismatch.ValueRedacted, Actual: "number: " + mismatch.ValueRedacted},
				{Path: "body.amount", Kind: models.DiffKindValueChanged, Expected: "100", Actual: "200"},
			},
			Kind: models.MissInTest,
		}, true},
		// Real models.FieldShape-shaped FieldReasons.Field (body.docs.msgs.{}.q.windowCursor) must match FieldDiffs path.
		{"mongo-shaped-field-reason-real-update", models.UnmatchedCall{
			Protocol:      "Mongo",
			ActualSummary: "OP_MSG update companies",
			ClosestMock:   "mock-mongo-shaped-reason",
			MatchPhase:    models.MatchPhaseBody,
			FieldDiffs: []models.MockFieldDiff{
				{Path: "body.docs.msgs.0.q.windowCursor", Kind: models.DiffKindValueChanged, Expected: "2026-10-05", Actual: "2026-12-24"},
				{Path: "body.docs.msgs.0.u.$set.count", Kind: models.DiffKindValueChanged, Expected: "1", Actual: "2"},
			},
			FieldReasons: []models.FieldReason{
				{Field: models.FieldShape("body.docs.msgs.0.q.windowCursor"), Why: "body.docs.msgs.{}.q.windowCursor was learned as a time written as date"},
			},
			Kind: models.MissInTest,
		}, true},
		// Real HTTP shaped Differs ("query.{}") alongside FieldDiffs timestamp ("query.ts_1") must FAIL when body differs.
		{"http-shaped-differs-query-hole-with-body-diff", models.UnmatchedCall{
			Protocol:      "HTTP",
			ActualSummary: "POST /events?ts_1=1766538000",
			ClosestMock:   "mock-http-shaped-differs",
			MatchPhase:    models.MatchPhaseBody,
			FieldDiffs: []models.MockFieldDiff{
				{Path: "query.ts_1", Kind: models.DiffKindValueChanged, Expected: "1766534400", Actual: "1766538000"},
				{Path: "body.amount", Kind: models.DiffKindValueChanged, Expected: "100", Actual: "200"},
			},
			Differs: []string{models.FieldShape("query.ts_1"), "body.amount"},
			Kind:    models.MissInTest,
		}, true},
		// DiffKindTypeChanged typed timestamp values + BSON $timestamp literal recognized as timestamps.
		{"mongo-typed-timestamp-and-bson-timestamp-real-update", models.UnmatchedCall{
			Protocol:      "Mongo",
			ActualSummary: "OP_MSG update companies",
			ClosestMock:   "mock-mongo-typed-ts",
			MatchPhase:    models.MatchPhaseBody,
			FieldDiffs: []models.MockFieldDiff{
				{Path: "body.cmd.filter.ts", Kind: models.DiffKindTypeChanged, Expected: "string: 2026-12-23T01:00:00Z", Actual: "number: 1766538000"},
				{Path: "body.cmd.filter.wm", Kind: models.DiffKindValueChanged, Expected: `{"$timestamp":{"t":1766538000,"i":1}}`, Actual: `{"$timestamp":{"t":1766541600,"i":1}}`},
				{Path: "body.cmd.update.$set.plan", Kind: models.DiffKindValueChanged, Expected: "pro", Actual: "free"},
			},
			Kind: models.MissInTest,
		}, true},
		// Real mongo/v2 clockField / clockDiffer emits [] brackets (body.docs.msgs[].q.windowCursor,
		// body.frames[].cmd.filter.windowCursor, body.docs.msgs[].q.windowCursor.{}) while JSONFieldDiffs
		// emits .0. dot indices: diffPathKeys must bridge both so real write regressions FAIL.
		{"mongo-real-clockfield-bracket-docs-msgs-and-differs", models.UnmatchedCall{
			Protocol:      "MongoDB",
			ActualSummary: "update on companies",
			ClosestMock:   "mock-mongo-clockfield-real",
			MatchPhase:    models.MatchPhaseBody,
			FieldDiffs: []models.MockFieldDiff{
				{Path: "body.docs.msgs.0.q.windowCursor", Kind: models.DiffKindValueChanged, Expected: "2026-10-05", Actual: "2026-12-24"},
				{Path: "body.docs.msgs.0.q.cutoff.$date.$numberLong", Kind: models.DiffKindValueChanged, Expected: "1766538000000", Actual: "1766541600000"},
				{Path: "body.docs.msgs.0.q.seenAt.$lt.$date.$numberLong", Kind: models.DiffKindValueChanged, Expected: "1766538000000", Actual: "1766541600000"},
				{Path: "body.docs.msgs.0.u.$set.count", Kind: models.DiffKindValueChanged, Expected: "1", Actual: "2"},
			},
			Differs: []string{"body.docs.msgs[].q.windowCursor", "body.docs.msgs[].q.cutoff", "body.docs.msgs[].q.seenAt.$lt", "body.docs.msgs[].u.$set.count"},
			FieldReasons: []models.FieldReason{
				{Field: "body.docs.msgs[].q.windowCursor", Why: "body.docs.msgs[].q.windowCursor was learned as a time written as date"},
				{Field: "body.docs.msgs[].q.seenAt.{}", Why: "body.docs.msgs[].q.seenAt.{} was learned as a read of the application's clock"},
			},
			Kind: models.MissInTest,
		}, true},
		{"mongo-real-clockfield-bracket-frames-batch", models.UnmatchedCall{
			Protocol:      "MongoDB",
			ActualSummary: "update on companies",
			ClosestMock:   "mock-mongo-frames-clock",
			MatchPhase:    models.MatchPhaseBody,
			FieldDiffs: []models.MockFieldDiff{
				{Path: "body.frames.0.cmd.filter.windowCursor", Kind: models.DiffKindValueChanged, Expected: "2026-10-05", Actual: "2026-12-24"},
				{Path: "body.frames.0.cmd.update.$set.plan", Kind: models.DiffKindValueChanged, Expected: "pro", Actual: "free"},
			},
			FieldReasons: []models.FieldReason{
				{Field: "body.frames[].cmd.filter.windowCursor", Why: "body.frames[].cmd.filter.windowCursor was learned as a time written as date"},
			},
			Kind: models.MissInTest,
		}, true},
		// Real MatchPhaseVariable refusals in MongoDB filters and HTTP query params (no DiffKindVariable / VariablePlaces) must FAIL.
		{"mongo-match-phase-variable-filter-fails", models.UnmatchedCall{
			Protocol:      "MongoDB",
			ActualSummary: "find on apps",
			ClosestMock:   "mock-mongo-var-filter",
			MatchPhase:    models.MatchPhaseVariable,
			FieldDiffs: []models.MockFieldDiff{
				{Path: "body.cmd.filter.appId", Kind: models.DiffKindValueChanged, Expected: "app-1", Actual: "app-2"},
			},
			Kind: models.MissInTest,
		}, true},
		{"http-match-phase-variable-query-fails", models.UnmatchedCall{
			Protocol:      "HTTP",
			ActualSummary: "GET /orders?tenant=other",
			ClosestMock:   "mock-http-var-query",
			MatchPhase:    models.MatchPhaseVariable,
			FieldDiffs: []models.MockFieldDiff{
				{Path: "query.tenant", Kind: models.DiffKindValueChanged, Expected: "acme", Actual: "other"},
			},
			Kind: models.MissInTest,
		}, true},
		// Real MongoDB multi-sequence OP_MSG bulkWrite paths: body.seqs.<identifier>.msgs.<idx>.{filter,q}.*
		{"mongo-seqs-ops-filter-entity-stays-notice", models.UnmatchedCall{
			Protocol:      "MongoDB",
			ActualSummary: "bulkWrite on companies",
			ClosestMock:   "mock-mongo-seqs-ops",
			MatchPhase:    models.MatchPhaseBody,
			FieldDiffs: []models.MockFieldDiff{
				{Path: "body.seqs.ops.msgs.0.filter.company_id", Kind: models.DiffKindValueChanged, Expected: "c-1", Actual: "c-2"},
			},
			Kind: models.MissInTest,
		}, false},
		{"mongo-seqs-updates-q-entity-stays-notice", models.UnmatchedCall{
			Protocol:      "MongoDB",
			ActualSummary: "update on companies",
			ClosestMock:   "mock-mongo-seqs-upd",
			MatchPhase:    models.MatchPhaseBody,
			FieldDiffs: []models.MockFieldDiff{
				{Path: "body.seqs.updates.msgs.0.q._id", Kind: models.DiffKindValueChanged, Expected: "id-1", Actual: "id-2"},
			},
			Kind: models.MissInTest,
		}, false},
		{"mongo-seqs-updates-payload-filter-fails", models.UnmatchedCall{
			Protocol:      "MongoDB",
			ActualSummary: "update on alerts",
			ClosestMock:   "mock-mongo-seqs-upd-u",
			MatchPhase:    models.MatchPhaseBody,
			FieldDiffs: []models.MockFieldDiff{
				{Path: "body.seqs.updates.msgs.0.u.$set.filter", Kind: models.DiffKindValueChanged, Expected: "a", Actual: "b"},
			},
			Kind: models.MissInTest,
		}, true},
		// Real MongoDB OP_MSG Type 1 insert document fields named "filter" or "q" under body.docs.msgs.0.* must FAIL.
		{"mongo-opmsg-insert-docs-msgs-filter-and-q-fail", models.UnmatchedCall{
			Protocol:      "MongoDB",
			Command:       "insert",
			ActualSummary: "insert on alerts",
			ClosestMock:   "mock-mongo-insert-opmsg",
			MatchPhase:    models.MatchPhaseBody,
			FieldDiffs: []models.MockFieldDiff{
				{Path: "body.docs.msgs.0.filter", Kind: models.DiffKindValueChanged, Expected: "cpu > 50", Actual: "cpu > 90"},
				{Path: "body.docs.msgs.0.q", Kind: models.DiffKindValueChanged, Expected: "old", Actual: "new"},
			},
			Kind: models.MissInTest,
		}, true},
		// Unclear classes stay notices (no red) per smaller counterpart rule:
		// NotOwned, Concurrent (several), MissExtraCall, Repeat, MissOutsideTest,
		// MatchPhaseExhausted, MatchPhaseProtoError, empty FieldDiffs+Differs.
		{"not-owned-another-test-stays-notice", models.UnmatchedCall{
			Protocol:      "HTTP",
			ActualSummary: "POST /orders",
			ClosestMock:   "mock-other-test",
			NotOwned:      true,
			MatchPhase:    models.MatchPhaseBody,
			Kind:          models.MissInTest,
		}, false},
		{"concurrent-several-counterparts-stays-notice", models.UnmatchedCall{
			Protocol:      "HTTP",
			ActualSummary: "POST /orders",
			ClosestMock:   "mock-shared",
			Concurrent:    &models.ConcurrentNote{With: []string{"test-2"}},
			MatchPhase:    models.MatchPhaseBody,
			FieldDiffs:    []models.MockFieldDiff{{Path: "body.amount", Kind: models.DiffKindValueChanged, Expected: "1", Actual: "2"}},
			Kind:          models.MissInTest,
		}, false},
		{"extra-call-stays-notice", models.UnmatchedCall{
			Protocol:      "Postgres",
			ActualSummary: "SELECT 1",
			ClosestMock:   "mock-pg-1",
			MatchPhase:    models.MatchPhaseBody,
			Kind:          models.MissExtraCall,
		}, false},
		{"repeat-call-stays-notice", models.UnmatchedCall{
			Protocol:      "HTTP",
			ActualSummary: "GET /items",
			ClosestMock:   "mock-http-1",
			Repeat:        &models.RepeatNote{Mock: "mock-http-1"},
			MatchPhase:    models.MatchPhaseBody,
			FieldDiffs:    []models.MockFieldDiff{{Path: "body.x", Kind: models.DiffKindValueChanged, Expected: "1", Actual: "2"}},
			Kind:          models.MissInTest,
		}, false},
		{"outside-test-miss-stays-notice", models.UnmatchedCall{
			Protocol:      "HTTP",
			ActualSummary: "POST /poll",
			ClosestMock:   "mock-poll-1",
			MatchPhase:    models.MatchPhaseBody,
			FieldDiffs:    []models.MockFieldDiff{{Path: "body.x", Kind: models.DiffKindValueChanged, Expected: "1", Actual: "2"}},
			Kind:          models.MissOutsideTest,
		}, false},
		{"exhausted-empty-diffs-stays-notice", models.UnmatchedCall{
			Protocol:      "HTTP",
			ActualSummary: "GET /items",
			ClosestMock:   "mock-http-1",
			MatchPhase:    models.MatchPhaseExhausted,
			Kind:          models.MissInTest,
		}, false},
		{"proto-error-stays-notice", models.UnmatchedCall{
			Protocol:      "MongoDB",
			ActualSummary: "hello",
			ClosestMock:   "mock-mongo-hb",
			MatchPhase:    models.MatchPhaseProtoError,
			Kind:          models.MissInTest,
		}, false},
		{"empty-diffs-body-phase-stays-notice", models.UnmatchedCall{
			Protocol:      "HTTP",
			ActualSummary: "POST /orders",
			ClosestMock:   "mock-1",
			MatchPhase:    models.MatchPhaseBody,
			Kind:          models.MissInTest,
		}, false},
		// VariablePlaces path handling: matching url.path[1] (both FieldDiffs and sanitized Differs) fails on body diff;
		// unrelated entity segment diff when only url.path[3] is variable stays notice.
		{"http-path-varplace-sanitized-differs-with-body-diff-fails", models.UnmatchedCall{
			Protocol:       "HTTP",
			ActualSummary:  "POST /orders/999",
			ClosestMock:    "mock-http-var-path",
			MatchPhase:     models.MatchPhaseStrict,
			VariablePlaces: []string{"url.path[1]"},
			Differs:        []string{"path", "body.amount"},
			Kind:           models.MissInTest,
		}, true},
		{"http-path-varplace-matching-segment-index-fails", models.UnmatchedCall{
			Protocol:       "HTTP",
			ActualSummary:  "POST /orders/999",
			ClosestMock:    "mock-http-var-path-2",
			MatchPhase:     models.MatchPhaseBody,
			VariablePlaces: []string{"url.path[1]"},
			FieldDiffs: []models.MockFieldDiff{
				{Path: "path", Kind: models.DiffKindValueChanged, Expected: "/orders/123", Actual: "/orders/999"},
				{Path: "body.amount", Kind: models.DiffKindValueChanged, Expected: "100", Actual: "200"},
			},
			Kind: models.MissInTest,
		}, true},
		{"http-path-varplace-non-variable-entity-segment-stays-notice", models.UnmatchedCall{
			Protocol:       "HTTP",
			ActualSummary:  "GET /orgs/globex/orders/999",
			ClosestMock:    "mock-http-var-path-3",
			MatchPhase:     models.MatchPhaseBody,
			VariablePlaces: []string{"url.path[3]"},
			FieldDiffs: []models.MockFieldDiff{
				{Path: "path", Kind: models.DiffKindValueChanged, Expected: "/orgs/acme/orders/123", Actual: "/orgs/globex/orders/999"},
				{Path: "body.amount", Kind: models.DiffKindValueChanged, Expected: "100", Actual: "200"},
			},
			Kind: models.MissInTest,
		}, false},
		// Shaped "{}" clock reason (query.{}) must NOT collide with a concrete sibling entity key (query.org_1: acme -> globex).
		{"http-shaped-clock-reason-does-not-collide-with-sibling-entity-key", models.UnmatchedCall{
			Protocol:      "HTTP",
			ActualSummary: "GET /events?ts_1=2026-12-24&org_1=globex",
			ClosestMock:   "mock-http-collision",
			MatchPhase:    models.MatchPhaseBody,
			FieldDiffs: []models.MockFieldDiff{
				{Path: "query.ts_1", Kind: models.DiffKindValueChanged, Expected: "2026-10-05", Actual: "2026-12-24"},
				{Path: "query.org_1", Kind: models.DiffKindValueChanged, Expected: "acme", Actual: "globex"},
			},
			FieldReasons: []models.FieldReason{
				{Field: "query.{}", Why: "query.{} was learned as a time written as date"},
			},
			Kind: models.MissInTest,
		}, false},
		// Non-core protocols (Pulsar, Generic) with body.key / body.query must FAIL on payload diffs.
		{"pulsar-body-key-query-payload-diff-fails", models.UnmatchedCall{
			Protocol:      "Pulsar",
			ActualSummary: "SEND topic-orders",
			ClosestMock:   "mock-pulsar-1",
			MatchPhase:    models.MatchPhaseBody,
			FieldDiffs: []models.MockFieldDiff{
				{Path: "body.key", Kind: models.DiffKindValueChanged, Expected: "k1", Actual: "k2"},
				{Path: "body.query", Kind: models.DiffKindValueChanged, Expected: "q1", Actual: "q2"},
			},
			Kind: models.MissInTest,
		}, true},
		// Multi-mock pool (CandidateCount > 1 reflects total pool size, not
		// same-route ambiguity): genuine value diff and MatchPhaseVariable MUST still fail.
		{"multi-mock-pool-body-value-diff-still-fails", models.UnmatchedCall{
			Protocol:       "HTTP",
			ActualSummary:  "POST /events",
			ClosestMock:    "mock-event-1",
			CandidateCount: 5,
			MatchPhase:     models.MatchPhaseBody,
			FieldDiffs:     []models.MockFieldDiff{{Path: "body.amount", Kind: models.DiffKindValueChanged, Expected: "1", Actual: "2"}},
			Kind:           models.MissInTest,
		}, true},
		{"multi-mock-pool-variable-phase-still-fails", models.UnmatchedCall{
			Protocol:       "HTTP",
			ActualSummary:  "POST /orders/bad-id",
			ClosestMock:    "mock-order-1",
			CandidateCount: 5,
			MatchPhase:     models.MatchPhaseVariable,
			Kind:           models.MissInTest,
		}, true},
		// Body-only DiffKindVariable / VariablePlaces mismatch in MatchPhaseBody -> fails.
		{"body-only-variable-mismatch-fails", models.UnmatchedCall{
			Protocol:       "HTTP",
			ActualSummary:  "POST /orders",
			ClosestMock:    "mock-order-1",
			MatchPhase:     models.MatchPhaseBody,
			VariablePlaces: []string{"body.orderId"},
			FieldDiffs: []models.MockFieldDiff{
				{Path: "body.orderId", Kind: models.DiffKindVariable, Expected: "ord-1", Actual: "ord-wrong"},
			},
			Kind: models.MissInTest,
		}, true},
		// SQL INSERT ... SELECT write statement literal diff (both plain and MySQL
		// wire-prefixed COM_QUERY / COM_STMT_EXECUTE) -> fails.
		{"sql-insert-select-literal-diff-fails", models.UnmatchedCall{
			Protocol:      "MySQL",
			ActualSummary: "INSERT INTO orders (amount) SELECT 200",
			ClosestMock:   "mock-mysql-ins-sel",
			MatchPhase:    models.MatchPhaseBody,
			FieldDiffs: []models.MockFieldDiff{
				{Path: "body.query.literals.0", Kind: models.DiffKindValueChanged, Expected: "100", Actual: "200"},
			},
			Kind: models.MissInTest,
		}, true},
		{"mysql-com-query-insert-select-literal-diff-fails", models.UnmatchedCall{
			Protocol:      "MySQL",
			ActualSummary: "COM_QUERY INSERT INTO orders (amount) SELECT 200",
			ClosestMock:   "mock-mysql-com-ins-sel",
			MatchPhase:    models.MatchPhaseBody,
			FieldDiffs: []models.MockFieldDiff{
				{Path: "body.query.literals.0", Kind: models.DiffKindValueChanged, Expected: "100", Actual: "200"},
			},
			Kind: models.MissInTest,
		}, true},
		// Real MySQL multiline SELECT with COM_QUERY prefix -> read query, stays notice.
		{"mysql-com-query-multiline-select-literal-diff-stays-notice", models.UnmatchedCall{
			Protocol:      "MySQL",
			ActualSummary: "COM_QUERY SELECT\n  id\nFROM orders WHERE company_id = 'globex'",
			ClosestMock:   "mock-mysql-multiline-select",
			MatchPhase:    models.MatchPhaseBody,
			FieldDiffs: []models.MockFieldDiff{
				{Path: "body.query.literals.0", Kind: models.DiffKindValueChanged, Expected: "acme", Actual: "globex"},
			},
			Kind: models.MissInTest,
		}, false},
		// Redis SET write value diff at args.1 -> fails (unlike HGET args.1 selector).
		{"redis-set-args1-value-diff-fails", models.UnmatchedCall{
			Protocol:      "Redis",
			ActualSummary: "SET order:1 200",
			ClosestMock:   "mock-redis-set",
			MatchPhase:    models.MatchPhaseBody,
			FieldDiffs: []models.MockFieldDiff{
				{Path: "args.1", Kind: models.DiffKindValueChanged, Expected: "100", Actual: "200"},
			},
			Kind: models.MissInTest,
		}, true},
		// Pure query/filter timestamp drift with zero non-changing payload diffs -> stays notice.
		{"http-pure-query-timestamp-drift-stays-notice", models.UnmatchedCall{
			Protocol:      "HTTP",
			ActualSummary: "GET /events",
			ClosestMock:   "mock-http-events",
			MatchPhase:    models.MatchPhaseBody,
			FieldDiffs: []models.MockFieldDiff{
				{Path: "query.since", Kind: models.DiffKindValueChanged, Expected: "2026-12-23T01:00:00Z", Actual: "2026-12-24T01:00:00Z"},
			},
			Kind: models.MissInTest,
		}, false},
		{"mongo-pure-filter-clock-drift-stays-notice", models.UnmatchedCall{
			Protocol:      "MongoDB",
			ActualSummary: "find on company",
			ClosestMock:   "mock-mongo-company",
			MatchPhase:    models.MatchPhaseBody,
			FieldDiffs: []models.MockFieldDiff{
				{Path: "body.cmd.filter.selfHostedSeenAt.$lt", Kind: models.DiffKindValueChanged, Expected: "2026-12-23T01:00:00Z", Actual: "2026-12-24T01:00:00Z"},
			},
			Kind: models.MissInTest,
		}, false},
		// SQL read query WHERE param diff and different SQL template -> stays notice.
		{"sql-select-where-param-diff-stays-notice", models.UnmatchedCall{
			Protocol:      "MySQL",
			ActualSummary: "SELECT * FROM users WHERE id = ?",
			ClosestMock:   "mock-mysql-select",
			MatchPhase:    models.MatchPhaseBody,
			FieldDiffs: []models.MockFieldDiff{
				{Path: "body.params.0", Kind: models.DiffKindValueChanged, Expected: "123", Actual: "999"},
			},
			Kind: models.MissInTest,
		}, false},
		{"sql-different-template-stays-notice", models.UnmatchedCall{
			Protocol:      "PostgreSQL",
			ActualSummary: "INSERT INTO invoices VALUES (?)",
			ClosestMock:   "mock-pg-users",
			MatchPhase:    models.MatchPhaseBody,
			FieldDiffs: []models.MockFieldDiff{
				{Path: "body.query.template", Kind: models.DiffKindValueChanged, Expected: "INSERT INTO users VALUES ($1)", Actual: "INSERT INTO invoices VALUES ($1)"},
			},
			Kind: models.MissInTest,
		}, false},
		// HTTP header-only diff -> stays notice.
		{"http-header-only-diff-stays-notice", models.UnmatchedCall{
			Protocol:      "HTTP",
			ActualSummary: "GET /profile",
			ClosestMock:   "mock-http-profile",
			MatchPhase:    models.MatchPhaseBody,
			FieldDiffs: []models.MockFieldDiff{
				{Path: "header.X-Correlation-Id", Kind: models.DiffKindValueChanged, Expected: "corr-1", Actual: "corr-2"},
			},
			Kind: models.MissInTest,
		}, false},
		// HTTP changing query timestamp + varying request header with zero body diffs -> stays notice.
		{"http-changing-query-ts-plus-header-diff-stays-notice", models.UnmatchedCall{
			Protocol:      "HTTP",
			ActualSummary: "GET /events?since=2026-12-24T01:00:00Z",
			ClosestMock:   "mock-http-events-hdr",
			MatchPhase:    models.MatchPhaseBody,
			FieldDiffs: []models.MockFieldDiff{
				{Path: "query.since", Kind: models.DiffKindValueChanged, Expected: "2026-12-23T01:00:00Z", Actual: "2026-12-24T01:00:00Z"},
				{Path: "header.X-Request-Id", Kind: models.DiffKindValueChanged, Expected: "req-1", Actual: "req-2"},
			},
			Kind: models.MissInTest,
		}, false},
		// Opaque pagination cursor ?after=<cursor> redacted/Differs -> stays notice (not misclassified as time).
		{"http-cursor-after-pagination-stays-notice", models.UnmatchedCall{
			Protocol:      "HTTP",
			ActualSummary: "GET /items",
			ClosestMock:   "mock-http-items",
			MatchPhase:    models.MatchPhaseBody,
			FieldDiffs: []models.MockFieldDiff{
				{Path: "query.after", Kind: models.DiffKindValueChanged, Expected: mismatch.ValueRedacted, Actual: mismatch.ValueRedacted},
				{Path: "body.limit", Kind: models.DiffKindValueChanged, Expected: "10", Actual: "20"},
			},
			Kind: models.MissInTest,
		}, false},
		// MongoDB different collection (find or insert) or different $db -> stays notice.
		{"mongo-different-collection-find-stays-notice", models.UnmatchedCall{
			Protocol:      "MongoDB",
			ActualSummary: "find on invoices",
			ClosestMock:   "mock-mongo-users",
			MatchPhase:    models.MatchPhaseBody,
			FieldDiffs: []models.MockFieldDiff{
				{Path: "body.cmd.find", Kind: models.DiffKindValueChanged, Expected: "users", Actual: "invoices"},
			},
			Kind: models.MissInTest,
		}, false},
		{"mongo-different-collection-insert-stays-notice", models.UnmatchedCall{
			Protocol:      "MongoDB",
			Command:       "insert",
			ActualSummary: "insert on audit_logs",
			ClosestMock:   "mock-mongo-orders",
			MatchPhase:    models.MatchPhaseBody,
			FieldDiffs: []models.MockFieldDiff{
				{Path: "body.cmd.insert", Kind: models.DiffKindValueChanged, Expected: "orders", Actual: "audit_logs"},
				{Path: "body.docs.msgs.0.amount", Kind: models.DiffKindValueChanged, Expected: "10", Actual: "20"},
			},
			Kind: models.MissInTest,
		}, false},
		// Redis multi-arg HGET field diff (args.1) -> stays notice.
		{"redis-hget-args1-stays-notice", models.UnmatchedCall{
			Protocol:      "Redis",
			ActualSummary: "HGET user_sessions session_2",
			ClosestMock:   "mock-redis-hget",
			MatchPhase:    models.MatchPhaseBody,
			FieldDiffs: []models.MockFieldDiff{
				{Path: "args.1", Kind: models.DiffKindValueChanged, Expected: "session_1", Actual: "session_2"},
			},
			Kind: models.MissInTest,
		}, false},
		// Unrecorded MongoDB distinct on app_config_audits (both no_schema_candidates
		// and body_mismatch where closest is an unrelated app.origin.clusterId distinct)
		// and unrecorded/cross-window no_mocks -> no recorded counterpart, stays notice.
		{"mongo-distinct-app-config-audits-no-schema-stays-notice", models.UnmatchedCall{
			Protocol:      "MongoDB",
			Command:       "distinct",
			ActualSummary: "distinct on app_config_audits",
			MatchPhase:    models.MatchPhaseSchema,
			Kind:          models.MissInTest,
		}, false},
		{"mongo-distinct-app-config-audits-unrelated-key-stays-notice", models.UnmatchedCall{
			Protocol:      "MongoDB",
			Command:       "distinct",
			ActualSummary: "distinct on app_config_audits",
			ClosestMock:   "mock-mongo-distinct-other-key",
			MatchPhase:    models.MatchPhaseBody,
			FieldDiffs: []models.MockFieldDiff{
				{Path: "body.cmd.key", Kind: models.DiffKindValueChanged, Expected: "app.origin.clusterId", Actual: "app.cid"},
			},
			Kind: models.MissInTest,
		}, false},
		{"mongo-unrecorded-cross-window-no-mocks-stays-notice", models.UnmatchedCall{
			Protocol:      "MongoDB",
			Command:       "find",
			ActualSummary: "find on clusters",
			MatchPhase:    models.MatchPhaseNoMocks,
			Kind:          models.MissInTest,
		}, false},
		// Redacted variable URL path with real body diff -> fails.
		{"http-redacted-variable-url-path-real-body-diff-fails", models.UnmatchedCall{
			Protocol:       "HTTP",
			ActualSummary:  "POST /orders/[redacted]",
			ClosestMock:    "mock-http-order",
			MatchPhase:     models.MatchPhaseBody,
			VariablePlaces: []string{"url.path[1]"},
			FieldDiffs: []models.MockFieldDiff{
				{Path: "path", Kind: models.DiffKindValueChanged, Expected: mismatch.ValueRedacted, Actual: mismatch.ValueRedacted},
				{Path: "body.amount", Kind: models.DiffKindValueChanged, Expected: "100", Actual: "200"},
			},
			Kind: models.MissInTest,
		}, true},
	}

	// Truncated FieldDiffs (report cap maxFieldDiffs = 25) is unclear and stays
	// a report notice without failing the test.
	cappedDiffs := make([]models.MockFieldDiff, 25)
	cappedDiffers := make([]string, 0, 26)
	for i := range cappedDiffs {
		p := fmt.Sprintf("body.docs.msgs.0.u.$set.f%02d", i)
		cappedDiffs[i] = models.MockFieldDiff{Path: p, Kind: models.DiffKindValueChanged, Expected: "a", Actual: "b"}
		cappedDiffers = append(cappedDiffers, p)
	}
	cappedDiffers = append(cappedDiffers, "body.docs.msgs.0.q.cutoff")
	if hasRecordedValueMismatch([]models.UnmatchedCall{{
		Protocol:      "Mongo",
		ActualSummary: "OP_MSG update companies",
		ClosestMock:   "mock-mongo-capped",
		MatchPhase:    models.MatchPhaseBody,
		FieldDiffs:    cappedDiffs,
		Differs:       cappedDiffers,
		Kind:          models.MissInTest,
	}}) {
		t.Fatal("truncated 25-entry FieldDiffs list is unclear and must stay a notice without failing")
	}

	// Unflagged MissOutsideTest arriving during test-end reads (test != "") is
	// attributed to the set with explicit Between/BeforeSet flags so it never
	// charges the next test and preserves OutsideEveryTest/OutsideCallsLogger,
	// while set-end reads (test == "", unclaimedCalls) leave after-last-test
	// MissOutsideTest calls in rest so RecordStopKilled stays intact.
	var sc setCalls
	// Before first test (s.last == "") -> BeforeSet=true.
	rest1, taken1 := sc.takeOfSplit([]models.UnmatchedCall{
		{Protocol: "HTTP", ActualSummary: "GET /boot-poll", Kind: models.MissOutsideTest},
	}, "test-1")
	if len(rest1) != 0 || len(taken1) != 1 || !taken1[0].BeforeSet {
		t.Fatalf("before-first-test MissOutsideTest: rest=%+v taken=%+v; want BeforeSet=true taken", rest1, taken1)
	}
	// Between test-1 and test-2 (s.last == "test-1") -> Between=true, MadeAfter/MadeBefore set.
	rest2, taken2 := sc.takeOfSplit([]models.UnmatchedCall{
		{Protocol: "HTTP", ActualSummary: "GET /bg-poll", Kind: models.MissOutsideTest},
	}, "test-2")
	if len(rest2) != 0 || len(taken2) != 1 || !taken2[0].Between || taken2[0].MadeAfter != "test-1" || taken2[0].MadeBefore != "test-2" || !taken2[0].OutsideEveryTest() {
		t.Fatalf("between-tests MissOutsideTest: rest=%+v taken=%+v; want Between=true MadeAfter=test-1 MadeBefore=test-2 OutsideEveryTest=true", rest2, taken2)
	}
	// Set-end read (test == "", unclaimedCalls) -> after-last-test MissOutsideTest stays in rest.
	restEnd := sc.take([]models.UnmatchedCall{
		{Protocol: "HTTP", ActualSummary: "POST /shutdown-flush", Kind: models.MissOutsideTest},
	})
	if len(restEnd) != 1 || restEnd[0].ActualSummary != "POST /shutdown-flush" {
		t.Fatalf("set-end unclaimedCalls MissOutsideTest must stay in rest; got %+v", restEnd)
	}

	if gotCount := recordedValueMismatchCount([]models.UnmatchedCall{httpBodyValueDiff, mongoDifferentFilterValues, mysqlInlineLiteralDiff}); gotCount != 2 {
		t.Fatalf("recordedValueMismatchCount = %d; want 2", gotCount)
	}

	results := make([]models.TestResult, len(cases))
	var wantFailedIDs []string
	for i, tc := range cases {
		results[i] = models.TestResult{
			TestCaseID:  tc.id,
			Status:      models.TestStatusPassed,
			FailureInfo: models.FailureInfo{UnmatchedCalls: []models.UnmatchedCall{tc.call}},
		}
		if tc.wantFail {
			wantFailedIDs = append(wantFailedIDs, tc.id)
		}
	}

	got := failTestsWithMisses(results)
	if !reflect.DeepEqual(got, wantFailedIDs) {
		t.Fatalf("failTestsWithMisses = %v; want %v", got, wantFailedIDs)
	}
	for i, tc := range cases {
		wantStatus := models.TestStatusPassed
		if tc.wantFail {
			wantStatus = models.TestStatusFailed
		}
		if results[i].Status != wantStatus {
			t.Fatalf("%s status = %s; want %s", tc.id, results[i].Status, wantStatus)
		}
	}
}

// TestRunTestSet_ReportHeaderMatchesRowsOnCounterpartDecision verifies that in
// default mode (no KEPLOY_PROVEN env override):
//  1. A test whose only miss has a different entity filter (q._id, q.company_id)
//     stays PASSED with its notice preserved in unmatched_calls.
//  2. A test whose miss has a recorded counterpart differing in a real value
//     fails without printing a false pass line, and TestReport header counts
//     (Success/Failure/Obsolete/Ignored) ALWAYS equal the persisted Tests rows.
//  3. Even if a row is written PASSED in the store and flipped by
//     failTestsWithMisses after the loop, header counts still equal Tests rows
//     from the single tallyFromVerdicts source of truth.
func TestRunTestSet_ReportHeaderMatchesRowsOnCounterpartDecision(t *testing.T) {
	filterDiffMiss := func() ([]models.UnmatchedCall, error) {
		return []models.UnmatchedCall{{
			Protocol:      "MongoDB",
			ActualSummary: "update on company",
			ClosestMock:   "mock-company",
			MatchPhase:    models.MatchPhaseBody,
			FieldDiffs: []models.MockFieldDiff{
				{Path: "body.docs.msgs.0.q._id", Kind: models.DiffKindValueChanged, Expected: "id-a", Actual: "id-b"},
				{Path: "body.docs.msgs.0.q.company_id", Kind: models.DiffKindValueChanged, Expected: "c-1", Actual: "c-2"},
				{Path: "body.docs.msgs.0.q.selfHostedSeenAt", Kind: models.DiffKindValueChanged, Expected: "2026-12-23T01:00:00Z", Actual: "2026-12-24T01:00:00Z"},
				{Path: "body.docs.msgs.0.u.$set.selfHostedSeenAt", Kind: models.DiffKindValueChanged, Expected: "2026-12-23T01:00:00Z", Actual: "2026-12-24T01:00:00Z"},
			},
			Kind: models.MissInTest,
		}}, nil
	}
	realValueDiffMiss := func() ([]models.UnmatchedCall, error) {
		return []models.UnmatchedCall{{
			Protocol:      "HTTP",
			ActualSummary: "POST /orders",
			ClosestMock:   "mock-order-1",
			MatchPhase:    models.MatchPhaseBody,
			FieldDiffs: []models.MockFieldDiff{
				{Path: "body.amount", Kind: models.DiffKindValueChanged, Expected: "100", Actual: "200"},
			},
			Kind: models.MissInTest,
		}}, nil
	}

	t.Run("end_to_end_request_response_header_matches_rows", func(t *testing.T) {
		h := newPartialRunHarness(t, 3, 0)
		pinWindows(h)
		h.mocks.filtered = []*models.Mock{
			httpAt("mock-order-1", 3010),
			{Name: "mock-company", Kind: models.Mongo},
		}
		mappingFile(t, h, map[string][]models.MockEntry{
			"test-2": {{Name: "mock-company", Kind: string(models.Mongo)}},
			"test-3": {{Name: "mock-order-1", Kind: string(models.HTTP)}},
		})
		// test-1: clean pass; test-2: different-entity filter miss (stays PASSED);
		// test-3: real body value diff on free owned recorded counterpart (FAILS).
		h.instr.mockErrorsFor = missesByTest(nil, filterDiffMiss, realValueDiffMiss)
		core, logs := observer.New(zap.InfoLevel)
		h.replayer.logger = zap.New(core)

		status := h.run(t)
		rep := h.report.report
		if status != models.TestSetStatusFailed || rep.Status != string(models.TestSetStatusFailed) {
			t.Fatalf("set status=%s report.Status=%s; want FAILED", status, rep.Status)
		}
		// test-3 must not print a passing result line.
		for _, e := range logs.FilterMessage("result").All() {
			if strings.Contains(fmt.Sprint(e.ContextMap()["testcase id"]), "test-3") &&
				strings.Contains(fmt.Sprint(e.ContextMap()["passed"]), "true") {
				t.Fatalf("test-3 emitted a passing result line before failing: %v", e.ContextMap())
			}
		}

		// Verify exact row verdicts and that header counts equal row counts.
		if got := resultOf(t, h, "test-1").Status; got != models.TestStatusPassed {
			t.Fatalf("test-1 status = %s; want PASSED", got)
		}
		t2 := resultOf(t, h, "test-2")
		if t2.Status != models.TestStatusPassed || len(t2.FailureInfo.UnmatchedCalls) != 1 {
			t.Fatalf("test-2 status=%s unmatched=%d; want PASSED with 1 notice", t2.Status, len(t2.FailureInfo.UnmatchedCalls))
		}
		t3 := resultOf(t, h, "test-3")
		if t3.Status != models.TestStatusFailed || !hasCategory(t3, models.CallUnmatched) {
			t.Fatalf("test-3 status=%s categories=%v; want FAILED with UNMATCHED_CALL", t3.Status, t3.FailureInfo.Category)
		}

		rowPassed, rowFailed, rowObsolete, rowIgnored := verdictCounts(rep.Tests)
		if rep.Success != rowPassed || rep.Failure != rowFailed || rep.Obsolete != rowObsolete || rep.Ignored != rowIgnored {
			t.Fatalf("header (%d/%d/%d/%d) diverged from rows (%d/%d/%d/%d)",
				rep.Success, rep.Failure, rep.Obsolete, rep.Ignored,
				rowPassed, rowFailed, rowObsolete, rowIgnored)
		}
		if rep.Success != 2 || rep.Failure != 1 {
			t.Fatalf("header success=%d failure=%d; want 2/1", rep.Success, rep.Failure)
		}
		// Run summary used by Replayer.Start for process exit code must mark
		// the set failed (status=false -> non-zero CLI exit code) with exact counts.
		h.replayer.completeTestReportMu.Lock()
		verdict := h.replayer.completeTestReport["test-set-0"]
		h.replayer.completeTestReportMu.Unlock()
		if verdict.status || verdict.total != 3 || verdict.passed != 2 || verdict.failed != 1 {
			t.Fatalf("completeTestReport verdict = %+v; want status=false total=3 passed=2 failed=1", verdict)
		}
	})

	t.Run("post_loop_flip_in_failTestsWithMisses_still_syncs_header", func(t *testing.T) {
		h := newPartialRunHarness(t, 2, 0)
		pinWindows(h)
		h.mocks.filtered = []*models.Mock{httpAt("mock-order-1", 2010)}
		mappingFile(t, h, map[string][]models.MockEntry{
			"test-2": {{Name: "mock-order-1", Kind: string(models.HTTP)}},
		})
		// Wrap reportDB so GetTestCaseResults injects a real-value miss on a
		// PASSED row after the loop, simulating a post-loop flip by
		// failTestsWithMisses: tallyFromVerdicts must still keep header == rows.
		miss, _ := realValueDiffMiss()
		h.replayer.reportDB = &injectPostLoopMissDB{
			prReportDB: h.report,
			injectOn:   "test-2",
			calls:      miss,
		}

		status := h.run(t)
		rep := h.report.report
		if status != models.TestSetStatusFailed || rep.Status != string(models.TestSetStatusFailed) {
			t.Fatalf("post-loop flip set status=%s report.Status=%s; want FAILED", status, rep.Status)
		}
		rowPassed, rowFailed, rowObsolete, rowIgnored := verdictCounts(rep.Tests)
		if rep.Success != rowPassed || rep.Failure != rowFailed || rep.Obsolete != rowObsolete || rep.Ignored != rowIgnored {
			t.Fatalf("header (%d/%d/%d/%d) diverged from rows (%d/%d/%d/%d) after post-loop flip",
				rep.Success, rep.Failure, rep.Obsolete, rep.Ignored,
				rowPassed, rowFailed, rowObsolete, rowIgnored)
		}
		if rep.Success != 1 || rep.Failure != 1 {
			t.Fatalf("header success=%d failure=%d; want 1/1", rep.Success, rep.Failure)
		}
		// reportDB.GetTestCaseResults (read by Replayer.Start) must also hold the
		// post-loop FAILED row with zero duplicates.
		stored, err := h.report.GetTestCaseResults(context.Background(), "", "")
		if err != nil {
			t.Fatalf("GetTestCaseResults: %v", err)
		}
		if len(stored) != 2 {
			t.Fatalf("stored test results count = %d; want 2 (no duplicates)", len(stored))
		}
		failedIDs := getFailedTCs(stored)
		if !reflect.DeepEqual(failedIDs, []string{"test-2"}) {
			t.Fatalf("getFailedTCs(reportDB) = %v; want [test-2]", failedIDs)
		}
	})

	t.Run("concurrent_recorded_test_defers_to_annotateConcurrent_and_stays_passed", func(t *testing.T) {
		h := newPartialRunHarness(t, 2, 0)
		// Seed a concurrency group sharing mock-order-1 across test-1 and test-2.
		h.replayer.mappingDB = &shMappingDB{
			prMappingDB: h.mappings,
			mapping: &models.Mapping{
				TestSetID: "test-set-0",
				Groups: []models.ConcurrencyGroup{
					{ID: "g1", Tests: []string{"test-1", "test-2"}},
				},
				TestCases: []models.MappedTestCase{
					{ID: "test-1", Mocks: []models.MockEntry{{Name: "mock-order-1", Kind: string(models.HTTP), Group: "g1"}}},
					{ID: "test-2", Mocks: []models.MockEntry{{Name: "mock-order-1", Kind: string(models.HTTP), Group: "g1"}}},
				},
			},
		}
		h.instr.mockErrorsFor = missesByTest(realValueDiffMiss, nil)

		status := h.run(t)
		rep := h.report.report
		if status != models.TestSetStatusPassed || rep.Status != string(models.TestSetStatusPassed) {
			t.Fatalf("concurrent recorded test must defer to annotateConcurrent and stay PASSED; got status=%s report=%s", status, rep.Status)
		}
		t1 := resultOf(t, h, "test-1")
		if t1.Status != models.TestStatusPassed || len(t1.FailureInfo.UnmatchedCalls) != 1 || t1.FailureInfo.UnmatchedCalls[0].Concurrent == nil {
			t.Fatalf("test-1 status=%s calls=%+v; want PASSED with Concurrent annotated", t1.Status, t1.FailureInfo.UnmatchedCalls)
		}
	})

	t.Run("streaming_test_real_value_diff_fails_with_matching_header", func(t *testing.T) {
		h := newPartialRunHarness(t, 2, 0)
		pinWindows(h)
		h.mocks.filtered = []*models.Mock{httpAt("mock-order-1", 2010)}
		mappingFile(t, h, map[string][]models.MockEntry{
			"test-2": {{Name: "mock-order-1", Kind: string(models.HTTP)}},
		})
		h.streaming("test-2")
		h.instr.mockErrorsFor = missesByTest(nil, realValueDiffMiss)

		status := h.run(t)
		rep := h.report.report
		if status != models.TestSetStatusFailed {
			t.Fatalf("streaming counterpart mismatch set status=%s; want FAILED", status)
		}
		rowPassed, rowFailed, rowObsolete, rowIgnored := verdictCounts(rep.Tests)
		if rep.Success != rowPassed || rep.Failure != rowFailed || rep.Obsolete != rowObsolete || rep.Ignored != rowIgnored {
			t.Fatalf("streaming header (%d/%d/%d/%d) diverged from rows (%d/%d/%d/%d)",
				rep.Success, rep.Failure, rep.Obsolete, rep.Ignored,
				rowPassed, rowFailed, rowObsolete, rowIgnored)
		}
		if rep.Success != 1 || rep.Failure != 1 {
			t.Fatalf("streaming header success=%d failure=%d; want 1/1", rep.Success, rep.Failure)
		}
	})
}

type injectPostLoopMissDB struct {
	*prReportDB
	injectOn string
	calls    []models.UnmatchedCall
}

func (d *injectPostLoopMissDB) GetTestCaseResults(ctx context.Context, testRunID, testSetID string) ([]models.TestResult, error) {
	rows, err := d.prReportDB.GetTestCaseResults(ctx, testRunID, testSetID)
	if err != nil {
		return rows, err
	}
	for i := range rows {
		if rows[i].TestCaseID == d.injectOn {
			rows[i].FailureInfo.UnmatchedCalls = append(rows[i].FailureInfo.UnmatchedCalls, d.calls...)
		}
	}
	return rows, nil
}

// TestStart_CounterpartFailureCLIRoutingAndRetryReset verifies through Start()
// that (a) a default-mode counterpart value mismatch reaches the user in CLI
// output with the mock-difference summary and MOCK MISMATCH box, and (b) when a
// flaky retry clears an earlier attempt's CallUnmatched failure so the final
// attempt has only a response diff, Start() does not retain stale mock-blame
// state across attempts.
func TestStart_CounterpartFailureCLIRoutingAndRetryReset(t *testing.T) {
	t.Run("default_mode_counterpart_failure_reaches_cli_mock_mismatch_output", func(t *testing.T) {
		provenOn(t, false)
		h := newPartialRunHarness(t, 1, 0)
		pinWindows(h)
		h.cases[0].Name = "tc-value-diff"
		h.cases[0].HTTPResp.StatusCode = 200
		h.cases[0].HTTPResp.Body = `{"ok":true}`
		h.mocks.filtered = []*models.Mock{httpAt("mock-order-1", 1010)}
		mappingFile(t, h, map[string][]models.MockEntry{
			"tc-value-diff": {{Name: "mock-order-1", Kind: string(models.HTTP)}},
		})
		h.replayer.hookImpl = statusHooks{
			respByTest: map[string]*models.HTTPResp{
				"tc-value-diff": {StatusCode: 200, Body: `{"ok":true}`},
			},
		}
		h.replayer.config.Command = "./app"
		h.replayer.config.CommandType = string(utils.Native)
		h.replayer.config.Test.MaxFlakyChecks = 1

		var consoleBuf bytes.Buffer
		h.replayer.console = &consoleBuf

		h.instr.mockErrorsFor = misses(reads(models.UnmatchedCall{
			Protocol:      "HTTP",
			ActualSummary: "POST /orders",
			Destination:   "orders.svc:8080",
			ClosestMock:   "mock-order-1",
			MatchPhase:    models.MatchPhaseBody,
			FieldDiffs:    []models.MockFieldDiff{{Path: "body.amount", Kind: models.DiffKindValueChanged, Expected: "100", Actual: "200"}},
		}))

		core, logs := observer.New(zapcore.InfoLevel)
		h.replayer.logger = zap.New(core)
		saved := utils.ErrCode
		utils.ErrCode = 0
		t.Cleanup(func() { utils.ErrCode = saved })

		ctx, cancel := context.WithTimeout(context.Background(), prTimeout)
		defer cancel()
		_ = h.replayer.Start(ctx)

		if utils.ErrCode == 0 {
			t.Fatalf("expected non-zero exit code for counterpart value mismatch")
		}
		if mockBlame := logs.FilterMessage("Some testsets failed due to mock differences.").All(); len(mockBlame) != 1 {
			t.Fatalf("expected mock-difference summary log for counterpart failure, got %d: %v", len(mockBlame), logs.All())
		}
		for _, entry := range logs.All() {
			if strings.Contains(entry.Message, "KEPLOY_PROVEN") {
				t.Fatalf("default mode must not print KEPLOY_PROVEN in user-facing log message: %q", entry.Message)
			}
			for _, field := range entry.Context {
				if strings.Contains(field.String, "KEPLOY_PROVEN") {
					t.Fatalf("default mode must not print KEPLOY_PROVEN in user-facing log field %s: %q", field.Key, field.String)
				}
			}
		}
		out := consoleBuf.String()
		if !strings.Contains(out, "=========================== MOCK MISMATCH ===========================") || !strings.Contains(out, "body.amount") {
			t.Fatalf("expected MOCK MISMATCH box naming body.amount in CLI output:\n%s", out)
		}
	})

	t.Run("flaky_retry_clears_prior_call_unmatched_state", func(t *testing.T) {
		provenOn(t, false)
		h := newPartialRunHarness(t, 1, 0)
		pinWindows(h)
		h.cases[0].Name = "tc-flaky-reset"
		h.cases[0].HTTPResp.StatusCode = 200
		h.cases[0].HTTPResp.Body = `{"ok":true}`
		h.mocks.filtered = []*models.Mock{httpAt("mock-order-1", 1010)}
		mappingFile(t, h, map[string][]models.MockEntry{
			"tc-flaky-reset": {{Name: "mock-order-1", Kind: string(models.HTTP)}},
		})
		h.replayer.hookImpl = statusHooks{
			respByTest: map[string]*models.HTTPResp{
				"tc-flaky-reset": {StatusCode: 500, Body: `{"err":"resp"}`},
			},
		}
		h.replayer.config.Command = "./app"
		h.replayer.config.CommandType = string(utils.Native)
		h.replayer.config.Test.MaxFlakyChecks = 2

		var consoleBuf bytes.Buffer
		h.replayer.console = &consoleBuf

		// Attempt 1 sees a counterpart value mismatch (CallUnmatched); attempt 2
		// sees only a pure timestamp diff (response-only failure).
		attempt1Miss := models.UnmatchedCall{
			Protocol:      "HTTP",
			ActualSummary: "POST /orders",
			Destination:   "orders.svc:8080",
			ClosestMock:   "mock-order-1",
			MatchPhase:    models.MatchPhaseBody,
			FieldDiffs:    []models.MockFieldDiff{{Path: "body.amount", Kind: models.DiffKindValueChanged, Expected: "100", Actual: "200"}},
		}
		attempt2TimestampDiff := models.UnmatchedCall{
			Protocol:      "Pulsar",
			ActualSummary: "SEND persistent://tenant/ns/events",
			Destination:   "broker:6650",
			ClosestMock:   "mock-pulsar-ts",
			MatchPhase:    models.MatchPhaseBody,
			FieldDiffs:    []models.MockFieldDiff{{Path: "body.timestamp", Kind: models.DiffKindValueChanged, Expected: "2026-11-24T17:30:00+05:30", Actual: "2026-11-24T12:00:00Z"}},
		}
		h.instr.mockErrorsFor = misses(reads(attempt1Miss), nil, reads(attempt2TimestampDiff))

		core, logs := observer.New(zapcore.InfoLevel)
		h.replayer.logger = zap.New(core)
		saved := utils.ErrCode
		utils.ErrCode = 0
		t.Cleanup(func() { utils.ErrCode = saved })

		ctx, cancel := context.WithTimeout(context.Background(), prTimeout)
		defer cancel()
		_ = h.replayer.Start(ctx)

		if attempts := logs.FilterMessage("running").All(); len(attempts) < 2 {
			t.Fatalf("precondition: expected flaky retry attempt 2 to run, got %d running logs", len(attempts))
		}
		if mockBlame := logs.FilterMessage("Some testsets failed due to mock differences.").All(); len(mockBlame) != 0 {
			t.Fatalf("attempt 2 had zero CallUnmatched failures; stale attempt 1 must not trigger mock-difference summary: %v", mockBlame)
		}
	})
}

// TestCounterpartGate_OwnFreeSingleAndAlone verifies through RunTestSet in
// default mode that a refused call counts against a test ONLY when the closest
// recording is owned by this test, not a worker/background recording, still
// free, the single free recording of that call, and the test ran alone.
func TestCounterpartGate_OwnFreeSingleAndAlone(t *testing.T) {
	t.Run("worker_shedlock_and_unleash_ticks_inside_test_stay_passed", func(t *testing.T) {
		h := newPartialRunHarness(t, 2, 0)
		pinWindows(h)
		shedMock := &models.Mock{
			Name: "worker-shedlock",
			Kind: models.MySQL,
			Spec: models.MockSpec{Metadata: map[string]string{"operation": "UPDATE shedlock"}},
		}
		unleashMock := httpAt("worker-unleash", 500)
		ownMock := httpAt("own-1", 1010)
		h.mocks.filtered = []*models.Mock{shedMock, unleashMock, ownMock}
		h.replayer.mappingDB = &shMappingDB{
			prMappingDB: h.mappings,
			mapping: &models.Mapping{
				TestSetID: "test-set-0",
				Worker: []models.MockEntry{
					{Name: "worker-shedlock", Kind: string(models.MySQL)},
					{Name: "worker-unleash", Kind: string(models.HTTP)},
				},
				TestCases: []models.MappedTestCase{
					{ID: "test-1", Mocks: []models.MockEntry{{Name: "own-1", Kind: string(models.HTTP)}}},
					{ID: "test-2"},
				},
			},
		}
		h.instr.mockErrorsFor = missesByTest(
			func() ([]models.UnmatchedCall, error) {
				return []models.UnmatchedCall{{
					Protocol:      "MySQL",
					Command:       "UPDATE",
					ActualSummary: "UPDATE shedlock SET lock_until=?, locked_at=?, locked_by=? WHERE name=?",
					ClosestMock:   "worker-shedlock",
					MatchPhase:    models.MatchPhaseStrict,
					FieldDiffs:    []models.MockFieldDiff{{Path: "body.parameters.2.value", Kind: models.DiffKindValueChanged, Expected: "pod-a", Actual: "pod-b"}},
					Kind:          models.MissInTest,
				}}, nil
			},
			func() ([]models.UnmatchedCall, error) {
				return []models.UnmatchedCall{{
					Protocol:      "HTTP",
					ActualSummary: "POST /client/metrics",
					ClosestMock:   "worker-unleash",
					MatchPhase:    models.MatchPhaseStrict,
					FieldDiffs:    []models.MockFieldDiff{{Path: "body.bucket.toggles.flagA.yes", Kind: models.DiffKindValueChanged, Expected: "1", Actual: "2"}},
					Kind:          models.MissInTest,
				}}, nil
			},
		)
		status := h.run(t)
		if status != models.TestSetStatusPassed {
			t.Fatalf("worker ShedLock/Unleash ticks must stay notices (PASSED); got %s", status)
		}
		if got := resultOf(t, h, "test-1").Status; got != models.TestStatusPassed {
			t.Fatalf("test-1 ShedLock worker tick status=%s; want PASSED", got)
		}
		if got := resultOf(t, h, "test-2").Status; got != models.TestStatusPassed {
			t.Fatalf("test-2 Unleash worker tick status=%s; want PASSED", got)
		}
	})

	t.Run("second_different_call_against_consumed_recording_stays_passed_http_and_mongo", func(t *testing.T) {
		h := newPartialRunHarness(t, 2, 0)
		pinWindows(h)
		httpMock := &models.Mock{
			Name: "webhook-1",
			Kind: models.HTTP,
			Spec: models.MockSpec{
				HTTPReq:          &models.HTTPReq{Method: models.Method("POST"), URL: "http://hooks.example/services/T/B/X"},
				ReqTimestampMock: time.Unix(1010, 0),
			},
		}
		mongoMock := &models.Mock{
			Name: "audit-insert-1",
			Kind: models.Mongo,
			Spec: models.MockSpec{
				Metadata:         map[string]string{"operation": "insert audit"},
				ReqTimestampMock: time.Unix(2010, 0),
			},
		}
		h.mocks.filtered = []*models.Mock{httpMock, mongoMock}
		mappingFile(t, h, map[string][]models.MockEntry{
			"test-1": {{Name: "webhook-1", Kind: string(models.HTTP)}},
			"test-2": {{Name: "audit-insert-1", Kind: string(models.Mongo)}},
		})
		// Both recordings ALREADY answered call 1 in their respective tests.
		h.replayer.hookImpl = prHooks{
			consumedFor: consumedByWindow(h, map[string][]models.MockState{
				"test-1": {{Name: "webhook-1", Kind: models.HTTP}},
				"test-2": {{Name: "audit-insert-1", Kind: models.Mongo}},
			}),
		}
		h.instr.mockErrorsFor = missesByTest(
			func() ([]models.UnmatchedCall, error) {
				return []models.UnmatchedCall{{
					Protocol:      "HTTP",
					ActualSummary: "POST /services/T/B/X",
					ClosestMock:   "webhook-1",
					MatchPhase:    models.MatchPhaseStrict,
					FieldDiffs:    []models.MockFieldDiff{{Path: "body.text", Kind: models.DiffKindValueChanged, Expected: "order created", Actual: "stock low"}},
					Kind:          models.MissInTest,
				}}, nil
			},
			func() ([]models.UnmatchedCall, error) {
				return []models.UnmatchedCall{{
					Protocol:      "MongoDB",
					Command:       "insert",
					ActualSummary: "insert audit",
					ClosestMock:   "audit-insert-1",
					MatchPhase:    models.MatchPhaseBody,
					FieldDiffs:    []models.MockFieldDiff{{Path: "body.docs.msgs.0.event", Kind: models.DiffKindValueChanged, Expected: "created", Actual: "notified"}},
					Kind:          models.MissInTest,
				}}, nil
			},
		)
		status := h.run(t)
		if status != models.TestSetStatusPassed {
			t.Fatalf("second call against already-consumed counterpart must stay PASSED; got %s", status)
		}
		if len(resultOf(t, h, "test-1").FailureInfo.UnmatchedCalls) != 1 || len(resultOf(t, h, "test-2").FailureInfo.UnmatchedCalls) != 1 {
			t.Fatalf("report notices must be preserved when counterpart is already consumed")
		}
	})

	t.Run("two_free_owned_recordings_of_same_call_stays_passed", func(t *testing.T) {
		h := newPartialRunHarness(t, 1, 0)
		pinWindows(h)
		m1 := &models.Mock{Name: "post-1", Kind: models.HTTP, Spec: models.MockSpec{HTTPReq: &models.HTTPReq{Method: models.Method("POST"), URL: "http://api/items"}}}
		m2 := &models.Mock{Name: "post-2", Kind: models.HTTP, Spec: models.MockSpec{HTTPReq: &models.HTTPReq{Method: models.Method("POST"), URL: "http://api/items"}}}
		h.mocks.filtered = []*models.Mock{m1, m2}
		mappingFile(t, h, map[string][]models.MockEntry{
			"test-1": {{Name: "post-1", Kind: string(models.HTTP)}, {Name: "post-2", Kind: string(models.HTTP)}},
		})
		h.instr.mockErrorsFor = missesByTest(func() ([]models.UnmatchedCall, error) {
			return []models.UnmatchedCall{{
				Protocol:      "HTTP",
				ActualSummary: "POST /items",
				ClosestMock:   "post-1",
				MatchPhase:    models.MatchPhaseBody,
				FieldDiffs:    []models.MockFieldDiff{{Path: "body.sku", Kind: models.DiffKindValueChanged, Expected: "A", Actual: "B"}},
				Kind:          models.MissInTest,
			}}, nil
		})
		if status := h.run(t); status != models.TestSetStatusPassed {
			t.Fatalf("two free owned recordings of same call must stay PASSED (ambiguous); got %s", status)
		}
	})

	t.Run("agent_mapping_without_groups_overlapping_windows_stays_passed", func(t *testing.T) {
		h := newPartialRunHarness(t, 2, 0)
		// Overlapping recorded windows: test-1 [1000..1050], test-2 [1020..1070].
		// Agent-style mappings.yaml carries NO Groups, while test-2 owns mock-b at t=1030 (inside test-1's window)
		// and test-1 owns mock-a at t=1025 (inside test-2's window).
		h.cases[0].HTTPReq.Timestamp = time.Unix(1000, 0)
		h.cases[0].HTTPResp.Timestamp = time.Unix(1050, 0)
		h.cases[1].HTTPReq.Timestamp = time.Unix(1020, 0)
		h.cases[1].HTTPResp.Timestamp = time.Unix(1070, 0)
		mA := &models.Mock{
			Name: "mock-a",
			Kind: models.MySQL,
			Spec: models.MockSpec{
				Metadata:         map[string]string{"operation": "INSERT INTO audit_log"},
				ReqTimestampMock: time.Unix(1025, 0),
			},
		}
		mB := &models.Mock{
			Name: "mock-b",
			Kind: models.MySQL,
			Spec: models.MockSpec{
				Metadata:         map[string]string{"operation": "INSERT INTO audit_log"},
				ReqTimestampMock: time.Unix(1030, 0),
			},
		}
		h.mocks.filtered = []*models.Mock{mA, mB}
		mappingFile(t, h, map[string][]models.MockEntry{
			"test-1": {{Name: "mock-a", Kind: string(models.MySQL)}},
			"test-2": {{Name: "mock-b", Kind: string(models.MySQL)}},
		})
		h.instr.mockErrorsFor = missesByTest(
			nil,
			func() ([]models.UnmatchedCall, error) {
				return []models.UnmatchedCall{{
					Protocol:      "MySQL",
					Command:       "INSERT",
					ActualSummary: "INSERT INTO audit_log(event) VALUES (?)",
					ClosestMock:   "mock-b",
					MatchPhase:    models.MatchPhaseStrict,
					FieldDiffs:    []models.MockFieldDiff{{Path: "body.parameters.0.value", Kind: models.DiffKindValueChanged, Expected: "paid", Actual: "created"}},
					Kind:          models.MissInTest,
				}}, nil
			},
		)
		if status := h.run(t); status != models.TestSetStatusPassed {
			t.Fatalf("overlapping tests with agent mapping (no groups) must stay PASSED; got %s", status)
		}
	})

	t.Run("single_free_owned_insert_changed_value_alone_fails", func(t *testing.T) {
		h := newPartialRunHarness(t, 1, 0)
		pinWindows(h)
		insMock := &models.Mock{
			Name: "ins-invoice-1",
			Kind: models.MySQL,
			Spec: models.MockSpec{
				Metadata:         map[string]string{"operation": "INSERT INTO invoices"},
				ReqTimestampMock: time.Unix(1010, 0),
			},
		}
		h.mocks.filtered = []*models.Mock{insMock}
		mappingFile(t, h, map[string][]models.MockEntry{
			"test-1": {{Name: "ins-invoice-1", Kind: string(models.MySQL)}},
		})
		h.instr.mockErrorsFor = missesByTest(func() ([]models.UnmatchedCall, error) {
			return []models.UnmatchedCall{{
				Protocol:      "MySQL",
				Command:       "INSERT",
				ActualSummary: "INSERT INTO invoices(amount) VALUES (?)",
				ClosestMock:   "ins-invoice-1",
				MatchPhase:    models.MatchPhaseStrict,
				FieldDiffs:    []models.MockFieldDiff{{Path: "body.parameters.0.value", Kind: models.DiffKindValueChanged, Expected: "100", Actual: "200"}},
				Kind:          models.MissInTest,
			}}, nil
		})
		if status := h.run(t); status != models.TestSetStatusFailed {
			t.Fatalf("single free owned INSERT with real changed value must FAIL; got %s", status)
		}
		t1 := resultOf(t, h, "test-1")
		if t1.Status != models.TestStatusFailed || !hasCategory(t1, models.CallUnmatched) {
			t.Fatalf("test-1 status=%s categories=%v; want FAILED with UNMATCHED_CALL", t1.Status, t1.FailureInfo.Category)
		}
	})
}

func TestCounterpartGate_GRPCMetadataHostHTTPOpHeadersAndPostAnswer(t *testing.T) {
	// gRPC metadata and host are notices; gRPC body diff fails;
	// HTTP X-Amz-Target / SOAPAction diff is another operation (notice).
	grpcCases := []struct {
		name string
		call models.UnmatchedCall
		want bool
	}{
		{
			name: "grpc_metadata_only_is_notice",
			call: models.UnmatchedCall{
				Protocol:    "gRPC",
				ClosestMock: "m-grpc",
				MatchPhase:  models.MatchPhaseStrict,
				FieldDiffs:  []models.MockFieldDiff{{Path: "header.x-session-id", Kind: models.DiffKindValueChanged, Expected: "a", Actual: "b"}},
			},
			want: false,
		},
		{
			name: "grpc_host_only_is_notice",
			call: models.UnmatchedCall{
				Protocol:    "gRPC",
				ClosestMock: "m-grpc",
				MatchPhase:  models.MatchPhaseStrict,
				FieldDiffs:  []models.MockFieldDiff{{Path: "host", Kind: models.DiffKindValueChanged, Expected: "svc-a:9090", Actual: "svc-b:9090"}},
			},
			want: false,
		},
		{
			name: "grpc_metadata_plus_time_is_notice",
			call: models.UnmatchedCall{
				Protocol:    "gRPC",
				ClosestMock: "m-grpc",
				MatchPhase:  models.MatchPhaseStrict,
				FieldDiffs: []models.MockFieldDiff{
					{Path: "header.authorization", Kind: models.DiffKindValueChanged, Expected: "t1", Actual: "t2"},
					{Path: "body.created_at", Kind: models.DiffKindValueChanged, Expected: "2026-12-23T01:00:00Z", Actual: "2026-12-24T01:00:00Z"},
				},
			},
			want: false,
		},
		{
			name: "grpc_body_value_diff_is_red",
			call: models.UnmatchedCall{
				Protocol:    "gRPC",
				ClosestMock: "m-grpc",
				MatchPhase:  models.MatchPhaseBody,
				FieldDiffs:  []models.MockFieldDiff{{Path: "body.amount", Kind: models.DiffKindValueChanged, Expected: "10", Actual: "20"}},
			},
			want: true,
		},
		{
			name: "http_x_amz_target_diff_is_another_operation_notice",
			call: models.UnmatchedCall{
				Protocol:    "HTTP",
				ClosestMock: "m-ddb",
				MatchPhase:  models.MatchPhaseStrict,
				FieldDiffs: []models.MockFieldDiff{
					{Path: "header.X-Amz-Target", Kind: models.DiffKindValueChanged, Expected: "DynamoDB_20120810.PutItem", Actual: "DynamoDB_20120810.UpdateItem"},
					{Path: "body.Item", Kind: models.DiffKindValueChanged, Expected: "a", Actual: "b"},
				},
			},
			want: false,
		},
		{
			name: "http_soapaction_diff_is_another_operation_notice",
			call: models.UnmatchedCall{
				Protocol:    "HTTP",
				ClosestMock: "m-soap",
				MatchPhase:  models.MatchPhaseStrict,
				FieldDiffs: []models.MockFieldDiff{
					{Path: "header.SOAPAction", Kind: models.DiffKindValueChanged, Expected: `"CreateOrder"`, Actual: `"CancelOrder"`},
					{Path: "body.orderId", Kind: models.DiffKindValueChanged, Expected: "1", Actual: "2"},
				},
			},
			want: false,
		},
	}
	for _, tc := range grpcCases {
		t.Run(tc.name, func(t *testing.T) {
			if got := hasRecordedValueMismatch([]models.UnmatchedCall{tc.call}); got != tc.want {
				t.Fatalf("hasRecordedValueMismatch(%s) = %v; want %v", tc.name, got, tc.want)
			}
		})
	}

	// MissOutsideTest arriving right after test-1's answer (At >= answeredAt)
	// must NOT be labeled BeforeSet or MadeBefore=test-1.
	answeredAt := time.Unix(1700000000, 0)
	var sc setCalls
	rest, taken := sc.takeOfSplitAt([]models.UnmatchedCall{{
		Protocol:      "HTTP",
		ActualSummary: "POST /audit",
		Kind:          models.MissOutsideTest,
		At:            answeredAt.Add(5 * time.Millisecond),
	}}, "test-1", answeredAt)
	if len(rest) != 0 || len(taken) != 1 {
		t.Fatalf("post-answer call split: rest=%d taken=%d; want 0, 1", len(rest), len(taken))
	}
	if taken[0].BeforeSet || taken[0].MadeBefore != "" || taken[0].MadeAfter != "test-1" || !taken[0].Between {
		t.Fatalf("post-answer call mislabeled: %+v; want Between=true MadeAfter=test-1 MadeBefore='' BeforeSet=false", taken[0])
	}
	if where := betweenWhere(taken[0]); where != "made after test test-1 ended" {
		t.Fatalf("betweenWhere(post-answer) = %q; want %q", where, "made after test test-1 ended")
	}

	// Nil plan, cross-test consumed mock, and missing lookup with 2 free owned mocks all fail closed.
	realDiff := []models.UnmatchedCall{{
		Protocol:      "HTTP",
		ActualSummary: "POST /orders",
		ClosestMock:   "mock-a",
		MatchPhase:    models.MatchPhaseBody,
		FieldDiffs:    []models.MockFieldDiff{{Path: "body.amount", Kind: models.DiffKindValueChanged, Expected: "100", Actual: "200"}},
		Kind:          models.MissInTest,
	}}
	if got := recordedValueMismatchCountForTest(nil, "test-1", realDiff, nil, nil); got != 0 {
		t.Fatalf("nil plan returned %d; want 0 (fail closed)", got)
	}
	resNilPlan := []models.TestResult{{TestCaseID: "test-1", Status: models.TestStatusPassed, FailureInfo: models.FailureInfo{UnmatchedCalls: realDiff}}}
	if got := failTestsWithMissesForPlan(nil, resNilPlan, nil, nil, nil); len(got) != 0 {
		t.Fatalf("failTestsWithMissesForPlan(nil) failed %v; want nil", got)
	}
	planTwo := &exactPlan{
		owned:    map[string][]string{"test-1": {"mock-a", "mock-b"}, "test-2": {"mock-a"}},
		ownedSet: map[string]map[string]bool{"test-1": {"mock-a": true, "mock-b": true}, "test-2": {"mock-a": true}},
	}
	// Missing lookup with 2 free owned mocks fails closed.
	if got := recordedValueMismatchCountForTest(planTwo, "test-1", realDiff, nil, nil); got != 0 {
		t.Fatalf("missing lookup with 2 free owned mocks returned %d; want 0", got)
	}
	// Mock already consumed by another test (in totalConsumed) is not free for test-2.
	if got := recordedValueMismatchCountForTest(planTwo, "test-2", realDiff, map[string]models.MockState{"mock-a": {Name: "mock-a"}}, nil); got != 0 {
		t.Fatalf("globally consumed mock returned %d; want 0", got)
	}
	// Symmetric overlap: test-1 has 0 mocks [1000..1050], test-2 owns mock-b [1020..1070]
	// -> BOTH test-1 and test-2 must be marked concurrent.
	symPlan := &exactPlan{
		owned:    map[string][]string{"test-2": {"mock-b"}},
		ownedSet: map[string]map[string]bool{"test-2": {"mock-b": true}},
	}
	symCases := []*models.TestCase{
		{Name: "test-1", Kind: models.HTTP, HTTPReq: models.HTTPReq{Timestamp: time.Unix(1000, 0)}, HTTPResp: models.HTTPResp{Timestamp: time.Unix(1050, 0)}},
		{Name: "test-2", Kind: models.HTTP, HTTPReq: models.HTTPReq{Timestamp: time.Unix(1020, 0)}, HTTPResp: models.HTTPResp{Timestamp: time.Unix(1070, 0)}},
	}
	symPlan.noteWindowOverlaps(symCases, nil)
	if !symPlan.isConcurrentTest("test-1") || !symPlan.isConcurrentTest("test-2") {
		t.Fatalf("symmetric overlap failed: test-1=%v test-2=%v; want both true", symPlan.isConcurrentTest("test-1"), symPlan.isConcurrentTest("test-2"))
	}
}

// k8sProxyShapeInstr embeds Instrumentation WITHOUT implementing
// BeginTestErrorCapture / ContinueTestErrorCapture, matching k8s-proxy's
// instrumentation wrapper shape.
type k8sProxyShapeInstr struct {
	Instrumentation
}

// TestCounterpartGate_K8sProxyWrapper_BetweenTestMissKeepsTest2Passed proves
// that through a wrapper lacking Begin/ContinueTestErrorCapture (k8s-proxy
// shape), a refused background poll arriving between test-1 and test-2
// (Kind == models.MissOutsideTest) is attributed to the set and leaves test-2
// PASSED.
func TestCounterpartGate_K8sProxyWrapper_BetweenTestMissKeepsTest2Passed(t *testing.T) {
	h := newPartialRunHarness(t, 2, 0)
	pinWindows(h)
	m1 := httpAt("mock-1", 1010)
	m2 := httpAt("mock-2", 2010)
	h.mocks.filtered = []*models.Mock{m1, m2}
	mappingFile(t, h, map[string][]models.MockEntry{
		"test-1": {{Name: "mock-1", Kind: string(models.HTTP)}},
		"test-2": {{Name: "mock-2", Kind: string(models.HTTP)}},
	})
	h.instr.mockErrorsFor = missesByTest(
		nil,
		func() ([]models.UnmatchedCall, error) {
			return []models.UnmatchedCall{{
				Protocol:      "HTTP",
				ActualSummary: "GET /poll",
				ClosestMock:   "mock-2",
				MatchPhase:    models.MatchPhaseBody,
				FieldDiffs:    []models.MockFieldDiff{{Path: "body.seq", Kind: models.DiffKindValueChanged, Expected: "1", Actual: "2"}},
				Kind:          models.MissOutsideTest,
				At:            time.Unix(1000, 0), // arrived before test-2 answered
			}}, nil
		},
	)
	// Wrap with k8sProxyShapeInstr (no Begin/ContinueTestErrorCapture).
	h.replayer.instrumentation = &k8sProxyShapeInstr{Instrumentation: h.instr}

	status := h.run(t)
	if status != models.TestSetStatusPassed {
		t.Fatalf("between-test MissOutsideTest through k8s-proxy wrapper failed set: status=%s", status)
	}
	t2 := resultOf(t, h, "test-2")
	if t2.Status != models.TestStatusPassed {
		t.Fatalf("test-2 status = %s; want PASSED (MissOutsideTest belongs to set, not test-2)", t2.Status)
	}
	if len(t2.FailureInfo.UnmatchedCalls) != 0 {
		t.Fatalf("test-2 should have 0 own unmatched calls, got %+v", t2.FailureInfo.UnmatchedCalls)
	}
	if h.report.report == nil || len(h.report.report.OutsideTestMisses) != 1 {
		t.Fatalf("expected 1 set-level OutsideTestMisses entry, got %+v", h.report.report)
	}
	outMiss := h.report.report.OutsideTestMisses[0]
	if outMiss.When != models.OutsideBetweenTests || outMiss.Count != 1 {
		t.Fatalf("OutsideTestMisses[0] = %+v; want When=%q Count=1", outMiss, models.OutsideBetweenTests)
	}
}

type failingConsumedHooks struct {
	TestHooks
	err error
}

func (f *failingConsumedHooks) GetConsumedMocks(context.Context) ([]models.MockState, error) {
	return nil, f.err
}

// TestCounterpartGate_ConsumedFetchErrorNeverFailsTest proves that when
// GetConsumedMocks returns an error, neither the in-loop check nor the
// post-loop failTestsWithMissesForPlan flips a passing test to FAILED in
// default mode.
func TestCounterpartGate_ConsumedFetchErrorNeverFailsTest(t *testing.T) {
	h := newPartialRunHarness(t, 1, 0)
	pinWindows(h)
	m1 := httpAt("mock-1", 1010)
	h.mocks.filtered = []*models.Mock{m1}
	mappingFile(t, h, map[string][]models.MockEntry{
		"test-1": {{Name: "mock-1", Kind: string(models.HTTP)}},
	})
	h.instr.mockErrorsFor = missesByTest(
		func() ([]models.UnmatchedCall, error) {
			return []models.UnmatchedCall{{
				Protocol:      "HTTP",
				ActualSummary: "POST /orders",
				ClosestMock:   "mock-1",
				MatchPhase:    models.MatchPhaseBody,
				FieldDiffs:    []models.MockFieldDiff{{Path: "body.amount", Kind: models.DiffKindValueChanged, Expected: "100", Actual: "200"}},
				Kind:          models.MissInTest,
			}}, nil
		},
	)
	h.replayer.hookImpl = &failingConsumedHooks{
		TestHooks: h.replayer.hookImpl,
		err:       fmt.Errorf("agent consumed fetch failed"),
	}

	status := h.run(t)
	if status != models.TestSetStatusPassed {
		t.Fatalf("GetConsumedMocks error turned set red: status=%s; want PASSED", status)
	}
	if r := resultOf(t, h, "test-1"); r.Status != models.TestStatusPassed {
		t.Fatalf("GetConsumedMocks error turned test-1 red: status=%s; want PASSED", r.Status)
	}
}
