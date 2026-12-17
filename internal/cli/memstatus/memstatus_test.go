package memstatus

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sparrow-agent/sparrow-agent/internal/agentcore"
	"github.com/sparrow-agent/sparrow-agent/internal/compaction"
	"github.com/sparrow-agent/sparrow-agent/internal/memory"
)

// TestRunMemoryDisabled renders the disabled state when the store is nil and
// still prints the context and checkpoint sections.
func TestRunMemoryDisabled(t *testing.T) {
	var buf bytes.Buffer
	RunMemory(&buf, nil, "", "", nil, 0)
	out := buf.String()
	for _, want := range []string{"persistent memory:", "disabled", "context:", "checkpoint:"} {
		if !strings.Contains(out, want) {
			t.Fatalf("output missing %q:\n%s", want, out)
		}
	}
}

// TestRunMemoryEnabledCounts reconciles a store with entries and asserts the
// report shows enabled status and per-scope counts.
func TestRunMemoryEnabledCounts(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "mem")
	if err := os.MkdirAll(filepath.Join(root, "global", "reference"), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(root, "global", "reference", "a.md"), []byte("hello"), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	st, err := memory.Open(filepath.Join(base, "index.db"), root, "")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	var buf bytes.Buffer
	msgs := agentcore.MessageList{agentcore.UserMessage{Content: agentcore.ContentList{agentcore.NewTextContent("hi")}}}
	RunMemory(&buf, st, root, "sess-1", msgs, 200000)
	out := buf.String()
	for _, want := range []string{"enabled", "entries:", "global:", "context:", "checkpoint:", "none yet"} {
		if !strings.Contains(out, want) {
			t.Fatalf("output missing %q:\n%s", want, out)
		}
	}
}

func TestRunMemoryWithSettingsMaxContext(t *testing.T) {
	var buf bytes.Buffer
	msgs := agentcore.MessageList{
		agentcore.AssistantMessage{
			RoleField:  agentcore.RoleAssistant,
			StopReason: agentcore.StopReasonEndTurn,
			Usage:      &agentcore.Usage{InputTokens: 50_000, OutputTokens: 0},
		},
	}
	settings := compaction.CompactionSettings{Enabled: true, ReserveTokens: 16384, MaxContext: 100_000}
	RunMemoryWithSettings(&buf, nil, "", "", msgs, 200_000, settings)
	out := buf.String()
	for _, want := range []string{"50000 / 200000 tokens", "utilization: 25%", "50000 tokens until trigger (100000)", "window: 200000, max_context: 100000, reserve: 16384"} {
		if !strings.Contains(out, want) {
			t.Errorf("output missing %q:\n%s", want, out)
		}
	}
}
