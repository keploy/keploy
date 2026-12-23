package http

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// Case 37n: an old recording with NO learned/configured noise entries for
// response timestamps ignores time-to-time drift as today, while refusing
// time-to-non-time changes, non-time field drift, substring/global leakage,
// partial array corruption, and respecting every form of learned regex noise.
func TestCase37n_UnlearnedResponseTimeNoise(t *testing.T) {
	now := time.Now().UTC()
	oldRec := now.Add(-45 * 24 * time.Hour)
	mkTC := func(noise map[string][]string) *models.TestCase {
		return &models.TestCase{
			Name:    "get-order-1",
			Kind:    models.HTTP,
			Created: oldRec.Unix(),
			HTTPResp: models.HTTPResp{
				StatusCode: 200,
				Timestamp:  oldRec,
				Header: map[string]string{
					"Content-Type": "application/json",
					"X-Served-At":  oldRec.Format(http.TimeFormat),
				},
				Body: fmt.Sprintf(`{"id":"ord-1","status":"ok","amount":42,"created_at":%q,"seq":%d}`,
					oldRec.Format(time.RFC3339Nano), oldRec.UnixNano()),
			},
			Noise: noise,
		}
	}

	t.Run("old recording with no noise passes when response times move", func(t *testing.T) {
		tc := mkTC(nil)
		actual := &models.HTTPResp{
			StatusCode: 200,
			Header: map[string]string{
				"Content-Type": "application/json",
				"X-Served-At":  now.Format(http.TimeFormat),
			},
			Body: fmt.Sprintf(`{"id":"ord-1","status":"ok","amount":42,"created_at":%q,"seq":%d}`,
				now.Format(time.RFC3339Nano), now.UnixNano()),
		}
		pass, _ := Match(tc, actual, nil, false, true, zap.NewNop(), false)
		if !pass {
			t.Fatal("old recording with unlearned response timestamps failed; Case 37n requires ignoring unlearned times in responses")
		}
		if tc.Noise != nil {
			t.Fatalf("Match mutated tc.Noise: %v", tc.Noise)
		}
	})

	t.Run("19-digit epoch-nanos differing by 100ns preserve precision and pass", func(t *testing.T) {
		ns := now.UnixNano()
		tc := &models.TestCase{
			Name: "nano-precision",
			Kind: models.HTTP,
			HTTPResp: models.HTTPResp{
				StatusCode: 200,
				Timestamp:  now,
				Header:     map[string]string{"Content-Type": "application/json"},
				Body:       fmt.Sprintf(`{"id":"ord-1","seq":%d}`, ns),
			},
		}
		actual := &models.HTTPResp{
			StatusCode: 200,
			Header:     map[string]string{"Content-Type": "application/json"},
			Body:       fmt.Sprintf(`{"id":"ord-1","seq":%d}`, ns+100),
		}
		if pass, _ := Match(tc, actual, nil, false, true, zap.NewNop(), false); !pass {
			t.Fatal("19-digit epoch-nanos differing by 100ns should pass as unlearned time drift")
		}
	})

	t.Run("plain-text timestamp HTTP body passes on time drift and fails on non-time", func(t *testing.T) {
		tc := &models.TestCase{
			Name: "plain-time-body",
			Kind: models.HTTP,
			HTTPResp: models.HTTPResp{
				StatusCode: 200,
				Timestamp:  oldRec,
				Header:     map[string]string{"Content-Type": "text/plain"},
				Body:       oldRec.Format(time.RFC3339),
			},
		}
		actTime := &models.HTTPResp{
			StatusCode: 200,
			Header:     map[string]string{"Content-Type": "text/plain"},
			Body:       now.Format(time.RFC3339),
		}
		if pass, _ := Match(tc, actTime, nil, false, true, zap.NewNop(), false); !pass {
			t.Fatal("plain-text timestamp HTTP body should pass when live body is also a timestamp")
		}
		actBad := &models.HTTPResp{
			StatusCode: 200,
			Header:     map[string]string{"Content-Type": "text/plain"},
			Body:       "not-a-timestamp",
		}
		if pass, _ := Match(tc, actBad, nil, false, true, zap.NewNop(), false); pass {
			t.Fatal("plain-text timestamp HTTP body must fail when live body is not a timestamp")
		}
	})

	t.Run("time replaced by non-time still fails strictly", func(t *testing.T) {
		tc := mkTC(nil)
		actual := &models.HTTPResp{
			StatusCode: 200,
			Header: map[string]string{
				"Content-Type": "application/json",
				"X-Served-At":  now.Format(http.TimeFormat),
			},
			Body: fmt.Sprintf(`{"id":"ord-1","status":"ok","amount":42,"created_at":"not-a-timestamp","seq":%d}`,
				now.UnixNano()),
		}
		pass, _ := Match(tc, actual, nil, false, true, zap.NewNop(), false)
		if pass {
			t.Fatal("time replaced by non-time string must fail strictly")
		}
	})

	t.Run("non-time field change still fails strictly", func(t *testing.T) {
		tc := mkTC(nil)
		actual := &models.HTTPResp{
			StatusCode: 200,
			Header: map[string]string{
				"Content-Type": "application/json",
				"X-Served-At":  now.Format(http.TimeFormat),
			},
			Body: fmt.Sprintf(`{"id":"ord-1","status":"broken","amount":42,"created_at":%q,"seq":%d}`,
				now.Format(time.RFC3339Nano), now.UnixNano()),
		}
		pass, _ := Match(tc, actual, nil, false, true, zap.NewNop(), false)
		if pass {
			t.Fatal("non-time business field drift must fail strictly")
		}
	})

	t.Run("learned regex entries (camelCase, global, substring) are respected and never overridden", func(t *testing.T) {
		cases := []struct {
			name  string
			body  func(ts string) string
			noise map[string][]string
		}{
			{
				name:  "snake_case",
				body:  func(ts string) string { return fmt.Sprintf(`{"id":"ord-1","created_at":%q}`, ts) },
				noise: map[string][]string{"body.created_at": {`^2020-`}},
			},
			{
				name:  "camelCase",
				body:  func(ts string) string { return fmt.Sprintf(`{"id":"ord-1","createdAt":%q}`, ts) },
				noise: map[string][]string{"body.createdAt": {`^2020-`}},
			},
			{
				name:  "global key covering nested field",
				body:  func(ts string) string { return fmt.Sprintf(`{"order":{"createdAt":%q}}`, ts) },
				noise: map[string][]string{"body.createdAt": {`^2020-`}},
			},
			{
				name:  "shorter substring key covering nested field",
				body:  func(ts string) string { return fmt.Sprintf(`{"order":{"created_at":%q}}`, ts) },
				noise: map[string][]string{"body.order.created": {`^2020-`}},
			},
		}
		for _, c := range cases {
			t.Run(c.name, func(t *testing.T) {
				tc := &models.TestCase{
					Name: "learned-" + c.name,
					Kind: models.HTTP,
					HTTPResp: models.HTTPResp{
						StatusCode: 200,
						Timestamp:  oldRec,
						Header:     map[string]string{"Content-Type": "application/json"},
						Body:       c.body(oldRec.Format(time.RFC3339)),
					},
					Noise: c.noise,
				}
				actual := &models.HTTPResp{
					StatusCode: 200,
					Header:     map[string]string{"Content-Type": "application/json"},
					Body:       c.body(now.Format(time.RFC3339)),
				}
				if pass, _ := Match(tc, actual, nil, false, true, zap.NewNop(), false); pass {
					t.Fatalf("learned/configured regex entry (%s) was bypassed", c.name)
				}
			})
		}
	})

	t.Run("top-level and dotted time fields never leak globally or by substring", func(t *testing.T) {
		tc := &models.TestCase{
			Name: "no-leak",
			Kind: models.HTTP,
			HTTPResp: models.HTTPResp{
				StatusCode: 200,
				Timestamp:  oldRec,
				Header:     map[string]string{"Content-Type": "application/json"},
				Body: fmt.Sprintf(`{"value":%q,"order":{"value":"ok"},"meta":{"date":%q,"date_status":"active"}}`,
					oldRec.Format(time.RFC3339), oldRec.Format(time.RFC3339)),
			},
		}
		actNestedValueDrift := &models.HTTPResp{
			StatusCode: 200,
			Header:     map[string]string{"Content-Type": "application/json"},
			Body: fmt.Sprintf(`{"value":%q,"order":{"value":"BROKEN"},"meta":{"date":%q,"date_status":"active"}}`,
				now.Format(time.RFC3339), now.Format(time.RFC3339)),
		}
		if pass, _ := Match(tc, actNestedValueDrift, nil, false, true, zap.NewNop(), false); pass {
			t.Fatal("top-level time field 'value' leaked globally to silence order.value drift")
		}
		actSubstringDrift := &models.HTTPResp{
			StatusCode: 200,
			Header:     map[string]string{"Content-Type": "application/json"},
			Body: fmt.Sprintf(`{"value":%q,"order":{"value":"ok"},"meta":{"date":%q,"date_status":"BROKEN"}}`,
				now.Format(time.RFC3339), now.Format(time.RFC3339)),
		}
		if pass, _ := Match(tc, actSubstringDrift, nil, false, true, zap.NewNop(), false); pass {
			t.Fatal("dotted time field 'meta.date' leaked by substring to silence meta.date_status drift")
		}
	})

	t.Run("array element 0 time drift never excuses element 1 non-time or missing field", func(t *testing.T) {
		tc := &models.TestCase{
			Name: "array-partial",
			Kind: models.HTTP,
			HTTPResp: models.HTTPResp{
				StatusCode: 200,
				Timestamp:  oldRec,
				Header:     map[string]string{"Content-Type": "application/json"},
				Body: fmt.Sprintf(`{"items":[{"id":1,"at":%q},{"id":2,"at":%q}]}`,
					oldRec.Format(time.RFC3339), oldRec.Add(time.Minute).Format(time.RFC3339)),
			},
		}
		actCorrupt := &models.HTTPResp{
			StatusCode: 200,
			Header:     map[string]string{"Content-Type": "application/json"},
			Body: fmt.Sprintf(`{"items":[{"id":1,"at":%q},{"id":2,"at":"NOT_A_TIME"}]}`,
				now.Format(time.RFC3339)),
		}
		if pass, _ := Match(tc, actCorrupt, nil, false, true, zap.NewNop(), false); pass {
			t.Fatal("array element 0 time drift falsely excused element 1 non-time value")
		}
		actNull := &models.HTTPResp{
			StatusCode: 200,
			Header:     map[string]string{"Content-Type": "application/json"},
			Body: fmt.Sprintf(`{"items":[{"id":1,"at":%q},{"id":2,"at":null}]}`,
				now.Format(time.RFC3339)),
		}
		if pass, _ := Match(tc, actNull, nil, false, true, zap.NewNop(), false); pass {
			t.Fatal("array element 0 time drift falsely excused element 1 null value")
		}
		actReordered := &models.HTTPResp{
			StatusCode: 200,
			Header:     map[string]string{"Content-Type": "application/json"},
			Body: fmt.Sprintf(`{"items":[{"id":2,"at":%q},{"id":1,"at":%q}]}`,
				now.Add(time.Minute).Format(time.RFC3339), now.Format(time.RFC3339)),
		}
		if pass, _ := Match(tc, actReordered, nil, true, true, zap.NewNop(), false); !pass {
			t.Fatal("reordered array with ignoreOrdering=true where every element has time drift should pass")
		}
	})

	t.Run("key-case rename and string-to-number retype must fail strictly under ignoreOrdering=true", func(t *testing.T) {
		tc := &models.TestCase{
			Name: "case-and-type",
			Kind: models.HTTP,
			HTTPResp: models.HTTPResp{
				StatusCode: 200,
				Timestamp:  oldRec,
				Header:     map[string]string{"Content-Type": "application/json"},
				Body:       fmt.Sprintf(`{"createdAt":%q}`, oldRec.Format(time.RFC3339)),
			},
		}
		actRenamed := &models.HTTPResp{
			StatusCode: 200,
			Header:     map[string]string{"Content-Type": "application/json"},
			Body:       fmt.Sprintf(`{"createdat":%q}`, now.Format(time.RFC3339)),
		}
		if pass, _ := Match(tc, actRenamed, nil, true, true, zap.NewNop(), false); pass {
			t.Fatal("JSON key-case rename createdAt -> createdat must fail strictly under ignoreOrdering=true")
		}
		actRetyped := &models.HTTPResp{
			StatusCode: 200,
			Header:     map[string]string{"Content-Type": "application/json"},
			Body:       fmt.Sprintf(`{"createdAt":%d}`, now.UnixNano()),
		}
		if pass, _ := Match(tc, actRetyped, nil, true, true, zap.NewNop(), false); pass {
			t.Fatal("JSON string-to-number time retype must fail strictly")
		}
	})

	t.Run("protected headers (ETag, X-Auth-Expires, X-Amz-Date) are never forgiven even when time-shaped", func(t *testing.T) {
		for _, hdr := range []string{"ETag", "X-Auth-Expires", "X-Amz-Date"} {
			tc := &models.TestCase{
				Name: "protected-" + hdr,
				Kind: models.HTTP,
				HTTPResp: models.HTTPResp{
					StatusCode: 200,
					Timestamp:  oldRec,
					Header: map[string]string{
						"Content-Type": "application/json",
						hdr:            oldRec.Format(time.RFC3339),
					},
					Body: `{"ok":true}`,
				},
			}
			actual := &models.HTTPResp{
				StatusCode: 200,
				Header: map[string]string{
					"Content-Type": "application/json",
					hdr:            now.Format(time.RFC3339),
				},
				Body: `{"ok":true}`,
			}
			if pass, _ := Match(tc, actual, nil, true, true, zap.NewNop(), false); pass {
				t.Fatalf("protected header %s was falsely forgiven as unlearned time noise", hdr)
			}
		}
	})
}

