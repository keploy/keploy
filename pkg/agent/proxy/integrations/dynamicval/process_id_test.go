package dynamicval

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestProcessIDField(t *testing.T) {
	recAt := time.Date(2026, 12, 25, 14, 15, 0, 0, time.UTC)
	now := time.Date(2026, 12, 26, 16, 42, 0, 0, time.UTC)
	opts := Options{RecordedAt: recAt, Now: now}

	t.Run("positive_names_and_values", func(t *testing.T) {
		fields := []string{
			"pid", "PID", "Pid",
			"processId", "ProcessId", "PROCESSID", "processid",
			"process_id", "PROCESS_ID", "Process_Id",
			"process-id", "Process-ID",
			"threadId", "ThreadId", "thread_id", "thread-id", "threadid",
			"ppid", "PPID", "parent_pid", "parentPid", "parentpid", "parent-pid",
			"host.processId", "meta.pid", "worker.process_id", "log.ThreadId",
			"t.pid", "`t`.`pid`", `"host"."processId"`,
			`host["processId"]`, `host['process_id']`, `host[processId]`,
			"stats:pid", "api/v1/pid", "workers[0].processId",
		}
		pairs := [][2]string{
			{"48213", "51877"},
			{"1", "23456"},
			{"0", "1234"},
			{"100", "9999999999"},
		}
		for _, field := range fields {
			for _, pair := range pairs {
				v, k, msg := MatchFieldValueVerdict(field, pair[0], pair[1], opts)
				require.Equal(t, VerdictUnclear, v, "field=%q %q->%q msg=%q", field, pair[0], pair[1], msg)
				require.Equal(t, KindNone, k)
				require.Equal(t, "process id value", msg)

				// Legacy MatchFieldValue must remain ok=false (only VerdictAppMinted is ok=true).
				_, legacyOK := MatchFieldValue(field, pair[0], pair[1], opts)
				require.False(t, legacyOK, "legacy MatchFieldValue must stay false for field=%q", field)

				// Works without RecordedAt as well.
				vNoClock, _, msgNoClock := MatchFieldValueVerdict(field, pair[0], pair[1], Options{})
				require.Equal(t, VerdictUnclear, vNoClock, "no-clock field=%q", field)
				require.Equal(t, "process id value", msgNoClock)

				// Incomplete origin index reports the incomplete reason.
				incOpts := opts
				incOpts.IndexIncomplete = true
				vInc, _, msgInc := MatchFieldValueVerdict(field, pair[0], pair[1], incOpts)
				require.Equal(t, VerdictUnclear, vInc, "incomplete field=%q", field)
				require.Equal(t, "origin index is incomplete", msgInc)
			}
		}
	})

	t.Run("negative_field_names", func(t *testing.T) {
		badFields := []string{
			"", "rapid", "cupid", "stupid", "tid", "TID",
			"pid_count", "max_pid", "min_pid", "pids", "pids[0]",
			"process_count", "process_name", "process_id_count",
			"order_id", "user_id", "quantity", "amount", "price", "status",
			`host["pid_count"]`, "host.process_name",
		}
		for _, field := range badFields {
			v, _, msg := MatchFieldValueVerdict(field, "48213", "51877", opts)
			require.Equal(t, VerdictDifferent, v, "field=%q must stay VerdictDifferent (got %s: %q)", field, v, msg)
		}
		// Letter B1: tid 5 -> 7 stays VerdictDifferent.
		vTid, _, msgTid := MatchFieldValueVerdict("tid", "5", "7", opts)
		require.Equal(t, VerdictDifferent, vTid, "tid 5->7 must be Different (msg=%q)", msgTid)
	})

	t.Run("negative_values_and_known_or_repeated", func(t *testing.T) {
		badPairs := [][2]string{
			{"-5", "-6"},
			{"+5", "+6"},
			{"12.5", "13.5"},
			{"foo", "bar"},
			{"48213", "48213"},
			{"0000", "0001"},
			{"0123", "0456"},
			{"0", "0000"},
			{"48213", "00048213"},
			{"12345678901", "12345678902"}, // > 10 digits
		}
		for _, pair := range badPairs {
			v, _, msg := MatchFieldValueVerdict("pid", pair[0], pair[1], opts)
			require.Equal(t, VerdictDifferent, v, "pid %q->%q must stay VerdictDifferent (got %s: %q)", pair[0], pair[1], v, msg)
		}

		// Known value (Letter B1): short (< 6 digits) pid runs BEFORE Step (2)
		// known-value check so container PID 1 -> 48213 is not refused when
		// Upgrade-Insecure-Requests: 1 is indexed from the request headers,
		// while 6+ digit recorded IDs (e.g. thread_id 100234 known -> 100999)
		// hit Step (2) known check FIRST and return VerdictDifferent.
		knownOpts := opts
		knownOpts.IsKnownValue = func(s string) bool {
			return s == "1" || s == "48213" || s == "51877" || s == "100234"
		}
		vKnown, kKnown, msgKnown := MatchFieldValueVerdict("host.processId", "1", "48213", knownOpts)
		require.Equal(t, VerdictUnclear, vKnown, "msg=%q", msgKnown)
		require.Equal(t, KindNone, kKnown)
		require.Equal(t, "process id value", msgKnown)

		vKnownLong, _, msgKnownLong := MatchFieldValueVerdict("thread_id", "100234", "100999", knownOpts)
		require.Equal(t, VerdictDifferent, vKnownLong, "6-digit known thread_id must be Different (msg=%q)", msgKnownLong)

		// Repeated clear-count check exempts process IDs (like measured numbers), so
		// repeated clear-count on pid/processId still serves as VerdictUnclear.
		repOpts := opts
		repOpts.RecClearCount = func(s string) int {
			if s == "48213" {
				return 2
			}
			return 0
		}
		vRep, _, msgRep := MatchFieldValueVerdict("host.processId", "48213", "51877", repOpts)
		require.Equal(t, VerdictUnclear, vRep, "msg=%q", msgRep)
	})

	t.Run("nested_json_processId_vs_business_field", func(t *testing.T) {
		recJSON := `{"host":{"machineName":"box1","processName":"app","processId":48213},"quantity":10}`
		livePIDDiff := `{"host":{"machineName":"box1","processName":"app","processId":51877},"quantity":10}`
		liveQtyDiff := `{"host":{"machineName":"box1","processName":"app","processId":51877},"quantity":11}`

		vOK, kOK, msgOK := MatchValueVerdict(recJSON, livePIDDiff, opts)
		require.Equal(t, VerdictUnclear, vOK, "msg=%q", msgOK)
		require.Equal(t, KindNone, kOK)

		vBad, _, msgBad := MatchValueVerdict(recJSON, liveQtyDiff, opts)
		require.Equal(t, VerdictDifferent, vBad, "quantity change must stay VerdictDifferent (msg=%q)", msgBad)
	})
}

