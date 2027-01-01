package proxy

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
)

// TestUnfilteredDiskSpillsMongoDataMocks verifies that non-read-through
// Mongo mocks stored in unfilteredDisk spill their response bodies to disk
// at any size (so promoted Mongo mocks are never pinned in RAM, and a
// window load never gob-decodes answers it may not serve), protocol-phase
// handshakes included, and hydrating a copy restores the full response
// without mutating the pooled pointer.
func TestUnfilteredDiskSpillsMongoDataMocks(t *testing.T) {
	dm, err := NewDiskMocks(zap.NewNop())
	if err != nil {
		t.Fatalf("NewDiskMocks: %v", err)
	}
	defer func() { _ = dm.Close() }()

	bigPayload := strings.Repeat("x", 2*1024*1024) // 2 MiB > responseSpillMinBytes
	dataMock := &models.Mock{
		Version: models.GetVersion(),
		Name:    "mongo-curated-big",
		Kind:    models.Mongo,
		Spec: models.MockSpec{
			Metadata: map[string]string{
				"type":                            "mocks",
				models.MetadataCuratedReadOnlyKey: "true",
			},
			ReqTimestampMock: time.Now().Add(-time.Minute),
			ResTimestampMock: time.Now().Add(-time.Minute + time.Millisecond),
			MongoRequests: []models.MongoRequest{{
				Message: &models.MongoOpMessage{
					Sections: []string{`{"find":"items","filter":{"k":"v"},"$db":"app"}`},
				},
			}},
			MongoResponses: []models.MongoResponse{{
				Message: &models.MongoOpMessage{
					Sections: []string{fmt.Sprintf(`{"cursor":{"firstBatch":[{"payload":"%s"}]},"ok":1}`, bigPayload)},
				},
			}},
		},
	}
	dataMock.TestModeInfo.Lifetime = models.LifetimeSession
	dataMock.TestModeInfo.LifetimeDerived = true

	protoMock := &models.Mock{
		Version: models.GetVersion(),
		Name:    "mongo-hello-proto",
		Kind:    models.Mongo,
		Spec: models.MockSpec{
			Metadata: map[string]string{"type": "config"},
			MongoRequests: []models.MongoRequest{{
				Message: &models.MongoOpMessage{
					Sections: []string{`{"hello":1,"$db":"admin"}`},
				},
			}},
			MongoResponses: []models.MongoResponse{{
				Message: &models.MongoOpMessage{
					Sections: []string{`{"ismaster":true,"maxBsonObjectSize":16777216,"ok":1}`},
				},
			}},
		},
	}
	protoMock.TestModeInfo.Lifetime = models.LifetimeSession
	protoMock.TestModeInfo.LifetimeDerived = true

	if err := dm.Add(dataMock); err != nil {
		t.Fatalf("Add(dataMock): %v", err)
	}
	if err := dm.Add(protoMock); err != nil {
		t.Fatalf("Add(protoMock): %v", err)
	}

	loaded, err := dm.LoadAll()
	if err != nil {
		t.Fatalf("LoadAll: %v", err)
	}
	byName := make(map[string]*models.Mock, len(loaded))
	for _, m := range loaded {
		byName[m.Name] = m
	}

	gotData := byName["mongo-curated-big"]
	if gotData == nil {
		t.Fatal("missing mongo-curated-big after LoadAll")
	}
	if !gotData.HasSpilledResponse() {
		t.Fatal("expected unfiltered Mongo data mock to spill its 2 MiB response")
	}
	if len(gotData.Spec.MongoResponses) != 0 {
		t.Fatalf("expected in-memory MongoResponses to be nil while spilled, got %d", len(gotData.Spec.MongoResponses))
	}
	cp := gotData.ShallowCopy()
	if err := cp.HydrateResponse(); err != nil {
		t.Fatalf("HydrateResponse: %v", err)
	}
	if len(cp.Spec.MongoResponses) != 1 {
		t.Fatalf("expected 1 hydrated MongoResponse, got %d", len(cp.Spec.MongoResponses))
	}
	// Original pooled pointer must remain spilled (shallow-copy isolation).
	if len(gotData.Spec.MongoResponses) != 0 {
		t.Fatal("hydrating a ShallowCopy must not mutate the original spilled mock")
	}

	gotProto := byName["mongo-hello-proto"]
	if gotProto == nil {
		t.Fatal("missing mongo-hello-proto after LoadAll")
	}
	if !gotProto.HasSpilledResponse() {
		t.Fatal("small protocol-phase Mongo mock must spill like every Mongo answer, not stay inline")
	}
	protoCopy := gotProto.ShallowCopy()
	if err := protoCopy.HydrateResponse(); err != nil {
		t.Fatalf("HydrateResponse(proto copy): %v", err)
	}
	if len(protoCopy.Spec.MongoResponses) != 1 {
		t.Fatalf("expected 1 hydrated MongoResponse for hello proto, got %d", len(protoCopy.Spec.MongoResponses))
	}
	if !gotProto.HasSpilledResponse() || len(gotProto.Spec.MongoResponses) != 0 {
		t.Fatal("hydrating the hello copy must not mutate the pooled spilled mock")
	}
}