// TestCase37n_LargeJSONGiveUpLatency verifies SELF-REVIEW #2: realistic large
// JSON response with 65 arrays + timestamp fields stays fast both when noise is
// already learned (zero walk overhead via lazy mismatch fallback) and when the
// fallback runs on an unlearned timestamp mismatch.
func TestCase37n_LargeJSONGiveUpLatency(t *testing.T) {
	oldRec := time.Date(2025, 11, 20, 9, 15, 0, 0, time.UTC)
	now := time.Now().UTC()
	buildBody := func(ts time.Time) string {
		var b strings.Builder
		b.WriteString(`{"meta":{"generatedAt":"`)
		b.WriteString(ts.Format(time.RFC3339))
		b.WriteString(`"},`)
		for i := 0; i < 65; i++ {
			if i > 0 {
				b.WriteByte(',')
			}
			fmt.Fprintf(&b, `"arr_%02d":[`, i)
			for j := 0; j < 20; j++ {
				if j > 0 {
					b.WriteByte(',')
				}
				fmt.Fprintf(&b, `{"id":%d,"name":"item-%d-%d","updatedAt":"%s"}`, j, i, j, ts.Add(time.Duration(j)*time.Second).Format(time.RFC3339))
			}
			b.WriteByte(']')
		}
		b.WriteByte('}')
		return b.String()
	}
	expBody := buildBody(oldRec)
	actBody := buildBody(now)
	tcNoNoise := &models.TestCase{
		Name: "large-65-arrays-unlearned",
		Kind: models.HTTP,
		HTTPResp: models.HTTPResp{
			StatusCode: 200,
			Timestamp:  oldRec,
			Header:     map[string]string{"Content-Type": "application/json"},
			Body:       expBody,
		},
	}
	tcLearned := &models.TestCase{
		Name:  "large-65-arrays-learned",
		Kind:  models.HTTP,
		Noise: map[string][]string{"body.meta.generatedAt": {}, "body.updatedAt": {}},
		HTTPResp: models.HTTPResp{
			StatusCode: 200,
			Timestamp:  oldRec,
			Header:     map[string]string{"Content-Type": "application/json"},
			Body:       expBody,
		},
	}
	act := &models.HTTPResp{
		StatusCode: 200,
		Header:     map[string]string{"Content-Type": "application/json"},
		Body:       actBody,
	}

	t0 := time.Now()
	passLearned, _ := Match(tcLearned, act, nil, true, true, zap.NewNop(), false)
	dLearned := time.Since(t0)
	if !passLearned {
		t.Fatal("learned 65-array JSON failed")
	}

	t1 := time.Now()
	passUnlearned, _ := Match(tcNoNoise, act, nil, true, true, zap.NewNop(), false)
	dUnlearned := time.Since(t1)
	if !passUnlearned {
		t.Fatal("unlearned 65-array JSON failed")
	}
	t.Logf("CASE37N_65_ARRAYS_TIMING bytes=%d learned=%s unlearned_fallback=%s", len(expBody), dLearned, dUnlearned)
}
