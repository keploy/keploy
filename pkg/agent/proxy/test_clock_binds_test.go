package proxy

import (
	"strconv"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/matcher/learn"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
)

func TestCaseBindsSetsClockFormOnlyForPatchedTestClockReads(t *testing.T) {
	t.Setenv(provenswitch.Env, "1")

	recBegan := time.Date(2026, 11, 28, 16, 23, 41, 100_000_000, time.UTC)
	recReqAt := recBegan.Add(50 * time.Millisecond)
	liveRealBegan := time.Now()
	liveShownBegan := recBegan.Add(15 * time.Second)
	liveReqReal := liveRealBegan.Add(50 * time.Millisecond)
	liveReqShown := liveShownBegan.Add(50 * time.Millisecond)

	recSec := strconv.FormatInt(recReqAt.Unix(), 10)
	liveSec := strconv.FormatInt(liveReqShown.Unix(), 10)
	recStarted := strconv.FormatInt(recReqAt.Unix()-60, 10)
	liveStarted := strconv.FormatInt(liveReqShown.Unix()-60, 10)

	run := func(withPatchedClock, timeForm bool) (stopped, started, fixed, word, singleWord0, multiWord0 models.VariableBinding) {
		p, mm, _, open := caseBindsProxy(t)
		mm.SetPoolTimeForm(timeForm)
		if withPatchedClock {
			p.SetTestClockShown(func(from, to time.Time) ([]learn.Span, bool) {
				if from.IsZero() || to.IsZero() || to.Before(from) {
					return nil, false
				}
				return []learn.Span{{
					From: liveShownBegan.Add(from.Sub(liveRealBegan)),
					To:   liveShownBegan.Add(to.Sub(liveRealBegan)),
				}}, true
			})
		}
		p.TakeRecordedBegin(recBegan)
		p.learnTracker.BeginAt(liveRealBegan)
		p.TakeClientCases("test-1", []models.ClientCase{{
			Name: "test-46",
			Binds: []models.ClientCaseBind{
				{Name: "stoppedAt", Recorded: recSec, Place: "body.stoppedAt"},
				{Name: "startedAt", Recorded: recStarted, Place: "body.startedAt"},
				{Name: "fixedAt", Recorded: "1767225600", Place: "body.fixedAt"},
				{Name: "nameWord", Recorded: recSec, Place: "body.name#1"},
				{Name: "singleWord0", Recorded: recSec, Place: "body.singleStr#0"},
				{Name: "multiWord0", Recorded: recSec, Place: "body.multiStr#0"},
			},
			Req: models.HTTPReq{
				Method:    "POST",
				URL:       "http://api/k8s-proxy/recording-runs",
				Header:    map[string]string{"Content-Type": "application/json"},
				Body:      `{"startedAt":` + recStarted + `,"stoppedAt":` + recSec + `,"fixedAt":1767225600,"name":"run ` + recSec + `","singleStr":"` + recSec + `","multiStr":"` + recSec + ` trailing"}`,
				Timestamp: recReqAt,
			},
		}})
		open()

		live := &models.HTTPReq{
			Method:    "POST",
			URL:       "http://api/k8s-proxy/recording-runs",
			Header:    map[string]string{"Content-Type": "application/json"},
			Body:      `{"startedAt":` + liveStarted + `,"stoppedAt":` + liveSec + `,"fixedAt":1767225600,"name":"run ` + liveSec + `","singleStr":"` + liveSec + `","multiStr":"` + liveSec + ` trailing"}`,
			Timestamp: liveReqReal,
		}
		p.TakeIncoming(live, "", nil, liveReqReal)
		stopped, _ = mm.vars.Lookup("stoppedAt")
		started, _ = mm.vars.Lookup("startedAt")
		fixed, _ = mm.vars.Lookup("fixedAt")
		word, _ = mm.vars.Lookup("nameWord")
		singleWord0, _ = mm.vars.Lookup("singleWord0")
		multiWord0, _ = mm.vars.Lookup("multiWord0")
		return stopped, started, fixed, word, singleWord0, multiWord0
	}

	stopped, started, fixed, word, singleWord0, multiWord0 := run(true, true)
	if stopped.ClockForm != "number 9999999999" || !stopped.TimeByForm {
		t.Fatalf("patched stoppedAt (TimeForm=true) ClockForm=%q TimeByForm=%v; want number 9999999999 / true", stopped.ClockForm, stopped.TimeByForm)
	}
	if started.ClockForm != "" || started.TimeByForm {
		t.Errorf("startedAt (now-60) got ClockForm=%q TimeByForm=%v; want empty / false", started.ClockForm, started.TimeByForm)
	}
	if fixed.ClockForm != "" || fixed.TimeByForm {
		t.Errorf("fixedAt got ClockForm=%q TimeByForm=%v; want empty / false", fixed.ClockForm, fixed.TimeByForm)
	}
	if word.ClockForm != "" || word.TimeByForm {
		t.Errorf("word bind inside multi-word string got ClockForm=%q TimeByForm=%v; want empty / false", word.ClockForm, word.TimeByForm)
	}
	if singleWord0.ClockForm != "text 9999999999" || !singleWord0.TimeByForm {
		t.Errorf("single-word #0 scalar (TimeForm=true) ClockForm=%q TimeByForm=%v; want text 9999999999 / true", singleWord0.ClockForm, singleWord0.TimeByForm)
	}
	if multiWord0.ClockForm != "" || multiWord0.TimeByForm {
		t.Errorf("multi-word #0 prefix got ClockForm=%q TimeByForm=%v; want empty / false", multiWord0.ClockForm, multiWord0.TimeByForm)
	}

	strictStopped, _, _, _, strictSingleWord0, _ := run(true, false)
	if strictStopped.ClockForm != "number 9999999999" || strictStopped.TimeByForm {
		t.Fatalf("strict stoppedAt (TimeForm=false) ClockForm=%q TimeByForm=%v; want number 9999999999 / false", strictStopped.ClockForm, strictStopped.TimeByForm)
	}
	if strictSingleWord0.ClockForm != "text 9999999999" || strictSingleWord0.TimeByForm {
		t.Fatalf("strict singleWord0 (TimeForm=false) ClockForm=%q TimeByForm=%v; want text 9999999999 / false", strictSingleWord0.ClockForm, strictSingleWord0.TimeByForm)
	}

	unpatchedStopped, _, _, _, unpatchedSingleWord0, _ := run(false, true)
	if unpatchedStopped.ClockForm != "" || unpatchedSingleWord0.ClockForm != "" || unpatchedStopped.TimeByForm || unpatchedSingleWord0.TimeByForm {
		t.Fatalf("unpatched test binary got ClockForm=(%q, %q) TimeByForm=(%v, %v); want empty / false", unpatchedStopped.ClockForm, unpatchedSingleWord0.ClockForm, unpatchedStopped.TimeByForm, unpatchedSingleWord0.TimeByForm)
	}
}