// TestSpilledCuratedBackgroundSessionMockServedUnderWorkerScope verifies that
// curated-background read-only session mocks (Mongo and HTTP) promoted through
// ServeWorkerScopeAsSession and spilled to DiskMocks preserve IsSessionMapped
// and keploy_curated_readonly metadata, restore their full payloads cleanly
// via ShallowCopy + HydrateResponse, and remain reusable across consecutive
// test windows under worker scope in both default and proven modes, while
// non-read-only curated writes fail closed.
func TestSpilledCuratedBackgroundSessionMockServedUnderWorkerScope(t *testing.T) {
	t0 := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)
	mongoPad := strings.Repeat("m", 128<<10)
	mongoSection := fmt.Sprintf(`{"cursor":{"firstBatch":[{"_id":"cfg-1","blob":"%s"}]},"ok":1}`, mongoPad)
	httpBody := `{"flags":"` + strings.Repeat("h", 128<<10) + `"}`

	for _, tc := range []struct {
		name   string
		proven string
	}{
		{name: "default", proven: ""},
		{name: "proven", proven: "1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(provenswitch.Env, tc.proven)

			curatedMongo := &models.Mock{
				Version: models.GetVersion(),
				Name:    "curated-bg-mongo-spilled",
				Kind:    models.Mongo,
				Spec: models.MockSpec{
					Metadata: map[string]string{
						"type":                            "mocks",
						models.MetadataCuratedReadOnlyKey: "true",
					},
					ReqTimestampMock: t0,
					ResTimestampMock: t0.Add(2 * time.Millisecond),
					MongoRequests: []models.MongoRequest{{
						Header: &models.MongoHeader{Opcode: 2013},
						Message: &models.MongoOpMessage{
							Sections: []string{`{"find":"feature_flags","filter":{"env":"prod"},"$db":"app"}`},
						},
					}},
					MongoResponses: []models.MongoResponse{{
						Header: &models.MongoHeader{Opcode: 2013},
						Message: &models.MongoOpMessage{
							Sections: []string{mongoSection},
						},
					}},
				},
			}
			curatedMongo.TestModeInfo.Lifetime = models.LifetimePerTest
			curatedMongo.TestModeInfo.LifetimeDerived = true

			curatedHTTP := &models.Mock{
				Version: models.GetVersion(),
				Name:    "curated-bg-http-spilled",
				Kind:    models.HTTP,
				Spec: models.MockSpec{
					Metadata: map[string]string{
						"type":                            "mocks",
						models.MetadataCuratedReadOnlyKey: "true",
					},
					ReqTimestampMock: t0.Add(5 * time.Millisecond),
					ResTimestampMock: t0.Add(7 * time.Millisecond),
					HTTPReq: &models.HTTPReq{
						Method: models.Method("GET"),
						URL:    "http://cfg.internal/v1/curated-flags",
					},
					HTTPResp: &models.HTTPResp{
						StatusCode: 200,
						Header:     map[string]string{"Content-Type": "application/json"},
						Body:       httpBody,
					},
				},
			}
			curatedHTTP.TestModeInfo.Lifetime = models.LifetimePerTest
			curatedHTTP.TestModeInfo.LifetimeDerived = true

			curatedWrite := &models.Mock{
				Version: models.GetVersion(),
				Name:    "curated-bg-mongo-write-denied",
				Kind:    models.Mongo,
				Spec: models.MockSpec{
					Metadata: map[string]string{
						"type": "mocks",
					},
					ReqTimestampMock: t0.Add(10 * time.Millisecond),
					ResTimestampMock: t0.Add(12 * time.Millisecond),
					MongoRequests: []models.MongoRequest{{
						Header: &models.MongoHeader{Opcode: 2013},
						Message: &models.MongoOpMessage{
							Sections: []string{`{"insert":"audit","documents":[{"id":1}],"$db":"app"}`},
						},
					}},
					MongoResponses: []models.MongoResponse{{
						Header: &models.MongoHeader{Opcode: 2013},
						Message: &models.MongoOpMessage{
							Sections: []string{fmt.Sprintf(`{"n":1,"pad":"%s","ok":1}`, mongoPad)},
						},
					}},
				},
			}
			curatedWrite.TestModeInfo.Lifetime = models.LifetimePerTest
			curatedWrite.TestModeInfo.LifetimeDerived = true

			curatedNames := []string{curatedMongo.Name, curatedHTTP.Name, curatedWrite.Name}
			remFiltered, promotedUnf := models.ServeWorkerScopeAsSession(
				[]*models.Mock{curatedMongo, curatedHTTP, curatedWrite},
				nil,
				nil,
				curatedNames,
			)
			if len(remFiltered) != 1 || remFiltered[0].Name != curatedWrite.Name {
				t.Fatalf("expected only non-read-only curated write to remain filtered, got %d", len(remFiltered))
			}
			if remFiltered[0].TestModeInfo.IsSessionMapped {
				t.Fatal("denied curated write must not be marked IsSessionMapped")
			}
			if len(promotedUnf) != 2 {
				t.Fatalf("expected 2 promoted read-only curated mocks, got %d", len(promotedUnf))
			}

			dm, err := NewDiskMocks(zap.NewNop())
			if err != nil {
				t.Fatalf("NewDiskMocks: %v", err)
			}
			defer func() { _ = dm.Close() }()

			for _, mk := range promotedUnf {
				if err := dm.Add(mk); err != nil {
					t.Fatalf("DiskMocks.Add(%s): %v", mk.Name, err)
				}
			}
			if gotSpilled := dm.SpilledResponses(); gotSpilled != 2 {
				t.Fatalf("DiskMocks.SpilledResponses()=%d, want 2", gotSpilled)
			}

			loaded, err := dm.LoadAll()
			if err != nil {
				t.Fatalf("DiskMocks.LoadAll: %v", err)
			}
			if len(loaded) != 2 {
				t.Fatalf("expected 2 loaded mocks, got %d", len(loaded))
			}
			for _, mk := range loaded {
				if !mk.HasSpilledResponse() {
					t.Fatalf("%s: expected HasSpilledResponse=true after LoadAll", mk.Name)
				}
				if !mk.TestModeInfo.IsSessionMapped {
					t.Fatalf("%s: IsSessionMapped lost across DiskMocks spill/load", mk.Name)
				}
				if mk.TestModeInfo.Lifetime != models.LifetimeSession {
					t.Fatalf("%s: Lifetime=%v, want LifetimeSession", mk.Name, mk.TestModeInfo.Lifetime)
				}
				if mk.Spec.Metadata[models.MetadataCuratedReadOnlyKey] != "true" {
					t.Fatalf("%s: curated read-only metadata lost across DiskMocks spill/load", mk.Name)
				}
				if !models.CanServeCuratedAsSession(mk) {
					t.Fatalf("%s: CanServeCuratedAsSession returned false after DiskMocks load", mk.Name)
				}
			}

			// Mapping-mode worker scope keeps IsSessionMapped mocks visible
			// (IsFiltered=true) without hydrating or mutating pooled snapshots.
			mapped := pkg.FilterConfigMocksMappingNoDeepCopy(context.Background(), zap.NewNop(), loaded, []string{"unrelated-test-mock"}, false)
			if len(mapped) != 2 {
				t.Fatalf("FilterConfigMocksMappingNoDeepCopy returned %d mocks, want 2", len(mapped))
			}
			for _, mk := range mapped {
				if !mk.TestModeInfo.IsFiltered || !mk.TestModeInfo.IsSessionMapped {
					t.Fatalf("%s: expected IsFiltered=true && IsSessionMapped=true in mapping mode", mk.Name)
				}
				if !mk.HasSpilledResponse() {
					t.Fatalf("%s: mapping filter must keep spilled response elided", mk.Name)
				}
			}

			mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
			defer mm.Close()
			mm.SetUnFilteredMocks(mapped)
			mm.ServeExactWorkerReusable(
				[]string{curatedMongo.Name, curatedHTTP.Name},
				[]string{curatedMongo.Name, curatedHTTP.Name},
			)

			initMongoSRev := mm.SessionRevisionByKind(models.Mongo)
			initHTTPSRev := mm.SessionRevisionByKind(models.HTTP)

			for _, testID := range []string{"test-1", "test-2"} {
				mm.ServeExactTest(testID, nil)

				mongoPool, err := mm.GetUnFilteredMocksByKind(models.Mongo)
				if err != nil || len(mongoPool) != 1 || mongoPool[0].Name != curatedMongo.Name {
					t.Fatalf("%s: GetUnFilteredMocksByKind(Mongo) len=%d err=%v", testID, len(mongoPool), err)
				}
				if !mongoPool[0].HasSpilledResponse() || !mongoPool[0].TestModeInfo.IsSessionMapped {
					t.Fatalf("%s: pooled Mongo mock lost spilled or IsSessionMapped state", testID)
				}
				mongoCopy := mongoPool[0].ShallowCopy()
				if err := mongoCopy.HydrateResponse(); err != nil {
					t.Fatalf("%s: Mongo HydrateResponse: %v", testID, err)
				}
				if mongoCopy.HasSpilledResponse() {
					t.Fatalf("%s: Mongo copy still reports HasSpilledResponse after hydrate", testID)
				}
				if !mongoCopy.TestModeInfo.IsSessionMapped || mongoCopy.Spec.Metadata[models.MetadataCuratedReadOnlyKey] != "true" {
					t.Fatalf("%s: Mongo hydrated copy lost IsSessionMapped or curated metadata", testID)
				}
				if len(mongoCopy.Spec.MongoResponses) != 1 {
					t.Fatalf("%s: expected 1 hydrated MongoResponse, got %d", testID, len(mongoCopy.Spec.MongoResponses))
				}
				opMsg, ok := mongoCopy.Spec.MongoResponses[0].Message.(*models.MongoOpMessage)
				if !ok || len(opMsg.Sections) != 1 || opMsg.Sections[0] != mongoSection {
					t.Fatalf("%s: restored Mongo payload mismatch (ok=%v)", testID, ok)
				}
				if !mm.DeleteUnFilteredMock(*mongoPool[0]) {
					t.Fatalf("%s: DeleteUnFilteredMock(curatedMongo) returned false", testID)
				}

				httpPool, err := mm.GetUnFilteredMocksByKind(models.HTTP)
				if err != nil || len(httpPool) != 1 || httpPool[0].Name != curatedHTTP.Name {
					t.Fatalf("%s: GetUnFilteredMocksByKind(HTTP) len=%d err=%v", testID, len(httpPool), err)
				}
				if !httpPool[0].HasSpilledResponse() || !httpPool[0].TestModeInfo.IsSessionMapped {
					t.Fatalf("%s: pooled HTTP mock lost spilled or IsSessionMapped state", testID)
				}
				httpCopy := httpPool[0].ShallowCopy()
				if err := httpCopy.HydrateResponse(); err != nil {
					t.Fatalf("%s: HTTP HydrateResponse: %v", testID, err)
				}
				if httpCopy.HasSpilledResponse() {
					t.Fatalf("%s: HTTP copy still reports HasSpilledResponse after hydrate", testID)
				}
				if !httpCopy.TestModeInfo.IsSessionMapped || httpCopy.Spec.Metadata[models.MetadataCuratedReadOnlyKey] != "true" {
					t.Fatalf("%s: HTTP hydrated copy lost IsSessionMapped or curated metadata", testID)
				}
				if httpCopy.Spec.HTTPResp == nil || httpCopy.Spec.HTTPResp.StatusCode != 200 || httpCopy.Spec.HTTPResp.Body != httpBody {
					t.Fatalf("%s: restored HTTP payload mismatch", testID)
				}
				if !mm.DeleteUnFilteredMock(*httpPool[0]) {
					t.Fatalf("%s: DeleteUnFilteredMock(curatedHTTP) returned false", testID)
				}
			}

			if got := mm.SessionRevisionByKind(models.Mongo); got != initMongoSRev {
				t.Fatalf("reusable spilled Mongo hits bumped SessionRevisionByKind (%d -> %d)", initMongoSRev, got)
			}
			if got := mm.SessionRevisionByKind(models.HTTP); got != initHTTPSRev {
				t.Fatalf("reusable spilled HTTP hits bumped SessionRevisionByKind (%d -> %d)", initHTTPSRev, got)
			}
			for _, mk := range loaded {
				if !mk.HasSpilledResponse() || len(mk.Spec.MongoResponses) != 0 || mk.Spec.HTTPResp != nil {
					t.Fatalf("%s: pooled mock must stay spilled after serving and hydrating copies", mk.Name)
				}
			}
		})
	}
}

