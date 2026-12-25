package dream

import (
	"os"
	"path/filepath"
	"testing"
)

func TestMergeConflictsKeepEverything(t *testing.T) {
	for _, second := range []string{`{"keep":"b","remove":["c"]}`, `{"keep":"c","remove":["a"]}`, `{"keep":"a","remove":["c"]}`, `{"keep":"c","remove":["b"]}`} {
		raw := `{"merges":[{"keep":"a","body":"one","remove":["b"]},` + second[:len(second)-1] + `,"body":"two"}]}`
		got := parseConsolidateResponse(raw, map[string]struct{}{"a": {}, "b": {}, "c": {}})
		if len(got.Deletions)+len(got.MergedBodies) != 0 {
			t.Fatal(got)
		}
	}
}
func TestDistillCollisionAndPreflight(t *testing.T) {
	root := t.TempDir()
	p := filepath.Join(root, "global", "user", "topic.md")
	if err := atomicWrite(p, []byte("old")); err != nil {
		t.Fatal(err)
	}
	entries, _ := parseDistillResponse(`{"entries":[{"title":"topic","type":"user","body":"different fact"}]}`, []MemoryFile{{Path: p, Body: "old"}}, root, "")
	if len(entries) != 1 || entries[0].Path == p {
		t.Fatal(entries)
	}
	for _, c := range []ConsolidateResult{
		{NewEntries: []NewEntry{{Path: p, Body: "replace"}}},
		{MergedBodies: map[string]string{p: "changed"}, Deletions: []string{p}},
		{MergedBodies: map[string]string{p: "changed"}, Deletions: []string{filepath.Join(root, "outside")}},
	} {
		if err := applyConsolidation(root, "", c, nil); err == nil {
			t.Fatal("accepted conflict")
		}
		b, err := os.ReadFile(p)
		if err != nil || string(b) != "old" {
			t.Fatal(string(b), err)
		}
	}
	if err := publishMemory(p, []byte("other"), true); !os.IsExist(err) {
		t.Fatal(err)
	}
}
