package integrations

import (
	"testing"

	"go.keploy.io/server/v3/pkg/models"
)

type stubPropagatedOnlyMemDb struct {
	MockMemDb
	excused map[string]string
}

func (s *stubPropagatedOnlyMemDb) AbsentOK(*models.Mock) func(key, recVal string) bool {
	if len(s.excused) == 0 {
		return nil
	}
	return func(key, recVal string) bool {
		v, ok := s.excused[key]
		return ok && v == recVal
	}
}

func (s *stubPropagatedOnlyMemDb) RecordServedAbsentExcused(*models.Mock, []string) {}

func TestAbsentVerdictFor_FallbackRefusesMarkedHeadersFailClosed(t *testing.T) {
	mk := &models.Mock{
		Name: "m-marked",
		Spec: models.MockSpec{
			Metadata: map[string]string{
				models.MetadataPropagatedHeaders: "x-prop-ok, x-prop-refused",
				models.MetadataHopMintedHeaders:  "x-hop-refused",
			},
		},
	}
	db := &stubPropagatedOnlyMemDb{
		excused: map[string]string{"x-prop-ok": "v1"},
	}

	verdict := AbsentVerdictFor(db, mk)
	if verdict == nil {
		t.Fatal("AbsentVerdictFor returned nil for marked mock")
	}
	if got := verdict("x-prop-ok", "v1"); got != AbsentVerdictExcused {
		t.Errorf("x-prop-ok matching value = %v, want Excused", got)
	}
	if got := verdict("x-prop-ok", "wrong-val"); got != AbsentVerdictRefused {
		t.Errorf("x-prop-ok mismatched value = %v, want Refused", got)
	}
	if got := verdict("x-prop-refused", "v2"); got != AbsentVerdictRefused {
		t.Errorf("x-prop-refused = %v, want Refused", got)
	}
	if got := verdict("x-hop-refused", "v3"); got != AbsentVerdictRefused {
		t.Errorf("x-hop-refused = %v, want Refused", got)
	}
	if got := verdict("x-unmarked", "v4"); got != AbsentVerdictNotGoverned {
		t.Errorf("x-unmarked = %v, want NotGoverned", got)
	}

	// Nil AbsentOK closure (store has no Rule 1 snapshot open) must still refuse
	// headers marked propagated_headers / hop_minted_headers on the mock instead
	// of returning nil and failing open.
	nilOKVerdict := AbsentVerdictFor(&stubPropagatedOnlyMemDb{}, mk)
	if nilOKVerdict == nil {
		t.Fatal("AbsentVerdictFor returned nil when AbsentOK is nil but mock has Rule 1 marks")
	}
	if got := nilOKVerdict("x-prop-ok", "v1"); got != AbsentVerdictRefused {
		t.Errorf("nil AbsentOK on propagated-marked header = %v, want Refused", got)
	}
	if got := nilOKVerdict("x-hop-refused", "v3"); got != AbsentVerdictRefused {
		t.Errorf("nil AbsentOK on hop-minted-marked header = %v, want Refused", got)
	}
	if got := nilOKVerdict("x-unmarked", "v4"); got != AbsentVerdictNotGoverned {
		t.Errorf("nil AbsentOK on unmarked header = %v, want NotGoverned", got)
	}

	// Empty store + unmarked mock fast-paths to nil.
	unmarked := &models.Mock{Name: "m-plain"}
	if got := AbsentVerdictFor(&stubPropagatedOnlyMemDb{}, unmarked); got != nil {
		t.Fatal("AbsentVerdictFor on empty store and unmarked mock should return nil")
	}
}