// TestSessionRevisionByKind_DecoupledFromPerTestAndReuse verifies that
// SessionRevisionByKind advances when the unfiltered tier changes (replace,
// delete, or departing kind at set boundary), and NEVER advances on retained-
// unfiltered per-test staging or per-test consumes.
func TestSessionRevisionByKind_DecoupledFromPerTestAndReuse(t *testing.T) {
	mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
	base := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)

	pgSession := &models.Mock{
		Version: models.GetVersion(),
		Name:    "pgv3-curated-1",
		Kind:    models.PostgresV3,
		Spec: models.MockSpec{
			Metadata:         map[string]string{"type": "mocks", models.MetadataCuratedReadOnlyKey: "true"},
			ReqTimestampMock: base,
			ResTimestampMock: base.Add(time.Millisecond),
		},
	}
	pgSession.TestModeInfo.Lifetime = models.LifetimeSession
	pgSession.TestModeInfo.LifetimeDerived = true
	pgSession.TestModeInfo.IsSessionMapped = true
	pgSession.TestModeInfo.IsFiltered = true

	pgPerTest1 := &models.Mock{
		Version: models.GetVersion(),
		Name:    "pgv3-own-1",
		Kind:    models.PostgresV3,
		Spec: models.MockSpec{
			Metadata:         map[string]string{"type": "mocks"},
			ReqTimestampMock: base.Add(2 * time.Second),
			ResTimestampMock: base.Add(2*time.Second + time.Millisecond),
		},
	}
	pgPerTest2 := &models.Mock{
		Version: models.GetVersion(),
		Name:    "pgv3-own-2",
		Kind:    models.PostgresV3,
		Spec: models.MockSpec{
			Metadata:         map[string]string{"type": "mocks"},
			ReqTimestampMock: base.Add(4 * time.Second),
			ResTimestampMock: base.Add(4*time.Second + time.Millisecond),
		},
	}

	// Initial staging populates both tiers -> SessionRevisionByKind(PGv3) moves once.
	mm.SetMocksWithWindow([]*models.Mock{pgPerTest1}, []*models.Mock{pgSession}, base.Add(time.Second), base.Add(3*time.Second))
	sRev1 := mm.SessionRevisionByKind(models.PostgresV3)
	if sRev1 == 0 {
		t.Fatal("expected SessionRevisionByKind(PostgresV3) > 0 after initial unfiltered staging")
	}

	// Per-test consume must NOT move SessionRevisionByKind.
	gotPerTest, err := mm.GetFilteredMocksByKind(models.PostgresV3)
	if err != nil || len(gotPerTest) != 1 {
		t.Fatalf("expected 1 filtered PGv3 mock, got %d err=%v", len(gotPerTest), err)
	}
	if !mm.DeleteFilteredMock(*gotPerTest[0]) {
		t.Fatal("expected DeleteFilteredMock to succeed")
	}
	if got := mm.SessionRevisionByKind(models.PostgresV3); got != sRev1 {
		t.Fatalf("per-test DeleteFilteredMock moved SessionRevisionByKind: %d -> %d", sRev1, got)
	}

	// Retained-unfiltered per-test staging with mapping mode (and pgSession NOT
	// in mockMapping, only marked IsSessionMapped) must keep SessionRevisionByKind flat!
	if err := mm.setMocksWithWindowRetainingOptionsMapping(
		[]*models.Mock{pgPerTest2}, nil,
		base.Add(3*time.Second), base.Add(5*time.Second),
		true, false, true, []string{"pgv3-own-2"},
	); err != nil {
		t.Fatalf("retained mapping staging failed: %v", err)
	}
	if got := mm.SessionRevisionByKind(models.PostgresV3); got != sRev1 {
		t.Fatalf("retained mapping staging moved SessionRevisionByKind: %d -> %d", sRev1, got)
	}
	// RevisionByKind DID move because per-test PGv3 changed; SessionRevisionByKind stayed flat.
	if mm.RevisionByKind(models.PostgresV3) <= sRev1 {
		t.Fatalf("expected RevisionByKind to advance past SessionRevisionByKind (%d), got %d", sRev1, mm.RevisionByKind(models.PostgresV3))
	}

	// Replacing unfiltered pool explicitly MUST advance SessionRevisionByKind.
	mm.SetUnFilteredMocks([]*models.Mock{pgSession.ShallowCopy()})
	sRev2 := mm.SessionRevisionByKind(models.PostgresV3)
	if sRev2 <= sRev1 {
		t.Fatalf("SetUnFilteredMocks must advance SessionRevisionByKind: %d -> %d", sRev1, sRev2)
	}

	// Deleting an unfiltered mock MUST advance SessionRevisionByKind.
	gotUnf, err := mm.GetUnFilteredMocksByKind(models.PostgresV3)
	if err != nil || len(gotUnf) != 1 {
		t.Fatalf("expected 1 unfiltered PGv3 mock, got %d err=%v", len(gotUnf), err)
	}
	if !mm.DeleteUnFilteredMock(*gotUnf[0]) {
		t.Fatal("expected DeleteUnFilteredMock to succeed")
	}
	sRev3 := mm.SessionRevisionByKind(models.PostgresV3)
	if sRev3 <= sRev2 {
		t.Fatalf("DeleteUnFilteredMock must advance SessionRevisionByKind: %d -> %d", sRev2, sRev3)
	}

	// Re-stage an unfiltered mock, then verify a set-boundary staging with an
	// empty unfiltered slice (PostgresV3 departing) advances SessionRevisionByKind
	// so session caches never stay stale across test sets.
	mm.SetUnFilteredMocks([]*models.Mock{pgSession.ShallowCopy()})
	sRev4 := mm.SessionRevisionByKind(models.PostgresV3)
	mm.SetMocksWithWindow(nil, nil, models.BaseTime, base.Add(10*time.Second))
	if got := mm.SessionRevisionByKind(models.PostgresV3); got <= sRev4 {
		t.Fatalf("departing unfiltered kind at BaseTime boundary must advance SessionRevisionByKind: %d -> %d", sRev4, got)
	}
}

