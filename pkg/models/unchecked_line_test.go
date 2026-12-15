package models

import "testing"

// The report's line for a test's background writes answered by their kind:
// how many, where, and of which kinds; nothing for a provisional answer or no
// answer.
func TestUncheckedLineCountsWritesAnsweredByKind(t *testing.T) {
	byKind := func(kind, where string) UnmatchedCall {
		return UnmatchedCall{Answer: AnswerByKind, WriteKind: kind, Kind: where}
	}
	for _, tc := range []struct {
		answers []UnmatchedCall
		want    string
	}{
		{nil, ""},
		{[]UnmatchedCall{{Answer: AnswerProvisional, WriteKind: "Mongo insert keploy.events"}}, ""},
		{[]UnmatchedCall{byKind("Mongo insert keploy.events", MissInTest)},
			"post-url-1: 1 background write answered inside its window, unchecked (Mongo insert keploy.events)"},
		{[]UnmatchedCall{byKind("Mongo insert keploy.events", MissInTest), byKind("Mongo delete keploy.events", MissInTest), byKind("Mongo insert keploy.events", MissInTest), byKind("Mongo insert keploy.events", MissOutsideTest)},
			"post-url-1: 3 background writes answered inside its window, unchecked (Mongo insert keploy.events x2, Mongo delete keploy.events); 1 background write answered in the gap before it, unchecked (Mongo insert keploy.events)"},
		// A by-kind answer that names no write kind is named by its protocol.
		{[]UnmatchedCall{{Answer: AnswerByKind, Protocol: "MongoDB", Kind: MissInTest}},
			"post-url-1: 1 background write answered inside its window, unchecked (MongoDB)"},
	} {
		if got := UncheckedLine("post-url-1", tc.answers); got != tc.want {
			t.Errorf("UncheckedLine(%+v) =\n %q\nwant\n %q", tc.answers, got, tc.want)
		}
	}
}

// The report's lines for a test's reads answered from before a write the
// replay had not made yet: one per read, in order, naming the call, the
// write and the recording that answered; nothing for an answer of another
// kind, a miss, or no answer.
func TestBeforeWriteLinesNameEachReadAnsweredFromBeforeAWrite(t *testing.T) {
	before := func(call, why string) UnmatchedCall {
		return UnmatchedCall{Protocol: "MongoDB", ActualSummary: call, Answer: AnswerBeforeUnmadeWrite, ClosestMock: "mock-3", NextSteps: why}
	}
	for _, tc := range []struct {
		answers []UnmatchedCall
		want    []string
	}{
		{nil, nil},
		{[]UnmatchedCall{{Answer: AnswerByKind, WriteKind: "Mongo insert keploy.events"}, {Answer: AnswerProvisional, ClosestMock: "mock-3"}, {Protocol: "MongoDB", NextSteps: "a miss"}}, nil},
		{[]UnmatchedCall{before("find oauth.blocklist", "an extra read before mock-7, answered from mock-3"), {Answer: AnswerByKind, WriteKind: "Mongo insert keploy.events"}, before("find oauth.clients", "an extra read before mock-9, answered from mock-8")},
			[]string{"post-url-1: MongoDB find oauth.blocklist: an extra read before mock-7, answered from mock-3", "post-url-1: MongoDB find oauth.clients: an extra read before mock-9, answered from mock-8"}},
		// An answer without its sentence still names the recording, if any.
		{[]UnmatchedCall{{Answer: AnswerBeforeUnmadeWrite, ClosestMock: "mock-3"}, {Answer: AnswerBeforeUnmadeWrite}},
			[]string{"post-url-1: an extra read before a write the replay had not made yet, answered from mock-3", "post-url-1: an extra read before a write the replay had not made yet, answered from a recording made before it"}},
	} {
		got := BeforeWriteLines("post-url-1", tc.answers)
		if len(got) != len(tc.want) {
			t.Fatalf("BeforeWriteLines(%+v) = %q, want %q", tc.answers, got, tc.want)
		}
		for i := range got {
			if got[i] != tc.want[i] {
				t.Errorf("BeforeWriteLines(%+v)[%d] =\n %q\nwant\n %q", tc.answers, i, got[i], tc.want[i])
			}
		}
	}
}

