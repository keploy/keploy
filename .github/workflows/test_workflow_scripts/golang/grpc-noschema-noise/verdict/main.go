// verdict reads a keploy test report of the grpc-noschema-noise lane.
//
//	verdict show  <report>             one line per test: id status risk categories
//	verdict learn <report> <tests dir> learns body noise for each failed test
//	                                   and writes it into its test case
//	verdict body  <report>             each failed test's replayed gRPC body,
//	                                   as keploy read it (protoscope)
//
// learn is what an auto-noise learner (k8s-proxy's auto-replay) does with a
// failed gRPC test: it takes the paths keploy's shared learner,
// grpc.NoiseFieldPaths (order kept, the mode the lane tests), gives for
// the test's body difference, and nothing
// when the learner refuses or the failure is high-risk
// (models.IsAutoReplayHighRisk: a schema change). It prints each
// test's paths ("learned body.5.9") for the lane to check.
package main

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	grpcMatcher "go.keploy.io/server/v3/pkg/matcher/grpc"
	"go.keploy.io/server/v3/pkg/models"
	"gopkg.in/yaml.v3"
)

func main() {
	if len(os.Args) < 3 {
		fail("usage: verdict show <report> | verdict learn <report> <tests dir> | verdict body <report>")
	}
	report := readReport(os.Args[2])
	switch os.Args[1] {
	case "show":
		for _, t := range report.Tests {
			fmt.Printf("%s %s %s %s\n", t.TestCaseID, t.Status, orDash(string(t.FailureInfo.Risk)), orDash(categories(t.FailureInfo.Category)))
		}
	case "body":
		for _, t := range report.Tests {
			if t.Status == models.TestStatusFailed {
				fmt.Println(t.GrpcRes.Body.DecodedData)
			}
		}
	case "learn":
		if len(os.Args) != 4 {
			fail("usage: verdict learn <report> <tests dir>")
		}
		for _, t := range report.Tests {
			if t.Status != models.TestStatusFailed {
				continue
			}
			learn(t, filepath.Join(os.Args[3], t.TestCaseID+".yaml"))
		}
	default:
		fail("unknown command " + os.Args[1])
	}
}

func learn(t models.TestResult, file string) {
	if models.IsAutoReplayHighRisk(t.FailureInfo) {
		fmt.Printf("%s refused: a high-risk failure (a changed schema) is never learned\n", t.TestCaseID)
		return
	}
	paths, skipped, why, _ := grpcMatcher.NoiseFieldPaths(t.Result, false)
	if why != "" || len(skipped) > 0 || len(paths) == 0 {
		refusals := make([]string, 0, len(skipped))
		for _, s := range skipped {
			refusals = append(refusals, s.Path+"="+string(s.Reason))
		}
		if why != "" {
			why += " "
		}
		fmt.Printf("%s refused: %s[%s]\n", t.TestCaseID, why, strings.Join(refusals, " "))
		return
	}
	raw, err := os.ReadFile(file)
	if err != nil {
		fail(err.Error())
	}
	var doc yaml.Node
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		fail(err.Error())
	}
	noise := mapAt(&doc, "spec", "assertions", "noise")
	noise.Style = 0
	for _, p := range paths {
		key := "body." + p
		if valueOf(noise, key) == nil {
			noise.Content = append(noise.Content,
				&yaml.Node{Kind: yaml.ScalarNode, Value: key},
				&yaml.Node{Kind: yaml.SequenceNode, Style: yaml.FlowStyle})
		}
		fmt.Printf("%s learned %s\n", t.TestCaseID, key)
	}
	out, err := yaml.Marshal(&doc)
	if err != nil {
		fail(err.Error())
	}
	if err := os.WriteFile(file, out, 0o644); err != nil {
		fail(err.Error())
	}
}

// mapAt is the mapping under the keys, each made when missing.
func mapAt(doc *yaml.Node, keys ...string) *yaml.Node {
	n := doc
	if n.Kind == yaml.DocumentNode {
		n = n.Content[0]
	}
	for _, k := range keys {
		v := valueOf(n, k)
		if v == nil || v.Kind != yaml.MappingNode {
			v = &yaml.Node{Kind: yaml.MappingNode}
			setValue(n, k, v)
		}
		v.Style = 0
		n = v
	}
	return n
}

func valueOf(m *yaml.Node, key string) *yaml.Node {
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			return m.Content[i+1]
		}
	}
	return nil
}

func setValue(m *yaml.Node, key string, v *yaml.Node) {
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			m.Content[i+1] = v
			return
		}
	}
	m.Content = append(m.Content, &yaml.Node{Kind: yaml.ScalarNode, Value: key}, v)
}

func readReport(path string) models.TestReport {
	raw, err := os.ReadFile(path)
	if err != nil {
		fail(err.Error())
	}
	var r models.TestReport
	if err := yaml.Unmarshal(raw, &r); err != nil {
		fail(err.Error())
	}
	return r
}

func categories(cs []models.FailureCategory) string {
	s := make([]string, 0, len(cs))
	for _, c := range cs {
		s = append(s, string(c))
	}
	slices.Sort(s)
	return strings.Join(s, ",")
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

func fail(msg string) {
	fmt.Fprintln(os.Stderr, "verdict:", msg)
	os.Exit(2)
}
