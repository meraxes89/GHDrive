package cli

import (
	"bytes"
	"strings"
	"testing"
)

func TestCLI_ProgressFlagConflicts(t *testing.T) {
	cases := []struct {
		name string
		args []string
		want string
	}{
		{
			name: "progress and no-progress",
			args: []string{"-P", "--no-progress", "version"},
			want: "cannot combine --progress/-P with --no-progress",
		},
		{
			name: "progress-interval too low",
			args: []string{"--progress-interval", "10ms", "version"},
			want: "--progress-interval must be between",
		},
		{
			name: "progress-interval too high",
			args: []string{"--progress-interval", "30s", "version"},
			want: "--progress-interval must be between",
		},
		{
			name: "stats negative",
			args: []string{"--stats", "-1s", "version"},
			want: "--stats must be >= 0",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			code := Execute(tc.args, IOStreams{
				In:  strings.NewReader(""),
				Out: &stdout,
				Err: &stderr,
			})
			if code != ExitUsageConfigAuth {
				t.Fatalf("expected exit %d, got %d (stderr=%q)", ExitUsageConfigAuth, code, stderr.String())
			}
			if !strings.Contains(stderr.String(), tc.want) {
				t.Fatalf("expected stderr containing %q, got %q", tc.want, stderr.String())
			}
		})
	}
}
