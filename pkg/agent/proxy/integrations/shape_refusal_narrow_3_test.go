package integrations

import (
	"context"
	"testing"

	"go.keploy.io/server/v3/pkg/models"
)

func TestShapeRefusalIndex_Narrow_MixedWhoDupKeysNeverHideCollisionOrMultiVal(t *testing.T) {
	t.Run("variant1_nonwho_then_who_dup_plus_second_who_returns_unknown_and_not_distinct", func(t *testing.T) {
		db := newShapeRefusalTestDB()
		mocks := []*models.Mock{{Name: "r0", Kind: models.HTTP}, {Name: "r1", Kind: models.HTTP}}
		res := LoadOrBuildShapeRefusalIndex(context.Background(), db, ShapeRefusalConfig{
			Kind:  models.HTTP,
			Shape: "POST:/narrow-r3-s1-v1",
			Stream: func(_ context.Context, visit func(*models.Mock) bool) error {
				for _, m := range mocks {
					if !visit(m) {
						return nil
					}
				}
				return nil
			},
			Extract: func(m *models.Mock) ShapeRefusalRecordingFacts {
				if m.Name == "r0" {
					return ShapeRefusalRecordingFacts{
						Name: m.Name,
						Keys: []ShapeRefusalKey{
							{Field: "body.email", Value: "alice@x.com", Who: false},
							{Field: "body.email", Value: "alice@x.com", Who: true},
							{Field: "body.email", Value: "bob@x.com", Who: true},
						},
					}
				}
				return ShapeRefusalRecordingFacts{
					Name: m.Name,
					Keys: []ShapeRefusalKey{{Field: "body.email", Value: "carol@x.com", Who: true}},
				}
			},
		})
		if res.Index.Summary().AllWhoDistinct {
			t.Fatalf("mixed Who:false+Who:true dup + second WHO must set AllWhoDistinct=false, got %+v", res.Index.Summary())
		}
		if nr := res.Index.NarrowByWho([]ShapeRefusalKey{{Field: "body.email", Value: "bob@x.com", Who: true}}, nil); nr.Outcome != ShapeRefusalUndecided {
			t.Fatalf("multi-val WHO hidden by Who:false dup must return Undecided, got %+v", nr)
		}
	})

	t.Run("variant2_cross_rec_who_nonwho_collision_after_dup_not_distinct", func(t *testing.T) {
		db := newShapeRefusalTestDB()
		mocks := []*models.Mock{{Name: "r0", Kind: models.HTTP}, {Name: "r1", Kind: models.HTTP}}
		res := LoadOrBuildShapeRefusalIndex(context.Background(), db, ShapeRefusalConfig{
			Kind:  models.HTTP,
			Shape: "POST:/narrow-r3-s1-v2",
			Stream: func(_ context.Context, visit func(*models.Mock) bool) error {
				for _, m := range mocks {
					if !visit(m) {
						return nil
					}
				}
				return nil
			},
			Extract: func(m *models.Mock) ShapeRefusalRecordingFacts {
				if m.Name == "r0" {
					return ShapeRefusalRecordingFacts{
						Name: m.Name,
						Keys: []ShapeRefusalKey{
							{Field: "body.email", Value: "alice@x.com", Who: false},
							{Field: "body.email", Value: "alice@x.com", Who: true},
						},
					}
				}
				return ShapeRefusalRecordingFacts{
					Name: m.Name,
					Keys: []ShapeRefusalKey{
						{Field: "body.email", Value: "alice@x.com", Who: false},
						{Field: "body.email", Value: "bob@x.com", Who: true},
					},
				}
			},
		})
		if res.Index.Summary().AllWhoDistinct {
			t.Fatalf("cross-rec Who/non-Who collision after dup must set AllWhoDistinct=false, got %+v", res.Index.Summary())
		}
	})

	t.Run("variant3_who_then_nonwho_dup_returns_unknown_and_not_distinct", func(t *testing.T) {
		db := newShapeRefusalTestDB()
		mocks := []*models.Mock{{Name: "r0", Kind: models.HTTP}}
		res := LoadOrBuildShapeRefusalIndex(context.Background(), db, ShapeRefusalConfig{
			Kind:  models.HTTP,
			Shape: "POST:/narrow-r3-s1-v3",
			Stream: func(_ context.Context, visit func(*models.Mock) bool) error {
				for _, m := range mocks {
					if !visit(m) {
						return nil
					}
				}
				return nil
			},
			Extract: func(m *models.Mock) ShapeRefusalRecordingFacts {
				return ShapeRefusalRecordingFacts{
					Name: m.Name,
					Keys: []ShapeRefusalKey{
						{Field: "body.email", Value: "alice@x.com", Who: true},
						{Field: "body.email", Value: "alice@x.com", Who: false},
					},
				}
			},
		})
		if res.Index.Summary().AllWhoDistinct {
			t.Fatalf("Who:true then Who:false dup must set AllWhoDistinct=false, got %+v", res.Index.Summary())
		}
		if nr := res.Index.NarrowByWho([]ShapeRefusalKey{{Field: "body.email", Value: "alice@x.com", Who: true}}, nil); nr.Outcome != ShapeRefusalUndecided {
			t.Fatalf("Who:true then Who:false dup must return Undecided, got %+v", nr)
		}
	})
}
