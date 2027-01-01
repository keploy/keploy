package provider

import (
	"testing"

	"github.com/spf13/cobra"
	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/utils/log"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

func TestCommandLogFields(t *testing.T) {
	cases := []struct {
		name        string
		build       func() *cobra.Command
		wantCommand string
		wantMode    string
	}{
		{
			name:        "record",
			build:       func() *cobra.Command { return &cobra.Command{Use: "record"} },
			wantCommand: "record",
			wantMode:    "record",
		},
		{
			name:        "test",
			build:       func() *cobra.Command { return &cobra.Command{Use: "test"} },
			wantCommand: "test",
			wantMode:    "test",
		},
		{
			name:        "mock replay",
			build:       func() *cobra.Command { return &cobra.Command{Use: "replay"} },
			wantCommand: "replay",
			wantMode:    "replay",
		},
		{
			name: "agent uses its mode flag",
			build: func() *cobra.Command {
				cmd := &cobra.Command{Use: "agent"}
				cmd.Flags().String("mode", "", "")
				_ = cmd.Flags().Set("mode", "test")
				return cmd
			},
			wantCommand: "agent",
			wantMode:    "test",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			command, mode := CommandLogFields(tc.build())
			if command != tc.wantCommand || mode != tc.wantMode {
				t.Errorf("CommandLogFields() = (%q, %q), want (%q, %q)", command, mode, tc.wantCommand, tc.wantMode)
			}
		})
	}
}

func TestAttachCommandLogContextAddsFieldsOnce(t *testing.T) {
	cases := []struct {
		name  string
		build func() *cobra.Command
		want  map[string]interface{}
	}{
		{
			name:  "record",
			build: func() *cobra.Command { return &cobra.Command{Use: "record"} },
			want:  map[string]interface{}{"command": "record"},
		},
		{
			name: "agent uses its mode flag",
			build: func() *cobra.Command {
				cmd := &cobra.Command{Use: "agent"}
				cmd.Flags().String("mode", "", "")
				_ = cmd.Flags().Set("mode", "test")
				return cmd
			},
			want: map[string]interface{}{"command": "agent", "mode": "test"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Cleanup(log.TestOnlyResetSink)
			log.TestOnlyResetSink()

			core, logs := observer.New(zapcore.InfoLevel)
			logger := zap.New(core)
			c := NewCmdConfigurator(logger, config.New())
			cmd := tc.build()

			c.attachCommandLogContext(cmd)
			c.attachCommandLogContext(cmd)
			c.logger.Info("probe")

			entries := logs.All()
			if len(entries) != 1 {
				t.Fatalf("expected 1 entry, got %d", len(entries))
			}
			fields := entries[0].ContextMap()
			if len(fields) != len(tc.want) {
				t.Errorf("expected exactly %d context fields, got %v", len(tc.want), fields)
			}
			for k, v := range tc.want {
				if fields[k] != v {
					t.Errorf("context field %q = %v, want %v", k, fields[k], v)
				}
			}
		})
	}
}