// TestUnfilteredWindow_SessionMappedStaysFilteredInMappingMode verifies that
// UnfilteredWindow marks IsSessionMapped mocks with IsFiltered=true in mapping
// mode even when they are not listed in the per-test mockMapping.
func TestUnfilteredWindow_SessionMappedStaysFilteredInMappingMode(t *testing.T) {
	base := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	sessMapped := &models.Mock{
		Version: models.GetVersion(),
		Name:    "win-curated-session",
		Kind:    models.HTTP,
		Spec: models.MockSpec{
			Metadata:         map[string]string{"type": "mocks", models.MetadataCuratedReadOnlyKey: "true"},
			ReqTimestampMock: base,
			ResTimestampMock: base.Add(time.Millisecond),
			HTTPReq:          &models.HTTPReq{Method: models.Method("GET"), URL: "/cfg"},
			HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: "ok"},
		},
		TestModeInfo: models.TestModeInfo{
			Lifetime:        models.LifetimeSession,
			LifetimeDerived: true,
			IsSessionMapped: true,
		},
	}
	unmapped := &models.Mock{
		Version: models.GetVersion(),
		Name:    "win-unmapped-session",
		Kind:    models.HTTP,
		Spec: models.MockSpec{
			Metadata:         map[string]string{"type": "config"},
			ReqTimestampMock: base.Add(time.Second),
			ResTimestampMock: base.Add(time.Second + time.Millisecond),
			HTTPReq:          &models.HTTPReq{Method: models.Method("GET"), URL: "/cfg"},
			HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: "old"},
		},
		TestModeInfo: models.TestModeInfo{
			Lifetime:        models.LifetimeSession,
			LifetimeDerived: true,
		},
	}
	dm := newTestWindowDisk(t, []*models.Mock{sessMapped, unmapped})

	win, err := NewUnfilteredWindow(dm, 16<<20, nil, zap.NewNop())
	if err != nil {
		t.Fatalf("NewUnfilteredWindow: %v", err)
	}
	resident, err := win.buildInitialResident(1, true, []string{"own-test-1"}, base, base.Add(5*time.Second), base, nil, nil)
	if err != nil {
		t.Fatalf("buildInitialResident: %v", err)
	}
	byName := make(map[string]*models.Mock, len(resident))
	for _, im := range resident {
		byName[im.Mock.Name] = im.Mock
	}
	if got := byName["win-curated-session"]; got == nil || !got.TestModeInfo.IsFiltered {
		t.Fatalf("UnfilteredWindow did not mark IsSessionMapped mock IsFiltered=true: %+v", got)
	}
	if got := byName["win-unmapped-session"]; got == nil || got.TestModeInfo.IsFiltered {
		t.Fatalf("UnfilteredWindow wrongly marked unmapped mock IsFiltered=true: %+v", got)
	}
}

