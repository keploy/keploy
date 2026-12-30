package http

import (
	"bytes"
	"context"
	"fmt"
	"mime/multipart"
	nethttp "net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"

	"go.keploy.io/server/v3/pkg/matcher"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func mkEqualLeafMock(name, method, rawURL, ct, body string, ts time.Time) *models.Mock {
	m := mkDiffMock(name, method, rawURL, ct, body, nil)
	m.Spec.ReqTimestampMock = ts
	return m
}

func buildTestStrictIndex(t *testing.T, mocks []*models.Mock, n strictNoise) (*strictIndex, string) {
	t.Helper()
	ix := buildStrictIndex(1, mocks, nil, n)
	if len(mocks) == 0 {
		t.Fatal("empty mocks")
	}
	return ix, strictKey(mocks[0], n)
}

func assertTopProposal(t *testing.T, label string, proposals []equalLeafProposal, maxEqual int, want *models.Mock) {
	t.Helper()
	if len(proposals) == 0 {
		t.Fatalf("%s: got 0 proposals, want %s first", label, want.Name)
	}
	if proposals[0].mock != want {
		t.Fatalf("%s: proposals[0] = %s (eq=%d, maxEqual=%d), want %s",
			label, proposals[0].mock.Name, proposals[0].equalLeaves, maxEqual, want.Name)
	}
	if maxEqual <= 0 || proposals[0].equalLeaves <= 0 {
		t.Fatalf("%s: expected maxEqual > 0 and proposals[0].equalLeaves > 0, got maxEqual=%d eq=%d",
			label, maxEqual, proposals[0].equalLeaves)
	}
}

func TestEqualLeaf_D1Shapes_17And200_RightOneLast(t *testing.T) {
	h := New(zap.NewNop()).(*HTTP)
	n := h.newStrictNoise(nil, nil, nil)
	ctx := context.Background()
	baseDay := time.Date(2026, 3, 25, 10, 0, 0, 0, time.UTC)

	for _, count := range []int{17, 200} {
		t.Run(fmt.Sprintf("business_date_per_day_%d", count), func(t *testing.T) {
			mocks := make([]*models.Mock, count)
			start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
			for i := 0; i < count; i++ {
				d := start.AddDate(0, 0, i).Format("2006-01-02")
				body := fmt.Sprintf(`{"requestId":"00000000-0000-4000-8000-%012d","checkIn":"%s","tenant":"acme"}`, i+1, d)
				mocks[i] = mkEqualLeafMock(fmt.Sprintf("m%d", i), "POST", "http://api.local/availability", "application/json", body, baseDay)
			}
			ix, key := buildTestStrictIndex(t, mocks, n)
			b, err := ix.equalLeafBucketFor(ctx, key, n)
			if err != nil {
				t.Fatalf("equalLeafBucketFor: %v", err)
			}
			wantDate := start.AddDate(0, 0, count-1).Format("2006-01-02")
			live := mkDiffReq("POST", "http://api.local/availability", "application/json",
				fmt.Sprintf(`{"requestId":"99999999-9999-4999-8999-999999999999","checkIn":"%s","tenant":"acme"}`, wantDate), nil)
			leaves := live.equalLeafHashes(n, baseDay, nil)
			props, maxEq := b.propose(ctx, 1, leaves, nil, 64)
			assertTopProposal(t, "business_date", props, maxEq, mocks[count-1])
		})
	}

	t.Run("slot_per_hour_17", func(t *testing.T) {
		count := 17
		mocks := make([]*models.Mock, count)
		slot0 := time.Date(2026, 3, 26, 10, 0, 0, 0, time.UTC)
		for i := 0; i < count; i++ {
			slot := slot0.Add(time.Duration(i) * time.Hour).Format(time.RFC3339)
			body := fmt.Sprintf(`{"requestId":"00000000-0000-4000-8000-%012d","slot":"%s"}`, i+1, slot)
			mocks[i] = mkEqualLeafMock(fmt.Sprintf("slot-%d", i), "POST", "http://api.local/reservations", "application/json", body, baseDay)
		}
		ix, key := buildTestStrictIndex(t, mocks, n)
		b, err := ix.equalLeafBucketFor(ctx, key, n)
		if err != nil {
			t.Fatalf("equalLeafBucketFor: %v", err)
		}
		// Same-day replay for the last slot.
		lastSlot := slot0.Add(time.Duration(count-1) * time.Hour).Format(time.RFC3339)
		live := mkDiffReq("POST", "http://api.local/reservations", "application/json",
			fmt.Sprintf(`{"requestId":"aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa","slot":"%s"}`, lastSlot), nil)
		props, maxEq := b.propose(ctx, 1, live.equalLeafHashes(n, baseDay, nil), nil, 64)
		assertTopProposal(t, "slot_same_day", props, maxEq, mocks[count-1])

		// Next-day replay at same time of day uniquely ranks slot-16 first.
		nextDaySame := baseDay.AddDate(0, 0, 1)
		nextSlot := slot0.AddDate(0, 0, 1).Add(time.Duration(count-1) * time.Hour).Format(time.RFC3339)
		liveNextSame := mkDiffReq("POST", "http://api.local/reservations", "application/json",
			fmt.Sprintf(`{"requestId":"bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb","slot":"%s"}`, nextSlot), nil)
		propsNextSame, maxEqNextSame := b.propose(ctx, 2, liveNextSame.equalLeafHashes(n, nextDaySame, nil), nil, 64)
		assertTopProposal(t, "slot_next_day", propsNextSame, maxEqNextSame, mocks[count-1])

		// Next-day replay at a shifted hour (+3h) still ranks both same-elapsed
		// (+37h, slot-13) and same-day-slot (+2d 02:00, slot-16) at the top.
		nextDayShifted := baseDay.AddDate(0, 0, 1).Add(3 * time.Hour)
		liveNext := mkDiffReq("POST", "http://api.local/reservations", "application/json",
			fmt.Sprintf(`{"requestId":"cccccccc-cccc-4ccc-8ccc-cccccccccccc","slot":"%s"}`, nextSlot), nil)
		propsNext, maxEqNext := b.propose(ctx, 3, liveNext.equalLeafHashes(n, nextDayShifted, nil), nil, 64)
		if maxEqNext <= 0 || len(propsNext) < 2 || (propsNext[0].mock != mocks[count-1] && propsNext[1].mock != mocks[count-1]) {
			t.Fatalf("slot_next_day_shifted_hour: want slot-16 in top 2, got maxEq=%d top2=%v", maxEqNext, propsNext[:min(2, len(propsNext))])
		}
	})

	t.Run("epoch_10_and_13_digit", func(t *testing.T) {
		count := 17
		mocks10 := make([]*models.Mock, count)
		mocks13 := make([]*models.Mock, count)
		for i := 0; i < count; i++ {
			tVal := baseDay.Add(time.Duration(i+1) * time.Hour)
			b10 := fmt.Sprintf(`{"uuid":"00000000-0000-4000-8000-%012d","exp":%d}`, i+1, tVal.Unix())
			b13 := fmt.Sprintf(`{"uuid":"00000000-0000-4000-8000-%012d","expMs":"%d"}`, i+1, tVal.UnixMilli())
			mocks10[i] = mkEqualLeafMock(fmt.Sprintf("e10-%d", i), "POST", "http://api.local/epoch10", "application/json", b10, baseDay)
			mocks13[i] = mkEqualLeafMock(fmt.Sprintf("e13-%d", i), "POST", "http://api.local/epoch13", "application/json", b13, baseDay)
		}
		ix10, k10 := buildTestStrictIndex(t, mocks10, n)
		b10, err := ix10.equalLeafBucketFor(ctx, k10, n)
		if err != nil {
			t.Fatal(err)
		}
		live10 := mkDiffReq("POST", "http://api.local/epoch10", "application/json",
			fmt.Sprintf(`{"uuid":"cccccccc-cccc-4ccc-8ccc-cccccccccccc","exp":%d}`, baseDay.Add(time.Duration(count)*time.Hour).Unix()), nil)
		p10, me10 := b10.propose(ctx, 1, live10.equalLeafHashes(n, baseDay, nil), nil, 64)
		assertTopProposal(t, "epoch10", p10, me10, mocks10[count-1])

		ix13, k13 := buildTestStrictIndex(t, mocks13, n)
		b13, err := ix13.equalLeafBucketFor(ctx, k13, n)
		if err != nil {
			t.Fatal(err)
		}
		live13 := mkDiffReq("POST", "http://api.local/epoch13", "application/json",
			fmt.Sprintf(`{"uuid":"dddddddd-dddd-4ddd-8ddd-dddddddddddd","expMs":"%d"}`, baseDay.Add(time.Duration(count)*time.Hour).UnixMilli()), nil)
		p13, me13 := b13.propose(ctx, 1, live13.equalLeafHashes(n, baseDay, nil), nil, 64)
		assertTopProposal(t, "epoch13", p13, me13, mocks13[count-1])
	})

	t.Run("suffixed_and_prefixed_uuid", func(t *testing.T) {
		count := 17
		mocks := make([]*models.Mock, count)
		for i := 0; i < count; i++ {
			body := fmt.Sprintf(`{"file":"00000000-0000-4000-8000-%012d.pdf","req":"req-00000000-0000-4000-8000-%012d","tag":"doc-%02d"}`, i+1, i+1, i+1)
			mocks[i] = mkEqualLeafMock(fmt.Sprintf("f-%d", i), "POST", "http://api.local/files", "application/json", body, baseDay)
		}
		ix, key := buildTestStrictIndex(t, mocks, n)
		b, err := ix.equalLeafBucketFor(ctx, key, n)
		if err != nil {
			t.Fatal(err)
		}
		live := mkDiffReq("POST", "http://api.local/files", "application/json",
			fmt.Sprintf(`{"file":"ffffffff-ffff-4fff-8fff-ffffffffffff.pdf","req":"req-eeeeeeee-eeee-4eee-8eee-eeeeeeeeeeee","tag":"doc-%02d"}`, count), nil)
		props, maxEq := b.propose(ctx, 1, live.equalLeafHashes(n, baseDay, nil), nil, 64)
		assertTopProposal(t, "suffixed_prefixed_uuid", props, maxEq, mocks[count-1])
	})

	t.Run("soap_xml_and_2mb_xml", func(t *testing.T) {
		count := 17
		mocks := make([]*models.Mock, count)
		for i := 0; i < count; i++ {
			d := time.Date(2026, 3, 1+i, 0, 0, 0, 0, time.UTC).Format("2006-01-02")
			xmlBody := fmt.Sprintf(`<Envelope><Header><MessageID>00000000-0000-4000-8000-%012d</MessageID></Header><Body><GetQuote><ServiceDate>%s</ServiceDate><Code>Q-%02d</Code></GetQuote></Body></Envelope>`, i+1, d, i+1)
			mocks[i] = mkEqualLeafMock(fmt.Sprintf("soap-%d", i), "POST", "http://api.local/soap", "application/xml", xmlBody, baseDay)
		}
		ix, key := buildTestStrictIndex(t, mocks, n)
		b, err := ix.equalLeafBucketFor(ctx, key, n)
		if err != nil {
			t.Fatal(err)
		}
		live := mkDiffReq("POST", "http://api.local/soap", "application/xml",
			`<Envelope><Header><MessageID>99999999-9999-4999-8999-999999999999</MessageID></Header><Body><GetQuote><ServiceDate>2026-03-17</ServiceDate><Code>Q-17</Code></GetQuote></Body></Envelope>`, nil)
		props, maxEq := b.propose(ctx, 1, live.equalLeafHashes(n, baseDay, nil), nil, 64)
		assertTopProposal(t, "soap_xml", props, maxEq, mocks[count-1])

		// 2 MB XML payload: last recording carries distinct 2 MB blob + new MessageID.
		blobA := strings.Repeat("A", 2*1024*1024)
		blobB := strings.Repeat("B", 2*1024*1024)
		bigMocks := make([]*models.Mock, 4)
		for i := 0; i < 4; i++ {
			blob := blobA
			if i == 3 {
				blob = blobB
			}
			body := fmt.Sprintf(`<Doc><MessageID>00000000-0000-4000-8000-%012d</MessageID><Payload>%s</Payload></Doc>`, i+1, blob)
			bigMocks[i] = mkEqualLeafMock(fmt.Sprintf("bigxml-%d", i), "POST", "http://api.local/bigxml", "text/xml", body, baseDay)
		}
		ixBig, kBig := buildTestStrictIndex(t, bigMocks, n)
		bBig, err := ixBig.equalLeafBucketFor(ctx, kBig, n)
		if err != nil {
			t.Fatal(err)
		}
		liveBig := mkDiffReq("POST", "http://api.local/bigxml", "text/xml",
			fmt.Sprintf(`<Doc><MessageID>99999999-9999-4999-8999-999999999999</MessageID><Payload>%s</Payload></Doc>`, blobB), nil)
		pBig, meBig := bBig.propose(ctx, 1, liveBig.equalLeafHashes(n, baseDay, nil), nil, 64)
		assertTopProposal(t, "2mb_xml", pBig, meBig, bigMocks[3])
	})

	t.Run("ndjson_and_300kb_text", func(t *testing.T) {
		count := 17
		ndMocks := make([]*models.Mock, count)
		for i := 0; i < count; i++ {
			body := fmt.Sprintf("{\"id\":\"00000000-0000-4000-8000-%012d\",\"event\":\"open\"}\n{\"id\":\"11111111-1111-4111-8111-%012d\",\"batch\":\"batch-%02d\"}\n", i+1, i+1, i+1)
			ndMocks[i] = mkEqualLeafMock(fmt.Sprintf("nd-%d", i), "POST", "http://api.local/ndjson", "application/x-ndjson", body, baseDay)
		}
		ixND, kND := buildTestStrictIndex(t, ndMocks, n)
		bND, err := ixND.equalLeafBucketFor(ctx, kND, n)
		if err != nil {
			t.Fatal(err)
		}
		liveND := mkDiffReq("POST", "http://api.local/ndjson", "application/x-ndjson",
			"{\"id\":\"aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa\",\"event\":\"open\"}\n{\"id\":\"bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb\",\"batch\":\"batch-17\"}\n", nil)
		pND, meND := bND.propose(ctx, 1, liveND.equalLeafHashes(n, baseDay, nil), nil, 64)
		assertTopProposal(t, "ndjson", pND, meND, ndMocks[count-1])

		// 300 KB plain text with 1 changed UUID line and distinct body lines per recording.
		commonBlock := strings.Repeat("common-line-content-0123456789abcdef0123456789abcdef\n", 5500) // ~291 KB
		txtMocks := make([]*models.Mock, count)
		for i := 0; i < count; i++ {
			uniqueTail := strings.Repeat(fmt.Sprintf("document-body-section-%02d-payload-data\n", i+1), 400) // >15 KB
			body := fmt.Sprintf("request-id: 00000000-0000-4000-8000-%012d\n%s%s", i+1, commonBlock, uniqueTail)
			txtMocks[i] = mkEqualLeafMock(fmt.Sprintf("txt-%d", i), "POST", "http://api.local/text", "text/plain", body, baseDay)
		}
		ixTxt, kTxt := buildTestStrictIndex(t, txtMocks, n)
		bTxt, err := ixTxt.equalLeafBucketFor(ctx, kTxt, n)
		if err != nil {
			t.Fatal(err)
		}
		liveTail := strings.Repeat("document-body-section-17-payload-data\n", 400)
		liveTxt := mkDiffReq("POST", "http://api.local/text", "text/plain",
			fmt.Sprintf("request-id: ffffffff-ffff-4fff-8fff-ffffffffffff\n%s%s", commonBlock, liveTail), nil)
		pTxt, meTxt := bTxt.propose(ctx, 1, liveTxt.equalLeafHashes(n, baseDay, nil), nil, 64)
		assertTopProposal(t, "300kb_text", pTxt, meTxt, txtMocks[count-1])
	})

	t.Run("items_array_noise", func(t *testing.T) {
		count := 17
		rawNoise := map[string][]string{"items[].x": nil}
		nArr := strictNoise{
			body:             matcher.NewNoiseLookup(rawNoise),
			userBodyNoiseRaw: rawNoise,
		}
		mocks := make([]*models.Mock, count)
		for i := 0; i < count; i++ {
			// items[].x is noisy (matches across wrong recordings if not skipped!);
			// items[].sku is static and identifies the right recording.
			xVal := "same-noise"
			if i == count-1 {
				xVal = "different-noise-on-right-rec"
			}
			body := fmt.Sprintf(`{"items":[{"x":"%s","sku":"SKU-%02d"}]}`, xVal, i+1)
			mocks[i] = mkEqualLeafMock(fmt.Sprintf("arr-%d", i), "POST", "http://api.local/cart", "application/json", body, baseDay)
		}
		ix, key := buildTestStrictIndex(t, mocks, nArr)
		b, err := ix.equalLeafBucketFor(ctx, key, nArr)
		if err != nil {
			t.Fatal(err)
		}
		// Live sends x="same-noise" (matching wrong recordings' raw x) + sku="SKU-17".
		// Because items[].x is noise, it MUST be omitted so SKU-17 wins cleanly.
		live := mkDiffReq("POST", "http://api.local/cart", "application/json",
			`{"items":[{"x":"same-noise","sku":"SKU-17"}]}`, nil)
		props, maxEq := b.propose(ctx, 1, live.equalLeafHashes(nArr, baseDay, nil), nil, 64)
		assertTopProposal(t, "items_array_noise", props, maxEq, mocks[count-1])
	})

	t.Run("2mb_multipart_fileA_vs_fileB", func(t *testing.T) {
		buildMP := func(uuid string, fileData []byte) (string, string) {
			var buf bytes.Buffer
			mw := multipart.NewWriter(&buf)
			_ = mw.WriteField("requestId", uuid)
			fw, _ := mw.CreateFormFile("file", "upload.bin")
			_, _ = fw.Write(fileData)
			_ = mw.Close()
			return mw.FormDataContentType(), buf.String()
		}
		fileA := bytes.Repeat([]byte("A"), 2*1024*1024)
		fileB := bytes.Repeat([]byte("B"), 2*1024*1024)
		count := 17
		mocks := make([]*models.Mock, count)
		for i := 0; i < count; i++ {
			data := fileA
			if i == count-1 {
				data = fileB
			}
			ct, body := buildMP(fmt.Sprintf("00000000-0000-4000-8000-%012d", i+1), data)
			mocks[i] = mkEqualLeafMock(fmt.Sprintf("mp-%d", i), "POST", "http://api.local/upload", ct, body, baseDay)
		}
		ix, key := buildTestStrictIndex(t, mocks, n)
		b, err := ix.equalLeafBucketFor(ctx, key, n)
		if err != nil {
			t.Fatal(err)
		}
		liveCT, liveBody := buildMP("99999999-9999-4999-8999-999999999999", fileB)
		live := mkDiffReq("POST", "http://api.local/upload", liveCT, liveBody, nil)
		liveLeaves := live.equalLeafHashes(n, baseDay, nil)
		props, maxEq := b.propose(ctx, 1, liveLeaves, nil, 64)
		assertTopProposal(t, "2mb_multipart", props, maxEq, mocks[count-1])
		if eqB, eqA := b.equalLeavesOf(liveLeaves, mocks[count-1]), b.equalLeavesOf(liveLeaves, mocks[0]); eqB <= eqA {
			t.Fatalf("expected equalLeavesOf(fileB)=%d > equalLeavesOf(fileA)=%d", eqB, eqA)
		}
	})

	t.Run("query_with_semicolon_and_bad_percent", func(t *testing.T) {
		count := 17
		mocks := make([]*models.Mock, count)
		for i := 0; i < count; i++ {
			u := fmt.Sprintf("http://api.local/orders?filter=a;b&bad=%%zz&req=00000000-0000-4000-8000-%012d&label=LBL-%02d", i+1, i+1)
			mocks[i] = mkEqualLeafMock(fmt.Sprintf("q-%d", i), "GET", u, "", "", baseDay)
		}
		ix, key := buildTestStrictIndex(t, mocks, n)
		b, err := ix.equalLeafBucketFor(ctx, key, n)
		if err != nil {
			t.Fatal(err)
		}
		live := mkDiffReq("GET", "http://api.local/orders?filter=a;b&bad=%zz&req=99999999-9999-4999-8999-999999999999&label=LBL-17", "", "", nil)
		props, maxEq := b.propose(ctx, 1, live.equalLeafHashes(n, baseDay, nil), nil, 64)
		assertTopProposal(t, "query_semicolon_bad_percent", props, maxEq, mocks[count-1])
	})

	t.Run("json_inside_string", func(t *testing.T) {
		count := 17
		mocks := make([]*models.Mock, count)
		for i := 0; i < count; i++ {
			inner := fmt.Sprintf(`{\"uuid\":\"00000000-0000-4000-8000-%012d\",\"kind\":\"K-%02d\"}`, i+1, i+1)
			body := fmt.Sprintf(`{"payload":"%s"}`, inner)
			mocks[i] = mkEqualLeafMock(fmt.Sprintf("emb-%d", i), "POST", "http://api.local/embed", "application/json", body, baseDay)
		}
		ix, key := buildTestStrictIndex(t, mocks, n)
		b, err := ix.equalLeafBucketFor(ctx, key, n)
		if err != nil {
			t.Fatal(err)
		}
		live := mkDiffReq("POST", "http://api.local/embed", "application/json",
			`{"payload":"{\"uuid\":\"99999999-9999-4999-8999-999999999999\",\"kind\":\"K-17\"}"}`, nil)
		props, maxEq := b.propose(ctx, 1, live.equalLeafHashes(n, baseDay, nil), nil, 64)
		assertTopProposal(t, "json_inside_string", props, maxEq, mocks[count-1])
	})
}

func TestEqualLeaf_D8_DatesClockDistanceAndInbound(t *testing.T) {
	h := New(zap.NewNop()).(*HTTP)
	n := h.newStrictNoise(nil, nil, nil)
	ctx := context.Background()
	day24 := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	day25 := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)

	t.Run("StayNight_2nights_08UTC_and_12UTC_plus1d_and_plus3d", func(t *testing.T) {
		for _, hour := range []int{8, 12} {
			for _, shiftDays := range []int{1, 3} {
				recClk := time.Date(2026, 12, 24, hour, 0, 0, 0, time.UTC)
				repClk := recClk.AddDate(0, 0, shiftDays)
				r1 := mkEqualLeafMock("night-24", "POST", "http://api.local/stay", "application/json",
					`{"id":"00000000-0000-4000-8000-000000000001","night":"2026-12-24"}`, recClk)
				r2 := mkEqualLeafMock("night-25", "POST", "http://api.local/stay", "application/json",
					`{"id":"00000000-0000-4000-8000-000000000002","night":"2026-12-25"}`, recClk)
				r3 := mkEqualLeafMock("night-26", "POST", "http://api.local/stay", "application/json",
					`{"id":"00000000-0000-4000-8000-000000000003","night":"2026-12-26"}`, recClk)
				ix, key := buildTestStrictIndex(t, []*models.Mock{r1, r2, r3}, n)
				b, err := ix.equalLeafBucketFor(ctx, key, n)
				if err != nil {
					t.Fatal(err)
				}
				// Live call 1 sends repClk's "today": same-distance r1 MUST rank #1!
				// When shiftDays==1, raw-equal r2 is ALSO proposed at #2 so the judge sees both.
				live1 := mkDiffReq("POST", "http://api.local/stay", "application/json",
					fmt.Sprintf(`{"id":"aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa","night":"%s"}`, repClk.Format("2006-01-02")), nil)
				p1, me1 := b.propose(ctx, 1, live1.equalLeafHashes(n, repClk, nil), nil, 64)
				assertTopProposal(t, fmt.Sprintf("nights2_h%d_d%d_c1", hour, shiftDays), p1, me1, r1)
				if shiftDays == 1 && (len(p1) < 2 || p1[1].mock != r2) {
					t.Fatalf("h%d +1d: expected raw-equal r2 at proposals[1], got %+v", hour, p1)
				}
				// Live call 2 sends repClk+1d: same-distance r2 MUST rank #1!
				live2 := mkDiffReq("POST", "http://api.local/stay", "application/json",
					fmt.Sprintf(`{"id":"bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb","night":"%s"}`, repClk.AddDate(0, 0, 1).Format("2006-01-02")), nil)
				p2, me2 := b.propose(ctx, 1, live2.equalLeafHashes(n, repClk, nil), nil, 64)
				assertTopProposal(t, fmt.Sprintf("nights2_h%d_d%d_c2", hour, shiftDays), p2, me2, r2)
			}
		}
	})

	t.Run("StayNight_7nights_08UTC_and_12UTC_plus1d_plus3d_sameday", func(t *testing.T) {
		for _, hour := range []int{8, 12} {
			recClk := time.Date(2026, 12, 24, hour, 0, 0, 0, time.UTC)
			mocks := make([]*models.Mock, 7)
			for i := 0; i < 7; i++ {
				d := recClk.AddDate(0, 0, i).Format("2006-01-02")
				body := fmt.Sprintf(`{"id":"00000000-0000-4000-8000-%012d","night":"%s"}`, i+1, d)
				mocks[i] = mkEqualLeafMock(fmt.Sprintf("stay-%d", i), "POST", "http://api.local/stay7", "application/json", body, recClk)
			}
			ix, key := buildTestStrictIndex(t, mocks, n)
			b, err := ix.equalLeafBucketFor(ctx, key, n)
			if err != nil {
				t.Fatal(err)
			}
			for _, shiftDays := range []int{0, 1, 3} {
				repClk := recClk.AddDate(0, 0, shiftDays)
				for i := 0; i < 7; i++ {
					d := repClk.AddDate(0, 0, i).Format("2006-01-02")
					live := mkDiffReq("POST", "http://api.local/stay7", "application/json",
						fmt.Sprintf(`{"id":"aaaaaaaa-aaaa-4aaa-8aaa-%012d","night":"%s"}`, i+1, d), nil)
					props, maxEq := b.propose(ctx, uint64(hour*10+shiftDays+1), live.equalLeafHashes(n, repClk, nil), nil, 64)
					assertTopProposal(t, fmt.Sprintf("stay7_h%d_d%d_%d", hour, shiftDays, i), props, maxEq, mocks[i])
				}
			}
		}
	})

	t.Run("nightsfix_7_fixed_consecutive_dates_in_order_next_day", func(t *testing.T) {
		recClk := time.Date(2026, 12, 24, 8, 0, 0, 0, time.UTC)
		repClk := time.Date(2026, 12, 25, 8, 0, 0, 0, time.UTC)
		mocks := make([]*models.Mock, 7)
		for i := 0; i < 7; i++ {
			d := recClk.AddDate(0, 0, i).Format("2006-01-02")
			body := fmt.Sprintf(`{"id":"00000000-0000-4000-8000-%012d","night":"%s"}`, i+1, d)
			mocks[i] = mkEqualLeafMock(fmt.Sprintf("fix-%d", i), "POST", "http://api.local/nightsfix", "application/json", body, recClk)
		}
		ix, key := buildTestStrictIndex(t, mocks, n)
		b, err := ix.equalLeafBucketFor(ctx, key, n)
		if err != nil {
			t.Fatal(err)
		}
		spent := map[*models.Mock]bool{}
		isFree := func(m *models.Mock) bool { return !spent[m] }
		// Asked in order 24..30 one day later with new UUIDs: call 0 has no
		// DATE_DIST match -> RAW_DATE proposes fix-0; call i finds fix-(i-1)
		// already served -> RAW_DATE proposes fix-i at #1!
		for i := 0; i < 7; i++ {
			d := recClk.AddDate(0, 0, i).Format("2006-01-02")
			live := mkDiffReq("POST", "http://api.local/nightsfix", "application/json",
				fmt.Sprintf(`{"id":"cccccccc-cccc-4ccc-8ccc-%012d","night":"%s"}`, i+1, d), nil)
			props, maxEq := b.propose(ctx, 1, live.equalLeafHashes(n, repClk, nil), isFree, 64)
			assertTopProposal(t, fmt.Sprintf("nightsfix_%d", i), props, maxEq, mocks[i])
			spent[mocks[i]] = true
			b.noteClaimed(1, mocks[i])
		}
	})

	t.Run("nightsdb_dates_from_earlier_answer_next_day", func(t *testing.T) {
		recClk := time.Date(2026, 12, 24, 8, 0, 0, 0, time.UTC)
		repClk := time.Date(2026, 12, 25, 8, 0, 0, 0, time.UTC)
		mocks := make([]*models.Mock, 7)
		for i := 0; i < 7; i++ {
			d := recClk.AddDate(0, 0, i).Format("2006-01-02")
			body := fmt.Sprintf(`{"id":"00000000-0000-4000-8000-%012d","night":"%s"}`, i+1, d)
			mocks[i] = mkEqualLeafMock(fmt.Sprintf("db-%d", i), "POST", "http://api.local/nightsdb", "application/json", body, recClk)
		}
		ix, key := buildTestStrictIndex(t, mocks, n)
		b, err := ix.equalLeafBucketFor(ctx, key, n)
		if err != nil {
			t.Fatal(err)
		}
		// Date came from an earlier DB answer (knownFromInbound returns true):
		// even out of order (last date first!), RAW_DATE proposes exact match #1!
		targetDate := recClk.AddDate(0, 0, 5).Format("2006-01-02")
		live := mkDiffReq("POST", "http://api.local/nightsdb", "application/json",
			fmt.Sprintf(`{"id":"dddddddd-dddd-4ddd-8ddd-dddddddddddd","night":"%s"}`, targetDate), nil)
		knownFromDB := func(v string) bool { return v == targetDate }
		props, maxEq := b.propose(ctx, 1, live.equalLeafHashes(n, repClk, knownFromDB), nil, 64)
		assertTopProposal(t, "nightsdb_out_of_order", props, maxEq, mocks[5])
	})

	t.Run("fixed_business_date_non_inbound_next_day", func(t *testing.T) {
		// 17 non-consecutive fixed business dates (not in inbound request),
		// replayed +1d later: no free DATE_DIST exists, RAW_DATE proposes #17 at #1.
		count := 17
		mocks := make([]*models.Mock, count)
		baseBiz := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
		for i := 0; i < count; i++ {
			d := baseBiz.AddDate(0, 0, i*5).Format("2006-01-02")
			body := fmt.Sprintf(`{"id":"00000000-0000-4000-8000-%012d","checkIn":"%s"}`, i+1, d)
			mocks[i] = mkEqualLeafMock(fmt.Sprintf("nbiz-%d", i), "POST", "http://api.local/nbiz", "application/json", body, day24)
		}
		ix, key := buildTestStrictIndex(t, mocks, n)
		b, err := ix.equalLeafBucketFor(ctx, key, n)
		if err != nil {
			t.Fatal(err)
		}
		wantDate := baseBiz.AddDate(0, 0, (count-1)*5).Format("2006-01-02")
		live := mkDiffReq("POST", "http://api.local/nbiz", "application/json",
			fmt.Sprintf(`{"id":"eeeeeeee-eeee-4eee-8eee-eeeeeeeeeeee","checkIn":"%s"}`, wantDate), nil)
		props, maxEq := b.propose(ctx, 1, live.equalLeafHashes(n, day25, nil), nil, 64)
		assertTopProposal(t, "fixed_business_date_non_inbound_next_day", props, maxEq, mocks[count-1])
	})

	t.Run("fixed_business_date_known_from_inbound_next_day", func(t *testing.T) {
		count := 17
		mocks := make([]*models.Mock, count)
		for i := 0; i < count; i++ {
			d := fmt.Sprintf("2026-03-%02d", i+1)
			body := fmt.Sprintf(`{"id":"00000000-0000-4000-8000-%012d","checkIn":"%s"}`, i+1, d)
			mocks[i] = mkEqualLeafMock(fmt.Sprintf("biz-%d", i), "POST", "http://api.local/book", "application/json", body, day24)
		}
		ix, key := buildTestStrictIndex(t, mocks, n)
		b, err := ix.equalLeafBucketFor(ctx, key, n)
		if err != nil {
			t.Fatal(err)
		}
		// Replayed 1 day later with checkIn known from test's own inbound request -> exact raw match.
		live := mkDiffReq("POST", "http://api.local/book", "application/json",
			`{"id":"ffffffff-ffff-4fff-8fff-ffffffffffff","checkIn":"2026-03-17"}`, nil)
		known := func(v string) bool { return v == "2026-03-17" }
		props, maxEq := b.propose(ctx, 1, live.equalLeafHashes(n, day25, known), nil, 64)
		assertTopProposal(t, "fixed_inbound_date", props, maxEq, mocks[count-1])
	})

	t.Run("fixed_historical_date_beyond_400d_horizon", func(t *testing.T) {
		count := 17
		mocks := make([]*models.Mock, count)
		for i := 0; i < count; i++ {
			d := fmt.Sprintf("2024-01-%02d", i+1)
			body := fmt.Sprintf(`{"id":"00000000-0000-4000-8000-%012d","reportDate":"%s"}`, i+1, d)
			mocks[i] = mkEqualLeafMock(fmt.Sprintf("hist-%d", i), "POST", "http://api.local/hist", "application/json", body, day24)
		}
		ix, key := buildTestStrictIndex(t, mocks, n)
		b, err := ix.equalLeafBucketFor(ctx, key, n)
		if err != nil {
			t.Fatal(err)
		}
		live := mkDiffReq("POST", "http://api.local/hist", "application/json",
			`{"id":"ffffffff-ffff-4fff-8fff-ffffffffffff","reportDate":"2024-01-17"}`, nil)
		props, maxEq := b.propose(ctx, 1, live.equalLeafHashes(n, day25, nil), nil, 64)
		assertTopProposal(t, "historical_fixed_date", props, maxEq, mocks[count-1])
	})

	t.Run("expiry_plus3d_vs_plus7d_next_day", func(t *testing.T) {
		count := 17
		mocks := make([]*models.Mock, count)
		for i := 0; i < count; i++ {
			days := 3
			if i == count-1 {
				days = 7
			}
			exp := day24.AddDate(0, 0, days).Format(time.RFC3339)
			created := day24.Format(time.RFC3339)
			body := fmt.Sprintf(`{"id":"00000000-0000-4000-8000-%012d","createdAt":"%s","expiresAt":"%s"}`, i+1, created, exp)
			mocks[i] = mkEqualLeafMock(fmt.Sprintf("tok-%d", i), "POST", "http://api.local/tokens", "application/json", body, day24)
		}
		ix, key := buildTestStrictIndex(t, mocks, n)
		b, err := ix.equalLeafBucketFor(ctx, key, n)
		if err != nil {
			t.Fatal(err)
		}
		// Replay on day25 sending +7d expiry (with 2s jitter): must propose the +7d recording!
		live := mkDiffReq("POST", "http://api.local/tokens", "application/json",
			fmt.Sprintf(`{"id":"99999999-9999-4999-8999-999999999999","createdAt":"%s","expiresAt":"%s"}`,
				day25.Add(2*time.Second).Format(time.RFC3339),
				day25.AddDate(0, 0, 7).Add(2*time.Second).Format(time.RFC3339)), nil)
		props, maxEq := b.propose(ctx, 1, live.equalLeafHashes(n, day25, nil), nil, 64)
		assertTopProposal(t, "expiry_plus7d", props, maxEq, mocks[count-1])
	})
}

