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

	run := func(withPatchedClock bool) (stopped, started, fixed, word, singleWord0, multiWord0 models.VariableBinding) {
		p, mm, _, open := caseBindsProxy(t)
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

	stopped, started, fixed, word, singleWord0, multiWord0 := run(true)
	if stopped.ClockForm != "number 9999999999" {
		t.Fatalf("patched stoppedAt ClockForm=%q; want number 9999999999", stopped.ClockForm)
	}
	if started.ClockForm != "" {
		t.Errorf("startedAt (now-60) got ClockForm=%q; want empty", started.ClockForm)
	}
	if fixed.ClockForm != "" {
		t.Errorf("fixedAt got ClockForm=%q; want empty", fixed.ClockForm)
	}
	if word.ClockForm != "" {
		t.Errorf("word bind inside multi-word string got ClockForm=%q; want empty", word.ClockForm)
	}
	if singleWord0.ClockForm != "text 9999999999" {
		t.Errorf("single-word #0 scalar ClockForm=%q; want text 9999999999", singleWord0.ClockForm)
	}
	if multiWord0.ClockForm != "" {
		t.Errorf("multi-word #0 prefix got ClockForm=%q; want empty", multiWord0.ClockForm)
	}

	unpatchedStopped, _, _, _, unpatchedSingleWord0, _ := run(false)
	if unpatchedStopped.ClockForm != "" || unpatchedSingleWord0.ClockForm != "" {
		t.Fatalf("unpatched test binary got ClockForm=(%q, %q); want both empty", unpatchedStopped.ClockForm, unpatchedSingleWord0.ClockForm)
	}
}
