package http

import (
	"context"
	"testing"

	"go.keploy.io/server/v3/pkg/matcher/learn"
	"go.keploy.io/server/v3/pkg/models"
)

type r24LearnDb struct {
	*learnDb
	recorded []models.ExcusedAbsentHeader
}

func (d *r24LearnDb) HasAbsentNames() bool     { return false }
func (d *r24LearnDb) AbsentNameOK(string) bool { return false }
func (d *r24LearnDb) RecordExcusedAbsentHeaderNames(_ *models.Mock, exc []models.ExcusedAbsentHeader) {
	d.recorded = append(d.recorded, exc...)
}

type r24VarDb struct {
	*varDb
	recorded []models.ExcusedAbsentHeader
}

func (d *r24VarDb) HasAbsentNames() bool     { return false }
func (d *r24VarDb) AbsentNameOK(string) bool { return false }
func (d *r24VarDb) RecordExcusedAbsentHeaderNames(_ *models.Mock, exc []models.ExcusedAbsentHeader) {
	d.recorded = append(d.recorded, exc...)
}

// TestR24_AbsentRequestHeaderBucketExcusedAndRecordedAcrossMatchStages verifies
// that a requestheader bucket entry (e.g. x-custom-trace carried from Round 1
// into Round 2) excuses an absent outgoing header and records it via
// RecordExcusedAbsentHeaderNames across learnMatch, learnedMatch, and
// variableStage, while still rejecting a present header with a mismatched value.
func TestR24_AbsentRequestHeaderBucketExcusedAndRecordedAcrossMatchStages(t *testing.T) {
	t.Cleanup(func() { models.RegisterAbsentHeaderNamePolicy(nil) })
	models.RegisterAbsentHeaderNamePolicy(func(name string, _ []string) bool {
		return name == "x-custom-trace"
	})
	noiseCfg := map[string]map[string][]string{
		"requestheader": {"x-custom-trace": {}},
	}
	bucket := models.ParseRequestHeaderNoise(noiseCfg)
	if bucket.Empty() {
		t.Fatal("expected requestheader bucket for x-custom-trace to be non-empty")
	}

	t.Run("learnMatch excuses absent bucket header and records excusal", func(t *testing.T) {
		h, _, opts := learnOn(t)
		opts.NoiseConfig = noiseCfg
		n := h.newLearnNoise(opts, nil, nil)
		tr := learn.NewTracker()
		tr.Begin()
		ctx := withAbsentHeaderBucket(learn.WithTracker(context.Background(), tr), bucket)

		rec := learnRecorded("mock-learn-1", 0, "POST", "/order/r2-tiny", `{"id":"1"}`,
			map[string]string{"X-Custom-Trace": "trace-r1"}, `{"ok":true}`)
		db := &r24LearnDb{learnDb: &learnDb{perTest: []*models.Mock{rec}, observe: tr.ServedMock}}

		call := live("POST", "/order/r2-tiny", `{"id":"1"}`, map[string]string{})
		served, miss, err := h.learnMatch(ctx, call, db, n, opts)
		if err != nil || served == nil {
			t.Fatalf("learnMatch did not serve mock when x-custom-trace was absent: miss=%+v err=%v", miss, err)
		}
		if len(db.recorded) != 1 || db.recorded[0].Name != "x-custom-trace" || db.recorded[0].Source != models.ExcusedAbsentHeaderSourceBucket {
			t.Fatalf("learnMatch recorded excused absent headers = %+v, want [{Name:x-custom-trace Source:bucket}]", db.recorded)
		}
	})

	t.Run("learnedMatch excuses absent bucket header, records excusal, and rejects present mismatch", func(t *testing.T) {
		ctx := withAbsentHeaderBucket(context.Background(), bucket)
		makeMock := func() *models.Mock {
			m := learnRecorded("mock-learned-1", 0, "POST", "/order/r2-tiny", `{"reqId":"rec-1"}`,
				map[string]string{"X-Custom-Trace": "trace-r1"}, `{"ok":true}`)
			m.Spec.ReqBodyNoise = map[string][]string{"body.reqId": {}}
			return m
		}

		db := &r24VarDb{varDb: &varDb{perTest: []*models.Mock{makeMock()}}}
		ok, stub, diag, err := newHTTP().match(ctx, live("POST", "/order/r2-tiny", `{"reqId":"live-2"}`, map[string]string{}), db, nil, nil, nil, true)
		if err != nil || !ok || stub == nil {
			t.Fatalf("learnedMatch did not serve mock when x-custom-trace was absent: ok=%v diag=%+v err=%v", ok, diag, err)
		}
		if len(db.recorded) != 1 || db.recorded[0].Name != "x-custom-trace" || db.recorded[0].Source != models.ExcusedAbsentHeaderSourceBucket {
			t.Fatalf("learnedMatch recorded excused absent headers = %+v, want [{Name:x-custom-trace Source:bucket}]", db.recorded)
		}

		// Present with a different value must NOT be excused by the absent-only bucket.
		dbMismatch := &r24VarDb{varDb: &varDb{perTest: []*models.Mock{makeMock()}}}
		ok, _, _, err = newHTTP().match(ctx, live("POST", "/order/r2-tiny", `{"reqId":"live-2"}`, map[string]string{"X-Custom-Trace": "wrong-trace"}), dbMismatch, nil, nil, nil, true)
		if err != nil {
			t.Fatalf("match mismatch: %v", err)
		}
		if ok {
			t.Fatal("learnedMatch served mock when x-custom-trace was present with a mismatched value; requestheader bucket must excuse absence only")
		}
	})

	t.Run("variableStage excuses absent bucket header and records excusal", func(t *testing.T) {
		ctx := withAbsentHeaderBucket(context.Background(), bucket)
		m := varMock("mock-var-1", "POST", "http://api.test/order/r2-tiny", `{"id":"ord-111"}`, 200, `{"id":"ord-111"}`, models.MockVariables{
			"id": {Bind: "body.id", Answer: []string{"body.id"}, Recorded: "ord-111", Echo: true},
		})
		m.Spec.HTTPReq.Header["Host"] = "api.test"
		m.Spec.HTTPReq.Header["X-Custom-Trace"] = "trace-r1"

		db := &r24VarDb{varDb: &varDb{perTest: []*models.Mock{m}}}
		ok, stub, diag, err := newHTTP().match(ctx, live("POST", "/order/r2-tiny", `{"id":"ord-222"}`, map[string]string{}), db, nil, nil, nil, true)
		if err != nil || !ok || stub == nil {
			t.Fatalf("variableStage did not serve mock when x-custom-trace was absent: ok=%v diag=%+v err=%v", ok, diag, err)
		}
		if len(db.recorded) != 1 || db.recorded[0].Name != "x-custom-trace" || db.recorded[0].Source != models.ExcusedAbsentHeaderSourceBucket {
			t.Fatalf("variableStage recorded excused absent headers = %+v, want [{Name:x-custom-trace Source:bucket}]", db.recorded)
		}
	})
}