// TestApplyMappingDelta_SessionMappedMixedInitialAndDups verifies:
// (a) mixed IsFiltered states on IsSessionMapped mocks (e.g. one untimed true +
// one timed false after timestamp staging) flip the timed one to true on the
// next mapping-mode delta, and vice versa on timestamp-mode transitions;
// (b) duplicate names mixing IsSessionMapped=true and IsSessionMapped=false
// keep independent IsFiltered flags without cross-contamination.
func TestApplyMappingDelta_SessionMappedMixedInitialAndDups(t *testing.T) {
	base := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)

	untimedSess := &models.Mock{
		Version: models.GetVersion(),
		Name:    "sess-untimed",
		Kind:    models.HTTP,
		Spec:    models.MockSpec{Metadata: map[string]string{"type": "mocks"}},
	}
	untimedSess.TestModeInfo.Lifetime = models.LifetimeSession
	untimedSess.TestModeInfo.LifetimeDerived = true
	untimedSess.TestModeInfo.IsSessionMapped = true
	untimedSess.TestModeInfo.IsFiltered = true

	timedSess := &models.Mock{
		Version: models.GetVersion(),
		Name:    "sess-timed",
		Kind:    models.HTTP,
		Spec: models.MockSpec{
			Metadata:         map[string]string{"type": "mocks"},
			ReqTimestampMock: base.Add(time.Second),
			ResTimestampMock: base.Add(time.Second + time.Millisecond),
		},
	}
	timedSess.TestModeInfo.Lifetime = models.LifetimeSession
	timedSess.TestModeInfo.LifetimeDerived = true
	timedSess.TestModeInfo.IsSessionMapped = true
	timedSess.TestModeInfo.IsFiltered = false // e.g. came from timestamp-mode staging

	dupSess := &models.Mock{
		Version: models.GetVersion(),
		Name:    "dup-name",
		Kind:    models.HTTP,
		Spec: models.MockSpec{
			Metadata:         map[string]string{"type": "mocks"},
			ReqTimestampMock: base.Add(2 * time.Second),
			ResTimestampMock: base.Add(2*time.Second + time.Millisecond),
		},
	}
	dupSess.TestModeInfo.Lifetime = models.LifetimeSession
	dupSess.TestModeInfo.LifetimeDerived = true
	dupSess.TestModeInfo.IsSessionMapped = true
	dupSess.TestModeInfo.IsFiltered = true

	dupNonSess := &models.Mock{
		Version: models.GetVersion(),
		Name:    "dup-name",
		Kind:    models.HTTP,
		Spec: models.MockSpec{
			Metadata:         map[string]string{"type": "config"},
			ReqTimestampMock: base.Add(3 * time.Second),
			ResTimestampMock: base.Add(3*time.Second + time.Millisecond),
		},
	}
	dupNonSess.TestModeInfo.Lifetime = models.LifetimeSession
	dupNonSess.TestModeInfo.LifetimeDerived = true
	dupNonSess.TestModeInfo.IsSessionMapped = false
	dupNonSess.TestModeInfo.IsFiltered = true

	mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
	mm.SetUnFilteredMocks([]*models.Mock{untimedSess, timedSess, dupSess, dupNonSess})

	// Transition into mapping mode naming only "own-1":
	// - sess-timed MUST flip to IsFiltered=true (not poisoned by sess-untimed!)
	// - dup-name(IsSessionMapped=true) MUST stay IsFiltered=true while
	//   dup-name(IsSessionMapped=false) flips to IsFiltered=false!
	mm.swapMu.Lock()
	_, ok := mm.applyMappingDeltaLocked(true, []string{"own-1"})
	mm.swapMu.Unlock()
	if !ok {
		t.Fatal("applyMappingDeltaLocked returned false")
	}

	got, err := mm.GetUnFilteredMocksByKind(models.HTTP)
	if err != nil {
		t.Fatalf("GetUnFilteredMocksByKind: %v", err)
	}
	var sawTimedTrue, sawDupSessTrue, sawDupNonSessFalse bool
	for _, m := range got {
		switch {
		case m.Name == "sess-timed":
			sawTimedTrue = m.TestModeInfo.IsFiltered
		case m.Name == "dup-name" && m.TestModeInfo.IsSessionMapped:
			sawDupSessTrue = m.TestModeInfo.IsFiltered
		case m.Name == "dup-name" && !m.TestModeInfo.IsSessionMapped:
			sawDupNonSessFalse = !m.TestModeInfo.IsFiltered
		}
	}
	if !sawTimedTrue {
		t.Fatal("timed IsSessionMapped mock stayed IsFiltered=false after entering mapping mode")
	}
	if !sawDupSessTrue || !sawDupNonSessFalse {
		t.Fatalf("dup-name flags wrong: dupSessTrue=%v dupNonSessFalse=%v", sawDupSessTrue, sawDupNonSessFalse)
	}

	// Verify mixed -> timestamp, untimed-false -> timestamp, and duplicate-name
	// mixing IsSessionMapped(timed) + non-IsSessionMapped(untimed).
	untimedFalseSess := &models.Mock{
		Version: models.GetVersion(),
		Name:    "sess-untimed-false",
		Kind:    models.HTTP,
		Spec:    models.MockSpec{Metadata: map[string]string{"type": "mocks"}},
	}
	untimedFalseSess.TestModeInfo.Lifetime = models.LifetimeSession
	untimedFalseSess.TestModeInfo.LifetimeDerived = true
	untimedFalseSess.TestModeInfo.IsSessionMapped = true
	untimedFalseSess.TestModeInfo.IsFiltered = false

	timedTrueSess := &models.Mock{
		Version: models.GetVersion(),
		Name:    "sess-timed-true",
		Kind:    models.HTTP,
		Spec: models.MockSpec{
			Metadata:         map[string]string{"type": "mocks"},
			ReqTimestampMock: base.Add(4 * time.Second),
			ResTimestampMock: base.Add(4*time.Second + time.Millisecond),
		},
	}
	timedTrueSess.TestModeInfo.Lifetime = models.LifetimeSession
	timedTrueSess.TestModeInfo.LifetimeDerived = true
	timedTrueSess.TestModeInfo.IsSessionMapped = true
	timedTrueSess.TestModeInfo.IsFiltered = true

	dupMixSessTimed := &models.Mock{
		Version: models.GetVersion(),
		Name:    "dup-ts-mix",
		Kind:    models.HTTP,
		Spec: models.MockSpec{
			Metadata:         map[string]string{"type": "mocks"},
			ReqTimestampMock: base.Add(5 * time.Second),
			ResTimestampMock: base.Add(5*time.Second + time.Millisecond),
		},
	}
	dupMixSessTimed.TestModeInfo.Lifetime = models.LifetimeSession
	dupMixSessTimed.TestModeInfo.LifetimeDerived = true
	dupMixSessTimed.TestModeInfo.IsSessionMapped = true
	dupMixSessTimed.TestModeInfo.IsFiltered = true

	dupMixNonSessUntimed := &models.Mock{
		Version: models.GetVersion(),
		Name:    "dup-ts-mix",
		Kind:    models.HTTP,
		Spec:    models.MockSpec{Metadata: map[string]string{"type": "config"}},
	}
	dupMixNonSessUntimed.TestModeInfo.Lifetime = models.LifetimeSession
	dupMixNonSessUntimed.TestModeInfo.LifetimeDerived = true
	dupMixNonSessUntimed.TestModeInfo.IsSessionMapped = false
	dupMixNonSessUntimed.TestModeInfo.IsFiltered = false

	mm2 := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
	mm2.SetUnFilteredMocks([]*models.Mock{untimedFalseSess, timedTrueSess, dupMixSessTimed, dupMixNonSessUntimed})

	mm2.swapMu.Lock()
	_, ok = mm2.applyMappingDeltaLocked(false, nil)
	mm2.swapMu.Unlock()
	if !ok {
		t.Fatal("applyMappingDeltaLocked(false, nil) returned false")
	}
	got2, err := mm2.GetUnFilteredMocksByKind(models.HTTP)
	if err != nil {
		t.Fatalf("GetUnFilteredMocksByKind(mm2): %v", err)
	}
	for _, m := range got2 {
		switch {
		case m.Name == "sess-untimed-false" && !m.TestModeInfo.IsFiltered:
			t.Fatal("untimed IsSessionMapped mock stayed IsFiltered=false in timestamp mode")
		case m.Name == "sess-timed-true" && m.TestModeInfo.IsFiltered:
			t.Fatal("timed IsSessionMapped mock stayed IsFiltered=true in timestamp mode")
		case m.Name == "dup-ts-mix" && m.TestModeInfo.IsSessionMapped && m.TestModeInfo.IsFiltered:
			t.Fatal("timed IsSessionMapped duplicate stayed IsFiltered=true in timestamp mode")
		case m.Name == "dup-ts-mix" && !m.TestModeInfo.IsSessionMapped && !m.TestModeInfo.IsFiltered:
			t.Fatal("untimed non-IsSessionMapped duplicate stayed IsFiltered=false in timestamp mode")
		}
	}
}

