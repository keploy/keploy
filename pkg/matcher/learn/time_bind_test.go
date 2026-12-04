package learn

import (
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
)

func TestTimeBindByForm(t *testing.T) {
	clockRead := []models.ClockRead{{At: time.Date(2026, 12, 4, 10, 0, 1, 0, time.UTC), Res: time.Second}}
	epochOff := &models.ClockOffset{Form: "text 9999999999", Res: time.Second}
	strictOff := &models.ClockOffset{Res: time.Second}
	zForm := TimeForm(Leaf{Type: String, Value: "2026-12-04T10:00:01Z"})
	tzForm := TimeForm(Leaf{Type: String, Value: "2026-12-04T15:30:01+05:30"})
	f1, f2 := models.FormsOf(zForm, tzForm)
	dualFormOff := &models.ClockOffset{Form: f1, FormF: f2, Res: time.Second}
	emptyOff := &models.ClockOffset{Form: models.FormApart}
	wordOff := &models.ClockOffset{Form: zForm, Word: models.ClockWordOf("at 2026-12-04T10:00:01Z", 3, len("at 2026-12-04T10:00:01Z"))}
	claimOff := &models.ClockOffset{Form: "number 9999999999", Claim: "exp"}

	epochRec := Leaf{Path: "body.docs.msgs.0.created_at.$numberLong", Type: String, Value: "1764886801"}
	epochLive := Leaf{Path: "body.docs.msgs.0.created_at.$numberLong", Type: String, Value: "1764900000"}
	epochMsLive := Leaf{Path: "body.docs.msgs.0.created_at.$numberLong", Type: String, Value: "1764900000000"}
	rfcRec := Leaf{Path: "body.created_at", Type: String, Value: "2026-12-04T10:00:01Z"}
	rfcLive := Leaf{Path: "body.created_at", Type: String, Value: "2026-12-04T11:00:00Z"}
	rfcTZLive := Leaf{Path: "body.created_at", Type: String, Value: "2026-12-04T16:30:00+05:30"}
	rfcSpaceLive := Leaf{Path: "body.created_at", Type: String, Value: "2026-12-04 11:00:00Z"}
	todLive := Leaf{Path: "body.created_at", Type: String, Value: "11:00:00"}
	instRec := Leaf{Path: "body.docs.msgs.0.created_at.$date.$numberLong", Type: Instant, Value: "2026-12-04T10:00:01.000Z"}
	instLive := Leaf{Path: "body.docs.msgs.0.created_at.$date.$numberLong", Type: Instant, Value: "2026-12-04T11:00:00.000Z"}
	uuid1 := Leaf{Path: "body.item_id", Type: String, Value: "c232ab00-9414-11ec-b3c8-9f6bdeced846"}
	nonInstant := Leaf{Path: "body.label", Type: String, Value: "cluster-alpha"}

	for _, proven := range []string{"", "1"} {
		mode := "proven_off"
		if proven == "1" {
			mode = "proven_on"
		}
		t.Run(mode, func(t *testing.T) {
			t.Setenv(provenswitch.Env, proven)
			cases := []struct {
				name          string
				place         string
				rec, live     Leaf
				clockOff      *models.ClockOffset
				clockDeclared bool
				clock         []models.ClockRead
				minted        bool
				timeForm      bool
				want          bool
			}{
				{"learned whole clock on epoch string under T2", "body.docs.msgs.0.created_at.$numberLong", epochRec, epochLive, epochOff, false, nil, false, true, true},
				{"strict-recorded whole clock (Form empty, Res set) under T2", "body.docs.msgs.0.created_at.$numberLong", epochRec, epochLive, strictOff, false, nil, false, true, true},
				{"learned whole clock on epoch string under strict", "body.docs.msgs.0.created_at.$numberLong", epochRec, epochLive, epochOff, false, nil, false, false, false},
				{"learn-recorded Clock reads on RFC3339 under T2", "body.created_at", rfcRec, rfcLive, nil, false, clockRead, false, true, true},
				{"learn-recorded Clock reads under strict", "body.created_at", rfcRec, rfcLive, nil, false, clockRead, false, false, false},
				{"decoder-typed Instant without Spec.Clocks under T2", "body.docs.msgs.0.created_at.$date.$numberLong", instRec, instLive, nil, false, nil, false, true, true},
				{"decoder-typed Instant under strict", "body.docs.msgs.0.created_at.$date.$numberLong", instRec, instLive, nil, false, nil, false, false, false},
				{"dual-form ClockOffset (Z and +05:30) accepts FormF under T2", "body.created_at", rfcRec, rfcTZLive, dualFormOff, false, nil, false, true, true},
				{"dual-form ClockOffset rejects third format under T2", "body.created_at", rfcRec, rfcSpaceLive, dualFormOff, false, nil, false, true, false},
				{"format mismatch: epoch seconds vs epoch ms refused", "body.docs.msgs.0.created_at.$numberLong", epochRec, epochMsLive, nil, false, clockRead, false, true, false},
				{"format mismatch: epoch seconds vs RFC3339 refused", "body.created_at", epochRec, rfcLive, nil, false, clockRead, false, true, false},
				{"format mismatch: RFC3339 vs time-of-day refused", "body.created_at", rfcRec, todLive, nil, false, clockRead, false, true, false},
				{"format mismatch: Z vs +05:30 without dual-form ClockOffset refused", "body.created_at", rfcRec, rfcTZLive, nil, false, clockRead, false, true, false},
				{"clockDeclared alone proves non-key field (no clockOff, no clock)", "body.created_at", rfcRec, rfcLive, nil, true, nil, false, true, true},
				{"key _id explicitly declared by clock rule (no clockOff) allowed", "body.docs.msgs.0._id", rfcRec, rfcLive, nil, true, nil, false, true, true},
				{"unproven epoch string (10-23 guardrail)", "body.docs.msgs.0.created_at.$numberLong", epochRec, epochLive, nil, false, nil, false, true, false},
				{"unproven RFC3339 string (10-23 guardrail)", "body.created_at", rfcRec, rfcLive, nil, false, nil, false, true, false},
				{"key _id with learned clock stays false", "body.docs.msgs.0._id", rfcRec, rfcLive, epochOff, false, nil, false, true, false},
				{"key url.path with Instant stays false", "url.path[2]", instRec, instLive, nil, false, nil, false, true, false},
				{"minted variable stays false even with clock", "body.created_at", rfcRec, rfcLive, epochOff, false, clockRead, true, true, false},
				{"UUIDv1 on both sides stays false", "body.item_id", uuid1, uuid1, epochOff, false, clockRead, false, true, false},
				{"UUIDv1 on rec only stays false", "body.item_id", uuid1, rfcLive, epochOff, false, clockRead, false, true, false},
				{"UUIDv1 on live only stays false", "body.item_id", rfcRec, uuid1, epochOff, false, clockRead, false, true, false},
				{"non-instant on both sides stays false", "body.label", nonInstant, nonInstant, epochOff, false, nil, false, true, false},
				{"non-instant on rec only stays false", "body.label", nonInstant, rfcLive, epochOff, false, clockRead, false, true, false},
				{"non-instant on live only stays false", "body.label", rfcRec, nonInstant, epochOff, false, clockRead, false, true, false},
				{"empty ClockOffset (FormApart) does not prove time", "body.created_at", rfcRec, rfcLive, emptyOff, false, nil, false, true, false},
				{"word-level ClockOffset does not prove whole time bind", "body.created_at", rfcRec, rfcLive, wordOff, false, nil, false, true, false},
				{"JWT-claim ClockOffset does not prove whole time bind", "body.created_at", rfcRec, rfcLive, claimOff, false, nil, false, true, false},
				{"mixed Instant rec and String live without clock stays false", "body.created_at", instRec, rfcLive, nil, false, nil, false, true, false},
			}
			for _, tc := range cases {
				if got := TimeBindByForm(tc.place, tc.rec, tc.live, tc.clockOff, tc.clockDeclared, tc.clock, tc.minted, tc.timeForm); got != tc.want {
					t.Errorf("%s: TimeBindByForm = %v, want %v", tc.name, got, tc.want)
				}
			}
		})
	}
}
