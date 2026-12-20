package mock

import (
	"errors"
	"strings"

	"go.keploy.io/server/v3/pkg/models"
)

func parentOf(windows []models.ScopeWindow, name string) string {
	top := ""
	for _, w := range windows {
		if strings.HasPrefix(name, w.Name+"/") && (top == "" || len(w.Name) < len(top)) {
			top = w.Name
		}
	}
	return top
}

func stepWindows(windows []models.ScopeWindow) []models.ScopeWindow {
	var out []models.ScopeWindow
	for _, w := range windows {
		top := parentOf(windows, w.Name)
		if top == "" {
			continue
		}
		step, _, _ := strings.Cut(w.Name[len(top)+1:], "/")
		out = append(out, models.ScopeWindow{Name: step, Start: w.Start, End: w.End, PID: w.PID})
	}
	return out
}

var ErrRecordRefused = errors.New("recording refused")

type refusal struct{ msg string }

func splitSuites(windows []models.ScopeWindow) ([]models.ScopeWindow, []models.SuiteSpan) {
	var tests []models.ScopeWindow
	var suites []models.SuiteSpan
	for _, w := range windows {
		if w.App {
			continue
		}
		if w.Suite {
			suites = append(suites, models.SuiteSpan{Dir: w.Dir, Start: w.Start, End: w.End})
			continue
		}
		tests = append(tests, w)
	}
	return tests, suites
}

func testWindows(windows []models.ScopeWindow) []models.ScopeWindow {
	tests, _ := splitSuites(windows)
	return tests
}

// beginRefusals are the windows of the tests keploy refused at their begin
// (models.ScopeWindow.BeginRefused), in the order the agent noted them.
func beginRefusals(windows []models.ScopeWindow) []models.ScopeWindow {
	var out []models.ScopeWindow
	for _, w := range windows {
		if w.BeginRefused != "" {
			out = append(out, w)
		}
	}
	return out
}

func appStarts(windows []models.ScopeWindow) []models.ScopeWindow {
	var out []models.ScopeWindow
	for _, w := range windows {
		if w.App {
			out = append(out, w)
		}
	}
	return out
}

func startsByTest(tests, starts []models.ScopeWindow) map[string]int {
	var out map[string]int
	for _, w := range tests {
		if parentOf(tests, w.Name) != "" {
			continue
		}
		for _, s := range starts {
			if !s.Start.Before(w.Start) && !s.Start.After(w.End) {
				if out == nil {
					out = map[string]int{}
				}
				out[w.Name]++
			}
		}
	}
	return out
}