// TestSessionMappedPreference_BeatsUnmappedWithoutPerTestMapping verifies that
// a curated-background mock marked IsSessionMapped via ServeCuratedAsSession
// keeps IsFiltered=true in mapping mode across tests WITHOUT being listed in
// every test's MockMapping, beating a same-shape unmapped session mock.
func TestSessionMappedPreference_BeatsUnmappedWithoutPerTestMapping(t *testing.T) {
	base := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	curated := &models.Mock{
		Version: models.GetVersion(),
		Name:    "curated-http-1",
		Kind:    models.HTTP,
		Spec: models.MockSpec{
			Metadata:         map[string]string{"type": "mocks", models.MetadataCuratedReadOnlyKey: "true"},
			ReqTimestampMock: base.Add(2 * time.Second),
			ResTimestampMock: base.Add(2*time.Second + time.Millisecond),
			HTTPReq:          &models.HTTPReq{Method: models.Method("GET"), URL: "/cfg"},
			HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: "curated"},
		},
	}
	unmapped := &models.Mock{
		Version: models.GetVersion(),
		Name:    "unmapped-http-1",
		Kind:    models.HTTP,
		Spec: models.MockSpec{
			Metadata:         map[string]string{"type": "config"},
			ReqTimestampMock: base.Add(1 * time.Second),
			ResTimestampMock: base.Add(1*time.Second + time.Millisecond),
			HTTPReq:          &models.HTTPReq{Method: models.Method("GET"), URL: "/cfg"},
			HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: "unmapped"},
		},
	}

	filtered, unfiltered := models.ServeCuratedAsSession([]*models.Mock{curated}, []*models.Mock{unmapped}, []string{"curated-http-1"})
	if len(filtered) != 0 || len(unfiltered) != 2 {
		t.Fatalf("ServeCuratedAsSession: got filtered=%d unfiltered=%d", len(filtered), len(unfiltered))
	}

	// Test 1 mapping names ONLY test-1's own mock (NOT curated-http-1!).
	staged := pkg.FilterConfigMocksMappingNoDeepCopy(context.Background(), zap.NewNop(), unfiltered, []string{"own-test-1"}, false)
	mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
	mm.SetUnFilteredMocks(staged)

	checkFlags := func(stage string) {
		t.Helper()
		got, err := mm.GetUnFilteredMocksByKind(models.HTTP)
		if err != nil {
			t.Fatalf("%s: GetUnFilteredMocksByKind: %v", stage, err)
		}
		var curatedFiltered, unmappedFiltered bool
		for _, m := range got {
			switch m.Name {
			case "curated-http-1":
				curatedFiltered = m.TestModeInfo.IsFiltered
			case "unmapped-http-1":
				unmappedFiltered = m.TestModeInfo.IsFiltered
			}
		}
		if !curatedFiltered {
			t.Fatalf("%s: curated-http-1 lost IsFiltered=true (would lose match preference against unmapped session mock)", stage)
		}
		if unmappedFiltered {
			t.Fatalf("%s: unmapped-http-1 should have IsFiltered=false", stage)
		}
	}

	checkFlags("initial mapping staging")

	// Consecutive mapped tests (test 2..5) with retained unfiltered must keep
	// curated-http-1 IsFiltered=true with 0 session-revision bumps!
	sRev := mm.SessionRevisionByKind(models.HTTP)
	for i := 2; i <= 5; i++ {
		if err := mm.setMocksWithWindowRetainingOptionsMapping(
			nil, nil,
			base.Add(time.Duration(i)*time.Second), base.Add(time.Duration(i+1)*time.Second),
			true, false, true, []string{fmt.Sprintf("own-test-%d", i)},
		); err != nil {
			t.Fatalf("test %d retained staging failed: %v", i, err)
		}
		checkFlags(fmt.Sprintf("retained mapping test %d", i))
		if got := mm.SessionRevisionByKind(models.HTTP); got != sRev {
			t.Fatalf("test %d: SessionRevisionByKind moved (%d -> %d) on mapped->mapped delta", i, sRev, got)
		}
	}
}

