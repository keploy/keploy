package mocknoise

import (
	"runtime"
	"strings"
	"testing"
	"time"
)

// refBruteForceSeqFits is the exact brute-force (i, j) double loop over every
// leading envelope cut 0 <= i <= m.maxCut and 0 <= j <= p.maxCut (identical to
// R5's full version-product semantics, without O(N^2) path copies).
func refBruteForceSeqFits(m, p maybeSeq) bool {
	if !numsCompatible(m.nums, p.nums) {
		return false
	}
	for i := 0; i <= m.maxCut; i++ {
		mHadEnv := m.baseHadEnv || i > 0
		mSlice := m.words[i:]
		for j := 0; j <= p.maxCut; j++ {
			if maybeSliceFits(mSlice, mHadEnv, m, p.words[j:], p) {
				return true
			}
		}
	}
	return false
}

func refBruteForceMaybeSamePlace(mark, place string) bool {
	m := parseMaybePlace(mark)
	p := parseMaybePlace(place)
	if m.raw == "" || p.raw == "" {
		return false
	}
	if m.raw == "*" || p.raw == "*" {
		return true
	}
	for _, ms := range m.seqs {
		for _, ps := range p.seqs {
			if refBruteForceSeqFits(ms, ps) {
				return true
			}
		}
	}
	return false
}

// TestMaybeSamePlace_R7Red_S1_ListPlaceVsNonListName verifies that a list-indexed
// mark under leading envelope words (e.g. request.query[0], request.query.0,
// http.body[0], request.form[0], kafka...value.body[0]) matches a non-list target
// sharing an envelope segment, and that maybeSeqFits agrees 100% with the exact
// brute-force (i, j) double loop across all cut combinations.
func TestMaybeSamePlace_R7Red_S1_ListPlaceVsNonListName(t *testing.T) {
	t.Run("Concrete_ListPlace_Vs_NonListName_Row29", func(t *testing.T) {
		rows := []struct {
			name  string
			mark  string
			place string
			want  bool
		}{
			{"request_query_bracket0_vs_body_query_token", "request.query[0]", "body.query.token", true},
			{"request_query_dot0_vs_body_query_token", "request.query.0", "body.query.token", true},
			{"http_body_bracket0_vs_body_email", "http.body[0]", "body.email", true},
			{"http_body_dot0_vs_body_email", "http.body.0", "body.email", true},
			{"request_headers_bracket0_vs_body_headers_auth", "request.headers[0]", "body.headers.authorization", true},
			{"request_headers_dot0_vs_body_headers_auth", "request.headers.0", "body.headers.authorization", true},
			{"request_body_data_dot0_vs_body_data_email", "request.body.data.0", "body.data.email", true},
			{"request_body_data_bracket0_vs_body_data_email", "request.body.data[0]", "body.data.email", true},
			{"request_form_bracket0_vs_body_form_contact", "request.form[0]", "body.form.contact", true},
			{"request_form_dot0_vs_body_form_contact", "request.form.0", "body.form.contact", true},
			{"kafka_value_body_bracket0_vs_body_email", "kafka.body.topics[].partitions[].recordBatches[].records[].value.body[0]", "body.email", true},
			{"kafka_value_headers_bracket0_vs_headers_auth", "kafka.body.topics[].partitions[].recordBatches[].records[].value.headers[0]", "headers.authorization", true},
			// Non-matching controls must remain false.
			{"request_query_bracket0_vs_body_amount_no_shared_env", "request.query[0]", "body.amount", false},
			{"request_query_bracket0_vs_body_query_1_diff_idx", "request.query[0]", "body.query[1].token", false},
		}
		for _, tc := range rows {
			t.Run(tc.name, func(t *testing.T) {
				got := MaybeSamePlace(tc.mark, tc.place)
				if got != tc.want {
					t.Fatalf("MaybeSamePlace(%q, %q) = %v, want %v", tc.mark, tc.place, got, tc.want)
				}
			})
		}
	})

	t.Run("Differential_BruteForceIJ_Parity", func(t *testing.T) {
		marks := []string{
			"query[0]", "query.0", "query[]", "query[*]",
			"request.query[0]", "request.query.0", "request.query[]", "request.query[*]",
			"http.body[0]", "http.body.0", "request.body.data.0", "request.body.data[0]",
			"request.headers[0]", "request.form[0]", "body.meta[0]", "body.data", "body.meta",
			"kafka.body.topics[].partitions[].recordBatches[].records[].value.body[0]",
			"kafka.body.topics[].partitions[].recordBatches[].records[].value.headers[0]",
			"request.body.query.email", "body.form.contact", "generic.headers[0].value",
		}
		places := []string{
			"body.query.token", "body.query[0].token", "body.query[1].token",
			"body.email", "email", "body.headers.authorization", "headers.authorization",
			"body.data.email", "body.data", "body.form.contact", "body.meta.id",
			"body.amount", "generic.headers.0.value", "request.query.token",
		}
		mismatches := 0
		for _, m := range marks {
			for _, p := range places {
				got := MaybeSamePlace(m, p)
				want := refBruteForceMaybeSamePlace(m, p)
				if got != want {
					mismatches++
					if mismatches <= 10 {
						t.Errorf("parity mismatch MaybeSamePlace(%q, %q) = %v, brute-force (i,j) = %v", m, p, got, want)
					}
				}
			}
		}
		if mismatches > 0 {
			t.Fatalf("total differential mismatches vs brute-force (i,j): %d", mismatches)
		}
	})
}

