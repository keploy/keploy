package http

import (
	"context"
	nethttp "net/http"
	"net/url"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/models"
)

type countingOriginIndexDb struct {
	integrations.MockMemDb
	keep       map[any]any
	rangeCalls atomic.Int64
}

func (d *countingOriginIndexDb) Keep(key any, init func() any) (any, bool) {
	if d.keep == nil {
		d.keep = make(map[any]any)
	}
	if v, ok := d.keep[key]; ok {
		return v, true
	}
	v := init()
	d.keep[key] = v
	return v, true
}

func (d *countingOriginIndexDb) RangeRecordedSet(visit func(*models.Mock) bool) error {
	d.rangeCalls.Add(1)
	return nil
}

func (d *countingOriginIndexDb) RangeRecordedSetRequestsOnly(visit func(*models.Mock) bool) error {
	d.rangeCalls.Add(1)
	return nil
}

func (d *countingOriginIndexDb) GetFilteredMocks() ([]*models.Mock, error) {
	d.rangeCalls.Add(1)
	return nil, nil
}

func (d *countingOriginIndexDb) GetUnFilteredMocks() ([]*models.Mock, error) {
	d.rangeCalls.Add(1)
	return nil, nil
}

func TestFilterOutsideToInsideClockFits_DoesNotBuildOriginIndex(t *testing.T) {
	db := &countingOriginIndexDb{}
	u, _ := url.Parse("/item/f2000-0?size=1024")
	input := &req{
		method: "GET",
		url:    u,
		header: nethttp.Header{"Host": {"upstream.test"}},
	}
	mk := &models.Mock{
		Name: "http-own-0",
		Kind: models.HTTP,
		Spec: models.MockSpec{
			Metadata: map[string]string{models.MetadataLifetimeKey: string(models.LifetimePerTest)},
			HTTPReq: &models.HTTPReq{
				Method: models.Method("GET"),
				URL:    "http://upstream.test/item/f2000-0?size=1024",
				Header: map[string]string{"Host": "upstream.test"},
			},
			ReqTimestampMock: time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC),
		},
	}

	t.Run("owned_fit_skips_origin_index", func(t *testing.T) {
		db.rangeCalls.Store(0)
		kept, pins := filterOutsideToInsideClockFitsWithPins(
			context.Background(),
			input,
			[]*models.Mock{mk},
			func(m *models.Mock) bool { return m == mk },
			db,
			strictNoise{},
		)
		if len(kept) != 1 || kept[0] != mk {
			t.Fatalf("kept = %v, want [%s]", kept, mk.Name)
		}
		if len(pins) != 0 {
			t.Fatalf("pins len = %d, want 0", len(pins))
		}
		if got := db.rangeCalls.Load(); got != 0 {
			t.Fatalf("filterOutsideToInsideClockFitsWithPins triggered %d origin-index scans for owned fit, want 0", got)
		}
	})

	t.Run("clock_zone_pin_alone_skips_origin_index", func(t *testing.T) {
		db.rangeCalls.Store(0)
		pin := integrations.DynamicValClockZonePin(db)
		if pin == nil {
			t.Fatal("DynamicValClockZonePin returned nil")
		}
		if got := db.rangeCalls.Load(); got != 0 {
			t.Fatalf("DynamicValClockZonePin triggered %d origin-index scans, want 0", got)
		}
	})
}
