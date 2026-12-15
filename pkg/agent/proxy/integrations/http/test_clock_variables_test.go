package http

import (
	"testing"

	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
)

func TestVariables_TestClockBindingFallsBackToT2FormOnSecondBoundary(t *testing.T) {
	const (
		recSec  = "1764347021"
		liveSec = "1764347050"
		nextSec = "1764347051"
	)
	for _, tc := range []struct {
		name      string
		clockForm string
		place     string
		recURL    string
		livePath  string
		recBody   string
		liveBody  string
		timeForm  bool
		served    bool
	}{
		{
			name:      "same-magnitude next second passes under T2 default",
			clockForm: "number 9999999999",
			place:     "body.auditedAt",
			recURL:    "http://store/audits",
			livePath:  "/audits",
			recBody:   `{"auditedAt":` + recSec + `}`,
			liveBody:  `{"auditedAt":` + nextSec + `}`,
			timeForm:  true,
			served:    true,
		},
		{
			name:      "strict times refuses next second",
			clockForm: "number 9999999999",
			place:     "body.auditedAt",
			recURL:    "http://store/audits",
			livePath:  "/audits",
			recBody:   `{"auditedAt":` + recSec + `}`,
			liveBody:  `{"auditedAt":` + nextSec + `}`,
			timeForm:  false,
			served:    false,
		},
		{
			name:      "non-clock binding keeps exact check",
			clockForm: "",
			place:     "body.auditedAt",
			recURL:    "http://store/audits",
			livePath:  "/audits",
			recBody:   `{"auditedAt":` + recSec + `}`,
			liveBody:  `{"auditedAt":` + nextSec + `}`,
			timeForm:  true,
			served:    false,
		},
		{
			name:      "wrong epoch magnitude (ms vs s) refused",
			clockForm: "number 9999999999",
			place:     "body.auditedAt",
			recURL:    "http://store/audits",
			livePath:  "/audits",
			recBody:   `{"auditedAt":` + recSec + `}`,
			liveBody:  `{"auditedAt":` + nextSec + `000}`,
			timeForm:  true,
			served:    false,
		},
		{
			name:      "key place _id keeps exact check",
			clockForm: "number 9999999999",
			place:     "body._id",
			recURL:    "http://store/audits",
			livePath:  "/audits",
			recBody:   `{"_id":` + recSec + `}`,
			liveBody:  `{"_id":` + nextSec + `}`,
			timeForm:  true,
			served:    false,
		},
		{
			name:      "key place url.path[1] keeps exact check",
			clockForm: "text 9999999999",
			place:     "url.path[1]",
			recURL:    "http://store/audits/" + recSec,
			livePath:  "/audits/" + nextSec,
			recBody:   `{}`,
			liveBody:  `{}`,
			timeForm:  true,
			served:    false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(provenswitch.Env, "1")
			m := at(varMock("mock-1625", "POST", tc.recURL, tc.recBody, 200, `{}`,
				models.MockVariables{"stoppedAt": useV(recSec, []string{tc.place})}), 1)
			vdb := &varDb{perTest: []*models.Mock{m}}
			vdb.Variables().Start(nil)
			if _, ok := vdb.Variables().Give(models.VariableBinding{
				Name:      "stoppedAt",
				Value:     liveSec,
				Recorded:  recSec,
				Mock:      "test case test-46",
				Place:     "request body.stoppedAt",
				Given:     true,
				ClockForm: tc.clockForm,
			}); !ok {
				t.Fatal("failed to give stoppedAt variable binding")
			}
			db := timedVarDb{varDb: vdb, timeForm: tc.timeForm}
			h := newHTTP()
			ok, stub, diag, err := h.match(t.Context(), liveReq("POST", tc.livePath, tc.liveBody), db, nil, nil, nil, true, false, false, true, true)
			if err != nil {
				t.Fatalf("match: %v", err)
			}
			if tc.served && (!ok || stub == nil || stub.Name != "mock-1625") {
				t.Fatalf("got ok=%v stub=%v diag=%+v; want mock-1625", ok, stub, diag)
			}
			if !tc.served && ok {
				t.Fatalf("FALSE GREEN? got ok=true stub=%v; want refusal", stub)
			}
		})
	}
}
