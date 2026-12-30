package replayer

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/spf13/viper"
	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/config/loader"
	"go.keploy.io/server/v3/pkg/models"
)

// The keploy.yml entry each exact-drift next step names loads as keploy.yml,
// through keploy's own read of it (loader.Files, as PreProcessFlags reads
// it), with its dotted key whole, under the requestbody bucket the replayer
// reads (requestBodyNoise). Before, keploy read the key through viper,
// which splits a key on "." and lowercases it.
func TestExactDriftNextStepsNoiseLoadsAsKeployYml(t *testing.T) {
	for _, c := range []struct{ steps, key string }{
		{exactDriftNextSteps, "body.parameters.0.value"},
		{exactLiteralNextSteps, "body.query.literals.0"},
	} {
		entry := regexp.MustCompile(`requestBody: \{[^}]*\}`).FindString(c.steps)
		if entry == "" {
			t.Fatalf("next steps %q name no requestBody entry", c.steps)
		}
		dir := t.TempDir()
		yml := "test:\n  globalNoise:\n    global:\n      " + entry + "\n"
		if err := os.WriteFile(filepath.Join(dir, "keploy.yml"), []byte(yml), 0o600); err != nil {
			t.Fatal(err)
		}
		v := viper.New()
		v.SetConfigType("yml")
		files := loader.New(v)
		if err := files.Read(loader.Find(dir)); err != nil {
			t.Fatalf("read keploy.yml %q: %v", yml, err)
		}
		cfg := config.New()
		if err := files.Unmarshal(cfg); err != nil {
			t.Fatalf("keploy refuses keploy.yml %q: %v", yml, err)
		}
		if _, ok := cfg.Test.GlobalNoise.Global["requestbody"][c.key]; !ok {
			t.Errorf("keploy.yml %q loads test.globalNoise.global as %v; want requestbody %q", yml, cfg.Test.GlobalNoise.Global, c.key)
		}
	}
}

func TestExactDriftNextStepsEmptyDiffsNeverRecommendsFieldZero(t *testing.T) {
	for _, isQuery := range []bool{false, true} {
		for _, detectionOn := range []bool{false, true} {
			for _, diffs := range [][]models.MockFieldDiff{
				nil,
				{},
				{{Path: "body.parameters.1.value", Kind: models.DiffKindTypeChanged}},
			} {
				got := formatExactDriftNextSteps(isQuery, detectionOn, diffs)
				if got == "" {
					t.Fatalf("isQuery=%v detectionOn=%v diffs=%v: expected non-empty nextSteps", isQuery, detectionOn, diffs)
				}
				for _, forbidden := range []string{"body.parameters.0.value", "body.query.literals.0", "noise.req"} {
					if strings.Contains(got, forbidden) {
						t.Errorf("isQuery=%v detectionOn=%v diffs=%v: nextSteps must not contain %q, got: %s", isQuery, detectionOn, diffs, forbidden, got)
					}
				}
			}
		}
	}

	gotParam := formatExactDriftNextSteps(false, false, []models.MockFieldDiff{
		{Path: "body.parameters.1.value", Kind: models.DiffKindValueChanged},
	})
	if !strings.Contains(gotParam, "body.parameters.1.value") {
		t.Errorf("expected nextSteps to name body.parameters.1.value, got: %s", gotParam)
	}
	if strings.Contains(gotParam, "body.parameters.0.value") {
		t.Errorf("nextSteps must not name unchanged body.parameters.0.value, got: %s", gotParam)
	}

	gotLit := formatExactDriftNextSteps(true, false, []models.MockFieldDiff{
		{Path: "body.query.literals.1", Kind: models.DiffKindValueChanged},
	})
	if !strings.Contains(gotLit, "body.query.literals.1") {
		t.Errorf("expected nextSteps to name body.query.literals.1, got: %s", gotLit)
	}
	if strings.Contains(gotLit, "body.query.literals.0") {
		t.Errorf("nextSteps must not name unchanged body.query.literals.0, got: %s", gotLit)
	}
}
