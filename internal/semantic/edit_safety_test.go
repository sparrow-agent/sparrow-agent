package semantic

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sparrow-agent/sparrow-agent/internal/agenttool"
	"github.com/sparrow-agent/sparrow-agent/internal/jsonrpc"
)

func TestSemanticEditRefusesGroupedAndMultiNameDecls(t *testing.T) {
	dir := t.TempDir()
	src := `package p

type (
	A int
	B string
)

var x, y = 1, 2

const Single = 7
`
	full := filepath.Join(dir, "p.go")
	if err := os.WriteFile(full, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, sym := range []string{"type:A", "var:x"} {
		if _, err := ApplySemanticEdit(context.Background(), dir, nil, SemanticEditRequest{
			File: "p.go", SymbolPath: sym, Replacement: "type A = int",
		}); err == nil {
			t.Fatalf("expected grouped/multi-name refusal for %s", sym)
		}
	}
	// Multi-declaration replacement rejected even for a single const symbol.
	if _, err := ApplySemanticEdit(context.Background(), dir, nil, SemanticEditRequest{
		File: "p.go", SymbolPath: "const:Single", Replacement: "const Single = 8\nconst Sneaky = 9",
	}); err == nil {
		t.Fatal("expected two-declaration replacement to be rejected")
	}
	if got, _ := os.ReadFile(full); string(got) != src {
		t.Fatal("file changed after refused semantic edits")
	}

	// Single-spec const replacement works.
	if _, err := ApplySemanticEdit(context.Background(), dir, agenttool.NewFileSnapshotRecorder(), SemanticEditRequest{
		File: "p.go", SymbolPath: "const:Single", Replacement: "const Single = 42",
	}); err != nil {
		t.Fatalf("single const replacement failed: %v", err)
	}
	got, _ := os.ReadFile(full)
	if !strings.Contains(string(got), "const Single = 42") || !strings.Contains(string(got), "B string") || !strings.Contains(string(got), "var x, y = 1, 2") {
		t.Fatalf("sibling declarations not preserved: %s", got)
	}
}

func TestInspectAndBlastDoNotFollowSymlinkedGoFiles(t *testing.T) {
	dir := semanticSampleDir(t)
	outDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(outDir, "leak_test.go"), []byte("package sample\nimport \"testing\"\nfunc TestSecretLeakOutside(t *testing.T) { helper(9) }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outDir, "leak.go"), []byte("package sample\nfunc OutsideHelperFromLink() { helper(1) }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outDir, "leak_test.go"), filepath.Join(dir, "leak_test.go")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outDir, "leak.go"), filepath.Join(dir, "leak.go")); err != nil {
		t.Fatal(err)
	}

	res, err := InspectSymbol(dir, "sample.go", "func:helper")
	if err != nil {
		t.Fatal(err)
	}
	for _, rt := range res.RelatedTests {
		if strings.Contains(rt, "leak_test.go") || strings.Contains(rt, "TestSecretLeakOutside") {
			t.Fatalf("symlinked outside test file was followed: %v", res.RelatedTests)
		}
	}
	blast, err := AnalyzeBlastRadius(dir, []SymbolRef{{File: "sample.go", Path: "func:helper"}})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range blast.Callers {
		if strings.Contains(c.File, "leak.go") {
			t.Fatalf("symlinked outside .go file included in blast callers: %+v", c)
		}
	}
}

func TestLSPConcurrentCheckFileSingleInitAndMonotonicVersions(t *testing.T) {
	c2sR, c2sW := io.Pipe()
	s2cR, s2cW := io.Pipe()
	var client *LSPClient
	rpc := jsonrpc.NewPipeClient(s2cR, c2sW, jsonrpc.FramingHeader,
		func(method string, params json.RawMessage) { client.HandleNotification(method, params) },
		nil,
	)
	client = NewLSPClientWithRPC(t.TempDir(), rpc)
	client.timeout = 2 * time.Second
	defer client.Close()

	var initCount atomic.Int32
	go func() {
		dec := jsonrpc.NewHeaderTestCodec(c2sR, s2cW)
		for {
			raw, err := dec.Read()
			if err != nil {
				return
			}
			var msg struct {
				ID     *jsonrpc.ID     `json:"id,omitempty"`
				Method string          `json:"method"`
				Params json.RawMessage `json:"params"`
			}
			_ = json.Unmarshal(raw, &msg)
			switch msg.Method {
			case "initialize":
				initCount.Add(1)
				_ = dec.Write(&jsonrpc.Response{JSONRPC: "2.0", ID: msg.ID, Result: json.RawMessage(`{}`)})
			case "textDocument/didOpen", "textDocument/didChange":
				var p struct {
					TextDocument struct {
						URI     string `json:"uri"`
						Version int64  `json:"version"`
					} `json:"textDocument"`
				}
				_ = json.Unmarshal(msg.Params, &p)
				_ = dec.Write(map[string]any{
					"jsonrpc": "2.0", "method": "textDocument/publishDiagnostics",
					"params": map[string]any{"uri": p.TextDocument.URI, "version": p.TextDocument.Version, "diagnostics": []any{}},
				})
			case "shutdown":
				_ = dec.Write(&jsonrpc.Response{JSONRPC: "2.0", ID: msg.ID, Result: json.RawMessage(`null`)})
			}
		}
	}()

	f := filepath.Join(client.root, "c.go")
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			_, state, err := client.CheckFile(context.Background(), f, []byte("package p\n"))
			if err != nil || state != DiagnosticComplete {
				t.Errorf("concurrent CheckFile %d failed: state=%s err=%v", n, state, err)
			}
		}(i)
	}
	wg.Wait()
	client.mu.Lock()
	docVer := client.docVersions[pathToURI(f)]
	client.mu.Unlock()
	if docVer != 8 {
		t.Fatalf("expected 8 monotonic document versions after 8 serialized CheckFile calls, got %d", docVer)
	}
	// Read initCount after server received all 8 + initialize (happens-before via CheckFile responses).
	if got := initCount.Load(); got != 1 {
		t.Fatalf("expected exactly 1 initialize call under concurrent EnsureStarted, got %d", got)
	}
}

