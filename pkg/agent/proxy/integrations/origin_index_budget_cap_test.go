package integrations

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
)

func makeOriginBudgetTestMock(idx, idsPerMock int, base time.Time) *models.Mock {
	var sb strings.Builder
	sb.Grow(idsPerMock*20 + 32)
	sb.WriteString(`{"ids":[`)
	for j := 0; j < idsPerMock; j++ {
		if j > 0 {
			sb.WriteByte(',')
		}
		fmt.Fprintf(&sb, `"id%06dx%07d"`, idx, j)
	}
	sb.WriteString(`]}`)
	ts := base.Add(time.Duration(idx) * time.Millisecond)
	return &models.Mock{
		Version: models.GetVersion(),
		Kind:    models.HTTP,
		Name:    fmt.Sprintf("mock-budget-%06d", idx),
		Spec: models.MockSpec{
			Metadata: map[string]string{
				"type":     "Http",
				"lifetime": "per-test",
			},
			HTTPReq: &models.HTTPReq{
				Method: models.Method("GET"),
				URL:    fmt.Sprintf("http://127.0.0.1:8097/items/%d", idx),
				Header: map[string]string{"Host": "127.0.0.1:8097"},
			},
			HTTPResp: &models.HTTPResp{
				StatusCode: 200,
				Header:     map[string]string{"Content-Type": "application/json"},
				Body:       sb.String(),
			},
			ReqTimestampMock: ts,
			ResTimestampMock: ts.Add(500 * time.Microsecond),
		},
	}
}

func TestOriginIndexBuilder_BuildBudgetCapHelpers(t *testing.T) {
	if MaxOriginIndexBuildBytes != 64<<20 {
		t.Fatalf("MaxOriginIndexBuildBytes = %d, want %d", MaxOriginIndexBuildBytes, 64<<20)
	}
	base := time.Date(2026, 12, 27, 4, 0, 0, 0, time.UTC)
	const smallCap int64 = 1 << 20 // 1 MiB

	for _, mode := range []string{"AddMock", "AddBatch"} {
		t.Run(mode, func(t *testing.T) {
			b := NewOriginIndexBuilderWithLimit(smallCap)
			if b.MaxBuildBytes() != smallCap {
				t.Fatalf("MaxBuildBytes = %d, want %d", b.MaxBuildBytes(), smallCap)
			}
			mocks := make([]*models.Mock, 60)
			names := make([]string, 60)
			for i := range mocks {
				mocks[i] = makeOriginBudgetTestMock(i, 1000, base)
				names[i] = mocks[i].Name
			}
			if mode == "AddMock" {
				for i, m := range mocks {
					b.AddMock(m, names[i])
				}
			} else {
				b.AddBatch(mocks, names)
			}
			if !b.Failed() || !b.BudgetExceeded() {
				t.Fatalf("%s: expected Failed && BudgetExceeded, got failed=%v exceeded=%v est=%d",
					mode, b.Failed(), b.BudgetExceeded(), b.EstimatedBuildBytes())
			}
			if est := b.EstimatedBuildBytes(); est != 0 {
				t.Fatalf("%s: expected EstimatedBuildBytes=0 immediately after trip, got %d", mode, est)
			}
			snap := b.Freeze()
			if !snap.Ready() || !snap.Incomplete() || !snap.BudgetExceeded() || snap.KnownSet() != nil {
				t.Fatalf("%s: unexpected snapshot ready=%v incomplete=%v exceeded=%v ks=%v",
					mode, snap.Ready(), snap.Incomplete(), snap.BudgetExceeded(), snap.KnownSet() != nil)
			}
		})
	}

	t.Run("non_positive_limit_defaults_to_64mib", func(t *testing.T) {
		b := NewOriginIndexBuilderWithLimit(0)
		if b.MaxBuildBytes() != MaxOriginIndexBuildBytes {
			t.Fatalf("MaxBuildBytes = %d, want %d", b.MaxBuildBytes(), MaxOriginIndexBuildBytes)
		}
		b.Abort()
	})
}
