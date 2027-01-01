package mockdb

import (
	"context"
	"fmt"
	"reflect"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// Exercise the on-disk prune as well as its predicate: Generic lifetime tags,
// retained payloads and learned noise must survive every supported format.
func TestUpdateMocks_GenericConfigLifetime(t *testing.T) {
	startupCutoff := pruneT0.Add(time.Minute)
	pruneBefore := pruneT0.Add(time.Hour)
	ordinary := startupCutoff.Add(time.Minute)
	for _, format := range []string{"yaml", "json", "gob"} {
		t.Run(format, func(t *testing.T) {
			generic := func(i int, lifetime string, at time.Time) *models.Mock {
				m := genericNoiseMock(fmt.Sprintf("mock-%d", i))
				m.Spec.Metadata = map[string]string{"type": "config", "fixture": fmt.Sprintf("exchange-%d", i)}
				if lifetime != "" {
					m.Spec.Metadata[models.MetadataLifetimeKey] = lifetime
				}
				m.Spec.GenericRequests[0].Message[0].Data = fmt.Sprintf("GET key-%d", i)
				m.Spec.GenericResponses[0].Message[0].Data = fmt.Sprintf("value-%d", i)
				m.Spec.Created = at.Unix()
				m.Spec.ReqTimestampMock = at
				m.Spec.ResTimestampMock = at.Add(time.Millisecond)
				return m
			}
			nonGeneric := pruneHTTPMock(4)
			nonGeneric.Spec.Metadata = map[string]string{"type": "config", models.MetadataLifetimeKey: models.MetadataLifetimePerTest}
			nonGeneric.Spec.Created = ordinary.Unix()
			nonGeneric.Spec.ReqTimestampMock = ordinary
			nonGeneric.Spec.ResTimestampMock = ordinary.Add(time.Millisecond)
			fixture := []*models.Mock{
				generic(0, models.MetadataLifetimePerTest, ordinary),                        // unused: pruned
				generic(1, models.MetadataLifetimePerTest, ordinary),                        // consumed: kept and learned noise merged
				generic(2, models.MetadataLifetimeSession, ordinary),                        // session: kept and learned noise merged
				generic(3, "", ordinary),                                                    // legacy: kept
				nonGeneric,                                                                  // non-Generic config/perTest: kept
				generic(5, models.MetadataLifetimePerTest, startupCutoff.Add(-time.Second)), // startup: kept
				generic(6, models.MetadataLifetimePerTest, pruneBefore.Add(time.Second)),    // recorded after replay start: kept
				generic(7, models.MetadataLifetimePerTest, ordinary),                        // undelivered: kept
				generic(8, models.MetadataLifetimePerTest, ordinary.Add(time.Minute)),       // between tests
				generic(9, models.MetadataLifetimePerTest, ordinary.Add(time.Second)),       // response outside test
			}
			fixture[1].Spec.ReqBodyNoise = map[string][]string{
				"body.existing": {},
				"body.shared":   {},
			}
			fixture[7].Spec.Metadata[models.MetadataUndeliveredKey] = models.MetadataUndelivered
			consumed := map[string]models.MockState{
				"mock-2": {Name: "mock-2", ReqBodyNoise: map[string][]string{"body.session": {}}},
				"mock-1": {Name: "mock-1", ReqBodyNoise: map[string][]string{
					"body.learned": {},
					"body.shared":  {},
				}},
			}
			dir := t.TempDir()
			writePruneFixture(t, dir, format, fixture, "")
			ys := New(zap.NewNop(), dir, "mocks")
			windows := models.NewWindowSchedule([]models.TestWindow{
				{Start: ordinary, End: ordinary.Add(time.Second)},
				{Start: ordinary.Add(2 * time.Minute), End: ordinary.Add(3 * time.Minute)},
			})
			if err := ys.UpdateMocksInWindows(context.Background(), pruneSet, consumed, pruneBefore, startupCutoff, windows); err != nil {
				t.Fatal(err)
			}
			got := readDepsSet(t, dir)
			wantNames := []string{"mock-1", "mock-2", "mock-3", "mock-4", "mock-5", "mock-6", "mock-7", "mock-8", "mock-9"}
			if names := depsNamesOf(got); !reflect.DeepEqual(names, wantNames) {
				t.Fatalf("prune kept %v, want %v", names, wantNames)
			}
			for i := 1; i < len(fixture); i++ {
				want := fixture[i]
				m := got[fmt.Sprintf("mock-%d", i)]
				if m.Kind != want.Kind || !reflect.DeepEqual(m.Spec.Metadata, want.Spec.Metadata) {
					t.Errorf("mock-%d changed kind or metadata: got %s %v, want %s %v", i, m.Kind, m.Spec.Metadata, want.Kind, want.Spec.Metadata)
				}
				if !m.Spec.ReqTimestampMock.Equal(want.Spec.ReqTimestampMock) || !m.Spec.ResTimestampMock.Equal(want.Spec.ResTimestampMock) {
					t.Errorf("mock-%d changed its recorded timestamps", i)
				}
				if want.Kind == models.GENERIC && (!reflect.DeepEqual(m.Spec.GenericRequests, want.Spec.GenericRequests) || !reflect.DeepEqual(m.Spec.GenericResponses, want.Spec.GenericResponses)) {
					t.Errorf("mock-%d changed its Generic request or response payload", i)
				}
			}
			if _, ok := got["mock-2"].Spec.ReqBodyNoise["body.session"]; !ok {
				t.Error("consumed session config lost learned noise")
			}
			noise := got["mock-1"].Spec.ReqBodyNoise
			if len(noise) != 3 {
				t.Errorf("consumed Generic mock should carry the union of existing and learned noise: %v", noise)
			}
			for _, field := range []string{"body.existing", "body.shared", "body.learned"} {
				if values, ok := noise[field]; !ok || len(values) != 0 {
					t.Errorf("consumed Generic mock lost noise field %s: %v", field, noise)
				}
			}
		})
	}
}
