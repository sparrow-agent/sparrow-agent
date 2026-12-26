package run

// Tests for the generic task tool wiring (US-004, #454): the nesting guard.
// BuiltinToolsExcept backs the child sub-agent registry, from which "task" is
// removed so a child cannot spawn further sub-agents.

import (
	"github.com/sparrow-agent/sparrow-agent/internal/agenttool"
	"testing"
)

// TestBuiltinToolsExceptExcludesTask verifies the child tool set produced for a
// task sub-agent (builtins minus "task") never contains "task", and that
// excluding a name actually present removes it.
func TestBuiltinToolsExceptExcludesTask(t *testing.T) {
	child := BuiltinToolsExcept("/tmp", false, "task")
	if len(child) == 0 {
		t.Fatal("expected builtin tools in the child set")
	}
	for _, tl := range child {
		if tl.Name() == "task" {
			t.Fatal("child tool set must not contain 'task'")
		}
	}
	// Excluding a name that IS present shrinks the set by exactly that tool.
	full := BuiltinToolsExcept("/tmp", false)
	dropped := BuiltinToolsExcept("/tmp", false, full[0].Name())
	if len(dropped) != len(full)-1 {
		t.Errorf("excluding %q: got %d tools, want %d", full[0].Name(), len(dropped), len(full)-1)
	}
}

// TestBuiltinToolsExceptNoExcept verifies that with no except names the result
// matches BuiltinTools, and that a disabled tool set stays empty.
func TestBuiltinToolsExceptNoExcept(t *testing.T) {
	if got, want := len(BuiltinToolsExcept("/tmp", false)), len(BuiltinTools("/tmp", false)); got != want {
		t.Errorf("no-except size = %d, want %d", got, want)
	}
	if got := BuiltinToolsExcept("/tmp", true, "task"); got != nil {
		t.Errorf("disabled tools should be nil, got %v", got)
	}
}

func TestChildFileVersionsAndBoundaries(t *testing.T) {
	dir := t.TempDir()
	parent := BuiltinTools(dir, false)
	child := (&subagentRuntimeConfig{parentTools: parent}).buildRunConfig(dir, NewToolPolicy([]string{"read", "write"}, nil))
	if child.Cleanup != nil {
		defer child.Cleanup()
	}
	read, _ := child.Batch.Registry.Get("read")
	write, _ := child.Batch.Registry.Get("write")
	snap := SnapshotRecorderFromTools(parent)
	if read.(*agenttool.ReadTool).Snap != snap || write.(*agenttool.WriteTool).Snap != snap {
		t.Fatal("child has a separate journal")
	}
	if _, ok := child.Batch.Registry.Get("edit"); ok {
		t.Fatal("child expanded parent tool policy")
	}
}