// TestMaybeSamePlace_R7Red_S2_LinearTime10kPiecesAllThreePaths verifies that
// MaybeSamePlace stays O(N) in BOTH memory and comparison work across all three
// matching paths (wordsContiguousMatch, Boundary 1 mTail, Boundary 2 pTail) on
// 10,000-piece adversarial inputs where the mismatch sits at index n-2.
//
// In O(N^2), each 10,000-piece case performs ~5e7 to ~2e8 word comparisons
// (taking hundreds of milliseconds and scaling ~100x from N=1000 to N=10000).
// In O(N) (KMP/Z-algorithm), each 10,000-piece case performs O(N) steps,
// completes well under 50ms, allocates <= 16 MiB, and scales linearly (~10x).
func TestMaybeSamePlace_R7Red_S2_LinearTime10kPiecesAllThreePaths(t *testing.T) {
	cases := []struct {
		name  string
		build func(n int) (mark, place string)
	}{
		{
			name: "path1_wordsContiguousMatch_nMinus2",
			build: func(n int) (string, string) {
				m := strings.Repeat("body.", n) + "a.body"
				p := strings.Repeat("body.", 2*n) + "b.body"
				return m, p
			},
		},
		{
			name: "path2_boundary1_mTail_nMinus2",
			build: func(n int) (string, string) {
				m := "1." + strings.Repeat("body.", n) + "a.body"
				p := strings.Repeat("body.", 2*n) + "1.b.body"
				return m, p
			},
		},
		{
			name: "path3_boundary2_pTail_nMinus2",
			build: func(n int) (string, string) {
				m := strings.Repeat("body.", n) + "1.a.body"
				p := "1." + strings.Repeat("body.", n) + "body"
				return m, p
			},
		},
	}

	const (
		smallN      = 1000
		largeN      = 10000
		maxElapsed  = 80 * time.Millisecond
		maxAlloc10k = 16 * 1024 * 1024
		maxRatio    = 35.0 // 10x input growth: O(N) is ~10x, O(N^2) is ~100x
	)

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mSmall, pSmall := tc.build(smallN)
			t0 := time.Now()
			if got := MaybeSamePlace(mSmall, pSmall); got {
				t.Fatalf("N=%d expected false, got true", smallN)
			}
			dSmall := time.Since(t0)
			if dSmall > maxElapsed {
				t.Fatalf("S2 O(N^2)/O(N^3) blowup already at N=%d: took %v > limit %v (%.1f ns/piece)",
					smallN, dSmall, maxElapsed, float64(dSmall.Nanoseconds())/float64(smallN))
			}

			mLarge, pLarge := tc.build(largeN)
			runtime.GC()
			var before, after runtime.MemStats
			runtime.ReadMemStats(&before)
			t1 := time.Now()
			got := MaybeSamePlace(mLarge, pLarge)
			dLarge := time.Since(t1)
			runtime.ReadMemStats(&after)
			allocBytes := after.TotalAlloc - before.TotalAlloc

			if got {
				t.Fatalf("N=%d expected false, got true", largeN)
			}

			ratio := float64(dLarge) / float64(max(dSmall, time.Microsecond))
			nsPerPiece := float64(dLarge.Nanoseconds()) / float64(largeN)
			t.Logf("%s: N=%d took %v, N=%d took %v (ratio=%.1fx, %.1f ns/piece, alloc=%d B)",
				tc.name, smallN, dSmall, largeN, dLarge, ratio, nsPerPiece, allocBytes)

			if allocBytes > maxAlloc10k {
				t.Fatalf("N=%d allocated %d bytes (limit %d)", largeN, allocBytes, maxAlloc10k)
			}
			if dLarge > maxElapsed {
				t.Fatalf("S2 O(N^2) blowup on %s: N=%d took %v > limit %v (N=%d took %v, ratio=%.1fx, %.1f ns/piece)",
					tc.name, largeN, dLarge, maxElapsed, smallN, dSmall, ratio, nsPerPiece)
			}
			if dSmall >= 500*time.Microsecond && ratio > maxRatio {
				t.Fatalf("S2 super-linear scaling on %s: N=%d (%v) -> N=%d (%v), ratio=%.1fx > limit %.1fx",
					tc.name, smallN, dSmall, largeN, dLarge, ratio, maxRatio)
			}
		})
	}
}
