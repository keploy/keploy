package integrations

import (
	"context"
	"testing"

	"go.keploy.io/server/v3/pkg/models"
)

func TestShapeRefusalIndex_NarrowR2_NeverSaysNone(t *testing.T) {
	db := newShapeRefusalTestDB()
	mocks := []*models.Mock{
		{Name: "r0", Kind: models.HTTP},
		{Name: "r1", Kind: models.HTTP},
	}
	res := LoadOrBuildShapeRefusalIndex(context.Background(), db, ShapeRefusalConfig{
		Kind:  models.HTTP,
		Shape: "POST:/narrow-r2-never-none",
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
				Keys: []ShapeRefusalKey{{Field: "body.email", Value: m.Name + "@example.com", Who: true}},
			}
		},
	})
	if res.Status != ShapeRefusalBuildComplete || res.Index == nil {
		t.Fatalf("build failed: %+v", res)
	}
	// Half 1 Query still refuses an absent WHO value.
	qr := res.Index.Query([]ShapeRefusalKey{{Field: "body.email", Value: "ghost@example.com", Who: true}}, true, nil)
	if qr.Outcome != ShapeRefusalDefinitelyNone {
		t.Fatalf("Half 1 Query must refuse absent WHO, got %+v", qr)
	}
	// Half 2 NarrowByWho NEVER says "none": absent WHO returns UNKNOWN (Undecided).
	nr := res.Index.NarrowByWho([]ShapeRefusalKey{{Field: "body.email", Value: "ghost@example.com", Who: true}}, nil)
	if nr.Outcome != ShapeRefusalUndecided {
		t.Fatalf("Half 2 NarrowByWho must NEVER say DefinitelyNone; expected Undecided, got %+v", nr)
	}
}