func TestEqualLeaf_D4_PoolIdentityAndNoteClaimedCursor(t *testing.T) {
	h := New(zap.NewNop()).(*HTTP)
	n := h.newStrictNoise(nil, nil, nil)
	ctx := context.Background()
	ts := time.Date(2026, 3, 25, 10, 0, 0, 0, time.UTC)

	count := 40
	fullBucket := make([]*models.Mock, count)
	for i := 0; i < count; i++ {
		body := fmt.Sprintf(`{"uuid":"00000000-0000-4000-8000-%012d","label":"LBL-%03d"}`, i+1, i+1)
		fullBucket[i] = mkEqualLeafMock(fmt.Sprintf("pool-%d", i), "POST", "http://api.local/events", "application/json", body, ts)
	}
	dynIx := &dynamicPoolBucketIndex{
		byMethodPath: map[string][]*models.Mock{"POST /events": fullBucket},
	}
	b, err := dynIx.equalLeafBucketFor(ctx, "POST /events", fullBucket, n)
	if err != nil {
		t.Fatal(err)
	}

	// Simulate consuming earlier recordings in a pool without exact view.
	spent := map[*models.Mock]bool{}
	isFree := func(m *models.Mock) bool { return !spent[m] }

	// Propose without calling noteClaimed: cursor MUST NOT advance.
	liveUnmatched := mkDiffReq("POST", "http://api.local/events", "application/json",
		`{"uuid":"aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa","label":"UNKNOWN"}`, nil)
	unmatchedLeaves := liveUnmatched.equalLeafHashes(n, ts, nil)
	p1, me1 := b.propose(ctx, 7, unmatchedLeaves, isFree, 4)
	if me1 != 0 || len(p1) != 4 || p1[0].mock != fullBucket[0] {
		t.Fatalf("before noteClaimed: got first=%v me=%d, want pool-0", p1[0].mock.Name, me1)
	}
	// Repeat propose without noteClaimed: MUST still start at pool-0.
	p2, _ := b.propose(ctx, 7, unmatchedLeaves, isFree, 4)
	if p2[0].mock != fullBucket[0] {
		t.Fatalf("cursor moved before noteClaimed: got %s, want pool-0", p2[0].mock.Name)
	}

	// Claim out of order: pool-1 first (cur stays 0), then pool-0 (cur jumps to 2).
	spent[fullBucket[1]] = true
	b.noteClaimed(7, fullBucket[1])
	p3, _ := b.propose(ctx, 7, unmatchedLeaves, isFree, 4)
	if p3[0].mock != fullBucket[0] {
		t.Fatalf("after claiming pool-1 only: got %s, want pool-0", p3[0].mock.Name)
	}
	spent[fullBucket[0]] = true
	b.noteClaimed(7, fullBucket[0])
	p4, _ := b.propose(ctx, 7, unmatchedLeaves, isFree, 4)
	if p4[0].mock != fullBucket[2] {
		t.Fatalf("after claiming pool-0 and pool-1: got %s, want pool-2", p4[0].mock.Name)
	}

	// Consume 0..9 and verify recording identity for pool-35 stays exact (no tail shift!).
	for i := 0; i < 10; i++ {
		spent[fullBucket[i]] = true
		b.noteClaimed(7, fullBucket[i])
	}
	live35 := mkDiffReq("POST", "http://api.local/events", "application/json",
		`{"uuid":"bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb","label":"LBL-036"}`, nil)
	p35, me35 := b.propose(ctx, 7, live35.equalLeafHashes(n, ts, nil), isFree, 16)
	assertTopProposal(t, "pool_identity_after_tail_advance", p35, me35, fullBucket[35])
}

