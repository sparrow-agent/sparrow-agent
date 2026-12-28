package dream

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sparrow-agent/sparrow-agent/internal/memory"
)

type captureConsolidator struct {
	in ConsolidateInput
}

func (c *captureConsolidator) Consolidate(_ context.Context, in ConsolidateInput) (ConsolidateResult, error) {
	c.in = in
	return ConsolidateResult{}, nil
}

func TestEnrichPlanRecallStatsAndDryRunNeverCreatesIndex(t *testing.T) {
	root := t.TempDir()
	filePath := writeMemFile(t, root, "global/user/a.md", "alpha preference content")

	// 1. Fresh root without index.db: dry-run must neither create index.db nor
	//    state.json, and recall fields stay zero.
	cons := &captureConsolidator{}
	r := &Runner{MemoryRoot: root, Consolidator: cons}
	if _, err := r.Run(context.Background(), RunOptions{DryRun: true, ProjectDir: "/proj/x"}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, "index.db")); !os.IsNotExist(err) {
		t.Fatalf("dry-run created index.db on fresh root (err=%v)", err)
	}
	if _, err := os.Stat(statePath(root)); !os.IsNotExist(err) {
		t.Fatalf("dry-run wrote state.json (err=%v)", err)
	}

	// 2. Existing index.db with recorded recalls: dry-run enriches the plan with
	//    recall metadata without bumping recall counters itself.
	st, err := memory.Open(filepath.Join(root, "index.db"), root, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.Reconcile(); err != nil {
		t.Fatal(err)
	}
	hits, err := st.Search("alpha preference", memory.SearchOptions{})
	if err != nil || len(hits) == 0 {
		t.Fatalf("seed search: %v, %v", hits, err)
	}
	st.Close()

	cons2 := &captureConsolidator{}
	r2 := &Runner{MemoryRoot: root, Consolidator: cons2}
	if _, err := r2.Run(context.Background(), RunOptions{DryRun: true, ProjectDir: "/proj/x"}); err != nil {
		t.Fatal(err)
	}
	var found *MemoryFile
	for i := range cons2.in.Plan.Files {
		if filepath.Clean(cons2.in.Plan.Files[i].Path) == filepath.Clean(filePath) {
			found = &cons2.in.Plan.Files[i]
			break
		}
	}
	if found == nil {
		t.Fatalf("seeded file not in captured plan: %+v", cons2.in.Plan.Files)
	}
	if found.RecallCount != 1 || found.LastRecalledAt.IsZero() {
		t.Fatalf("plan recall fields = count %d at %v, want count 1 and non-zero time", found.RecallCount, found.LastRecalledAt)
	}

	st2, err := memory.Open(filepath.Join(root, "index.db"), root, "")
	if err != nil {
		t.Fatal(err)
	}
	stats, err := st2.RecallStats()
	st2.Close()
	if err != nil {
		t.Fatal(err)
	}
	if got := stats[filepath.Clean(filePath)].Count; got != 1 {
		t.Fatalf("dry-run/enrich changed recall count to %d, want 1", got)
	}

	prompt, _ := buildConsolidatePrompt(ConsolidateInput{Plan: cons2.in.Plan}, cons2.in.Plan.Files, defaultBodyBudget)
	if !strings.Contains(prompt, "recalls=1") || !strings.Contains(prompt, "last_recalled=") {
		t.Fatalf("consolidate prompt missing recall metadata:\n%s", prompt[:min(len(prompt), 800)])
	}
}