func TestShapeRefusalIndex_Narrow_WhoCoverageNonWhoAndMultiWho(t *testing.T) {
	t.Run("1a_non_who_key_returns_unknown_even_when_other_who_exists", func(t *testing.T) {
		db := newShapeRefusalTestDB()
		mocks := []*models.Mock{{Name: "r0", Kind: models.HTTP}}
		res := LoadOrBuildShapeRefusalIndex(context.Background(), db, ShapeRefusalConfig{
			Kind:  models.HTTP,
			Shape: "POST:/narrow-r2-s1a",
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
						{Field: "body.email", Value: "alice@example.com", Who: true},
						{Field: "body.req_id", Value: "req-1", Who: false},
					},
				}
			},
		})
		// Querying with Who:false must return UNKNOWN.
		if nr := res.Index.NarrowByWho([]ShapeRefusalKey{{Field: "body.req_id", Value: "fresh-req-2", Who: false}}, nil); nr.Outcome != ShapeRefusalUndecided {
			t.Fatalf("Who:false absent must return Undecided, got %+v", nr)
		}
		if nr := res.Index.NarrowByWho([]ShapeRefusalKey{{Field: "body.req_id", Value: "req-1", Who: false}}, nil); nr.Outcome != ShapeRefusalUndecided {
			t.Fatalf("Who:false present must return Undecided, got %+v", nr)
		}
		// Querying a field that was only indexed as non-WHO with Who:true must return UNKNOWN.
		if nr := res.Index.NarrowByWho([]ShapeRefusalKey{{Field: "body.req_id", Value: "req-1", Who: true}}, nil); nr.Outcome != ShapeRefusalUndecided {
			t.Fatalf("non-WHO indexed field must return Undecided even when queried with Who:true, got %+v", nr)
		}
		if nr := res.Index.NarrowByWho([]ShapeRefusalKey{{Field: "body.req_id", Value: "fresh-req-2", Who: true}}, nil); nr.Outcome != ShapeRefusalUndecided {
			t.Fatalf("non-WHO absent field must return Undecided, got %+v", nr)
		}
	})

	t.Run("1b_unindexed_who_field_returns_unknown", func(t *testing.T) {
		db := newShapeRefusalTestDB()
		mocks := []*models.Mock{{Name: "r0", Kind: models.HTTP}}
		res := LoadOrBuildShapeRefusalIndex(context.Background(), db, ShapeRefusalConfig{
			Kind:  models.HTTP,
			Shape: "POST:/narrow-r2-s1b",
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
					Keys: []ShapeRefusalKey{{Field: "body.email", Value: "alice@example.com", Who: true}},
				}
			},
		})
		if nr := res.Index.NarrowByWho([]ShapeRefusalKey{{Field: "body.tenant_id", Value: "t-1", Who: true}}, nil); nr.Outcome != ShapeRefusalUndecided {
			t.Fatalf("unindexed WHO field must return Undecided, got %+v", nr)
		}
	})

	t.Run("1c_sparse_or_empty_who_sibling_returns_unknown_never_drops", func(t *testing.T) {
		db := newShapeRefusalTestDB()
		mocks := []*models.Mock{{Name: "r0", Kind: models.HTTP}, {Name: "r1", Kind: models.HTTP}}
		res := LoadOrBuildShapeRefusalIndex(context.Background(), db, ShapeRefusalConfig{
			Kind:  models.HTTP,
			Shape: "POST:/narrow-r2-s1c",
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
						Keys: []ShapeRefusalKey{{Field: "body.email", Value: "alice@example.com", Who: true}},
					}
				}
				return ShapeRefusalRecordingFacts{
					Name: m.Name,
					Keys: []ShapeRefusalKey{{Field: "body.email", Value: "", Who: true}},
				}
			},
		})
		if nr := res.Index.NarrowByWho([]ShapeRefusalKey{{Field: "body.email", Value: "alice@example.com", Who: true}}, nil); nr.Outcome != ShapeRefusalUndecided {
			t.Fatalf("sparse WHO sibling must return Undecided (never drop r1), got %+v", nr)
		}
		if nr := res.Index.NarrowByWho([]ShapeRefusalKey{{Field: "body.email", Value: "bob@example.com", Who: true}}, nil); nr.Outcome != ShapeRefusalUndecided {
			t.Fatalf("sparse WHO absent must return Undecided, got %+v", nr)
		}
	})

	t.Run("1d_disjoint_or_duplicate_multi_who_returns_unknown", func(t *testing.T) {
		db := newShapeRefusalTestDB()
		mocks := []*models.Mock{{Name: "r0", Kind: models.HTTP}, {Name: "r1", Kind: models.HTTP}}
		res := LoadOrBuildShapeRefusalIndex(context.Background(), db, ShapeRefusalConfig{
			Kind:  models.HTTP,
			Shape: "POST:/narrow-r2-s1d-disjoint",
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
						Keys: []ShapeRefusalKey{{Field: "body.email", Value: "alice@example.com", Who: true}},
					}
				}
				return ShapeRefusalRecordingFacts{
					Name: m.Name,
					Keys: []ShapeRefusalKey{{Field: "body.phone", Value: "555-0100", Who: true}},
				}
			},
		})
		nr := res.Index.NarrowByWho([]ShapeRefusalKey{
			{Field: "body.email", Value: "alice@example.com", Who: true},
			{Field: "body.phone", Value: "555-0100", Who: true},
		}, nil)
		if nr.Outcome != ShapeRefusalUndecided {
			t.Fatalf("disjoint multi-WHO must return Undecided, got %+v", nr)
		}

		// Two values on the same WHO field in live call -> UNKNOWN.
		db2 := newShapeRefusalTestDB()
		res2 := LoadOrBuildShapeRefusalIndex(context.Background(), db2, ShapeRefusalConfig{
			Kind:  models.HTTP,
			Shape: "POST:/narrow-r2-s1d-dup",
			Stream: func(_ context.Context, visit func(*models.Mock) bool) error {
				for _, m := range mocks {
					if !visit(m) {
						return nil
					}
				}
				return nil
			},
			Extract: func(m *models.Mock) ShapeRefusalRecordingFacts {
				val := "a@x.com"
				if m.Name == "r1" {
					val = "b@x.com"
				}
				return ShapeRefusalRecordingFacts{
					Name: m.Name,
					Keys: []ShapeRefusalKey{{Field: "body.email", Value: val, Who: true}},
				}
			},
		})
		nr2 := res2.Index.NarrowByWho([]ShapeRefusalKey{
			{Field: "body.email", Value: "a@x.com", Who: true},
			{Field: "body.email", Value: "b@x.com", Who: true},
		}, nil)
		if nr2.Outcome != ShapeRefusalUndecided {
			t.Fatalf("duplicate-field multi-WHO must return Undecided, got %+v", nr2)
		}
	})
}

