package http

import (
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/models"
)

type stubTwoStoreMetaDb struct {
	integrations.MockMemDb
	integrations.WindowBackstop
	meta       any
	mocks      []*models.Mock
	rangeCalls int
}

var (
	_ integrations.WindowBackstop    = (*stubTwoStoreMetaDb)(nil)
	_ integrations.RecordedSetRanger = (*stubTwoStoreMetaDb)(nil)
)

func (s *stubTwoStoreMetaDb) WindowGlobalPoolMeta(kind models.Kind) any {
	if kind == models.HTTP {
		return s.meta
	}
	return nil
}

func (s *stubTwoStoreMetaDb) WindowTotalByKind(models.Kind) int {
	return len(s.mocks)
}

func (s *stubTwoStoreMetaDb) RecordedWindowSchedule() []models.TestWindow {
	return nil
}

func (s *stubTwoStoreMetaDb) RangeRecordedSet(kind models.Kind, visit func(string, func() (*models.Mock, error)) bool) (bool, error) {
	s.rangeCalls++
	if kind != models.HTTP {
		return true, nil
	}
	for _, m := range s.mocks {
		cur := m
		if !visit(cur.Name, func() (*models.Mock, error) { return cur, nil }) {
			break
		}
	}
	return true, nil
}

func TestHTTPTwoStoreMergedMeta_HostLoginWallAndRedacted(t *testing.T) {
	base := time.Date(2026, 12, 27, 4, 0, 0, 0, time.UTC)
	testStart := base.Add(10 * time.Minute)

	// Per-test accumulator holds billing host, login-wall Authorization + Set-Cookie, and a redacted URL.
	accPT := newHTTPWindowMetaAccumulator()
	loginMock := &models.Mock{
		Version: models.GetVersion(),
		Name:    "pt-login-1",
		Kind:    models.HTTP,
		Spec: models.MockSpec{
			ReqTimestampMock: testStart.Add(time.Second),
			ResTimestampMock: testStart.Add(2 * time.Second),
			HTTPReq: &models.HTTPReq{
				Method:     models.Method("POST"),
				ProtoMajor: 1,
				ProtoMinor: 1,
				URL:        "http://billing.internal/charge",
				Header: map[string]string{
					"Host":          "billing.internal",
					"Authorization": "Bearer alice-token-001",
				},
			},
			HTTPResp: &models.HTTPResp{
				StatusCode: 200,
				Body:       `{"charged":true}`,
				Header: map[string]string{
					"Content-Length": "16",
					"Set-Cookie":     "sid=alice-cookie-1; Path=/",
				},
			},
		},
	}
	redactedMock := &models.Mock{
		Version: models.GetVersion(),
		Name:    "pt-redacted-1",
		Kind:    models.HTTP,
		Noise:   []string{"^REDACT:secret-99$"},
		Spec: models.MockSpec{
			ReqTimestampMock: testStart.Add(3 * time.Second),
			ResTimestampMock: testStart.Add(4 * time.Second),
			HTTPReq: &models.HTTPReq{
				Method:     models.Method("GET"),
				ProtoMajor: 1,
				ProtoMinor: 1,
				URL:        "http://audit.internal/items/REDACT:secret-99",
				Header:     map[string]string{"Host": "audit.internal"},
			},
			HTTPResp: &models.HTTPResp{StatusCode: 200, Body: `{"ok":true}`},
		},
	}
	accPT.Add(loginMock)
	accPT.Add(redactedMock)

	// Session accumulator holds ONLY plain audit.internal mock (no billing host, no login wall, no redacted URLs).
	accSess := newHTTPWindowMetaAccumulator()
	sessMock := &models.Mock{
		Version: models.GetVersion(),
		Name:    "sess-audit-1",
		Kind:    models.HTTP,
		Spec: models.MockSpec{
			ReqTimestampMock: base.Add(time.Second),
			ResTimestampMock: base.Add(2 * time.Second),
			HTTPReq: &models.HTTPReq{
				Method:     models.Method("GET"),
				ProtoMajor: 1,
				ProtoMinor: 1,
				URL:        "http://audit.internal/health",
				Header:     map[string]string{"Host": "audit.internal"},
			},
			HTTPResp: &models.HTTPResp{StatusCode: 200, Body: `{"ok":true}`},
		},
	}
	accSess.Add(sessMock)

	// 1. Session-only meta has hasLoginWall=false -> httpLoginWallIndexFor short-circuits with 0 scans.
	dbSessOnly := &stubTwoStoreMetaDb{
		meta:  accSess.Result(),
		mocks: []*models.Mock{sessMock},
	}
	_ = httpLoginWallIndexFor(dbSessOnly, nil)
	if dbSessOnly.rangeCalls != 0 {
		t.Fatalf("expected 0 RangeRecordedSet scans when session-only hasLoginWall=false, got %d", dbSessOnly.rangeCalls)
	}

	// 2. Merged session + per-test meta preserves host, login-wall, and redacted-URL flags from per-test store.
	merged := accSess.Result().(integrations.MergeableWindowMeta).MergeWindowMeta(accPT.Result())
	db := &stubTwoStoreMetaDb{
		meta:  merged,
		mocks: []*models.Mock{loginMock, redactedMock, sessMock},
	}

	meta, ok := httpGlobalPoolMetaOf(db)
	if !ok || meta == nil {
		t.Fatalf("expected merged httpGlobalPoolMeta, got ok=%v meta=%v", ok, meta)
	}
	if has, auth := httpGlobalPoolHasHost(db, destination{host: "billing.internal"}); !auth || !has {
		t.Fatalf("expected billing.internal host from per-test store to be authoritative & present, got has=%v auth=%v", has, auth)
	}
	if !meta.hasLoginWall {
		t.Fatalf("expected merged meta.hasLoginWall=true from per-test store")
	}
	if !meta.hasRedactedURL {
		t.Fatalf("expected merged meta.hasRedactedURL=true from per-test store")
	}
	if idx := httpLoginWallIndexFor(db, nil); idx == nil || db.rangeCalls == 0 {
		t.Fatalf("expected merged hasLoginWall=true to run LoginWallIndexFor scan (rangeCalls=%d, idx=%v)", db.rangeCalls, idx)
	}
}