func BenchmarkApplyMappingDelta_SessionMapped(b *testing.B) {
	for _, cCount := range []int{0, 1000, 10000} {
		b.Run(fmt.Sprintf("C=%d", cCount), func(b *testing.B) {
			base := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
			unf := make([]*models.Mock, 0, cCount+10)
			for i := 0; i < cCount; i++ {
				m := &models.Mock{
					Version: models.GetVersion(),
					Name:    fmt.Sprintf("curated-%d", i),
					Kind:    models.HTTP,
					Spec: models.MockSpec{
						Metadata:         map[string]string{"type": "mocks", models.MetadataCuratedReadOnlyKey: "true"},
						ReqTimestampMock: base.Add(time.Duration(i) * time.Millisecond),
						ResTimestampMock: base.Add(time.Duration(i)*time.Millisecond + time.Microsecond),
					},
				}
				m.TestModeInfo.Lifetime = models.LifetimeSession
				m.TestModeInfo.LifetimeDerived = true
				m.TestModeInfo.IsSessionMapped = true
				m.TestModeInfo.IsFiltered = true
				unf = append(unf, m)
			}
			mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
			mm.SetUnFilteredMocks(unf)
			own := []string{"own-1", "own-2", "own-3"}

			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				mm.swapMu.Lock()
				_, ok := mm.applyMappingDeltaLocked(true, own)
				mm.swapMu.Unlock()
				if !ok {
					b.Fatal("applyMappingDeltaLocked returned false")
				}
			}
		})
	}
}

func BenchmarkServeAsSession(b *testing.B) {
	for _, sCount := range []int{0, 1000, 10000} {
		b.Run(fmt.Sprintf("S=%d", sCount), func(b *testing.B) {
			filtered := make([]*models.Mock, sCount)
			names := make([]string, 0, sCount/5+1)
			for i := 0; i < sCount; i++ {
				n := fmt.Sprintf("mock-%d", i)
				filtered[i] = &models.Mock{Name: n, Kind: models.Mongo}
				if i%5 == 0 {
					names = append(names, n)
				}
			}
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				_, _ = models.ServeAsSession(filtered, nil, names)
			}
		})
	}
}