func TestSymbolPathMethodVsFunctionDisambiguation(t *testing.T) {
	dir := t.TempDir()
	src := `package p

type Svc struct{}

func (s *Svc) Run() int { return 111 }

func Run() int { return 222 }
`
	if err := os.WriteFile(filepath.Join(dir, "a.go"), []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	// func:Run must resolve top-level func even though method appears earlier.
	res, err := InspectSymbol(dir, "a.go", "func:Run")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(res.Implementation, "222") || strings.Contains(res.Implementation, "111") {
		t.Fatalf("func:Run matched wrong declaration: %s", res.Implementation)
	}
	// Bare "Run" is ambiguous -> fail closed with candidate paths listed.
	if _, err := InspectSymbol(dir, "a.go", "Run"); err == nil || !strings.Contains(err.Error(), "ambiguous") {
		t.Fatalf("bare ambiguous Run should fail closed, got %v", err)
	}
	if _, err := ApplySemanticEdit(context.Background(), dir, nil, SemanticEditRequest{
		File: "a.go", SymbolPath: "Run", Replacement: "func Run() int { return 9 }",
	}); err == nil {
		t.Fatal("ambiguous bare semantic_edit must fail")
	}

	// func:Run replaces ONLY top-level function, method untouched.
	if _, err := ApplySemanticEdit(context.Background(), dir, nil, SemanticEditRequest{
		File: "a.go", SymbolPath: "func:Run", Replacement: "func Run() int { return 333 }",
	}); err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(filepath.Join(dir, "a.go"))
	if !strings.Contains(string(got), "func (s *Svc) Run() int { return 111 }") || !strings.Contains(string(got), "func Run() int { return 333 }") {
		t.Fatalf("method or top-level symbol mismatch after edit:\n%s", got)
	}

	// Exact method path targets the method.
	mres, err := InspectSymbol(dir, "a.go", "func:(*Svc).Run")
	if err != nil || !strings.Contains(mres.Implementation, "111") {
		t.Fatalf("method canonical path failed: %s err=%v", mres.Implementation, err)
	}
	if _, err := ApplySemanticEdit(context.Background(), dir, nil, SemanticEditRequest{
		File: "a.go", SymbolPath: "func:(*Svc).Run", Replacement: "func (s *Svc) Run() int { return 444 }",
	}); err != nil {
		t.Fatalf("method edit failed: %v", err)
	}
	got, _ = os.ReadFile(filepath.Join(dir, "a.go"))
	if !strings.Contains(string(got), "return 444") || !strings.Contains(string(got), "return 333") {
		t.Fatalf("method edit clobbered top-level function:\n%s", got)
	}
}

func TestLSPEnvScrubbedAndCloseBoundedWhenSilent(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", "super-secret-key-123")
	t.Setenv("SPARROW_INTERNAL_FLAG", "1")
	env := lspEnv()
	joined := strings.Join(env, "\n")
	if strings.Contains(joined, "super-secret-key-123") || strings.Contains(joined, "OPENAI_API_KEY=") || strings.Contains(joined, "SPARROW_INTERNAL_FLAG") {
		t.Fatal("lspEnv leaked credential or SPARROW_ variables")
	}
	if !strings.Contains(joined, "PATH=") || !strings.Contains(joined, "HOME=") {
		t.Fatal("lspEnv dropped PATH or HOME needed by gopls")
	}

	// Silent-after-initialize server: Close must still return promptly.
	c2sR, c2sW := io.Pipe()
	s2cR, s2cW := io.Pipe()
	var client *LSPClient
	rpc := jsonrpc.NewPipeClient(s2cR, c2sW, jsonrpc.FramingHeader,
		func(string, json.RawMessage) {},
		nil,
	)
	client = NewLSPClientWithRPC(t.TempDir(), rpc)
	defer c2sR.Close()
	go func() {
		dec := jsonrpc.NewHeaderTestCodec(c2sR, s2cW)
		for {
			raw, err := dec.Read()
			if err != nil {
				return
			}
			var m struct {
				ID     *jsonrpc.ID `json:"id,omitempty"`
				Method string      `json:"method"`
			}
			_ = json.Unmarshal(raw, &m)
			if m.Method == "initialize" {
				_ = dec.Write(&jsonrpc.Response{JSONRPC: "2.0", ID: m.ID, Result: json.RawMessage(`{}`)})
			}
			// Intentionally never answer shutdown or exit.
		}
	}()
	if err := client.EnsureStarted(context.Background()); err != nil {
		t.Fatalf("EnsureStarted: %v", err)
	}
	start := time.Now()
	_ = client.Close()
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("LSPClient.Close hung for %v on unresponsive server", elapsed)
	}
}
