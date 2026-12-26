package http

import (
	"testing"
	"time"
)

func TestStrictHTTP_HiveDateFoldersServedAcrossDaysAndYears(t *testing.T) {
	recDec25 := time.Date(2026, 12, 25, 14, 0, 0, 0, time.UTC)
	liveDec26 := time.Date(2026, 12, 26, 14, 0, 0, 0, time.UTC)
	recDec31 := time.Date(2026, 12, 31, 14, 0, 0, 0, time.UTC)
	liveJan01 := time.Date(2027, 1, 1, 14, 0, 0, 0, time.UTC)

	jsonHdr := map[string]string{"Content-Type": "application/json"}

	t.Run("s3_copy_source_header_next_day", func(t *testing.T) {
		m := recorded("s3-copy-day", "/lake/out/latest.parquet", map[string]string{
			"X-Amz-Copy-Source": "lake/raw/year=2026/month=12/day=25/part-0.parquet",
		}, "")
		m.Spec.ReqTimestampMock = recDec25
		m.Spec.ResTimestampMock = recDec25.Add(time.Millisecond)
		in := sent("/lake/out/latest.parquet", map[string]string{
			"X-Amz-Copy-Source": "lake/raw/year=2026/month=12/day=26/part-0.parquet",
		}, "")
		in.arrived = liveDec26
		if got, diag := strictMatchIn(t, clockConn(true, liveDec26), in, nil, nil, nil, m); got == nil {
			t.Fatalf("CopyObject x-amz-copy-source next-day Hive prefix refused: diag=%v", diag)
		}
	})

	t.Run("s3_copy_source_header_year_boundary", func(t *testing.T) {
		m := recorded("s3-copy-year", "/lake/out/latest.parquet", map[string]string{
			"X-Amz-Copy-Source": "lake/raw/year=2026/month=12/day=31/part-0.parquet",
		}, "")
		m.Spec.ReqTimestampMock = recDec31
		m.Spec.ResTimestampMock = recDec31.Add(time.Millisecond)
		in := sent("/lake/out/latest.parquet", map[string]string{
			"X-Amz-Copy-Source": "lake/raw/year=2027/month=01/day=01/part-0.parquet",
		}, "")
		in.arrived = liveJan01
		if got, diag := strictMatchIn(t, clockConn(true, liveJan01), in, nil, nil, nil, m); got == nil {
			t.Fatalf("CopyObject x-amz-copy-source year-boundary Hive prefix refused: diag=%v", diag)
		}
	})

	t.Run("s3_copy_source_header_monthly", func(t *testing.T) {
		m := recorded("s3-copy-month", "/lake/out/latest.parquet", map[string]string{
			"X-Amz-Copy-Source": "lake/raw/year=2026/month=12/part-0.parquet",
		}, "")
		m.Spec.ReqTimestampMock = recDec31
		m.Spec.ResTimestampMock = recDec31.Add(time.Millisecond)
		in := sent("/lake/out/latest.parquet", map[string]string{
			"X-Amz-Copy-Source": "lake/raw/year=2027/month=01/part-0.parquet",
		}, "")
		in.arrived = liveJan01
		if got, diag := strictMatchIn(t, clockConn(true, liveJan01), in, nil, nil, nil, m); got == nil {
			t.Fatalf("CopyObject x-amz-copy-source monthly Hive prefix refused: diag=%v", diag)
		}
	})

	t.Run("webhook_body_url_next_day", func(t *testing.T) {
		m := recorded("hook-day", "/webhook", jsonHdr, `{"url":"https://bucket.s3.amazonaws.com/events/year=2026/month=12/day=25/part-0.json"}`)
		m.Spec.ReqTimestampMock = recDec25
		m.Spec.ResTimestampMock = recDec25.Add(time.Millisecond)
		in := sent("/webhook", jsonHdr, `{"url":"https://bucket.s3.amazonaws.com/events/year=2026/month=12/day=26/part-0.json"}`)
		in.arrived = liveDec26
		if got, diag := strictMatchIn(t, clockConn(true, liveDec26), in, nil, nil, nil, m); got == nil {
			t.Fatalf("webhook Hive URL next day refused: diag=%v", diag)
		}
	})

	t.Run("webhook_body_url_year_boundary", func(t *testing.T) {
		m := recorded("hook-year", "/webhook", jsonHdr, `{"url":"https://bucket.s3.amazonaws.com/events/year=2026/month=12/day=31/part-0.json"}`)
		m.Spec.ReqTimestampMock = recDec31
		m.Spec.ResTimestampMock = recDec31.Add(time.Millisecond)
		in := sent("/webhook", jsonHdr, `{"url":"https://bucket.s3.amazonaws.com/events/year=2027/month=01/day=01/part-0.json"}`)
		in.arrived = liveJan01
		if got, diag := strictMatchIn(t, clockConn(true, liveJan01), in, nil, nil, nil, m); got == nil {
			t.Fatalf("webhook Hive URL year boundary refused: diag=%v", diag)
		}
	})

	t.Run("webhook_body_url_monthly", func(t *testing.T) {
		m := recorded("hook-month", "/webhook", jsonHdr, `{"url":"https://bucket.s3.amazonaws.com/events/year=2026/month=12/part-0.json"}`)
		m.Spec.ReqTimestampMock = recDec31
		m.Spec.ResTimestampMock = recDec31.Add(time.Millisecond)
		in := sent("/webhook", jsonHdr, `{"url":"https://bucket.s3.amazonaws.com/events/year=2027/month=01/part-0.json"}`)
		in.arrived = liveJan01
		if got, diag := strictMatchIn(t, clockConn(true, liveJan01), in, nil, nil, nil, m); got == nil {
			t.Fatalf("webhook Hive URL monthly partition refused: diag=%v", diag)
		}
	})

	t.Run("webhook_body_url_wrong_table_refused", func(t *testing.T) {
		m := recorded("hook-bad", "/webhook", jsonHdr, `{"url":"https://bucket.s3.amazonaws.com/events/year=2026/month=12/day=25/part-0.json"}`)
		m.Spec.ReqTimestampMock = recDec25
		m.Spec.ResTimestampMock = recDec25.Add(time.Millisecond)
		in := sent("/webhook", jsonHdr, `{"url":"https://bucket.s3.amazonaws.com/orders/year=2026/month=12/day=26/part-0.json"}`)
		in.arrived = liveDec26
		if got, _ := strictMatchIn(t, clockConn(true, liveDec26), in, nil, nil, nil, m); got != nil {
			t.Fatalf("webhook Hive URL with changed table folder unexpectedly served: %s", got.Name)
		}
	})
}