func TestClientPortField(t *testing.T) {
	recAt := time.Date(2026, 12, 25, 14, 15, 0, 0, time.UTC)
	now := time.Date(2026, 12, 26, 16, 42, 0, 0, time.UTC)
	opts := Options{RecordedAt: recAt, Now: now}

	t.Run("positive_names_and_values", func(t *testing.T) {
		fields := []string{
			"remote_port", "remotePort", "REMOTE_PORT", "remote-port",
			"client_port", "clientPort", "CLIENT_PORT", "client-port",
			"peer_port", "peerPort", "PEER_PORT", "peer-port",
			"src_port", "srcPort", "SRC_PORT", "src-port",
			"source_port", "sourcePort", "SOURCE_PORT", "source-port",
			"local_port", "localPort", "LOCAL_PORT", "local-port",
			"conn.remote_port", "net.clientPort", `meta["peer_port"]`,
			"t.src_port", "`t`.`local_port`", "socket:sourcePort",
		}
		pairs := [][2]string{
			{"1024", "65535"},
			{"54321", "54322"},
			{"49152", "61000"},
		}
		for _, field := range fields {
			for _, pair := range pairs {
				v, k, msg := MatchFieldValueVerdict(field, pair[0], pair[1], opts)
				require.Equal(t, VerdictUnclear, v, "field=%q %q->%q msg=%q", field, pair[0], pair[1], msg)
				require.Equal(t, KindNone, k)
				require.Equal(t, "client port value", msg)

				_, legacyOK := MatchFieldValue(field, pair[0], pair[1], opts)
				require.False(t, legacyOK, "legacy MatchFieldValue must stay false for field=%q", field)

				incOpts := opts
				incOpts.IndexIncomplete = true
				vInc, _, msgInc := MatchFieldValueVerdict(field, pair[0], pair[1], incOpts)
				require.Equal(t, VerdictUnclear, vInc, "incomplete field=%q", field)
				require.Equal(t, "origin index is incomplete", msgInc)
			}
		}

		// Runs before Step (2) known-value check.
		knownOpts := opts
		knownOpts.IsKnownValue = func(s string) bool { return s == "54321" || s == "54322" }
		vKnown, kKnown, msgKnown := MatchFieldValueVerdict("conn.remote_port", "54321", "54322", knownOpts)
		require.Equal(t, VerdictUnclear, vKnown, "known client port msg=%q", msgKnown)
		require.Equal(t, KindNone, kKnown)
		require.Equal(t, "client port value", msgKnown)
	})

	t.Run("negative_names_and_values", func(t *testing.T) {
		badFields := []string{
			"", "port", "server_port", "listen_port", "db_port",
			"http_port", "target_port", "dest_port", "max_client_port",
			"client_ports", "remote_port_count",
		}
		for _, field := range badFields {
			v, _, msg := MatchFieldValueVerdict(field, "54321", "54322", opts)
			require.Equal(t, VerdictDifferent, v, "field=%q must stay VerdictDifferent (msg=%q)", field, msg)
		}

		badPairs := [][2]string{
			{"80", "443"},
			{"1023", "1024"},
			{"0", "65536"},
			{"65535", "65536"},
			{"01024", "02048"},
			{"-54321", "-54322"},
			{"54321.5", "54322.5"},
			{"foo", "bar"},
		}
		for _, pair := range badPairs {
			v, _, msg := MatchFieldValueVerdict("client_port", pair[0], pair[1], opts)
			require.Equal(t, VerdictDifferent, v, "client_port %q->%q must stay VerdictDifferent (msg=%q)", pair[0], pair[1], msg)
		}
	})
}
