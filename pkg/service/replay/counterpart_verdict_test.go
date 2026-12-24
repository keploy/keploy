package replay

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mismatch"
	"go.keploy.io/server/v3/pkg/matcher"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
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
	planCapped := &exactPlan{
		owned:    map[string][]string{"tc-capped": {"mock-mongo-capped"}},
		ownedSet: map[string]map[string]bool{"tc-capped": {"mock-mongo-capped": true}},
	}
	lookupCapped := map[string]mockDisplayInfo{
		"mock-mongo-capped": {protocol: "Mongo", callKey: "mongo|update on companies"},
	}
	if recordedValueMismatchCountForTest(planCapped, "tc-capped", []models.UnmatchedCall{{
		Protocol:      "Mongo",
		ActualSummary: "OP_MSG update companies",
		ClosestMock:   "mock-mongo-capped",
		MatchPhase:    models.MatchPhaseBody,
		FieldDiffs:    cappedDiffs,
		Differs:       cappedDiffers,
		Kind:          models.MissInTest,
	}}, nil, lookupCapped) > 0 {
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

	countPlan := &exactPlan{
		owned: map[string][]string{
			"tc-count": {httpBodyValueDiff.ClosestMock, mongoDifferentFilterValues.ClosestMock, mysqlInlineLiteralDiff.ClosestMock},
		},
		ownedSet: map[string]map[string]bool{
			"tc-count": {
				httpBodyValueDiff.ClosestMock:          true,
				mongoDifferentFilterValues.ClosestMock: true,
				mysqlInlineLiteralDiff.ClosestMock:     true,
			},
		},
	}
	countLookup := map[string]mockDisplayInfo{
		httpBodyValueDiff.ClosestMock:          {protocol: "HTTP", callKey: "http|POST /orders"},
		mongoDifferentFilterValues.ClosestMock: {protocol: "Mongo", callKey: "mongo|update on companies"},
		mysqlInlineLiteralDiff.ClosestMock:     {protocol: "MySQL", callKey: "mysql|INSERT INTO invoices (amount) VALUES (?)"},
	}
	if gotCount := recordedValueMismatchCountForTest(countPlan, "tc-count", []models.UnmatchedCall{httpBodyValueDiff, mongoDifferentFilterValues, mysqlInlineLiteralDiff}, nil, countLookup); gotCount != 2 {
		t.Fatalf("recordedValueMismatchCountForTest = %d; want 2", gotCount)
	}

	// Build a real exactPlan and lookup covering every table row so the table
	// runs through production's failTestsWithMissesForPlan.
	tablePlan := &exactPlan{
		owned:    make(map[string][]string, len(cases)),
		ownedSet: make(map[string]map[string]bool, len(cases)),
	}
	tableLookup := make(map[string]mockDisplayInfo, len(cases))
	results := make([]models.TestResult, len(cases))
	var wantFailedIDs []string
	for i, tc := range cases {
		results[i] = models.TestResult{
			TestCaseID:  tc.id,
			Status:      models.TestStatusPassed,
			FailureInfo: models.FailureInfo{UnmatchedCalls: []models.UnmatchedCall{tc.call}},
		}
		if tc.call.ClosestMock != "" {
			tablePlan.owned[tc.id] = []string{tc.call.ClosestMock}
			tablePlan.ownedSet[tc.id] = map[string]bool{tc.call.ClosestMock: true}
			tableLookup[tc.call.ClosestMock] = mockDisplayInfo{
				protocol: tc.call.Protocol,
				callKey:  fmt.Sprintf("%s|%s", strings.ToLower(tc.call.Protocol), tc.id),
			}
		}
		if tc.wantFail {
			wantFailedIDs = append(wantFailedIDs, tc.id)
		}
	}

	got := failTestsWithMissesForPlan(tablePlan, results, nil, nil, tableLookup)
	if !reflect.DeepEqual(got, wantFailedIDs) {
		t.Fatalf("failTestsWithMissesForPlan = %v; want %v", got, wantFailedIDs)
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
func httpPostAt(name string, ms int, url string) *models.Mock {
	m := httpAt(name, ms)
	m.Spec.HTTPReq = &models.HTTPReq{
		Method: models.Method("POST"),
		URL:    url,
	}
	return m
}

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
			httpPostAt("mock-order-1", 3010, "http://orders.svc:8080/orders"),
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
		h.mocks.filtered = []*models.Mock{httpPostAt("mock-order-1", 2010, "http://orders.svc:8080/orders")}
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
		h.mocks.filtered = []*models.Mock{httpPostAt("mock-order-1", 2010, "http://orders.svc:8080/orders")}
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
		h.mocks.filtered = []*models.Mock{httpPostAt("mock-order-1", 1010, "http://orders.svc:8080/orders")}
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
		h.mocks.filtered = []*models.Mock{httpPostAt("mock-order-1", 1010, "http://orders.svc:8080/orders")}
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
		// Real MySQL v2 recorder shape: requestOperation + destAddr + MySQLRequests (no invented "operation").
		insMock := &models.Mock{
			Name: "ins-invoice-1",
			Kind: models.MySQL,
			Spec: models.MockSpec{
				Metadata: map[string]string{
					"type":              "mocks",
					"requestOperation":  "COM_QUERY",
					"responseOperation": "OK",
					"destAddr":          "db:3306",
				},
				MySQLRequests: []mysql.Request{{
					PacketBundle: mysql.PacketBundle{
						Message: &mysql.QueryPacket{Query: "INSERT INTO invoices(amount) VALUES (100)"},
					},
				}},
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
	grpcLookup := map[string]mockDisplayInfo{}
	addMockDisplayInfo(grpcLookup, []*models.Mock{
		{
			Name: "m-grpc",
			Kind: models.GRPC_EXPORT,
			Spec: models.MockSpec{
				GRPCReq: &models.GrpcReq{
					Headers: models.GrpcHeaders{
						PseudoHeaders: map[string]string{":method": "POST", ":path": "/orders.v1.Orders/Create"},
					},
				},
			},
		},
		{
			Name: "m-ddb",
			Kind: models.HTTP,
			Spec: models.MockSpec{
				HTTPReq: &models.HTTPReq{
					Method: models.Method("POST"),
					URL:    "https://dynamodb.us-east-1.amazonaws.com/",
					Header: map[string]string{"X-Amz-Target": "DynamoDB_20120810.PutItem"},
				},
			},
		},
		{
			Name: "m-soap",
			Kind: models.HTTP,
			Spec: models.MockSpec{
				HTTPReq: &models.HTTPReq{
					Method: models.Method("POST"),
					URL:    "https://erp.internal/soap",
					Header: map[string]string{"SOAPAction": `"CreateOrder"`},
				},
			},
		},
	})
	for _, tc := range grpcCases {
		t.Run(tc.name, func(t *testing.T) {
			p := &exactPlan{
				owned:    map[string][]string{"tc": {tc.call.ClosestMock}},
				ownedSet: map[string]map[string]bool{"tc": {tc.call.ClosestMock: true}},
			}
			got := recordedValueMismatchCountForTest(p, "tc", []models.UnmatchedCall{tc.call}, nil, grpcLookup) > 0
			if got != tc.want {
				t.Fatalf("recordedValueMismatchCountForTest(%s) = %v; want %v", tc.name, got, tc.want)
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
	m1 := httpPostAt("mock-1", 1010, "http://orders.svc:8080/orders")
	m2 := httpPostAt("mock-2", 2010, "http://orders.svc:8080/poll")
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
	m1 := httpPostAt("mock-1", 1010, "http://orders.svc:8080/orders")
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
	core, logs := observer.New(zapcore.WarnLevel)
	h.replayer.logger = zap.New(core)

	status := h.run(t)
	if status != models.TestSetStatusPassed {
		t.Fatalf("GetConsumedMocks error turned set red: status=%s; want PASSED", status)
	}
	if r := resultOf(t, h, "test-1"); r.Status != models.TestStatusPassed {
		t.Fatalf("GetConsumedMocks error turned test-1 red: status=%s; want PASSED", r.Status)
	}
	warnCount := 0
	for _, entry := range logs.All() {
		if strings.Contains(entry.Message, "Could not read answered recordings") {
			warnCount++
		}
	}
	if warnCount != 1 {
		t.Fatalf("expected exactly 1 set-level warning on GetConsumedMocks error; got %d", warnCount)
	}
}

// TestCounterpartGate_RecordedCallKeyPerProtocolAndOldMongo verifies that
// counterpartDisplayKey builds its key from the actual recorded request across
// MySQL (real requestOperation + destAddr + MySQLRequests, incl. prepared),
// PostgresV3, gRPC, HTTP/2, MongoDB (including legacy pre-14-Nov-2026
// whole-message operation metadata), Redis, Kafka, SQS, and Pulsar — and
// treats recordings with no extractable call key as a report notice (never red).
func TestCounterpartGate_RecordedCallKeyPerProtocolAndOldMongo(t *testing.T) {
	realDiffCall := func(proto, closest string) []models.UnmatchedCall {
		return []models.UnmatchedCall{{
			Protocol:    proto,
			ClosestMock: closest,
			MatchPhase:  models.MatchPhaseBody,
			FieldDiffs:  []models.MockFieldDiff{{Path: "body.amount", Kind: models.DiffKindValueChanged, Expected: "100", Actual: "200"}},
			Kind:        models.MissInTest,
		}}
	}

	eval := func(t *testing.T, proto, closest string, mocks []*models.Mock) int {
		t.Helper()
		lookup := map[string]mockDisplayInfo{}
		addMockDisplayInfo(lookup, mocks)
		owned := make([]string, 0, len(mocks))
		ownedSet := make(map[string]bool, len(mocks))
		for _, m := range mocks {
			owned = append(owned, m.Name)
			ownedSet[m.Name] = true
		}
		plan := &exactPlan{
			owned:    map[string][]string{"test-1": owned},
			ownedSet: map[string]map[string]bool{"test-1": ownedSet},
		}
		return recordedValueMismatchCountForTest(plan, "test-1", realDiffCall(proto, closest), nil, lookup)
	}

	mysqlMock := func(name, sql string) *models.Mock {
		return &models.Mock{
			Name: name,
			Kind: models.MySQL,
			Spec: models.MockSpec{
				Metadata: map[string]string{
					"type":              "mocks",
					"requestOperation":  "COM_QUERY",
					"responseOperation": "OK",
					"destAddr":          "db:3306",
				},
				MySQLRequests: []mysql.Request{{
					PacketBundle: mysql.PacketBundle{Message: &mysql.QueryPacket{Query: sql}},
				}},
			},
		}
	}
	mysqlPrepExec := func(name, sql string) *models.Mock {
		return &models.Mock{
			Name: name,
			Kind: models.MySQL,
			Spec: models.MockSpec{
				Metadata: map[string]string{
					"type":             "mocks",
					"requestOperation": "COM_STMT_EXECUTE",
					"destAddr":         "db:3306",
					"query":            sql,
				},
				MySQLRequests: []mysql.Request{{
					PacketBundle: mysql.PacketBundle{Message: &mysql.StmtExecutePacket{StatementID: 1}},
				}},
			},
		}
	}
	pgMock := func(name, sqlNorm, hash string) *models.Mock {
		return &models.Mock{
			Name: name,
			Kind: models.PostgresV3,
			Spec: models.MockSpec{
				PostgresV3: &models.PostgresV3Spec{
					Type: models.PostgresV3TypeQuery,
					Query: &models.PostgresV3QuerySpec{
						SQLNormalized: sqlNorm,
						SQLAstHash:    hash,
					},
				},
			},
		}
	}
	grpcMock := func(name, path string) *models.Mock {
		return &models.Mock{
			Name: name,
			Kind: models.GRPC_EXPORT,
			Spec: models.MockSpec{
				GRPCReq: &models.GrpcReq{
					Headers: models.GrpcHeaders{PseudoHeaders: map[string]string{":method": "POST", ":path": path}},
				},
			},
		}
	}
	h2Mock := func(name, method, rawURL string) *models.Mock {
		return &models.Mock{
			Name: name,
			Kind: models.HTTP2,
			Spec: models.MockSpec{
				HTTP2Req: &models.HTTP2Req{Method: models.Method(method), URL: rawURL, Authority: "api.svc"},
			},
		}
	}
	oldMongoMock := func(name, wholeOp string) *models.Mock {
		return &models.Mock{
			Name: name,
			Kind: models.Mongo,
			Spec: models.MockSpec{
				Metadata: map[string]string{"type": "mocks", "operation": wholeOp},
			},
		}
	}
	redisMock := func(name, respWire string) *models.Mock {
		return &models.Mock{
			Name: name,
			Kind: models.REDIS,
			Spec: models.MockSpec{
				GenericRequests: []models.Payload{{
					Origin:  models.FromClient,
					Message: []models.OutputBinary{{Type: "utf-8", Data: respWire}},
				}},
			},
		}
	}
	kafkaMock := func(name, api, topic string) *models.Mock {
		return &models.Mock{
			Name: name,
			Kind: models.KAFKA,
			Spec: models.MockSpec{
				Metadata: map[string]string{"kafka_api_name": api, "topic": topic},
			},
		}
	}
	sqsMock := func(name, action, queueURL string) *models.Mock {
		return &models.Mock{
			Name: name,
			Kind: models.HTTP,
			Spec: models.MockSpec{
				HTTPReq: &models.HTTPReq{
					Method: models.Method("POST"),
					URL:    "https://sqs.us-east-1.amazonaws.com/",
					Header: map[string]string{"X-Amz-Target": "AmazonSQS." + action},
					Body:   fmt.Sprintf(`{"QueueUrl":%q,"MessageBody":"hello"}`, queueURL),
				},
			},
		}
	}
	pulsarMock := func(name, cmd, topic string) *models.Mock {
		return &models.Mock{
			Name: name,
			Kind: models.Kind("Pulsar"),
			Spec: models.MockSpec{
				Metadata: map[string]string{"commandType": cmd, "topic": topic},
			},
		}
	}

	t.Run("mysql_changed_insert_with_other_table_free_turns_red_and_two_similar_stay_notice", func(t *testing.T) {
		if got := eval(t, "MySQL", "m1", []*models.Mock{
			mysqlMock("m1", "INSERT INTO audit_log(amount) VALUES (100)"),
			mysqlMock("m2", "UPDATE audit_stats SET total = 1"),
		}); got != 1 {
			t.Fatalf("MySQL different tables: got %d; want 1 (red)", got)
		}
		if got := eval(t, "MySQL", "m1", []*models.Mock{
			mysqlMock("m1", "INSERT INTO audit_log(amount) VALUES (100)"),
			mysqlMock("m2", "INSERT INTO audit_log(amount) VALUES (200)"),
		}); got != 0 {
			t.Fatalf("MySQL two similar inserts: got %d; want 0 (notice)", got)
		}
		if got := eval(t, "MySQL", "m1", []*models.Mock{
			mysqlPrepExec("m1", "INSERT INTO audit_log(amount) VALUES (?)"),
			mysqlPrepExec("m2", "UPDATE audit_stats SET total = ?"),
		}); got != 1 {
			t.Fatalf("MySQL prepared different tables: got %d; want 1 (red)", got)
		}
		// Missing SQL (bare COM_QUERY + destAddr only) -> no key -> notice, never red.
		bare := &models.Mock{Name: "m-bare", Kind: models.MySQL, Spec: models.MockSpec{Metadata: map[string]string{"requestOperation": "COM_QUERY", "destAddr": "db:3306"}}}
		if got := eval(t, "MySQL", "m-bare", []*models.Mock{bare}); got != 0 {
			t.Fatalf("MySQL bare COM_QUERY with no SQL must stay notice (0); got %d", got)
		}
	})

	t.Run("postgres_v3_different_table_red_two_similar_notice", func(t *testing.T) {
		if got := eval(t, "PostgresV3", "p1", []*models.Mock{
			pgMock("p1", "INSERT INTO invoices (amount) VALUES ($1)", "h1"),
			pgMock("p2", "UPDATE totals SET amount = $1", "h2"),
		}); got != 1 {
			t.Fatalf("PostgresV3 different tables: got %d; want 1 (red)", got)
		}
		if got := eval(t, "PostgresV3", "p1", []*models.Mock{
			pgMock("p1", "INSERT INTO invoices (amount) VALUES ($1)", "h1"),
			pgMock("p2", "INSERT INTO invoices (amount) VALUES ($1)", "h1"),
		}); got != 0 {
			t.Fatalf("PostgresV3 two similar inserts: got %d; want 0 (notice)", got)
		}
	})

	t.Run("grpc_different_method_red_two_similar_notice", func(t *testing.T) {
		if got := eval(t, "gRPC", "g1", []*models.Mock{
			grpcMock("g1", "/orders.v1.OrderService/Create"),
			grpcMock("g2", "/billing.v1.BillingService/Charge"),
		}); got != 1 {
			t.Fatalf("gRPC different methods: got %d; want 1 (red)", got)
		}
		if got := eval(t, "gRPC", "g1", []*models.Mock{
			grpcMock("g1", "/orders.v1.OrderService/Create"),
			grpcMock("g2", "/orders.v1.OrderService/Create"),
		}); got != 0 {
			t.Fatalf("gRPC two similar methods: got %d; want 0 (notice)", got)
		}
	})

	t.Run("http2_different_path_red_two_similar_notice", func(t *testing.T) {
		if got := eval(t, "HTTP2", "h1", []*models.Mock{
			h2Mock("h1", "POST", "https://api.svc/orders"),
			h2Mock("h2", "POST", "https://api.svc/audit"),
		}); got != 1 {
			t.Fatalf("HTTP/2 different paths: got %d; want 1 (red)", got)
		}
		if got := eval(t, "HTTP2", "h1", []*models.Mock{
			h2Mock("h1", "POST", "https://api.svc/orders"),
			h2Mock("h2", "POST", "https://api.svc/orders"),
		}); got != 0 {
			t.Fatalf("HTTP/2 two similar paths: got %d; want 0 (notice)", got)
		}
	})

	t.Run("old_mongo_whole_message_two_inserts_stay_notice_and_different_collection_red", func(t *testing.T) {
		if got := eval(t, "Mongo", "mg1", []*models.Mock{
			oldMongoMock("mg1", `OP_MSG { "insert": "events", "documents": [{"duration_ms": 12}] }`),
			oldMongoMock("mg2", `OP_MSG { "insert": "events", "documents": [{"duration_ms": 48}] }`),
		}); got != 0 {
			t.Fatalf("old MongoDB two inserts into same collection must stay notice (0); got %d", got)
		}
		if got := eval(t, "Mongo", "mg1", []*models.Mock{
			oldMongoMock("mg1", `OP_MSG { "insert": "events", "documents": [{"amount": 100}] }`),
			oldMongoMock("mg2", `OP_MSG { "update": "audit_stats", "updates": [{"q": {}, "u": {"$inc": {"n": 1}}}] }`),
		}); got != 1 {
			t.Fatalf("old MongoDB different collections: got %d; want 1 (red)", got)
		}
	})

	t.Run("redis_kafka_sqs_pulsar_and_unkeyable_fallback", func(t *testing.T) {
		if got := eval(t, "REDIS", "r1", []*models.Mock{
			redisMock("r1", "*3\r\n$3\r\nSET\r\n$9\r\nkey:alpha\r\n$1\r\n1\r\n"),
			redisMock("r2", "*3\r\n$3\r\nSET\r\n$8\r\nkey:beta\r\n$1\r\n2\r\n"),
		}); got != 1 {
			t.Fatalf("Redis different keys: got %d; want 1 (red)", got)
		}
		if got := eval(t, "REDIS", "r1", []*models.Mock{
			redisMock("r1", "*3\r\n$3\r\nSET\r\n$9\r\nkey:alpha\r\n$1\r\n1\r\n"),
			redisMock("r2", "*3\r\n$3\r\nSET\r\n$9\r\nkey:alpha\r\n$1\r\n2\r\n"),
		}); got != 0 {
			t.Fatalf("Redis two similar keys: got %d; want 0 (notice)", got)
		}
		if got := eval(t, "KAFKA", "k1", []*models.Mock{
			kafkaMock("k1", "Produce", "orders"),
			kafkaMock("k2", "Produce", "audit"),
		}); got != 1 {
			t.Fatalf("Kafka different topics: got %d; want 1 (red)", got)
		}
		if got := eval(t, "KAFKA", "k1", []*models.Mock{
			kafkaMock("k1", "Produce", "orders"),
			kafkaMock("k2", "Produce", "orders"),
		}); got != 0 {
			t.Fatalf("Kafka two similar topics: got %d; want 0 (notice)", got)
		}
		if got := eval(t, "HTTP", "s1", []*models.Mock{
			sqsMock("s1", "SendMessage", "https://sqs.us-east-1.amazonaws.com/123/orders-q"),
			sqsMock("s2", "SendMessage", "https://sqs.us-east-1.amazonaws.com/123/audit-q"),
		}); got != 1 {
			t.Fatalf("SQS different queues: got %d; want 1 (red)", got)
		}
		if got := eval(t, "HTTP", "s1", []*models.Mock{
			sqsMock("s1", "SendMessage", "https://sqs.us-east-1.amazonaws.com/123/orders-q"),
			sqsMock("s2", "SendMessage", "https://sqs.us-east-1.amazonaws.com/123/orders-q"),
		}); got != 0 {
			t.Fatalf("SQS two similar queues: got %d; want 0 (notice)", got)
		}
		if got := eval(t, "PULSAR", "pu1", []*models.Mock{
			pulsarMock("pu1", "SEND", "persistent://t/ns/orders"),
			pulsarMock("pu2", "SEND", "persistent://t/ns/audit"),
		}); got != 1 {
			t.Fatalf("Pulsar different topics: got %d; want 1 (red)", got)
		}
		if got := eval(t, "PULSAR", "pu1", []*models.Mock{
			pulsarMock("pu1", "SEND", "persistent://t/ns/orders"),
			pulsarMock("pu2", "SEND", "persistent://t/ns/orders"),
		}); got != 0 {
			t.Fatalf("Pulsar two similar topics: got %d; want 0 (notice)", got)
		}
		// Unkeyable recording (empty spec) even as the ONLY owned recording -> notice (0), never red.
		unkeyable := &models.Mock{Name: "u1", Kind: models.GENERIC}
		if got := eval(t, "Generic", "u1", []*models.Mock{unkeyable}); got != 0 {
			t.Fatalf("unkeyable recording must stay notice (0), never red; got %d", got)
		}
	})

	t.Run("real_recorder_shapes_mongo_binary_redis_kafka_pg_quoted_http1_op_sqs_query_ondisk", func(t *testing.T) {
		// Real MongoOpMessage ({ SectionSingle msg: ... }, kind-1 + kind-0 two-section),
		// real legacy OpMsg.String(), WireOperation JSON, and MongoOpQuery.
		realMongoMsg := func(name string, sections []string) *models.Mock {
			return &models.Mock{
				Name: name,
				Kind: models.Mongo,
				Spec: models.MockSpec{
					MongoRequests: []models.MongoRequest{{
						Message: &models.MongoOpMessage{Sections: sections},
					}},
				},
			}
		}
		if got := eval(t, "MongoDB", "m1", []*models.Mock{
			realMongoMsg("m1", []string{
				`{ SectionSingle identifier: documents , msgs: [ {"id":1} ] }`,
				`{ SectionSingle msg: {"insert":"orders","ordered":true,"$db":"app"} }`,
			}),
			realMongoMsg("m2", []string{
				`{ SectionSingle msg: {"insert":"audit_log","ordered":true,"$db":"app"} }`,
			}),
		}); got != 1 {
			t.Fatalf("real MongoOpMessage different collections: got %d; want 1 (red)", got)
		}
		if got := eval(t, "MongoDB", "m1", []*models.Mock{
			realMongoMsg("m1", []string{`{ SectionSingle msg: {"insert":"orders","ordered":true,"$db":"app"} }`}),
			realMongoMsg("m2", []string{`{ SectionSingle msg: {"insert":"orders","ordered":true,"$db":"app"} }`}),
		}); got != 0 {
			t.Fatalf("real MongoOpMessage two similar inserts: got %d; want 0 (notice)", got)
		}
		legacyOpMsg := func(name, op string) *models.Mock {
			return &models.Mock{
				Name: name,
				Kind: models.Mongo,
				Spec: models.MockSpec{Metadata: map[string]string{"operation": op}},
			}
		}
		if got := eval(t, "MongoDB", "l1", []*models.Mock{
			legacyOpMsg("l1", `{ OpMsg flags: 0, sections: [{ SectionSingle msg: {"insert":"orders","ordered":true,"$db":"app"} }], checksum: 0 }`),
			legacyOpMsg("l2", `{ OpMsg flags: 0, sections: [{ SectionSingle msg: {"insert":"audit_log","ordered":true,"$db":"app"} }], checksum: 0 }`),
		}); got != 1 {
			t.Fatalf("legacy OpMsg.String() different collections: got %d; want 1 (red)", got)
		}
		if got := eval(t, "MongoDB", "w1", []*models.Mock{
			legacyOpMsg("w1", `{"flag_bits":0,"sections":["{ SectionSingle msg: {\"insert\":\"orders\",\"$db\":\"app\"} }"],"checksum":0}`),
			legacyOpMsg("w2", `{"flag_bits":0,"sections":["{ SectionSingle msg: {\"insert\":\"audit_log\",\"$db\":\"app\"} }"],"checksum":0}`),
		}); got != 1 {
			t.Fatalf("WireOperation JSON different collections: got %d; want 1 (red)", got)
		}
		mongoOpQuery := func(name, fullColl string) *models.Mock {
			return &models.Mock{
				Name: name,
				Kind: models.Mongo,
				Spec: models.MockSpec{
					MongoRequests: []models.MongoRequest{{
						Message: &models.MongoOpQuery{FullCollectionName: fullColl},
					}},
				},
			}
		}
		if got := eval(t, "MongoDB", "q1", []*models.Mock{
			mongoOpQuery("q1", "app.orders"),
			mongoOpQuery("q2", "app.audit_log"),
		}); got != 1 {
			t.Fatalf("MongoOpQuery different collections in same DB: got %d; want 1 (red)", got)
		}

		// Real Redis binary base64 (Type: "binary") two similar SETs -> notice (0), NEVER false red;
		// malformed integer-overflow RESP frame must not panic and must return notice (0).
		redisBinary := func(name, key, val string) *models.Mock {
			resp := fmt.Sprintf("*3\r\n$3\r\nSET\r\n$%d\r\n%s\r\n$%d\r\n%s\r\n", len(key), key, len(val), val)
			return &models.Mock{
				Name: name,
				Kind: models.REDIS,
				Spec: models.MockSpec{
					GenericRequests: []models.Payload{{
						Message: []models.OutputBinary{{
							Type: "binary",
							Data: base64.StdEncoding.EncodeToString([]byte(resp)),
						}},
					}},
				},
			}
		}
		if got := eval(t, "Redis", "rb1", []*models.Mock{
			redisBinary("rb1", "key:alpha", "\xff\xfevalue-1"),
			redisBinary("rb2", "key:alpha", "\xff\xfevalue-2"),
		}); got != 0 {
			t.Fatalf("Redis Type=binary two similar SETs must stay notice (0), never false red; got %d", got)
		}
		if got := eval(t, "Redis", "rb1", []*models.Mock{
			redisBinary("rb1", "key:alpha", "\xff\xfevalue-1"),
			redisBinary("rb2", "key:beta", "\xff\xfevalue-2"),
		}); got != 1 {
			t.Fatalf("Redis Type=binary different keys: got %d; want 1 (red)", got)
		}
		overflowRESP := &models.Mock{
			Name: "rb-overflow",
			Kind: models.REDIS,
			Spec: models.MockSpec{
				GenericRequests: []models.Payload{{
					Message: []models.OutputBinary{{Type: "utf-8", Data: "*1\r\n$9223372036854775807\r\n"}},
				}},
			},
		}
		if got := eval(t, "Redis", "rb-overflow", []*models.Mock{overflowRESP}); got != 0 {
			t.Fatalf("malformed overflow RESP must not panic and must stay notice (0); got %d", got)
		}

		// Real Kafka GenericRequests JSON frame without Metadata["topic"] and real Pulsar GenericRequests JSON.
		realKafka := func(name, apiName, topic string) *models.Mock {
			return &models.Mock{
				Name: name,
				Kind: models.KAFKA,
				Spec: models.MockSpec{
					Metadata: map[string]string{"kafka_api_name": apiName},
					GenericRequests: []models.Payload{{
						Message: []models.OutputBinary{{
							Type: "utf-8",
							Data: fmt.Sprintf(`{"header":{"apiKey":0,"apiVersion":10},"apiKeyName":%q,"body":{"topics":[{"topic":%q}]}}`, apiName, topic),
						}},
					}},
				},
			}
		}
		if got := eval(t, "KAFKA", "rk1", []*models.Mock{
			realKafka("rk1", "Produce", "order-events"),
			realKafka("rk2", "Produce", "audit-events"),
		}); got != 1 {
			t.Fatalf("real Kafka GenericRequests different topics: got %d; want 1 (red)", got)
		}
		if got := eval(t, "KAFKA", "rk1", []*models.Mock{
			realKafka("rk1", "Produce", "order-events"),
			realKafka("rk2", "Produce", "order-events"),
		}); got != 0 {
			t.Fatalf("real Kafka GenericRequests same topic: got %d; want 0 (notice)", got)
		}
		realPulsar := func(name, cmdType, topic string) *models.Mock {
			return &models.Mock{
				Name: name,
				Kind: models.Kind("Pulsar"),
				Spec: models.MockSpec{
					Metadata: map[string]string{"commandType": cmdType},
					GenericRequests: []models.Payload{{
						Message: []models.OutputBinary{{
							Type: "utf-8",
							Data: fmt.Sprintf(`{"commandType":%q,"body":{"topic":%q}}`, cmdType, topic),
						}},
					}},
				},
			}
		}
		if got := eval(t, "Pulsar", "rp1", []*models.Mock{
			realPulsar("rp1", "SEND", "persistent://t/ns/orders"),
			realPulsar("rp2", "SEND", "persistent://t/ns/audit"),
		}); got != 1 {
			t.Fatalf("real Pulsar GenericRequests different topics: got %d; want 1 (red)", got)
		}

		// PostgresV3 double-quoted ORM table names ("invoices" vs "audit_log") via SQLAstHash,
		// MySQL leading + inline /* ... */ comments stripped, and real COM_STMT_PREPARE + COM_STMT_EXECUTE
		// resolved by StatementID without invented Metadata["query"].
		pgQuoted := func(name, sqlNorm, astHash string) *models.Mock {
			return &models.Mock{
				Name: name,
				Kind: models.PostgresV3,
				Spec: models.MockSpec{
					PostgresV3: &models.PostgresV3Spec{
						Type: models.PostgresV3TypeQuery,
						Query: &models.PostgresV3QuerySpec{
							SQLNormalized: sqlNorm,
							SQLAstHash:    astHash,
						},
					},
				},
			}
		}
		if got := eval(t, "PostgresV3", "pq1", []*models.Mock{
			pgQuoted("pq1", `INSERT INTO "invoices" ("amount") VALUES ($1)`, "ast-invoices-insert"),
			pgQuoted("pq2", `INSERT INTO "audit_log" ("amount") VALUES ($1)`, "ast-audit-insert"),
		}); got != 1 {
			t.Fatalf("PostgresV3 double-quoted ORM different tables: got %d; want 1 (red)", got)
		}
		mysqlComment := func(name, q string) *models.Mock {
			return &models.Mock{
				Name: name,
				Kind: models.MySQL,
				Spec: models.MockSpec{
					MySQLRequests: []mysql.Request{{
						PacketBundle: mysql.PacketBundle{
							Message: &mysql.QueryPacket{Query: q},
						},
					}},
				},
			}
		}
		if got := eval(t, "MySQL", "mc1", []*models.Mock{
			mysqlComment("mc1", "/* traceparent=00-abc */ INSERT /* tag=1 */ INTO orders (amount) VALUES (100)"),
			mysqlComment("mc2", "/* traceparent=00-def */ INSERT /* tag=2 */ INTO audit_log (msg) VALUES ('x')"),
		}); got != 1 {
			t.Fatalf("MySQL leading+inline block comment different tables: got %d; want 1 (red)", got)
		}
		// Real MySQL prepared statement execute mocks carry only StatementID + connID
		// (no Metadata["query"]); buildMockLookup resolves them from COM_STMT_PREPARE.
		prepOrders := &models.Mock{
			Name: "prep-orders",
			Kind: models.MySQL,
			Spec: models.MockSpec{
				Metadata: map[string]string{"connID": "c1", "requestOperation": "COM_STMT_PREPARE"},
				MySQLRequests: []mysql.Request{{
					PacketBundle: mysql.PacketBundle{Message: &mysql.StmtPreparePacket{Query: "INSERT INTO orders (amount) VALUES (?)"}},
				}},
				MySQLResponses: []mysql.Response{{
					PacketBundle: mysql.PacketBundle{Message: &mysql.StmtPrepareOkPacket{StatementID: 7}},
				}},
			},
		}
		prepAudit := &models.Mock{
			Name: "prep-audit",
			Kind: models.MySQL,
			Spec: models.MockSpec{
				Metadata: map[string]string{"connID": "c1", "requestOperation": "COM_STMT_PREPARE"},
				MySQLRequests: []mysql.Request{{
					PacketBundle: mysql.PacketBundle{Message: &mysql.StmtPreparePacket{Query: "INSERT INTO audit_log (msg) VALUES (?)"}},
				}},
				MySQLResponses: []mysql.Response{{
					PacketBundle: mysql.PacketBundle{Message: &mysql.StmtPrepareOkPacket{StatementID: 8}},
				}},
			},
		}
		execOrders := &models.Mock{
			Name: "exec-orders",
			Kind: models.MySQL,
			Spec: models.MockSpec{
				Metadata: map[string]string{"connID": "c1", "requestOperation": "COM_STMT_EXECUTE"},
				MySQLRequests: []mysql.Request{{
					PacketBundle: mysql.PacketBundle{Message: &mysql.StmtExecutePacket{StatementID: 7}},
				}},
			},
		}
		execAudit := &models.Mock{
			Name: "exec-audit",
			Kind: models.MySQL,
			Spec: models.MockSpec{
				Metadata: map[string]string{"connID": "c1", "requestOperation": "COM_STMT_EXECUTE"},
				MySQLRequests: []mysql.Request{{
					PacketBundle: mysql.PacketBundle{Message: &mysql.StmtExecutePacket{StatementID: 8}},
				}},
			},
		}
		prepLookup := newMockLookup([]*models.Mock{execOrders, execAudit}, []*models.Mock{prepOrders, prepAudit})
		prepPlan := &exactPlan{
			owned:    map[string][]string{"test-1": {"exec-orders", "exec-audit"}},
			ownedSet: map[string]map[string]bool{"test-1": {"exec-orders": true, "exec-audit": true}},
		}
		if got := recordedValueMismatchCountForTest(prepPlan, "test-1", []models.UnmatchedCall{{
			Protocol:    "MySQL",
			ClosestMock: "exec-orders",
			MatchPhase:  models.MatchPhaseBody,
			FieldDiffs:  []models.MockFieldDiff{{Path: "param.0", Kind: models.DiffKindValueChanged, Expected: "100", Actual: "200"}},
			Kind:        models.MissInTest,
		}}, nil, prepLookup); got != 1 {
			t.Fatalf("real MySQL COM_STMT_EXECUTE resolved via COM_STMT_PREPARE different tables: got %d; want 1 (red)", got)
		}

		// HTTP/1.1 X-Amz-Target (DynamoDB) and SQS Query form-body with path QueueUrl.
		dynamoHTTP := func(name, target string) *models.Mock {
			return &models.Mock{
				Name: name,
				Kind: models.HTTP,
				Spec: models.MockSpec{
					HTTPReq: &models.HTTPReq{
						Method: models.Method("POST"),
						URL:    "https://dynamodb.us-east-1.amazonaws.com/",
						Header: map[string]string{"X-Amz-Target": target},
					},
				},
			}
		}
		if got := eval(t, "HTTP", "d1", []*models.Mock{
			dynamoHTTP("d1", "DynamoDB_20120810.PutItem"),
			dynamoHTTP("d2", "DynamoDB_20120810.UpdateItem"),
		}); got != 1 {
			t.Fatalf("HTTP/1.1 DynamoDB different X-Amz-Target: got %d; want 1 (red)", got)
		}
		sqsQueryForm := func(name, action string) *models.Mock {
			return &models.Mock{
				Name: name,
				Kind: models.HTTP,
				Spec: models.MockSpec{
					HTTPReq: &models.HTTPReq{
						Method: models.Method("POST"),
						URL:    "https://sqs.us-east-1.amazonaws.com/123456789012/orders-q",
						Body:   "Action=" + action + "&MessageBody=hello",
					},
				},
			}
		}
		if got := eval(t, "HTTP", "sq1", []*models.Mock{
			sqsQueryForm("sq1", "SendMessage"),
			sqsQueryForm("sq2", "DeleteMessage"),
		}); got != 1 {
			t.Fatalf("SQS Query form-body different Actions on same queue URL: got %d; want 1 (red)", got)
		}

		// OnDiskView.CallKey(): zero disk reads when test has 0 refused calls,
		// exact key computed on demand when test has a refused call.
		onDiskMock := &models.Mock{
			Name: "disk-1",
			Kind: models.HTTP,
			Spec: models.MockSpec{
				HTTPReq: &models.HTTPReq{Method: models.Method("POST"), URL: "http://orders.svc/orders"},
			},
		}
		src := &countingPayloadSource{mock: onDiskMock.ShallowCopy()}
		onDiskMock.LeavePayloadOnDisk(src, models.PayloadAt{})
		view := onDiskMock.OnDiskView()
		lookup := map[string]mockDisplayInfo{"disk-1": {onDisk: view}}
		plan := &exactPlan{
			owned:    map[string][]string{"test-1": {"disk-1"}},
			ownedSet: map[string]map[string]bool{"test-1": {"disk-1": true}},
		}
		if got := recordedValueMismatchCountForTest(plan, "test-1", nil, nil, lookup); got != 0 || src.loads != 0 {
			t.Fatalf("0 refused calls must perform 0 disk loads; got count=%d loads=%d", got, src.loads)
		}
		if got := recordedValueMismatchCountForTest(plan, "test-1", []models.UnmatchedCall{{
			Protocol:    "HTTP",
			ClosestMock: "disk-1",
			MatchPhase:  models.MatchPhaseBody,
			FieldDiffs:  []models.MockFieldDiff{{Path: "body.amount", Kind: models.DiffKindValueChanged, Expected: "1", Actual: "2"}},
			Kind:        models.MissInTest,
		}}, nil, lookup); got != 1 || src.loads == 0 {
			t.Fatalf("on-demand OnDiskView.CallKey() failed: got count=%d loads=%d; want 1, >0", got, src.loads)
		}
	})
}

type countingPayloadSource struct {
	mock  *models.Mock
	loads int
	mut   models.PayloadMutator
}

func (c *countingPayloadSource) LoadPayload(context.Context, models.PayloadAt) (*models.Mock, error) {
	c.loads++
	return c.mock.ShallowCopy(), nil
}

func (c *countingPayloadSource) SetPayloadMutator(m models.PayloadMutator) { c.mut = m }
func (c *countingPayloadSource) PayloadMutator() models.PayloadMutator     { return c.mut }

// TestCounterpartGate_Scale5000Tests100kRecordings10kWorkers verifies that
// noteWindowOverlaps (with O(1) workerSet + sorted binary search) and 5,000
// test-end counterpart evaluations with 0 refused calls (zero consumed-map
// copy) scale linearly on 5,000 tests, 100,000 recordings, and 10,000 workers.
func TestCounterpartGate_Scale5000Tests100kRecordings10kWorkers(t *testing.T) {
	const (
		numTests   = 5000
		numMocks   = 100000
		numWorkers = 10000
	)
	base := time.Date(2026, 4, 1, 10, 0, 0, 0, time.UTC)
	plan := &exactPlan{
		owned:     make(map[string][]string, numTests),
		ownedSet:  make(map[string]map[string]bool, numTests),
		worker:    make([]models.MockEntry, numWorkers),
		workerSet: make(map[string]struct{}, numWorkers),
	}
	for i := 0; i < numWorkers; i++ {
		name := fmt.Sprintf("worker-%05d", i)
		plan.worker[i] = models.MockEntry{Name: name}
		plan.workerSet[name] = struct{}{}
	}
	testCases := make([]*models.TestCase, numTests)
	results := make([]models.TestResult, numTests)
	for i := 0; i < numTests; i++ {
		tName := fmt.Sprintf("test-%05d", i)
		start := base.Add(time.Duration(i*10) * time.Millisecond)
		testCases[i] = &models.TestCase{
			Name:     tName,
			Kind:     models.HTTP,
			HTTPReq:  models.HTTPReq{Timestamp: start},
			HTTPResp: models.HTTPResp{Timestamp: start.Add(5 * time.Millisecond)},
		}
		results[i] = models.TestResult{TestCaseID: tName, Status: models.TestStatusPassed}
	}
	stored := make([]*models.Mock, numMocks)
	totalConsumed := make(map[string]models.MockState, numMocks/2)
	for i := 0; i < numMocks; i++ {
		var name string
		if i < numWorkers {
			name = fmt.Sprintf("worker-%05d", i)
		} else {
			name = fmt.Sprintf("mock-%06d", i)
			tIdx := i % numTests
			tName := testCases[tIdx].Name
			plan.owned[tName] = append(plan.owned[tName], name)
			if plan.ownedSet[tName] == nil {
				plan.ownedSet[tName] = map[string]bool{}
			}
			plan.ownedSet[tName][name] = true
			if i%2 == 0 {
				totalConsumed[name] = models.MockState{Name: name}
			}
		}
		tIdx := i % numTests
		stored[i] = &models.Mock{
			Name: name,
			Kind: models.HTTP,
			Spec: models.MockSpec{
				ReqTimestampMock: testCases[tIdx].HTTPReq.Timestamp.Add(time.Millisecond),
				HTTPReq: &models.HTTPReq{
					Method: models.Method("POST"),
					URL:    fmt.Sprintf("http://orders.svc:8080/orders/%d", i%50),
				},
			},
		}
	}

	startLookup := time.Now()
	lookup := newMockLookup(stored, nil)
	lookupDur := time.Since(startLookup)

	startOverlaps := time.Now()
	plan.noteWindowOverlaps(testCases, stored)
	overlapDur := time.Since(startOverlaps)

	startVerdicts := time.Now()
	for i := 0; i < numTests; i++ {
		if got := recordedValueMismatchCountForTest(plan, testCases[i].Name, nil, totalConsumed, lookup); got != 0 {
			t.Fatalf("empty calls returned %d; want 0", got)
		}
	}
	if failed := failTestsWithMissesForPlan(plan, results, nil, totalConsumed, lookup); len(failed) != 0 {
		t.Fatalf("failTestsWithMissesForPlan failed %d tests with 0 misses; want 0", len(failed))
	}
	verdictDur := time.Since(startVerdicts)
	t.Logf("scale 5,000 tests / 100,000 recordings / 10,000 workers: buildMockLookup=%v noteWindowOverlaps=%v verdicts=%v", lookupDur, overlapDur, verdictDur)
}

func TestCounterpartGate_SQLNormalizerAndOnDiskMySQLPreparedStmts(t *testing.T) {
	t.Run("mysql_escaped_literals_and_booleans_stay_same_key_no_false_red", func(t *testing.T) {
		m1 := &models.Mock{
			Name: "mysql-esc-1",
			Kind: models.MySQL,
			Spec: models.MockSpec{
				MySQLRequests: []mysql.Request{{
					PacketBundle: mysql.PacketBundle{
						Message: &mysql.QueryPacket{Query: `INSERT INTO events(payload, flag, delta, note) VALUES ('{\"a\":\"b\"}', true, -1, NULL)`},
					},
				}},
			},
		}
		m2 := &models.Mock{
			Name: "mysql-esc-2",
			Kind: models.MySQL,
			Spec: models.MockSpec{
				MySQLRequests: []mysql.Request{{
					PacketBundle: mysql.PacketBundle{
						Message: &mysql.QueryPacket{Query: `INSERT INTO events(payload, flag, delta, note) VALUES ('don\'t', false, 1, 'plain')`},
					},
				}},
			},
		}
		k1, k2 := models.MockCallKey(m1), models.MockCallKey(m2)
		if k1 == "" || k1 != k2 {
			t.Fatalf("escaped/boolean/signed MySQL literals split keys: k1=%q k2=%q", k1, k2)
		}
		plan := &exactPlan{
			owned:    map[string][]string{"t-esc": {"mysql-esc-1", "mysql-esc-2"}},
			ownedSet: map[string]map[string]bool{"t-esc": {"mysql-esc-1": true, "mysql-esc-2": true}},
		}
		lookup := newMockLookup([]*models.Mock{m1, m2}, nil)
		miss := models.UnmatchedCall{
			Protocol:    "MySQL",
			ClosestMock: "mysql-esc-1",
			MatchPhase:  models.MatchPhaseBody,
			FieldDiffs:  []models.MockFieldDiff{{Path: "sql.values[0]", Kind: models.DiffKindValueChanged, Expected: "a", Actual: "b"}},
		}
		if got := recordedValueMismatchCountForTest(plan, "t-esc", []models.UnmatchedCall{miss}, nil, lookup); got != 0 {
			t.Fatalf("two free identical MySQL inserts with escaped literal turned red (%d); want 0 (notice)", got)
		}
	})

	t.Run("mysql_inline_comments_hints_and_pg_quoted_tables_distinct_turn_red", func(t *testing.T) {
		cases := []struct {
			name string
			a, b *models.Mock
		}{
			{
				name: "mysql_inline_dash_comment",
				a: &models.Mock{Name: "a", Kind: models.MySQL, Spec: models.MockSpec{MySQLRequests: []mysql.Request{{PacketBundle: mysql.PacketBundle{
					Message: &mysql.QueryPacket{Query: "INSERT -- order\nINTO invoices(amount) VALUES (100)"},
				}}}}},
				b: &models.Mock{Name: "b", Kind: models.MySQL, Spec: models.MockSpec{MySQLRequests: []mysql.Request{{PacketBundle: mysql.PacketBundle{
					Message: &mysql.QueryPacket{Query: "INSERT -- audit\nINTO audit_log(msg) VALUES ('x')"},
				}}}}},
			},
			{
				name: "mysql_optimizer_hint",
				a: &models.Mock{Name: "a", Kind: models.MySQL, Spec: models.MockSpec{MySQLRequests: []mysql.Request{{PacketBundle: mysql.PacketBundle{
					Message: &mysql.QueryPacket{Query: "INSERT /*+ MAX_EXECUTION_TIME(5000) */ INTO invoices(amount) VALUES (100)"},
				}}}}},
				b: &models.Mock{Name: "b", Kind: models.MySQL, Spec: models.MockSpec{MySQLRequests: []mysql.Request{{PacketBundle: mysql.PacketBundle{
					Message: &mysql.QueryPacket{Query: "INSERT /*+ MAX_EXECUTION_TIME(5000) */ INTO audit_log(amount) VALUES (100)"},
				}}}}},
			},
			{
				name: "mysql_leading_hash_comment",
				a: &models.Mock{Name: "a", Kind: models.MySQL, Spec: models.MockSpec{MySQLRequests: []mysql.Request{{PacketBundle: mysql.PacketBundle{
					Message: &mysql.QueryPacket{Query: "# billing\nINSERT INTO invoices(amount) VALUES (100)"},
				}}}}},
				b: &models.Mock{Name: "b", Kind: models.MySQL, Spec: models.MockSpec{MySQLRequests: []mysql.Request{{PacketBundle: mysql.PacketBundle{
					Message: &mysql.QueryPacket{Query: "# audit\nINSERT INTO audit_log(amount) VALUES (100)"},
				}}}}},
			},
			{
				name: "postgres_v3_quoted_identifiers_without_ast_hash",
				a: &models.Mock{Name: "a", Kind: models.PostgresV3, Spec: models.MockSpec{PostgresV3: &models.PostgresV3Spec{
					Query: &models.PostgresV3QuerySpec{SQLNormalized: `INSERT INTO "invoices" ("amount") VALUES ($1)`},
				}}},
				b: &models.Mock{Name: "b", Kind: models.PostgresV3, Spec: models.MockSpec{PostgresV3: &models.PostgresV3Spec{
					Query: &models.PostgresV3QuerySpec{SQLNormalized: `INSERT INTO "audit_log" ("event") VALUES ($1)`},
				}}},
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				ka, kb := models.MockCallKey(tc.a), models.MockCallKey(tc.b)
				if ka == "" || kb == "" || ka == kb {
					t.Fatalf("keys must be non-empty and distinct: ka=%q kb=%q", ka, kb)
				}
				plan := &exactPlan{
					owned:    map[string][]string{"t": {"a", "b"}},
					ownedSet: map[string]map[string]bool{"t": {"a": true, "b": true}},
				}
				lookup := newMockLookup([]*models.Mock{tc.a, tc.b}, nil)
				miss := models.UnmatchedCall{
					Protocol:    string(tc.a.Kind),
					ClosestMock: "a",
					MatchPhase:  models.MatchPhaseBody,
					FieldDiffs:  []models.MockFieldDiff{{Path: "sql.params[0]", Kind: models.DiffKindValueChanged, Expected: "100", Actual: "999"}},
				}
				if got := recordedValueMismatchCountForTest(plan, "t", []models.UnmatchedCall{miss}, nil, lookup); got != 1 {
					t.Fatalf("got %d; want 1 (red)", got)
				}
			})
		}
	})

	t.Run("ondisk_mysql_prepared_execute_resolves_lazily_and_reused_stmtid_fails_closed", func(t *testing.T) {
		mkPrep := func(name, connID string, stmtID uint32, q string) *models.Mock {
			return &models.Mock{
				Name: name,
				Kind: models.MySQL,
				Spec: models.MockSpec{
					Metadata: map[string]string{"connID": connID},
					MySQLRequests: []mysql.Request{{
						PacketBundle: mysql.PacketBundle{
							Message: &mysql.StmtPreparePacket{Query: q},
						},
					}},
					MySQLResponses: []mysql.Response{{
						PacketBundle: mysql.PacketBundle{
							Message: &mysql.StmtPrepareOkPacket{StatementID: stmtID},
						},
					}},
				},
			}
		}
		mkExec := func(name, connID string, stmtID uint32) *models.Mock {
			return &models.Mock{
				Name: name,
				Kind: models.MySQL,
				Spec: models.MockSpec{
					Metadata: map[string]string{"connID": connID},
					MySQLRequests: []mysql.Request{{
						PacketBundle: mysql.PacketBundle{
							Message: &mysql.StmtExecutePacket{StatementID: stmtID},
						},
					}},
				},
			}
		}

		// 1. Disk-backed (LeavePayloadOnDisk) pre-#4810 COM_STMT_EXECUTE:
		// 0 misses => 0 disk loads; 1 miss => resolves via on-disk prepare => RED.
		prepDisk := mkPrep("prep-disk", "c1", 7, "INSERT INTO invoices(amount) VALUES (?)")
		execDisk := mkExec("exec-disk", "c1", 7)
		otherDisk := mkPrep("prep-other", "c1", 8, "INSERT INTO audit_log(msg) VALUES (?)")
		execOtherDisk := mkExec("exec-other", "c1", 8)
		srcs := []*countingPayloadSource{}
		for _, m := range []*models.Mock{prepDisk, execDisk, otherDisk, execOtherDisk} {
			s := &countingPayloadSource{mock: m.ShallowCopy()}
			srcs = append(srcs, s)
			m.LeavePayloadOnDisk(s, models.PayloadAt{})
		}
		totalLoads := func() int {
			sum := 0
			for _, s := range srcs {
				sum += s.loads
			}
			return sum
		}
		lookup := newMockLookup([]*models.Mock{execDisk, execOtherDisk}, []*models.Mock{prepDisk, otherDisk})
		if n := totalLoads(); n != 0 {
			t.Fatalf("newMockLookup loaded %d on-disk MySQL payloads on 0-miss build; want 0", n)
		}
		plan := &exactPlan{
			owned:    map[string][]string{"t-disk": {"exec-disk", "exec-other"}},
			ownedSet: map[string]map[string]bool{"t-disk": {"exec-disk": true, "exec-other": true}},
		}
		if got := recordedValueMismatchCountForTest(plan, "t-disk", nil, nil, lookup); got != 0 || totalLoads() != 0 {
			t.Fatalf("0-miss verdict loaded %d on-disk payloads (got=%d); want 0, 0", totalLoads(), got)
		}
		miss := models.UnmatchedCall{
			Protocol:    "MySQL",
			ClosestMock: "exec-disk",
			MatchPhase:  models.MatchPhaseBody,
			FieldDiffs:  []models.MockFieldDiff{{Path: "mysql.params[0]", Kind: models.DiffKindValueChanged, Expected: "100", Actual: "250"}},
		}
		if got := recordedValueMismatchCountForTest(plan, "t-disk", []models.UnmatchedCall{miss}, nil, lookup); got != 1 {
			t.Fatalf("on-disk MySQL COM_STMT_EXECUTE mismatch = %d; want 1 (red)", got)
		}

		// 2. StatementID reuse on the same connID (in-memory & on-disk): fails closed to "".
		prepReuse1 := mkPrep("prep-r1", "c2", 1, "INSERT INTO invoices(amount) VALUES (?)")
		prepReuse2 := mkPrep("prep-r2", "c2", 1, "INSERT INTO audit_log(msg) VALUES (?)")
		execReuse := mkExec("exec-reuse", "c2", 1)
		lookupReuse := newMockLookup([]*models.Mock{execReuse}, []*models.Mock{prepReuse1, prepReuse2})
		if gotKey := lookupReuse["exec-reuse"].callKeyOf(); gotKey != "" {
			t.Fatalf("reused (connID, StatementID) resolved to %q; want empty (fail-closed)", gotKey)
		}
	})

	t.Run("mongo_db_http_host_http2_op_and_pulsar_metadata_variants", func(t *testing.T) {
		mDB1 := &models.Mock{Kind: models.Mongo, Spec: models.MockSpec{MongoRequests: []models.MongoRequest{{
			Message: &models.MongoOpMessage{Sections: []string{`{ SectionSingle msg: {"$db":"db1","insert":"orders","documents":[{"x":1}]} }`}},
		}}}}
		mDB2 := &models.Mock{Kind: models.Mongo, Spec: models.MockSpec{MongoRequests: []models.MongoRequest{{
			Message: &models.MongoOpMessage{Sections: []string{`{ SectionSingle msg: {"$db":"db2","insert":"orders","documents":[{"x":1}]} }`}},
		}}}}
		if k1, k2 := models.MockCallKey(mDB1), models.MockCallKey(mDB2); k1 == "" || k2 == "" || k1 == k2 {
			t.Fatalf("Mongo $db separation failed: k1=%q k2=%q", k1, k2)
		}
		hA := &models.Mock{Kind: models.HTTP, Spec: models.MockSpec{HTTPReq: &models.HTTPReq{Method: "POST", URL: "http://api-a.internal/v1/orders"}}}
		hB := &models.Mock{Kind: models.HTTP, Spec: models.MockSpec{HTTPReq: &models.HTTPReq{Method: "POST", URL: "http://api-b.internal/v1/orders"}}}
		if kA, kB := models.MockCallKey(hA), models.MockCallKey(hB); kA == "" || kB == "" || kA == kB {
			t.Fatalf("HTTP host separation failed: kA=%q kB=%q", kA, kB)
		}
		h2A := &models.Mock{Kind: models.HTTP2, Spec: models.MockSpec{HTTP2Req: &models.HTTP2Req{Method: "POST", Authority: "api.internal", URL: "/graphql", Body: `{"operationName":"CreateOrder","query":"mutation CreateOrder { ok }"}`}}}
		h2B := &models.Mock{Kind: models.HTTP2, Spec: models.MockSpec{HTTP2Req: &models.HTTP2Req{Method: "POST", Authority: "api.internal", URL: "/graphql", Body: `{"operationName":"DeleteOrder","query":"mutation DeleteOrder { ok }"}`}}}
		if k2A, k2B := models.MockCallKey(h2A), models.MockCallKey(h2B); k2A == "" || k2B == "" || k2A == k2B {
			t.Fatalf("HTTP/2 GraphQL op label failed: k2A=%q k2B=%q", k2A, k2B)
		}
		pMeta := &models.Mock{Kind: models.Kind("Pulsar"), Spec: models.MockSpec{Metadata: map[string]string{"operation": "SEND persistent://public/default/orders"}}}
		pCmdAndOp := &models.Mock{Kind: models.Kind("Pulsar"), Spec: models.MockSpec{Metadata: map[string]string{"commandType": "SEND", "operation": "SEND persistent://public/default/orders"}}}
		pWS := &models.Mock{Kind: models.Kind("Pulsar"), Spec: models.MockSpec{GenericRequests: []models.Payload{{
			Message: []models.OutputBinary{{Type: "string", Data: "  \n{\"commandType\":\"SEND\",\"topic\":\"persistent://public/default/orders\"}"}},
		}}}}
		if kp1, kp2, kp3 := models.MockCallKey(pMeta), models.MockCallKey(pWS), models.MockCallKey(pCmdAndOp); kp1 == "" || kp1 != kp2 || kp1 != kp3 {
			t.Fatalf("Pulsar metadata/whitespace JSON failed: kp1=%q kp2=%q kp3=%q", kp1, kp2, kp3)
		}
		// Path-only //fees/state must not invent host "fees".
		hPathOnly := &models.Mock{Kind: models.HTTP, Spec: models.MockSpec{HTTPReq: &models.HTTPReq{Method: "GET", URL: "//fees/state", Header: map[string]string{"Host": "api.internal"}}}}
		hNormal := &models.Mock{Kind: models.HTTP, Spec: models.MockSpec{HTTPReq: &models.HTTPReq{Method: "GET", URL: "http://api.internal/fees/state"}}}
		if kP, kN := models.MockCallKey(hPathOnly), models.MockCallKey(hNormal); kP == "" || !strings.Contains(kP, "api.internal") || strings.Contains(kP, "|fees|") || kN == "" {
			t.Fatalf("path-only URL host misparsed: kPathOnly=%q kNormal=%q", kP, kN)
		}
		// Postgres standard '...' literal backslash, E'...' escape string,
		// BETWEEN -5 AND 10 signed literal after keyword, and linear-time
		// multiline bulk INSERT.
		pgPath1 := &models.Mock{Kind: models.PostgresV3, Spec: models.MockSpec{PostgresV3: &models.PostgresV3Spec{Query: &models.PostgresV3QuerySpec{SQLNormalized: `INSERT INTO files(path) VALUES ('C:\data\')`}}}}
		pgPath2 := &models.Mock{Kind: models.PostgresV3, Spec: models.MockSpec{PostgresV3: &models.PostgresV3Spec{Query: &models.PostgresV3QuerySpec{SQLNormalized: `INSERT INTO files(path) VALUES ('C:\other')`}}}}
		pgEsc := &models.Mock{Kind: models.PostgresV3, Spec: models.MockSpec{PostgresV3: &models.PostgresV3Spec{Query: &models.PostgresV3QuerySpec{SQLNormalized: `INSERT INTO files(path) VALUES (E'don\'t')`}}}}
		if k1, k2, k3 := models.MockCallKey(pgPath1), models.MockCallKey(pgPath2), models.MockCallKey(pgEsc); k1 == "" || k1 != k2 || k1 != k3 {
			t.Fatalf("Postgres string literal key mismatch: k1=%q k2=%q k3=%q", k1, k2, k3)
		}
		sqlNeg := &models.Mock{Kind: models.MySQL, Spec: models.MockSpec{MySQLRequests: []mysql.Request{{PacketBundle: mysql.PacketBundle{Message: &mysql.QueryPacket{Query: "SELECT id FROM t WHERE score BETWEEN -5 AND 10"}}}}}}
		sqlPos := &models.Mock{Kind: models.MySQL, Spec: models.MockSpec{MySQLRequests: []mysql.Request{{PacketBundle: mysql.PacketBundle{Message: &mysql.QueryPacket{Query: "SELECT id FROM t WHERE score BETWEEN 5 AND 10"}}}}}}
		if kn, kp := models.MockCallKey(sqlNeg), models.MockCallKey(sqlPos); kn == "" || kn != kp {
			t.Fatalf("signed literal after SQL keyword mismatch: neg=%q pos=%q", kn, kp)
		}
		var bulk strings.Builder
		bulk.WriteString("INSERT INTO items(a, b) VALUES\n")
		for i := 0; i < 4000; i++ {
			if i > 0 {
				bulk.WriteString("\n , ")
			}
			bulk.WriteString("(1 , 'val' )")
		}
		tBulk := time.Now()
		bulkKey := models.MockCallKey(&models.Mock{Kind: models.MySQL, Spec: models.MockSpec{MySQLRequests: []mysql.Request{{PacketBundle: mysql.PacketBundle{Message: &mysql.QueryPacket{Query: bulk.String()}}}}}})
		if bulkKey == "" || time.Since(tBulk) > 2*time.Second {
			t.Fatalf("bulk multiline SQL normalization slow or empty: len=%d elapsed=%v", len(bulkKey), time.Since(tBulk))
		}
	})

	t.Run("ondisk_mysql_non_exec_no_scan_and_reused_stmtid_scans_at_most_once_per_set", func(t *testing.T) {
		mkPrep := func(name, connID string, stmtID uint32, sqlText string) *models.Mock {
			return &models.Mock{
				Name: name,
				Kind: models.MySQL,
				Spec: models.MockSpec{
					Metadata: map[string]string{"connID": connID},
					MySQLRequests: []mysql.Request{{
						PacketBundle: mysql.PacketBundle{Message: &mysql.StmtPreparePacket{Query: sqlText}},
					}},
					MySQLResponses: []mysql.Response{{
						PacketBundle: mysql.PacketBundle{Message: &mysql.StmtPrepareOkPacket{StatementID: stmtID}},
					}},
				},
			}
		}
		mkExec := func(name, connID string, stmtID uint32) *models.Mock {
			return &models.Mock{
				Name: name,
				Kind: models.MySQL,
				Spec: models.MockSpec{
					Metadata: map[string]string{"connID": connID},
					MySQLRequests: []mysql.Request{{
						PacketBundle: mysql.PacketBundle{Message: &mysql.StmtExecutePacket{StatementID: stmtID}},
					}},
				},
			}
		}
		mkPing := func(name string) *models.Mock {
			return &models.Mock{
				Name: name,
				Kind: models.MySQL,
				Spec: models.MockSpec{
					MySQLRequests: []mysql.Request{{
						PacketBundle: mysql.PacketBundle{Message: &mysql.PingPacket{}},
					}},
				},
			}
		}

		// 1. Free COM_PING on a missed test must NOT trigger a full-set scan.
		ping := mkPing("ping-1")
		prepOther := mkPrep("prep-bg", "c1", 9, "SELECT 1")
		pingSrc := &countingPayloadSource{mock: ping.ShallowCopy()}
		bgSrc := &countingPayloadSource{mock: prepOther.ShallowCopy()}
		ping.LeavePayloadOnDisk(pingSrc, models.PayloadAt{})
		prepOther.LeavePayloadOnDisk(bgSrc, models.PayloadAt{})
		lookupPing := newMockLookup([]*models.Mock{ping}, []*models.Mock{prepOther})
		planPing := &exactPlan{
			owned:    map[string][]string{"t1": {"ping-1"}},
			ownedSet: map[string]map[string]bool{"t1": {"ping-1": true}},
		}
		missPing := models.UnmatchedCall{
			Protocol:    "MySQL",
			ClosestMock: "ping-1",
			MatchPhase:  models.MatchPhaseBody,
			FieldDiffs:  []models.MockFieldDiff{{Path: "mysql.cmd", Kind: models.DiffKindValueChanged, Expected: "ping", Actual: "quit"}},
		}
		if got := recordedValueMismatchCountForTest(planPing, "t1", []models.UnmatchedCall{missPing}, nil, lookupPing); got != 0 {
			t.Fatalf("COM_PING mismatch = %d; want 0", got)
		}
		if bgSrc.loads != 0 {
			t.Fatalf("COM_PING triggered full-set scan: unrelated mock loaded %d times; want 0", bgSrc.loads)
		}

		// 2. Reused (connID, StatementID) across TWO missed tests scans at most ONCE per set.
		p1 := mkPrep("p-r1", "c2", 1, "INSERT INTO a(v) VALUES (?)")
		p2 := mkPrep("p-r2", "c2", 1, "INSERT INTO b(v) VALUES (?)")
		e1 := mkExec("e-r1", "c2", 1)
		e2 := mkExec("e-r2", "c2", 1)
		var srcs []*countingPayloadSource
		for _, m := range []*models.Mock{p1, p2, e1, e2} {
			s := &countingPayloadSource{mock: m.ShallowCopy()}
			srcs = append(srcs, s)
			m.LeavePayloadOnDisk(s, models.PayloadAt{})
		}
		lookupReuse := newMockLookup([]*models.Mock{e1, e2}, []*models.Mock{p1, p2})
		planReuse := &exactPlan{
			owned:    map[string][]string{"t1": {"e-r1"}, "t2": {"e-r2"}},
			ownedSet: map[string]map[string]bool{"t1": {"e-r1": true}, "t2": {"e-r2": true}},
		}
		miss1 := models.UnmatchedCall{Protocol: "MySQL", ClosestMock: "e-r1", MatchPhase: models.MatchPhaseBody, FieldDiffs: []models.MockFieldDiff{{Path: "p", Kind: models.DiffKindValueChanged, Expected: "1", Actual: "2"}}}
		miss2 := models.UnmatchedCall{Protocol: "MySQL", ClosestMock: "e-r2", MatchPhase: models.MatchPhaseBody, FieldDiffs: []models.MockFieldDiff{{Path: "p", Kind: models.DiffKindValueChanged, Expected: "1", Actual: "2"}}}
		_ = recordedValueMismatchCountForTest(planReuse, "t1", []models.UnmatchedCall{miss1}, nil, lookupReuse)
		loadsAfterT1 := srcs[0].loads + srcs[1].loads
		_ = recordedValueMismatchCountForTest(planReuse, "t2", []models.UnmatchedCall{miss2}, nil, lookupReuse)
		loadsAfterT2 := srcs[0].loads + srcs[1].loads
		if loadsAfterT2 != loadsAfterT1 {
			t.Fatalf("second missed test re-scanned on-disk MySQL set: loads %d -> %d; want flat", loadsAfterT1, loadsAfterT2)
		}

		// 3. Distinct non-empty connIDs must NOT cross-pollinate via byID.
		pC1 := mkPrep("p-c1", "conn-1", 42, "INSERT INTO invoices(v) VALUES (?)")
		eC2 := mkExec("e-c2", "conn-2", 42)
		lookupCross := newMockLookup([]*models.Mock{eC2}, []*models.Mock{pC1})
		if k := lookupCross["e-c2"].callKeyOf(); k != "" {
			t.Fatalf("distinct connID fell back to another connection's prepare: got %q; want empty", k)
		}
	})

	t.Run("noteWindowOverlaps_preserves_boundary_stamp_for_later_window", func(t *testing.T) {
		t0 := time.Date(2026, 4, 1, 10, 0, 0, 0, time.UTC)
		m1 := &models.Mock{Name: "m1", Kind: models.HTTP, Spec: models.MockSpec{ReqTimestampMock: t0.Add(10 * time.Second)}}
		cases := []*models.TestCase{
			{Name: "T1", Kind: models.HTTP, HTTPReq: models.HTTPReq{Timestamp: t0}, HTTPResp: models.HTTPResp{Timestamp: t0.Add(10 * time.Second)}},
			{Name: "T2", Kind: models.HTTP, HTTPReq: models.HTTPReq{Timestamp: t0.Add(5 * time.Second)}, HTTPResp: models.HTTPResp{Timestamp: t0.Add(10 * time.Second)}},
			{Name: "T3", Kind: models.HTTP, HTTPReq: models.HTTPReq{Timestamp: t0.Add(10 * time.Second)}, HTTPResp: models.HTTPResp{Timestamp: t0.Add(20 * time.Second)}},
		}
		plan := &exactPlan{
			owned: map[string][]string{"T1": {"m1"}},
		}
		plan.noteWindowOverlaps(cases, []*models.Mock{m1})
		if !plan.windowOverlap["T3"] {
			t.Fatalf("T3 was not marked overlapping despite T1's stamp at boundary t0+10s: windowOverlap=%v", plan.windowOverlap)
		}
	})
}
