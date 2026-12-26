package dream

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/sparrow-agent/sparrow-agent/internal/agentcore"
	"github.com/sparrow-agent/sparrow-agent/internal/session"
)

func TestDreamPromptLimits(t *testing.T) {
	in := ConsolidateInput{Transcripts: "recent" + strings.Repeat("界", 40000)}
	for i := range 600 {
		path := fmt.Sprintf("/mem/%d.md", i)
		in.Plan.Files = append(in.Plan.Files, MemoryFile{Path: path, Body: strings.Repeat("界", 2200)})
		in.Plan.InvalidPathRefs = append(in.Plan.InvalidPathRefs, InvalidPathRef{File: path, Ref: strings.Repeat("x", 8000)})
	}
	entries := 0
	distilled := false
	c := llmConsolidator{complete: func(_ context.Context, system, prompt string) (string, error) {
		if len(system)+len(prompt) > 65536 || !utf8.ValidString(prompt) || !strings.Contains(prompt, "Return the JSON") {
			t.Fatalf("invalid prompt (%d bytes)", len(prompt))
		}
		if system == dreamDistillSystemPrompt {
			distilled = strings.Contains(prompt, "recent")
		} else {
			entries += strings.Count(prompt, "### [")
		}
		return "{}", nil
	}}
	if _, err := c.Consolidate(t.Context(), in); err != nil {
		t.Fatal(err)
	}
	if !distilled || entries != len(in.Plan.Files) {
		t.Fatalf("distill=%t, entries=%d", distilled, entries)
	}
}

func TestDreamProjectWatermarks(t *testing.T) {
	a, b := t.TempDir(), t.TempDir()
	old := time.Now().Add(-time.Hour)
	src := &stubSessions{headers: []session.SessionHeader{{ID: "a", Cwd: a, UpdatedAt: old}, {ID: "b", Cwd: b, UpdatedAt: old}}, msgs: map[string]agentcore.MessageList{"a": {userMsg("first")}, "b": {userMsg("other")}, "new": {userMsg("during")}}}
	var prompts []string
	r := Runner{MemoryRoot: t.TempDir(), Sessions: src, Consolidator: &llmConsolidator{complete: func(_ context.Context, _, prompt string) (string, error) {
		prompts = append(prompts, prompt)
		if len(prompts) == 1 {
			src.headers = append(src.headers, session.SessionHeader{ID: "new", Cwd: a, UpdatedAt: time.Now()})
		}
		return "{}", nil
	}}}
	for _, dir := range []string{a, b, a, b} {
		if _, err := r.Run(t.Context(), RunOptions{ProjectDir: dir}); err != nil {
			t.Fatal(err)
		}
	}
	if len(prompts) != 3 || !strings.Contains(prompts[1], "other") || !strings.Contains(prompts[2], "during") || strings.Contains(prompts[2], "Session a ") {
		t.Fatalf("unexpected prompts %v", prompts)
	}
}

func TestDreamFailureCooldown(t *testing.T) {
	root := t.TempDir()
	last := time.Now().Add(-30 * 24 * time.Hour).UTC()
	writeDueState(t, root, last)
	writeMemFile(t, root, "global/user/a.md", "text")
	r := Runner{MemoryRoot: root, Consolidator: &llmConsolidator{complete: func(context.Context, string, string) (string, error) { return "", errors.New("provider unavailable") }}}
	for _, dry := range []bool{true, false} {
		if _, err := r.Run(t.Context(), RunOptions{DryRun: dry}); err == nil {
			t.Fatal("missing failure")
		}
		st, _ := LoadState(root)
		if !st.LastRunAt.Equal(last) || (st.LastStatus == "failed") == dry {
			t.Fatalf("dry=%v state=%+v", dry, st)
		}
	}
	cfg := NewConfig(nil, 7, 20)
	now := time.Now()
	s := Scheduler{}
	if s.Due(root, "", cfg, now) || !s.Due(root, "", cfg, now.Add(2*time.Hour)) {
		t.Fatal("failure did not delay retry for one hour")
	}
}

func TestProjectScheduleAfterSpawnFailure(t *testing.T) {
	now := time.Now().UTC()
	root := t.TempDir()
	cfg := NewConfig(nil, 7, 20)
	writeDueState(t, root, now.Add(-8*24*time.Hour))
	before, _ := LoadState(root)
	recordSpawnFailure(root, "a", before, now)
	after, _ := LoadState(root)
	if after.dueFor("a", cfg, now) || !after.dueFor("a", cfg, now.Add(2*time.Hour)) || !after.dueFor("b", cfg, now) {
		t.Fatal("retry must only delay a")
	}
	after.record("b", now, &Report{})
	if err := SaveState(root, after); err != nil {
		t.Fatal(err)
	}
	recordSpawnFailure(root, "b", before, now)
	st, _ := LoadState(root)
	scheduler := Scheduler{}
	if st.LastStatus != "ok" || scheduler.Due(root, "b", cfg, now) || !scheduler.Due(root, "a", cfg, now.Add(2*time.Hour)) {
		t.Fatal("stale failure or unrelated success changed schedule")
	}
}
