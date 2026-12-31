package integrations

import (
	"context"
	"testing"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mocknoise"
	"go.keploy.io/server/v3/pkg/models"
)

func TestShapeRefusalIndex_ORMarkedKeyNeverRefusesOrDrops(t *testing.T) {
	db := newShapeRefusalTestDB()
	mocks := []*models.Mock{
		{Name: "rec-1", Kind: models.HTTP},
		{Name: "rec-2", Kind: models.HTTP},
	}
	res := LoadOrBuildShapeRefusalIndex(context.Background(), db, ShapeRefusalConfig{
		Kind:  models.HTTP,
		Shape: "POST:/r3-b1-or-marked",
		Stream: func(_ context.Context, visit func(*models.Mock) bool) error {
			for _, m := range mocks {
				if !visit(m) {
					return nil
				}
			}
			return nil
		},
		Extract: func(m *models.Mock) ShapeRefusalRecordingFacts {
			if m.Name == "rec-1" {
				return ShapeRefusalRecordingFacts{
					Name:         m.Name,
					MarkedFields: []string{"body.a"},
					Keys: []ShapeRefusalKey{
						{Field: "body.a", Value: "rec-a-1"},
						{Field: "body.b", Value: "rec-b-1"},
						{Field: "body.email", Value: "alice@example.com", Who: true},
					},
				}
			}
			return ShapeRefusalRecordingFacts{
				Name: m.Name,
				Keys: []ShapeRefusalKey{
					{Field: "body.a", Value: "rec-a-2"},
					{Field: "body.b", Value: "rec-b-2"},
					{Field: "body.email", Value: "bob@example.com", Who: true},
				},
			}
		},
	})
	if res.Status != ShapeRefusalBuildComplete || res.Index == nil {
		t.Fatalf("build failed: %+v", res)
	}

	t.Run("B1a_or_marked_plus_absent_returns_undecided", func(t *testing.T) {
		qr := res.Index.Query([]ShapeRefusalKey{
			{Field: "body.a", Value: "live-a"},
			{Field: "body.b", Value: "live-b-absent"},
		}, false, nil)
		if qr.Outcome != ShapeRefusalUndecided {
			t.Fatalf("requireAllPresent=false with marked body.a + absent body.b must return Undecided, got %+v", qr)
		}
	})

	t.Run("B1b_or_marked_plus_hit_returns_undecided_never_drops_candidate", func(t *testing.T) {
		qr := res.Index.Query([]ShapeRefusalKey{
			{Field: "body.a", Value: "live-a"},
			{Field: "body.b", Value: "rec-b-2"},
		}, false, nil)
		if qr.Outcome != ShapeRefusalUndecided {
			t.Fatalf("requireAllPresent=false with marked body.a + hit body.b must return Undecided (never drop rec-1), got %+v", qr)
		}
	})

	t.Run("unmarked_absent_who_still_refuses_in_pass1", func(t *testing.T) {
		qr := res.Index.Query([]ShapeRefusalKey{
			{Field: "body.a", Value: "live-a"},
			{Field: "body.email", Value: "ghost@example.com", Who: true},
		}, false, nil)
		if qr.Outcome != ShapeRefusalDefinitelyNone {
			t.Fatalf("unmarked never-recorded WHO key must still refuse in Pass 1, got %+v", qr)
		}
	})
}

func TestShapeRefusalIndex_NoiseFieldPathEnvelopeBareAndScoped(t *testing.T) {
	cases := []struct {
		name  string
		mark  string
		field string
		want  bool
	}{
		{"whole_body_covers_body_email", "body", "body.email", true},
		{"request_body_covers_body_email", "request.body", "body.email", true},
		{"trailing_dot_body_covers_body_email", "body.", "body.email", true},
		{"whole_header_covers_header_auth", "header", "header.authorization", true},
		{"whole_headers_covers_header_auth", "headers", "header.x-auth", true},
		{"whole_query_covers_query_tok", "query", "query.token", true},
		{"whole_url_query_covers_query_tok", "url.query", "query.token", true},
		{"bare_email_covers_array_element", "email", "body.items[0].email", true},
		{"index_free_array_path_covers_indexed_element", "body.items.email", "body.items[0].email", true},
		{"cross_envelope_body_does_not_cover_header", "body", "header.authorization", false},
		{"cross_envelope_header_does_not_cover_body", "header", "body.email", false},
		{"specific_body_email_does_not_cover_bare_body", "body.email", "body", false},
		{"concrete_index_0_does_not_leak_to_index_1", "body.items[0].email", "body.items[1].email", false},
		{"positional_param_0_does_not_leak_to_param_1", "param.0", "param.1", false},
		{"nested_body_wildcard_does_not_become_global_star", "body.body.*", "body.email", false},
		{"nested_body_wildcard_covers_nested_body_child", "body.body.*", "body.body.trace", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := mocknoise.MatchNoiseFieldPath(tc.mark, tc.field); got != tc.want {
				t.Fatalf("MatchNoiseFieldPath(%q, %q) = %v, want %v", tc.mark, tc.field, got, tc.want)
			}
		})
	}

	t.Run("end_to_end_whole_body_mark_prevents_false_refusal", func(t *testing.T) {
		db := newShapeRefusalTestDB()
		mocks := []*models.Mock{{Name: "r0", Kind: models.HTTP}}
		res := LoadOrBuildShapeRefusalIndex(context.Background(), db, ShapeRefusalConfig{
			Kind:  models.HTTP,
			Shape: "POST:/r3-b2-whole-body",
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
					Name:         m.Name,
					MarkedFields: []string{"body"},
					Keys:         []ShapeRefusalKey{{Field: "body.email", Value: "alice@example.com", Who: true}},
				}
			},
		})
		qr := res.Index.Query([]ShapeRefusalKey{{Field: "body.email", Value: "bob@example.com", Who: true}}, true, nil)
		if qr.Outcome != ShapeRefusalUndecided {
			t.Fatalf("MarkedFields:[body] must make Query return Undecided, got %+v", qr)
		}
	})

	t.Run("end_to_end_concrete_index0_and_nested_body_wild_keep_who_refusal", func(t *testing.T) {
		for _, tc := range []struct {
			shape string
			mark  string
			field string
		}{
			{"POST:/r3-sb-index1", "body.items[0].email", "body.items[1].email"},
			{"POST:/r3-sd-nested-body", "body.body.*", "body.email"},
		} {
			db := newShapeRefusalTestDB()
			mocks := []*models.Mock{{Name: "r0", Kind: models.HTTP}}
			res := LoadOrBuildShapeRefusalIndex(context.Background(), db, ShapeRefusalConfig{
				Kind:  models.HTTP,
				Shape: tc.shape,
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
						Name:         m.Name,
						MarkedFields: []string{tc.mark},
						Keys:         []ShapeRefusalKey{{Field: tc.field, Value: "alice@example.com", Who: true}},
					}
				},
			})
			qr := res.Index.Query([]ShapeRefusalKey{{Field: tc.field, Value: "mallory@example.com", Who: true}}, true, nil)
			if qr.Outcome != ShapeRefusalDefinitelyNone {
				t.Fatalf("mark=%q must NOT silence WHO refusal on %q, got %+v", tc.mark, tc.field, qr)
			}
		}
	})
}
