// learn is what an auto-noise learner (k8s-proxy's auto-replay) does with a
// failed HTTP test of the noise-id-keys lane: it takes the body paths
// keploy's shared learner, matcher.BodyNoiseFromJSONDiff, gives for the
// test's JSON body difference, the test case's own noise known.
//
//	learn <report> <url pattern> <ignore ordering: true|false>
//
// It prints the paths ("learned body.rooms.stamp") and what the learner
// refused ("refused rooms=UNSTABLE_ORDER"), one per line, sorted; the lane
// writes the learned paths into the test case and checks the lines.
package main

import (
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"sort"
	"strconv"

	"go.keploy.io/server/v3/pkg/matcher"
	"go.keploy.io/server/v3/pkg/models"
	"gopkg.in/yaml.v3"
)

func main() {
	if len(os.Args) != 4 {
		fail("usage: learn <report> <url pattern> <ignore ordering>")
	}
	raw, err := os.ReadFile(os.Args[1])
	if err != nil {
		fail(err.Error())
	}
	var report models.TestReport
	if err := yaml.Unmarshal(raw, &report); err != nil {
		fail(err.Error())
	}
	url, err := regexp.Compile(os.Args[2])
	if err != nil {
		fail(err.Error())
	}
	ignoreOrdering, err := strconv.ParseBool(os.Args[3])
	if err != nil {
		fail(err.Error())
	}
	for _, t := range report.Tests {
		if !url.MatchString(t.Req.URL) {
			continue
		}
		if t.Status != models.TestStatusFailed {
			fail(fmt.Sprintf("the test of %s did not fail (%s): nothing to learn", t.Req.URL, t.Status))
		}
		for _, b := range t.Result.BodyResult {
			if b.Normal || b.Type != models.JSON {
				continue
			}
			paths, skipped := matcher.BodyNoiseFromJSONDiff(b.Expected, b.Actual, bodyNoise(t.Noise), ignoreOrdering)
			var out []string
			for _, p := range paths {
				out = append(out, "learned body."+p)
			}
			for _, s := range skipped {
				out = append(out, "refused "+s.Path+"="+string(s.Reason))
			}
			sort.Strings(out)
			for _, l := range out {
				fmt.Println(l)
			}
			return
		}
		fail(fmt.Sprintf("the test of %s holds no JSON body difference", t.Req.URL))
	}
	fail("no test of " + os.Args[2] + " in the report")
}

// bodyNoise is the test case's body noise ("body.rooms.stamp") as the
// learner reads it: by its path in the body ("rooms.stamp").
func bodyNoise(noise models.Noise) map[string][]string {
	out := map[string][]string{}
	for k, v := range noise {
		if len(k) > len("body.") && k[:len("body.")] == "body." {
			out[k[len("body."):]] = v
		}
	}
	return out
}

func fail(msg string) {
	b, _ := json.Marshal(msg)
	fmt.Fprintln(os.Stderr, "learn:", string(b))
	os.Exit(2)
}