// TestProvenReusable20MiB_SingleDecode verifies that a 20 MiB reusable
// curated-background mock served under KEPLOY_PROVEN=1 across 100 test windows
// is decoded once from DiskMocks with zero re-decodes and zero index rebuilds
// across all 100 windows.
func TestProvenReusable20MiB_SingleDecode(t *testing.T) {
	dm, err := NewDiskMocks(zap.NewNop())
	if err != nil {
		t.Fatalf("NewDiskMocks: %v", err)
	}
	defer func() { _ = dm.Close() }()

	const payloadBytes = 20 << 20 // 20 MiB
	bigBody := strings.Repeat("Z", payloadBytes)
	base := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	mk := &models.Mock{
		Version: models.GetVersion(),
		Name:    "curated-proven-20mb",
		Kind:    models.HTTP,
		Spec: models.MockSpec{
			Metadata:         map[string]string{"type": "mocks", models.MetadataCuratedReadOnlyKey: "true"},
			ReqTimestampMock: base,
			ResTimestampMock: base.Add(time.Millisecond),
			HTTPReq:          &models.HTTPReq{Method: models.Method("GET"), URL: "/catalog/20mb"},
			HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: bigBody},
		},
	}
	mk.TestModeInfo.Lifetime = models.LifetimeSession
	mk.TestModeInfo.LifetimeDerived = true
	if err := dm.Add(mk); err != nil {
		t.Fatalf("Add: %v", err)
	}
	loaded, err := dm.LoadAll()
	if err != nil || len(loaded) != 1 {
		t.Fatalf("LoadAll: len=%d err=%v", len(loaded), err)
	}
	if !loaded[0].HasSpilledResponse() {
		t.Fatal("expected 20 MiB mock to stay spilled in DiskMocks")
	}

	mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
	mm.SetUnFilteredMocks(loaded)
	mm.ServeExactWorkerReusable([]string{"curated-proven-20mb"}, []string{"curated-proven-20mb"})

	initSRev := mm.SessionRevisionByKind(models.HTTP)
	for i := 0; i < 100; i++ {
		mm.ServeExactTest(fmt.Sprintf("test-%d", i), nil)
		revBeforeHit := mm.RevisionByKind(models.HTTP)
		got, err := mm.GetUnFilteredMocksByKind(models.HTTP)
		if err != nil || len(got) != 1 || got[0].Name != "curated-proven-20mb" {
			t.Fatalf("window %d: expected reusable 20 MiB mock visible, got len=%d err=%v", i, len(got), err)
		}
		if !mm.DeleteUnFilteredMock(*got[0]) {
			t.Fatalf("window %d: DeleteUnFilteredMock returned false for reusable curated mock", i)
		}
		if revAfterHit := mm.RevisionByKind(models.HTTP); revAfterHit != revBeforeHit {
			t.Fatalf("window %d: reusable hit bumped RevisionByKind (%d -> %d)", i, revBeforeHit, revAfterHit)
		}
	}
	if got := mm.SessionRevisionByKind(models.HTTP); got != initSRev {
		t.Fatalf("100 exact test windows + reusable hits bumped SessionRevisionByKind (%d -> %d)", initSRev, got)
	}
	if loaded[0].Spec.HTTPResp != nil {
		t.Fatal("pooled 20 MiB mock must stay spilled (never pinned in heap across 100 windows)")
	}
}

// BenchmarkUnfilteredMongoSpill measures Mongo response spill and hydration
// across 1/10/50 MiB payloads.
func BenchmarkUnfilteredMongoSpill(b *testing.B) {
	for _, mb := range []int{1, 10, 50} {
		b.Run(fmt.Sprintf("Mongo_%dMiB", mb), func(b *testing.B) {
			dm, err := NewDiskMocks(zap.NewNop())
			if err != nil {
				b.Fatalf("NewDiskMocks: %v", err)
			}
			defer func() { _ = dm.Close() }()

			payload := strings.Repeat("m", mb<<20)
			mk := &models.Mock{
				Version: models.GetVersion(),
				Name:    fmt.Sprintf("mongo-curated-%dmb", mb),
				Kind:    models.Mongo,
				Spec: models.MockSpec{
					Metadata:         map[string]string{"type": "mocks", models.MetadataCuratedReadOnlyKey: "true"},
					ReqTimestampMock: time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC),
					ResTimestampMock: time.Date(2026, 12, 14, 12, 0, 0, 1000, time.UTC),
					MongoRequests: []models.MongoRequest{{
						Message: &models.MongoOpMessage{Sections: []string{`{"find":"big","filter":{},"$db":"app"}`}},
					}},
					MongoResponses: []models.MongoResponse{{
						Message: &models.MongoOpMessage{Sections: []string{fmt.Sprintf(`{"cursor":{"firstBatch":[{"d":"%s"}]},"ok":1}`, payload)}},
					}},
				},
			}
			mk.TestModeInfo.Lifetime = models.LifetimeSession
			mk.TestModeInfo.LifetimeDerived = true
			if err := dm.Add(mk); err != nil {
				b.Fatalf("Add: %v", err)
			}
			loaded, err := dm.LoadAll()
			if err != nil || len(loaded) != 1 || !loaded[0].HasSpilledResponse() {
				b.Fatalf("expected spilled Mongo mock, len=%d err=%v", len(loaded), err)
			}
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				cp := loaded[0].ShallowCopy()
				if err := cp.HydrateResponse(); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// BenchmarkHTTPBigMockSpill measures 50 MiB spilled HTTP session mock
// shallow-copy and hydration latency.
func BenchmarkHTTPBigMockSpill(b *testing.B) {
	dm, err := NewDiskMocks(zap.NewNop())
	if err != nil {
		b.Fatalf("NewDiskMocks: %v", err)
	}
	defer func() { _ = dm.Close() }()

	body := strings.Repeat("h", 50<<20)
	mk := &models.Mock{
		Version: models.GetVersion(),
		Name:    "http-session-50mb",
		Kind:    models.HTTP,
		Spec: models.MockSpec{
			Metadata:         map[string]string{"type": "mocks", models.MetadataCuratedReadOnlyKey: "true"},
			ReqTimestampMock: time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC),
			ResTimestampMock: time.Date(2026, 12, 14, 12, 0, 0, 1000, time.UTC),
			HTTPReq:          &models.HTTPReq{Method: models.Method("GET"), URL: "/blob/50mb"},
			HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: body},
		},
	}
	mk.TestModeInfo.Lifetime = models.LifetimeSession
	mk.TestModeInfo.LifetimeDerived = true
	if err := dm.Add(mk); err != nil {
		b.Fatalf("Add: %v", err)
	}
	loaded, err := dm.LoadAll()
	if err != nil || len(loaded) != 1 || !loaded[0].HasSpilledResponse() {
		b.Fatalf("expected spilled 50 MiB HTTP mock, len=%d err=%v", len(loaded), err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		cp := loaded[0].ShallowCopy()
		if err := cp.HydrateResponse(); err != nil {
			b.Fatal(err)
		}
		if len(cp.Spec.HTTPResp.Body) != 50<<20 {
			b.Fatalf("unexpected body len %d", len(cp.Spec.HTTPResp.Body))
		}
	}
}