func TestShapeRefusalIndex_Narrow_UnnamedAndUndecidedReturnUnknown(t *testing.T) {
	t.Run("2a_unnamed_decided_sibling_returns_unknown", func(t *testing.T) {
		db := newShapeRefusalTestDB()
		mocks := []*models.Mock{{Name: "", Kind: models.HTTP}, {Name: "rec-1", Kind: models.HTTP}}
		res := LoadOrBuildShapeRefusalIndex(context.Background(), db, ShapeRefusalConfig{
			Kind:  models.HTTP,
			Shape: "POST:/narrow-r2-s2a",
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
					Keys: []ShapeRefusalKey{{Field: "body.email", Value: "alice@example.com", Who: true}},
				}
			},
		})
		nr := res.Index.NarrowByWho([]ShapeRefusalKey{{Field: "body.email", Value: "alice@example.com", Who: true}}, nil)
		if nr.Outcome != ShapeRefusalUndecided {
			t.Fatalf("unnamed decided recording must force Undecided (never silently drop), got %+v", nr)
		}
	})

	t.Run("2b_unnamed_undecided_recording_returns_unknown", func(t *testing.T) {
		db := newShapeRefusalTestDB()
		mocks := []*models.Mock{{Name: "", Kind: models.HTTP}, {Name: "rec-1", Kind: models.HTTP}}
		res := LoadOrBuildShapeRefusalIndex(context.Background(), db, ShapeRefusalConfig{
			Kind:  models.HTTP,
			Shape: "POST:/narrow-r2-s2b",
			Stream: func(_ context.Context, visit func(*models.Mock) bool) error {
				for _, m := range mocks {
					if !visit(m) {
						return nil
					}
				}
				return nil
			},
			Extract: func(m *models.Mock) ShapeRefusalRecordingFacts {
				if m.Name == "" {
					return ShapeRefusalRecordingFacts{Name: "", Undecided: true, EarlierTest: true}
				}
				return ShapeRefusalRecordingFacts{
					Name: m.Name,
					Keys: []ShapeRefusalKey{{Field: "body.email", Value: "alice@example.com", Who: true}},
				}
			},
		})
		nr := res.Index.NarrowByWho([]ShapeRefusalKey{{Field: "body.email", Value: "alice@example.com", Who: true}}, nil)
		if nr.Outcome != ShapeRefusalUndecided {
			t.Fatalf("unnamed undecided recording must force Undecided, got %+v", nr)
		}
	})
}