func TestHeaderExcusedAnswerAndLines(t *testing.T) {
	if AnsweredAsAnother(AnswerHeaderExcused) {
		t.Fatalf("AnsweredAsAnother(%q) = true, want false", AnswerHeaderExcused)
	}
	if EnvRewriteKindEnv != "env" || EnvRewriteKindPod != "pod" {
		t.Fatalf("unexpected EnvRewriteKind constants: env=%q pod=%q", EnvRewriteKindEnv, EnvRewriteKindPod)
	}
	for _, tc := range []struct {
		answers []UnmatchedCall
		want    []string
	}{
		{nil, nil},
		{[]UnmatchedCall{{Answer: AnswerByKind, Protocol: "HTTP"}, {Answer: AnswerOtherID, Protocol: "HTTP"}}, nil},
		{
			[]UnmatchedCall{{
				Protocol:      "HTTP",
				ActualSummary: "POST /v1/orders",
				Answer:        AnswerHeaderExcused,
				ClosestMock:   "mock-order-1",
				Differs:       []string{"header.x-pod-name"},
				Diff:          "header.x-pod-name (pod_identity_value: substituted by POD_NAME)",
			}},
			[]string{"post-url-1: HTTP POST /v1/orders: matched mock-order-1 with excused headers: header.x-pod-name (pod_identity_value: substituted by POD_NAME)"},
		},
		{
			[]UnmatchedCall{{
				Protocol:      "HTTP",
				ActualSummary: "GET /health",
				Answer:        AnswerHeaderExcused,
				Differs:       []string{"header.x-vpc"},
			}},
			[]string{"post-url-1: HTTP GET /health: excused headers: header.x-vpc"},
		},
		{
			[]UnmatchedCall{{
				Protocol:      "HTTP",
				ActualSummary: "POST /v1/items",
				Answer:        AnswerHeaderExcused,
				ClosestMock:   "mock-item-1",
				Differs:       []string{"body", "header.x-pod-name", "path", "query.vpc"},
				Diff:          "body (pod_identity_value: substituted by POD_NAME); header.x-pod-name (pod_identity_value: substituted by POD_NAME); path (pod_identity_value: substituted by POD_NAME); query.vpc (pod_identity_value: substituted by CLOUD_VPC)",
			}},
			[]string{"post-url-1: HTTP POST /v1/items: matched mock-item-1 with excused fields: body (pod_identity_value: substituted by POD_NAME); header.x-pod-name (pod_identity_value: substituted by POD_NAME); path (pod_identity_value: substituted by POD_NAME); query.vpc (pod_identity_value: substituted by CLOUD_VPC)"},
		},
		{
			[]UnmatchedCall{{
				Protocol:      "gRPC",
				ActualSummary: "POST /svc.Orders/Stream",
				Answer:        AnswerHeaderExcused,
				ClosestMock:   "mock-grpc-1",
				FieldReasons: []FieldReason{
					{Field: "body.0", Why: "pod_identity_value: substituted by POD_NAME"},
				},
			}},
			[]string{"post-url-1: gRPC POST /svc.Orders/Stream: matched mock-grpc-1 with excused fields: body.0 (pod_identity_value: substituted by POD_NAME)"},
		},
	} {
		got := HeaderExcusedLines("post-url-1", tc.answers)
		if len(got) != len(tc.want) {
			t.Fatalf("HeaderExcusedLines(%+v) = %q, want %q", tc.answers, got, tc.want)
		}
		for i := range got {
			if got[i] != tc.want[i] {
				t.Errorf("HeaderExcusedLines(%+v)[%d] =\n %q\nwant\n %q", tc.answers, i, got[i], tc.want[i])
			}
		}
	}
}

func TestResponseEnvExcusedLine(t *testing.T) {
	for _, tc := range []struct {
		name     string
		test     string
		envNoise []EnvNoiseHit
		want     string
	}{
		{"nil", "tc-1", nil, ""},
		{"empty", "tc-1", []EnvNoiseHit{}, ""},
		{"blank_field_only", "tc-1", []EnvNoiseHit{{Field: "  ", EnvKey: "HOSTNAME"}}, ""},
		{
			"single_header",
			"tc-1",
			[]EnvNoiseHit{{Field: "header.x-served-by", EnvKey: "HOSTNAME"}},
			"tc-1: response fields excused by env rewrite: header.x-served-by (HOSTNAME)",
		},
		{
			"multiple_sorted_and_deduped",
			"post-url-1",
			[]EnvNoiseHit{
				{Field: "header.x-served-by", EnvKey: "HOSTNAME"},
				{Field: "body", EnvKey: "CLUSTER_NAME"},
				{Field: "header.x-served-by", EnvKey: "HOSTNAME"},
				{Field: "trailer.x-node", EnvKey: ""},
			},
			"post-url-1: response fields excused by env rewrite: body (CLUSTER_NAME), header.x-served-by (HOSTNAME), trailer.x-node",
		},
		{
			"no_test_id",
			"",
			[]EnvNoiseHit{{Field: "body", EnvKey: "POD_NAME"}},
			"response fields excused by env rewrite: body (POD_NAME)",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := ResponseEnvExcusedLine(tc.test, tc.envNoise); got != tc.want {
				t.Fatalf("ResponseEnvExcusedLine(%q, %+v) =\n %q\nwant\n %q", tc.test, tc.envNoise, got, tc.want)
			}
		})
	}
}