func TestEqualLeaf_D7_SingleFlightCtxCancelAndReqCache(t *testing.T) {
	t.Run("singleflight_10_callers_and_waiter_cancel", func(t *testing.T) {
		var cache equalLeafBucketCache
		var builds atomic.Int32
		started := make(chan struct{})
		release := make(chan struct{})

		buildFn := func(ctx context.Context) (*equalLeafBucket, error) {
			builds.Add(1)
			select {
			case <-started:
			default:
				close(started)
			}
			select {
			case <-release:
				return &equalLeafBucket{}, nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}

		const workers = 10
		results := make([]*equalLeafBucket, workers)
		errs := make([]error, workers)
		var wg sync.WaitGroup
		wg.Add(workers)
		for i := 0; i < workers; i++ {
			go func(idx int) {
				defer wg.Done()
				results[idx], errs[idx] = cache.getOrBuild(context.Background(), "k1", buildFn)
			}(i)
		}

		<-started
		// A waiter whose ctx cancels must unblock cleanly without cancelling the active build.
		cancelCtx, cancel := context.WithCancel(context.Background())
		cancelDone := make(chan error, 1)
		go func() {
			_, err := cache.getOrBuild(cancelCtx, "k1", buildFn)
			cancelDone <- err
		}()
		cancel()
		if err := <-cancelDone; err != context.Canceled {
			t.Fatalf("canceled waiter err = %v, want context.Canceled", err)
		}

		close(release)
		wg.Wait()

		if got := builds.Load(); got != 1 {
			t.Fatalf("concurrent callers triggered %d builds, want 1", got)
		}
		for i := 0; i < workers; i++ {
			if errs[i] != nil || results[i] == nil || results[i] != results[0] {
				t.Fatalf("worker %d got (%p, %v), want %p", i, results[i], errs[i], results[0])
			}
		}
	})

	t.Run("builder_cancel_recovers_cleanly", func(t *testing.T) {
		var cache equalLeafBucketCache
		var builds atomic.Int32
		cCtx, cancel := context.WithCancel(context.Background())
		cancel()
		b, err := cache.getOrBuild(cCtx, "k2", func(ctx context.Context) (*equalLeafBucket, error) {
			builds.Add(1)
			return nil, ctx.Err()
		})
		if b != nil || err != context.Canceled {
			t.Fatalf("canceled build = (%v, %v), want (nil, context.Canceled)", b, err)
		}
		// Subsequent live caller must succeed cleanly.
		b2, err2 := cache.getOrBuild(context.Background(), "k2", func(ctx context.Context) (*equalLeafBucket, error) {
			builds.Add(1)
			return &equalLeafBucket{}, nil
		})
		if b2 == nil || err2 != nil {
			t.Fatalf("recovery build = (%v, %v), want non-nil, nil", b2, err2)
		}
	})

	t.Run("req_caches_equalLeafHashes", func(t *testing.T) {
		h := New(zap.NewNop()).(*HTTP)
		n := h.newStrictNoise(nil, nil, nil)
		ts := time.Date(2026, 3, 25, 10, 0, 0, 0, time.UTC)
		r := mkDiffReq("POST", "http://api.local/cache", "application/json", `{"a":"1","b":"2"}`, nil)
		h1 := r.equalLeafHashes(n, ts, nil)
		h2 := r.equalLeafHashes(n, ts, nil)
		if len(h1) == 0 || len(h1) != len(h2) {
			t.Fatalf("unexpected leaf counts: %d vs %d", len(h1), len(h2))
		}
		if unsafe.SliceData(h1) != unsafe.SliceData(h2) {
			t.Fatal("expected *req.equalLeafHashes to return cached slice without recomputing")
		}
	})
}

func TestEqualLeaf_StrictOwnedBuilder(t *testing.T) {
	h := New(zap.NewNop()).(*HTTP)
	n := h.newStrictNoise(nil, nil, nil)
	ctx := context.Background()
	ts := time.Date(2026, 3, 25, 10, 0, 0, 0, time.UTC)

	count := 20
	owned := make([]*models.Mock, count)
	for i := 0; i < count; i++ {
		body := fmt.Sprintf(`{"id":"00000000-0000-4000-8000-%012d","k":"V-%02d"}`, i+1, i+1)
		owned[i] = mkEqualLeafMock(fmt.Sprintf("own-%d", i), "POST", "http://api.local/own", "application/json", body, ts)
	}
	so := buildStrictOwned(owned, n)
	key := strictKey(owned[0], n)
	b, err := so.equalLeafBucketFor(ctx, key, owned, n)
	if err != nil {
		t.Fatal(err)
	}
	live := mkDiffReq("POST", "http://api.local/own", "application/json",
		`{"id":"ffffffff-ffff-4fff-8fff-ffffffffffff","k":"V-20"}`, nil)
	props, maxEq := b.propose(ctx, 1, live.equalLeafHashes(n, ts, nil), nil, 64)
	assertTopProposal(t, "strictOwned", props, maxEq, owned[count-1])
}

func TestEqualLeaf_Scale_2000And10000_TwoUnclearLeaves(t *testing.T) {
	h := New(zap.NewNop()).(*HTTP)
	n := h.newStrictNoise(nil, nil, nil)
	ctx := context.Background()
	ts := time.Date(2026, 3, 25, 10, 0, 0, 0, time.UTC)

	for _, count := range []int{2000, 10000} {
		t.Run(fmt.Sprintf("N_%d", count), func(t *testing.T) {
			mocks := make([]*models.Mock, count)
			for i := 0; i < count; i++ {
				body := fmt.Sprintf(`{"id":"00000000-0000-4000-8000-%012d","codeA":"A-%06d","codeB":"B-%06d","static":"same"}`, i+1, i+1, i+1)
				mocks[i] = mkEqualLeafMock(fmt.Sprintf("w-%d", i), "POST", "http://api.local/writes", "application/json", body, ts)
			}
			ix, key := buildTestStrictIndex(t, mocks, n)
			b, err := ix.equalLeafBucketFor(ctx, key, n)
			if err != nil {
				t.Fatal(err)
			}
			spent := make([]bool, count)
			spentByPtr := make(map[*models.Mock]int, count)
			for i, m := range mocks {
				spentByPtr[m] = i
			}
			isFree := func(m *models.Mock) bool { return !spent[spentByPtr[m]] }

			start := time.Now()
			for i := 0; i < count; i++ {
				live := &req{
					method: "POST",
					url:    &url.URL{Scheme: "http", Host: "api.local", Path: "/writes"},
					header: nethttp.Header{"Content-Type": []string{"application/json"}},
					body:   []byte(fmt.Sprintf(`{"id":"99999999-9999-4999-8999-%012d","codeA":"LIVE-A-%06d","codeB":"LIVE-B-%06d","static":"same"}`, i+1, i+1, i+1)),
				}
				props, maxEq := b.propose(ctx, 1, live.equalLeafHashes(n, ts, nil), isFree, 64)
				if maxEq != 0 || len(props) == 0 || props[0].mock != mocks[i] {
					t.Fatalf("step %d: got len=%d maxEq=%d first=%v, want w-%d", i, len(props), maxEq, props, i)
				}
				spent[i] = true
				b.noteClaimed(1, mocks[i])
			}
			elapsed := time.Since(start)
			if elapsed > 10*time.Second {
				t.Fatalf("N=%d two-unclear propose loop took %v (expected O(1) per call)", count, elapsed)
			}
		})
	}
}