func TestShapeRefusalIndex_Narrow_AllWhoDistinctInvariants(t *testing.T) {
	t.Run("3a_who_true_then_who_false_collision_is_not_distinct", func(t *testing.T) {
		for _, order := range []string{"who_first", "nonwho_first"} {
			t.Run(order, func(t *testing.T) {
				db := newShapeRefusalTestDB()
				mocks := []*models.Mock{{Name: "r0", Kind: models.HTTP}, {Name: "r1", Kind: models.HTTP}}
				res := LoadOrBuildShapeRefusalIndex(context.Background(), db, ShapeRefusalConfig{
					Kind:  models.HTTP,
					Shape: "POST:/narrow-r2-s3a-" + order,
					Stream: func(_ context.Context, visit func(*models.Mock) bool) error {
						for _, m := range mocks {
							if !visit(m) {
								return nil
							}
						}
						return nil
					},
					Extract: func(m *models.Mock) ShapeRefusalRecordingFacts {
						who := (m.Name == "r0") == (order == "who_first")
						return ShapeRefusalRecordingFacts{
							Name: m.Name,
							Keys: []ShapeRefusalKey{{Field: "body.email", Value: "alice@example.com", Who: who}},
						}
					},
				})
				if res.Index.Summary().AllWhoDistinct {
					t.Fatalf("order=%s: Who/non-Who collision must set AllWhoDistinct=false, got %+v", order, res.Index.Summary())
				}
			})
		}
	})

	t.Run("3b_marked_or_wildcard_who_field_is_not_distinct", func(t *testing.T) {
		for _, mark := range []string{"*", "body.email", "body"} {
			t.Run("mark_"+mark, func(t *testing.T) {
				db := newShapeRefusalTestDB()
				mocks := []*models.Mock{{Name: "r0", Kind: models.HTTP}, {Name: "r1", Kind: models.HTTP}}
				res := LoadOrBuildShapeRefusalIndex(context.Background(), db, ShapeRefusalConfig{
					Kind:  models.HTTP,
					Shape: "POST:/narrow-r2-s3b-" + mark,
					Stream: func(_ context.Context, visit func(*models.Mock) bool) error {
						for _, m := range mocks {
							if !visit(m) {
								return nil
							}
						}
						return nil
					},
					Extract: func(m *models.Mock) ShapeRefusalRecordingFacts {
						var marked []string
						if m.Name == "r0" {
							marked = []string{mark}
						}
						return ShapeRefusalRecordingFacts{
							Name:         m.Name,
							MarkedFields: marked,
							Keys:         []ShapeRefusalKey{{Field: "body.email", Value: m.Name + "@x.com", Who: true}},
						}
					},
				})
				if res.Index.Summary().AllWhoDistinct {
					t.Fatalf("mark=%q: marked WHO field must set AllWhoDistinct=false, got %+v", mark, res.Index.Summary())
				}
			})
		}
	})

	t.Run("3c_missing_or_empty_who_sibling_is_not_distinct", func(t *testing.T) {
		db := newShapeRefusalTestDB()
		mocks := []*models.Mock{{Name: "r0", Kind: models.HTTP}, {Name: "r1", Kind: models.HTTP}}
		res := LoadOrBuildShapeRefusalIndex(context.Background(), db, ShapeRefusalConfig{
			Kind:  models.HTTP,
			Shape: "POST:/narrow-r2-s3c",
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
						Keys: []ShapeRefusalKey{{Field: "body.email", Value: "a@x.com", Who: true}},
					}
				}
				return ShapeRefusalRecordingFacts{
					Name: m.Name,
					Keys: []ShapeRefusalKey{{Field: "body.email", Value: "", Who: true}},
				}
			},
		})
		if res.Index.Summary().AllWhoDistinct {
			t.Fatalf("missing/empty WHO sibling must set AllWhoDistinct=false, got %+v", res.Index.Summary())
		}
	})
}

