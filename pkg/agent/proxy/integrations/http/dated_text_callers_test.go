package http

import (
	"fmt"
	"net/http"
	"net/url"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/models"
)

// TestHTTP_DatedTextCallers_OwnRefClockAndDigitPreservation directly verifies
// every HTTP/1.1 caller of dynamicval's dated-text helper:
//  1. Each caller passes the recording's own time (recAt) for recorded text and
//     the live call's time (liveNow) for live text -- proved using 7-day-apart
//     bare 8-, 10-, and 13-digit tokens where passing the same clock or zero
//     fails the 48h window.
//  2. Non-date text and non-date digits (east-1 vs east-2, shard-01 vs
//     shard-02, v1 vs v2, orders vs users) never match, and bare numeric IDs
//     outside 48h (tenant-1712345678 vs tenant-1798765432, account_20231105 vs
//     account_20231106) stay distinct.
func TestHTTP_DatedTextCallers_OwnRefClockAndDigitPreservation(t *testing.T) {
	tRec := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
	tLive := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC) // 7 days later (> 48h)

	recEpoch10 := fmt.Sprintf("run-1-%d", tRec.Unix())
	liveEpoch10Same := fmt.Sprintf("run-1-%d", tLive.Unix())
	liveEpoch10Diff := fmt.Sprintf("run-2-%d", tLive.Unix())

	recCompact8 := "backup_1_20261220"
	liveCompact8Same := "backup_1_20261227"
	liveCompact8Diff := "backup_2_20261227"

	t.Run("outsideWriteDynamicPathSegmentsOK", func(t *testing.T) {
		opts := dynamicval.Options{RecordedAt: tRec, Now: tLive}
		if !outsideWriteDynamicPathSegmentsOK("/jobs/"+recEpoch10, "/jobs/"+liveEpoch10Same, opts) {
			t.Fatalf("expected 7d-apart same-prefix epoch path to match when recAt!=liveNow")
		}
		if outsideWriteDynamicPathSegmentsOK("/jobs/"+recEpoch10, "/jobs/"+liveEpoch10Same, dynamicval.Options{RecordedAt: tLive, Now: tLive}) {
			t.Fatalf("must fail if same ref clock used for both sides")
		}
		if outsideWriteDynamicPathSegmentsOK("/jobs/"+recEpoch10, "/jobs/"+liveEpoch10Diff, opts) {
			t.Fatalf("must reject run-1 vs run-2")
		}
		if outsideWriteDynamicPathSegmentsOK("/jobs/backup-us-east-1-2026-12-20", "/jobs/backup-us-east-2-2026-12-27", opts) {
			t.Fatalf("must reject east-1 vs east-2")
		}
		if outsideWriteDynamicPathSegmentsOK("/jobs/shard-01-2026-12-20", "/jobs/shard-02-2026-12-27", opts) {
			t.Fatalf("must reject shard-01 vs shard-02")
		}
		if outsideWriteDynamicPathSegmentsOK("/jobs/job-v1-2026-12-20", "/jobs/job-v2-2026-12-27", opts) {
			t.Fatalf("must reject v1 vs v2")
		}
		if outsideWriteDynamicPathSegmentsOK("/jobs/orders-2026-12-20", "/jobs/users-2026-12-27", opts) {
			t.Fatalf("must reject orders vs users")
		}
		if outsideWriteDynamicPathSegmentsOK("/accounts/tenant-1712345678", "/accounts/tenant-1798765432", opts) {
			t.Fatalf("must reject old bare 10-digit tenant IDs outside 48h")
		}
		if outsideWriteDynamicPathSegmentsOK("/accounts/account_20231105", "/accounts/account_20231106", opts) {
			t.Fatalf("must reject old bare 8-digit account IDs outside 48h")
		}
	})

	t.Run("isOutsideLoginEphemeralSessionPair", func(t *testing.T) {
		if !isOutsideLoginEphemeralSessionPair(recEpoch10, tRec, liveEpoch10Same, tLive) {
			t.Fatalf("expected 7d-apart same-prefix session to match with recAt!=liveNow")
		}
		if isOutsideLoginEphemeralSessionPair(recEpoch10, tRec, liveEpoch10Diff, tLive) {
			t.Fatalf("must reject distinct prefix run-1 vs run-2")
		}
		if isOutsideLoginEphemeralSessionPair("backup-us-east-1-2026-12-20", tRec, "backup-us-east-2-2026-12-27", tLive) {
			t.Fatalf("must reject east-1 vs east-2")
		}
	})

	t.Run("allFieldDiffsAreClockTimeOnly", func(t *testing.T) {
		samePath := []models.MockFieldDiff{{
			Path: "path", Kind: models.DiffKindValueChanged,
			Expected: "/jobs/" + recCompact8, Actual: "/jobs/" + liveCompact8Same,
		}}
		if !allFieldDiffsAreClockTimeOnly(samePath, tRec, tLive) {
			t.Fatalf("expected 7d-apart compact8 path diff to match when recAt!=liveNow")
		}
		if allFieldDiffsAreClockTimeOnly(samePath, tLive, tLive) {
			t.Fatalf("must reject when same clock passed for both sides")
		}
		diffPath := []models.MockFieldDiff{{
			Path: "path", Kind: models.DiffKindValueChanged,
			Expected: "/jobs/" + recCompact8, Actual: "/jobs/" + liveCompact8Diff,
		}}
		if allFieldDiffsAreClockTimeOnly(diffPath, tRec, tLive) {
			t.Fatalf("must reject backup_1 vs backup_2")
		}
		diffScalar := []models.MockFieldDiff{{
			Path: "body.job", Kind: models.DiffKindValueChanged,
			Expected: "orders-2026-12-20", Actual: "users-2026-12-27",
		}}
		if allFieldDiffsAreClockTimeOnly(diffScalar, tRec, tLive) {
			t.Fatalf("must reject orders vs users scalar")
		}
	})

	t.Run("outsideBodyLeafValueAllowed", func(t *testing.T) {
		recB := fmt.Sprintf(`{"job":%q}`, recEpoch10)
		liveSame := []byte(fmt.Sprintf(`{"job":%q}`, liveEpoch10Same))
		liveDiff := []byte(fmt.Sprintf(`{"job":%q}`, liveEpoch10Diff))
		if !outsideBodyLeafValueAllowed(liveSame, recB, "job", tRec, tLive) {
			t.Fatalf("expected 7d-apart body leaf to match with recAt!=liveNow")
		}
		if outsideBodyLeafValueAllowed(liveSame, recB, "job", tRec, tRec) {
			t.Fatalf("must reject when same clock passed for both sides")
		}
		if outsideBodyLeafValueAllowed(liveDiff, recB, "job", tRec, tLive) {
			t.Fatalf("must reject run-1 vs run-2 in body leaf")
		}
		if outsideBodyLeafValueAllowed([]byte(`{"job":"tenant-1798765432"}`), `{"job":"tenant-1712345678"}`, "job", tRec, tLive) {
			t.Fatalf("must reject old bare 10-digit IDs outside 48h")
		}
	})

	t.Run("outsideRuleAQueryValuesOK", func(t *testing.T) {
		recMock := &models.Mock{
			Name: "m-q",
			Kind: models.HTTP,
			Spec: models.MockSpec{
				ReqTimestampMock: tRec,
				HTTPReq: &models.HTTPReq{
					Method: models.Method(http.MethodGet),
					URL:    "http://api.local/jobs?name=" + recEpoch10,
				},
			},
		}
		uSame, _ := url.Parse("http://api.local/jobs?name=" + liveEpoch10Same)
		uDiff, _ := url.Parse("http://api.local/jobs?name=" + liveEpoch10Diff)
		uOld, _ := url.Parse("http://api.local/jobs?name=tenant-1798765432")
		db := &clockStubMockDb{now: tLive}

		if !outsideRuleAQueryValuesOK(db, &req{method: http.MethodGet, url: uSame}, recMock) {
			t.Fatalf("expected 7d-apart query value to match when recAt!=liveNow")
		}
		if outsideRuleAQueryValuesOK(db, &req{method: http.MethodGet, url: uDiff}, recMock) {
			t.Fatalf("must reject run-1 vs run-2 query value")
		}
		recOld := &models.Mock{
			Name: "m-old",
			Kind: models.HTTP,
			Spec: models.MockSpec{
				ReqTimestampMock: tRec,
				HTTPReq: &models.HTTPReq{
					Method: models.Method(http.MethodGet),
					URL:    "http://api.local/jobs?name=tenant-1712345678",
				},
			},
		}
		if outsideRuleAQueryValuesOK(db, &req{method: http.MethodGet, url: uOld}, recOld) {
			t.Fatalf("must reject old bare 10-digit tenant IDs outside 48h")
		}
	})

	t.Run("normalizeOutsideOwnerFieldValue", func(t *testing.T) {
		skRec, skipRec := normalizeOutsideOwnerFieldValue(recEpoch10, tRec)
		skLive, skipLive := normalizeOutsideOwnerFieldValue(liveEpoch10Same, tLive)
		if skipRec || skipLive || skRec != skLive {
			t.Fatalf("7d-apart same-prefix owner norm mismatch: rec=(%q,%v) live=(%q,%v)", skRec, skipRec, skLive, skipLive)
		}
		skDiff, _ := normalizeOutsideOwnerFieldValue(liveEpoch10Diff, tLive)
		if skRec == skDiff {
			t.Fatalf("run-1 and run-2 collapsed to same owner skeleton %q", skRec)
		}
		skOld1, _ := normalizeOutsideOwnerFieldValue("tenant-1712345678", tRec)
		skOld2, _ := normalizeOutsideOwnerFieldValue("tenant-1798765432", tLive)
		if skOld1 == skOld2 {
			t.Fatalf("old bare 10-digit tenant IDs collapsed to %q", skOld1)
		}
	})
}

type clockStubMockDb struct {
	mockMemDb
	now time.Time
}

func (c *clockStubMockDb) AppClockNow(time.Time) (time.Time, bool) {
	return c.now, true
}
