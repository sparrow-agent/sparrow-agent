package semantic

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sparrow-agent/sparrow-agent/internal/agentcore"
	"github.com/sparrow-agent/sparrow-agent/internal/agenttool"
)

func semanticSampleDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	src := "package sample\n\nfunc helper(x int) int { return x + 1 }\n\nfunc Run() int { return helper(2) }\n"
	if err := os.WriteFile(filepath.Join(dir, "sample.go"), []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestSemanticToolsRejectPathEscapes(t *testing.T) {
	dir := semanticSampleDir(t)
	outsideDir := t.TempDir()
	outsideFile := filepath.Join(outsideDir, "secret.go")
	if err := os.WriteFile(outsideFile, []byte("package out\nfunc Outside() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Symlink inside workspace pointing to outside file/directory.
	if err := os.Symlink(outsideDir, filepath.Join(dir, "linkout")); err != nil {
		t.Fatal(err)
	}

	mgr := NewManager(dir, nil)
	defer mgr.Close()
	var byName = map[string]agentcore.AgentTool{}
	for _, tl := range mgr.Tools() {
		byName[tl.Name()] = tl
	}
	for _, tl := range mgr.ReadOnlyTools() {
		if _, ok := tl.(interface{ ReadOnlySemantic() bool }); !ok {
			t.Fatalf("read-only tool %s missing ReadOnlySemantic marker", tl.Name())
		}
	}
	if _, ok := byName["semantic_edit"].(interface{ ReadOnlySemantic() bool }); ok {
		t.Fatal("semantic_edit must NOT have ReadOnlySemantic marker")
	}

	// repo_map escaping via .. and symlink dir.
	for _, d := range []string{"..", "linkout"} {
		res, err := byName["repo_map"].Execute(context.Background(), "1", json.RawMessage(`{"dir":"`+d+`"}`), nil)
		if err != nil || !res.IsError {
			t.Fatalf("repo_map(%s) expected IsError, got err=%v res=%+v", d, err, res)
		}
	}
	// symbol_inspect escaping.
	res, err := byName["symbol_inspect"].Execute(context.Background(), "2", json.RawMessage(`{"file":`+jsonString(outsideFile)+`,"symbol":"func:Outside"}`), nil)
	if err != nil || !res.IsError {
		t.Fatalf("symbol_inspect absolute escape expected IsError: err=%v", err)
	}

	// blast_radius excludes outside paths and marks low confidence/unresolved.
	rep, err := AnalyzeBlastRadius(dir, []SymbolRef{{File: outsideFile, Path: "func:Outside"}})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Confidence != ConfidenceLow || len(rep.Unresolved) == 0 {
		t.Fatalf("outside blast_radius must be low confidence & unresolved: %+v", rep)
	}

	// semantic_edit escaping never writes outside file.
	_, err = ApplySemanticEdit(context.Background(), dir, nil, SemanticEditRequest{
		File: outsideFile, SymbolPath: "func:Outside", Replacement: "func Outside() { panic(1) }",
	})
	if err == nil {
		t.Fatal("semantic_edit must reject absolute path outside root")
	}
	if got, _ := os.ReadFile(outsideFile); strings.Contains(string(got), "panic(1)") {
		t.Fatal("outside file modified by semantic_edit")
	}
}

func TestSemanticEditVersionCheckAndSnapshot(t *testing.T) {
	dir := semanticSampleDir(t)
	snap := agenttool.NewFileSnapshotRecorder()
	snap.OnChange = nil
	listenerCalls := 0
	snap.AddChangeListener(func(path string) { listenerCalls++ })

	readTool := &agenttool.ReadTool{Root: dir, Snap: snap}
	if _, err := readTool.Execute(context.Background(), "r1", json.RawMessage(`{"path":"sample.go"}`), nil); err != nil {
		t.Fatal(err)
	}
	// External edit after Read -> WriteChecked (via A3 mutate) must refuse to overwrite.
	full := filepath.Join(dir, "sample.go")
	if err := os.WriteFile(full, []byte("package sample\n// EXTERNAL EDIT\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := ApplySemanticEdit(context.Background(), dir, snap, SemanticEditRequest{
		File: "sample.go", SymbolPath: "func:helper", Replacement: "func helper(x int) int { return 99 }",
	})
	if err == nil {
		t.Fatal("expected external version conflict error after un-re-read external edit")
	}
	if got, _ := os.ReadFile(full); !strings.Contains(string(got), "EXTERNAL EDIT") {
		t.Fatal("external edit was overwritten")
	}

	// Re-read then edit with correct ExpectedDigest succeeds, notifies listener and preserves mode.
	if err := os.Chmod(full, 0o755); err != nil {
		t.Fatal(err)
	}
	_, _ = readTool.Execute(context.Background(), "r2", json.RawMessage(`{"path":"sample.go"}`), nil)
	// Restore a valid Go file externally then read to refresh version:
	src := "package sample\n\nfunc helper(x int) int { return x + 1 }\n"
	if err := os.WriteFile(full, []byte(src), 0o755); err != nil {
		t.Fatal(err)
	}
	_, _ = readTool.Execute(context.Background(), "r3", json.RawMessage(`{"path":"sample.go"}`), nil)
	_ = os.Chmod(full, 0o755)
	dig := digestHexOf([]byte(src))
	if _, err := ApplySemanticEdit(context.Background(), dir, snap, SemanticEditRequest{
		File: "sample.go", SymbolPath: "func:helper", Replacement: "func helper(x int) int { return x + 2 }", ExpectedDigest: dig,
	}); err != nil {
		t.Fatalf("expected valid edit: %v", err)
	}
	if listenerCalls == 0 {
		t.Fatal("snapshot change listener not invoked after semantic edit")
	}
	if info, _ := os.Stat(full); info.Mode().Perm() != 0o755 {
		t.Fatalf("file mode not preserved: %v", info.Mode())
	}
	// Wrong ExpectedDigest fails.
	if _, err := ApplySemanticEdit(context.Background(), dir, snap, SemanticEditRequest{
		File: "sample.go", SymbolPath: "func:helper", Replacement: "func helper(x int) int { return 3 }", ExpectedDigest: strings.Repeat("0", 64),
	}); err == nil {
		t.Fatal("wrong ExpectedDigest must fail")
	}
}

func TestSemanticEditDiagnosticsUnavailableExplicit(t *testing.T) {
	dir := semanticSampleDir(t)
	mgr := NewManager(dir, agenttool.NewFileSnapshotRecorder())
	defer mgr.Close()
	t.Setenv("PATH", t.TempDir()) // force gopls LookPath failure
	for _, tl := range mgr.Tools() {
		if tl.Name() != "semantic_edit" {
			continue
		}
		res, err := tl.Execute(context.Background(), "e1", json.RawMessage(`{"file":"sample.go","symbol_path":"func:helper","replacement":"func helper(x int) int { return x + 5 }"}`), nil)
		if err != nil || res.IsError {
			t.Fatalf("semantic_edit failed: %v %s", err, agentcore.ContentToText(res.Content))
		}
		out := agentcore.ContentToText(res.Content)
		if !strings.Contains(out, "diagnostics: unknown (gopls unavailable") {
			t.Fatalf("expected explicit unavailable diagnostics marker, got: %s", out)
		}
		return
	}
	t.Fatal("semantic_edit not registered")
}

func jsonString(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}