func TestShapeRefusalIndex_Narrow_ListWildcardAndMarkedPaths(t *testing.T) {
	cases := []struct {
		name      string
		recField  string
		recMark   string
		liveField string
		liveVal   string
	}{
		{
			name:      "marked_parent_covers_bracket_index_path",
			recField:  "body.items[0].email",
			recMark:   "body.items",
			liveField: "body.items[0].email",
			liveVal:   "alice@x.com",
		},
		{
			name:      "unmarked_bracket_list_path_returns_unknown",
			recField:  "body.items[0].email",
			liveField: "body.items[0].email",
			liveVal:   "alice@x.com",
		},
		{
			name:      "unmarked_dot_digit_list_path_returns_unknown",
			recField:  "body.items.0.email",
			liveField: "body.items.0.email",
			liveVal:   "alice@x.com",
		},
		{
			name:      "wildcard_in_who_field_returns_unknown",
			recField:  "a.*.email",
			liveField: "a.*.email",
			liveVal:   "alice@x.com",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			db := newShapeRefusalTestDB()
			mocks := []*models.Mock{{Name: "r0", Kind: models.HTTP}}
			res := LoadOrBuildShapeRefusalIndex(context.Background(), db, ShapeRefusalConfig{
				Kind:  models.HTTP,
				Shape: "POST:/narrow-r2-s4-" + tc.name,
				Stream: func(_ context.Context, visit func(*models.Mock) bool) error {
					for _, m := range mocks {
						if !visit(m) {
							return nil
						}
					}
					return nil
				},
				Extract: func(m *models.Mock) ShapeRefusalRecordingFacts {
					var marks []string
					if tc.recMark != "" {
						marks = []string{tc.recMark}
					}
					return ShapeRefusalRecordingFacts{
						Name:         m.Name,
						MarkedFields: marks,
						Keys:         []ShapeRefusalKey{{Field: tc.recField, Value: "alice@x.com", Who: true}},
					}
				},
			})
			nr := res.Index.NarrowByWho([]ShapeRefusalKey{{Field: tc.liveField, Value: tc.liveVal, Who: true}}, nil)
			if nr.Outcome != ShapeRefusalUndecided {
				t.Fatalf("%s: list/wildcard/marked WHO path must return Undecided, got %+v", tc.name, nr)
			}
			if res.Index.Summary().AllWhoDistinct {
				t.Fatalf("%s: list/wildcard/marked WHO path must not claim AllWhoDistinct=true", tc.name)
			}
		})
	}
}

func TestShapeRefusalIndex_Narrow_L6_SeenInEarlierTestAndTotalRecordings(t *testing.T) {
	db := newShapeRefusalTestDB()
	mocks := []*models.Mock{
		{Name: "u0", Kind: models.HTTP},
		{Name: "r1", Kind: models.HTTP},
	}
	res := LoadOrBuildShapeRefusalIndex(context.Background(), db, ShapeRefusalConfig{
		Kind:  models.HTTP,
		Shape: "POST:/narrow-r2-l5-l6",
		Stream: func(_ context.Context, visit func(*models.Mock) bool) error {
			for _, m := range mocks {
				if !visit(m) {
					return nil
				}
			}
			return nil
		},
		Extract: func(m *models.Mock) ShapeRefusalRecordingFacts {
			if m.Name == "u0" {
				return ShapeRefusalRecordingFacts{
					Name:        "u0",
					Undecided:   true,
					EarlierTest: true,
					Keys:        []ShapeRefusalKey{{Field: "body.email", Value: "alice@x.com", Who: true}},
				}
			}
			return ShapeRefusalRecordingFacts{
				Name:        "r1",
				EarlierTest: false,
				Keys:        []ShapeRefusalKey{{Field: "body.email", Value: "alice@x.com", Who: true}},
			}
		},
	})
	sum := res.Index.Summary()
	if sum.TotalRecordings != 2 || sum.UndecidedCount != 1 {
		t.Fatalf("Summary.TotalRecordings must include undecided recordings (want Total=2 Undecided=1), got %+v", sum)
	}
	nr := res.Index.NarrowByWho([]ShapeRefusalKey{{Field: "body.email", Value: "alice@x.com", Who: true}}, nil)
	if nr.Outcome != ShapeRefusalUndecided {
		t.Fatalf("shape with undecided recording must return Undecided, got %+v", nr)
	}
	if !nr.SeenInEarlierTest {
		t.Fatalf("SeenInEarlierTest must reflect EarlierTest:true on Undecided recording with WHO keys, got %+v", nr)
	}
}
