package http_test

import (
	"fmt"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	httpparser "go.keploy.io/server/v3/pkg/agent/proxy/integrations/http"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// TestHTTP_R4B1_OpenDataWrite_DeliveredFakeAndFallbackOwnNotRefused verifies
// that on a >256-mock data-bearing write shape during an open test:
//  1. When the open test has already been served a PII-masked answer
//     (DeliveredPIIMaskedFakes.HasAny() == true) and holds an unused own write
//     recording whose body carries a masked fake value, the shape bucket
//     WindowEnded fast-refusal path hands off to the masked own-shape fallback
//     instead of returning httpBucketRefuse (502).
//  2. When an open test has no delivered fakes and no matching own recording
//     (fallbackOwn == 0), a foreign never-recorded write still refuses (502) in
//     O(1) without extra full cohort scans.
func TestHTTP_R4B1_OpenDataWrite_DeliveredFakeAndFallbackOwnNotRefused(t *testing.T) {
	base := time.Date(2026, 7, 7, 10, 0, 0, 0, time.UTC)
	liveMoved := time.Date(2026, 12, 29, 14, 0, 0, 0, time.UTC)
	const (
		recDay     = "2026-07-07"
		liveDay    = "2026-12-29"
		numPauses  = 5
		poolSize   = 300
		urlProfile = "http://127.0.0.1:8097/api/r4b1/profile"
		urlWrite   = "http://127.0.0.1:8097/api/r4b1/orders"
	)

	mkUUID := func(prefix string, n int) string {
		return fmt.Sprintf("%s-0000-4000-8000-%012x", prefix, n)
	}
	pauseTS := func(p, j int) time.Time {
		return base.Add(time.Duration(p*60+1)*time.Second + time.Duration(j)*50*time.Millisecond)
	}
	t4OwnTS := func(j int) time.Time {
		return base.Add(time.Duration(3*60+45)*time.Second + time.Duration(j)*200*time.Millisecond)
	}
	mkWriteBody := func(uid, email, day string) string {
		return fmt.Sprintf(`{"order_id":%q,"email":%q,"day":%q}`, uid, email, day)
	}
	buildOutside := func() []*models.Mock {
		perPause := poolSize / numPauses
		out := make([]*models.Mock, 0, poolSize)
		for p := 1; p <= numPauses; p++ {
			for j := 0; j < perPause; j++ {
				seq := (p-1)*perPause + j + 1
				m := makeR5ProdMock(
					fmt.Sprintf("r4b1-out-p%d-%03d", p, j), http.MethodPost,
					urlWrite, "", mkWriteBody(mkUUID("b7000001", seq), "common-out@example.com", recDay),
					fmt.Sprintf(`{"receipt":"out-%d"}`, seq), pauseTS(p, j), false,
				)
				out = append(out, m)
			}
		}
		return out
	}

	t.Run("open_delivered_fake_serves_own_write_not_refused", func(t *testing.T) {
		out := buildOutside()
		profileMock := makeR5ProdMock(
			"r4b1-own-profile", http.MethodGet,
			urlProfile, "", "",
			`{"email":"fake.r4b1@example.com"}`, t4OwnTS(0), true,
		)
		profileMock.Spec.Metadata[models.PIIMetadataKey] = "v1:r4b1deadbeef"
		profileMock.Spec.Metadata[models.PIIFieldsMetadataKey] = "body.email"

		ownWrite := makeR5ProdMock(
			"r4b1-own-write-0", http.MethodPost,
			urlWrite, "", mkWriteBody(mkUUID("d7000001", 1), "rec.masked.r4b1@example.com", recDay),
			`{"receipt":"own-0"}`, t4OwnTS(1), true,
		)
		ownWrite.Spec.Metadata[models.PIIMetadataKey] = "v1:r4b1deadbeef"

		db, _ := buildAuditCountedEnv(t, base, liveMoved, numPauses, out, []*models.Mock{profileMock, ownWrite}, 4, true)
		h := httpparser.New(zap.NewNop())

		// 1. Serve the PII-masked profile response so DeliveredPIIMaskedFakes is populated.
		pCode, pMock, _ := sendR5HTTP(t, h, db, http.MethodGet, urlProfile, "", "")
		if pCode != http.StatusOK || pMock != "r4b1-own-profile" {
			t.Fatalf("profile call: got code=%d mock=%q, want 200 r4b1-own-profile", pCode, pMock)
		}

		// 2. Live write carries a new app-minted order_id and the delivered-fake
		// email returned by profileMock while ownWrite recorded a distinct masked
		// email on a >256-mock write shape. Must match r4b1-own-write-0 via
		// masked own-shape fallback, never 502.
		wCode, wMock, wBody := sendR5HTTP(
			t, h, db, http.MethodPost, urlWrite, "",
			mkWriteBody(mkUUID("e7000001", 99), "fake.r4b1@example.com", liveDay),
		)
		if wCode != http.StatusOK || wMock != "r4b1-own-write-0" {
			t.Fatalf("open write with delivered fake: got code=%d mock=%q body=%q, want 200 r4b1-own-write-0", wCode, wMock, wBody)
		}
	})

	t.Run("open_foreign_write_without_own_or_fakes_o1_refused", func(t *testing.T) {
		out := buildOutside()
		db, fullScans := buildAuditCountedEnv(t, base, liveMoved, numPauses, out, nil, 4, true)
		h := httpparser.New(zap.NewNop())
		fullScans.Store(0)

		for i := 0; i < 5; i++ {
			code, mk, rb := sendR5HTTP(
				t, h, db, http.MethodPost, urlWrite, "",
				mkWriteBody(mkUUID("f7000001", i+1), "common-out@example.com", liveDay),
			)
			if code != http.StatusBadGateway {
				t.Fatalf("call %d: got code=%d mock=%q body=%q, want 502 refusal", i, code, mk, rb)
			}
		}
		if scans := fullScans.Load(); scans > 1 {
			t.Fatalf("expected O(1) refusal with <=1 full scan (index build only), got fullScans=%d", scans)
		}
	})

	t.Run("open_own_write_without_fakes_not_refused", func(t *testing.T) {
		out := buildOutside()
		ownWrite := makeR5ProdMock(
			"r4b1-own-plain-0", http.MethodPost,
			urlWrite, "", mkWriteBody(mkUUID("d7000002", 1), "common-out@example.com", recDay),
			`{"receipt":"own-plain-0"}`, t4OwnTS(1), true,
		)
		db, _ := buildAuditCountedEnv(t, base, liveMoved, numPauses, out, []*models.Mock{ownWrite}, 4, true)
		h := httpparser.New(zap.NewNop())

		wCode, wMock, wBody := sendR5HTTP(
			t, h, db, http.MethodPost, urlWrite, "",
			mkWriteBody(mkUUID("e7000002", 99), "common-out@example.com", liveDay),
		)
		if wCode != http.StatusOK || wMock != "r4b1-own-plain-0" {
			t.Fatalf("open own write without fakes: got code=%d mock=%q body=%q, want 200 r4b1-own-plain-0", wCode, wMock, wBody)
		}
	})

	t.Run("open_200c_unrec_with_delivered_fakes_bounded", func(t *testing.T) {
		out := buildOutside()
		profileMock := makeR5ProdMock(
			"r4b1-own-profile-200c", http.MethodGet,
			urlProfile, "", "",
			`{"email":"fake.r4b1.200c@example.com"}`, t4OwnTS(0), true,
		)
		profileMock.Spec.Metadata[models.PIIMetadataKey] = "v1:r4b1deadbeef"
		profileMock.Spec.Metadata[models.PIIFieldsMetadataKey] = "body.email"

		ownWrite := makeR5ProdMock(
			"r4b1-own-write-200c", http.MethodPost,
			urlWrite, "", mkWriteBody(mkUUID("d7000003", 1), "rec.masked.r4b1.200c@example.com", recDay),
			`{"receipt":"own-200c"}`, t4OwnTS(1), true,
		)
		ownWrite.Spec.Metadata[models.PIIMetadataKey] = "v1:r4b1deadbeef"

		db, _ := buildAuditCountedEnv(t, base, liveMoved, numPauses, out, []*models.Mock{profileMock, ownWrite}, 4, true)
		h := httpparser.New(zap.NewNop())

		pCode, pMock, _ := sendR5HTTP(t, h, db, http.MethodGet, urlProfile, "", "")
		if pCode != http.StatusOK || pMock != "r4b1-own-profile-200c" {
			t.Fatalf("profile call: got code=%d mock=%q, want 200 r4b1-own-profile-200c", pCode, pMock)
		}

		const callers = 200
		var okCnt, refuseCnt atomic.Int32
		start := make(chan struct{})
		var wg sync.WaitGroup
		tStart := time.Now()
		for i := 0; i < callers; i++ {
			wg.Add(1)
			go func(cid int) {
				defer wg.Done()
				<-start
				c, mk, _ := sendR5HTTP(
					t, h, db, http.MethodPost, urlWrite, "",
					mkWriteBody(mkUUID("f7000003", cid+1), "fake.r4b1.200c@example.com", liveDay),
				)
				if c == http.StatusOK && mk == "r4b1-own-write-200c" {
					okCnt.Add(1)
				} else if c == http.StatusBadGateway {
					refuseCnt.Add(1)
				}
			}(i)
		}
		close(start)
		wg.Wait()
		elapsed := time.Since(tStart)
		if okCnt.Load() != 1 || refuseCnt.Load() != callers-1 {
			t.Fatalf("200c with delivered fakes: ok=%d refuse=%d (elapsed=%v), want 1 ok and %d refuse",
				okCnt.Load(), refuseCnt.Load(), elapsed, callers-1)
		}
		if elapsed > 30*time.Second {
			t.Fatalf("200c with delivered fakes too slow: elapsed=%v (>30s)", elapsed)
		}
	})
}
