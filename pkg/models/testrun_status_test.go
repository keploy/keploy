package models

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestStringToTestSetStatus(t *testing.T) {
	tests := []struct {
		name    string
		input   string
		want    TestSetStatus
		wantErr bool
	}{
		{name: "running", input: "RUNNING", want: TestSetStatusRunning},
		{name: "failed", input: "FAILED", want: TestSetStatusFailed},
		{name: "passed", input: "PASSED", want: TestSetStatusPassed},
		{name: "app_halted", input: "APP_HALTED", want: TestSetStatusAppHalted},
		{name: "user_abort", input: "USER_ABORT", want: TestSetStatusUserAbort},
		{name: "app_fault", input: "APP_FAULT", want: TestSetStatusFaultUserApp},
		{name: "internal_error", input: "INTERNAL_ERR", want: TestSetStatusInternalErr},
		{name: "script_fault", input: "SCRIPT_FAULT", want: TestSetStatusFaultScript},
		{name: "ignored", input: "IGNORED", want: TestSetStatusIgnored},
		{name: "no_tests_to_run", input: "NO_TESTS_TO_RUN", want: TestSetStatusNoTestsToRun},
		{name: "empty", input: "", wantErr: true},
		{name: "unknown", input: "NOT_A_STATUS", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := StringToTestSetStatus(tt.input)
			if tt.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
				require.Equal(t, string(tt.want), tt.input)
			}
			require.Equal(t, tt.want, got)
		})
	}
}
