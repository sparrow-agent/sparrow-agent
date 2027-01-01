package cli

import (
	"errors"
	"strings"
	"testing"

	"github.com/sparrow-agent/sparrow-agent/internal/agentcore"
	"github.com/sparrow-agent/sparrow-agent/internal/agenttool"
)

func TestParseShellCommand(t *testing.T) {
	cases := []struct {
		name        string
		in          string
		wantCmd     string
		wantExclude bool
		wantOK      bool
	}{
		{"single bang", "!ls -la", "ls -la", false, true},
		{"single bang with spaces", "  !  git status  ", "git status", false, true},
		{"double bang", "!!echo secret", "echo secret", true, true},
		{"double bang with spaces", "\t!!  pwd ", "pwd", true, true},
		{"bare single bang", "!", "", false, true},
		{"bare double bang", "!!", "", true, true},
		{"bare double bang spaces", "  !!  ", "", true, true},
		{"plain text", "hello world", "", false, false},
		{"non-leading bang", "hello !world", "", false, false},
		{"markdown image syntax", "![alt](/tmp/a.png)", "", false, false},
		{"markdown image with leading space", "  ![img](pic.png)", "", false, false},
		{"slash command", "/help", "", false, false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cmd, exclude, ok := ParseShellCommand(tc.in)
			if cmd != tc.wantCmd || exclude != tc.wantExclude || ok != tc.wantOK {
				t.Errorf("ParseShellCommand(%q) = (%q, %v, %v), want (%q, %v, %v)",
					tc.in, cmd, exclude, ok, tc.wantCmd, tc.wantExclude, tc.wantOK)
			}
		})
	}
}

func TestShellCommandUsageMentionsLocalOnly(t *testing.T) {
	if !strings.Contains(ShellCommandUsage, "local-only") {
		t.Errorf("usage should describe !! as local-only shell: %q", ShellCommandUsage)
	}
}

func TestFormatShellContextMessage(t *testing.T) {
	t.Run("exit 0 with output", func(t *testing.T) {
		got := FormatShellContextMessage(agenttool.ShellCommandResult{
			Command:  "echo hi",
			Output:   "hi\n",
			ExitCode: 0,
		})
		if !strings.Contains(got, "<bash-input>\necho hi\n</bash-input>") {
			t.Errorf("missing bash-input: %s", got)
		}
		if !strings.Contains(got, `<bash-output exit-code="0">`) || !strings.Contains(got, "\nhi\n</bash-output>") {
			t.Errorf("unexpected bash-output: %s", got)
		}
	})

	t.Run("empty output", func(t *testing.T) {
		got := FormatShellContextMessage(agenttool.ShellCommandResult{
			Command:  "true",
			Output:   "",
			ExitCode: 0,
		})
		if !strings.Contains(got, "(no output)") {
			t.Errorf("expected (no output), got %s", got)
		}
	})

	t.Run("non-zero exit", func(t *testing.T) {
		got := FormatShellContextMessage(agenttool.ShellCommandResult{
			Command:  "false",
			Output:   "err",
			ExitCode: 2,
			Err:      errors.New("exit status 2"),
		})
		if !strings.Contains(got, `<bash-output exit-code="2">`) {
			t.Errorf("expected exit-code 2, got %s", got)
		}
	})

	t.Run("canceled", func(t *testing.T) {
		got := FormatShellContextMessage(agenttool.ShellCommandResult{
			Command:  "sleep 10",
			Output:   "",
			ExitCode: -1,
			Canceled: true,
			Err:      errors.New("canceled"),
		})
		if !strings.Contains(got, `status="canceled"`) {
			t.Errorf("expected canceled status, got %s", got)
		}
	})

	t.Run("timed out", func(t *testing.T) {
		got := FormatShellContextMessage(agenttool.ShellCommandResult{
			Command:  "sleep 10",
			Output:   "partial",
			ExitCode: -1,
			TimedOut: true,
			Err:      errors.New("timed out"),
		})
		if !strings.Contains(got, `status="timed-out"`) {
			t.Errorf("expected timed-out status, got %s", got)
		}
	})
}

func TestShellContextUserMessage(t *testing.T) {
	msg := ShellContextUserMessage(agenttool.ShellCommandResult{
		Command:  "pwd",
		Output:   "/tmp\n",
		ExitCode: 0,
	})
	if msg.Role() != agentcore.RoleUser {
		t.Errorf("role = %q, want user", msg.Role())
	}
	if msg.Timestamp == 0 {
		t.Errorf("expected non-zero timestamp")
	}
	if text := agentcore.ContentToText(msg.Content); !strings.Contains(text, "/tmp") {
		t.Errorf("text = %q, want to contain /tmp", text)
	}
}
