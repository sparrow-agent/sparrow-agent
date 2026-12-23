package headless

// Tests for the sub-agent RPC subprocess mode (US-019, #135): the pure
// filterBuiltinTools helper and the RunSubAgentRPC validation branches
// (method-not-found, invalid params, parse error) that return RPC errors before
// any provider is resolved. The happy-path transport is covered in
// internal/runtime via a compiled helper binary; RunSubAgentOnce (the agent
// core) is covered there with a faux provider.

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sparrow-agent/sparrow-agent/internal/agentcore"
	"github.com/sparrow-agent/sparrow-agent/internal/cli/run"
	"github.com/sparrow-agent/sparrow-agent/internal/jsonrpc"
	"github.com/sparrow-agent/sparrow-agent/internal/provider"
	"github.com/sparrow-agent/sparrow-agent/internal/runtime"
)

// TestFilterBuiltinTools verifies the subprocess tool filter: an empty name
// list keeps all builtins, a subset keeps only the named tools, and unknown
// names are silently ignored.
func TestFilterBuiltinTools(t *testing.T) {
	all := run.BuiltinTools(t.TempDir(), false)
	if len(all) == 0 {
		t.Fatal("BuiltinTools returned no tools")
	}
	namesOf := func(ts []agentcore.AgentTool) []string {
		out := make([]string, len(ts))
		for i, tl := range ts {
			out[i] = tl.Name()
		}
		return out
	}

	if got := filterBuiltinTools(all, nil); len(got) != len(all) {
		t.Errorf("nil names kept %d, want all %d", len(got), len(all))
	}
	if got := filterBuiltinTools(all, []string{}); len(got) != len(all) {
		t.Errorf("empty names kept %d, want all %d", len(got), len(all))
	}

	got := filterBuiltinTools(all, []string{"read", "grep"})
	if len(got) != 2 {
		t.Fatalf("subset kept %d, want 2: %v", len(got), namesOf(got))
	}
	gotNames := namesOf(got)
	if gotNames[0] != "read" || gotNames[1] != "grep" {
		t.Errorf("subset names = %v, want [read grep]", gotNames)
	}

	// Unknown names are ignored, known ones kept.
	got = filterBuiltinTools(all, []string{"read", "does-not-exist"})
	if len(got) != 1 || got[0].Name() != "read" {
		t.Errorf("unknown-name filter kept %v, want [read]", namesOf(got))
	}
}

// TestRunSubAgentRPCValidation verifies the subprocess returns JSON-RPC errors
// for malformed requests without reaching provider resolution: a parse error,
// an unknown method, and missing prompt/model params. These branches are the
// server's contract for bad input and need not involve a provider.
func TestRunSubAgentRPCValidation(t *testing.T) {
	cases := []struct {
		name     string
		line     string
		wantCode int
		wantMsg  string
	}{
		{"parse error", "not-json", -32700, "parse error"},
		{"method not found", `{"jsonrpc":"2.0","id":1,"method":"other","params":{}}`, -32601, "method not found"},
		{"missing prompt", `{"jsonrpc":"2.0","id":2,"method":"` + runtime.SubAgentRPCMethod + `","params":{"model":"x"}}`, -32602, "prompt and model are required"},
		{"missing model", `{"jsonrpc":"2.0","id":3,"method":"` + runtime.SubAgentRPCMethod + `","params":{"prompt":"x"}}`, -32602, "prompt and model are required"},
		{"nonexistent workingDir", `{"jsonrpc":"2.0","id":4,"method":"` + runtime.SubAgentRPCMethod + `","params":{"prompt":"x","model":"m","workingDir":"` + filepath.ToSlash(filepath.Join(t.TempDir(), "missing")) + `"}}`, -32602, "workingDir"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var out, errOut bytes.Buffer
			code := RunSubAgentRPC(context.Background(), strings.NewReader(c.line+"\n"), &out, &errOut)
			if code != 0 {
				t.Errorf("exit code = %d, want 0 (validation errors are RPC responses, not non-zero exits)", code)
			}
			line, _ := out.ReadString('\n')
			if line == "" {
				t.Fatal("no response written")
			}
			var resp jsonrpc.Response
			if err := json.Unmarshal([]byte(line), &resp); err != nil {
				t.Fatalf("unmarshal response %q: %v", line, err)
			}
			if resp.Error == nil {
				t.Fatalf("response has no error: %s", line)
			}
			if resp.Error.Code != c.wantCode {
				t.Errorf("error code = %d, want %d (msg=%q)", resp.Error.Code, c.wantCode, resp.Error.Message)
			}
			if !strings.Contains(resp.Error.Message, c.wantMsg) {
				t.Errorf("error msg = %q, want it to contain %q", resp.Error.Message, c.wantMsg)
			}
		})
	}
}

// TestRunSubAgentRPCScannerError verifies a stdin read error (a line exceeding
// the scanner cap) is surfaced on stderr and yields a non-zero exit, rather
// than a silent clean exit.
func TestRunSubAgentRPCScannerError(t *testing.T) {
	// A line longer than the 16 MiB scanner cap triggers a scanner error.
	huge := strings.Repeat("a", 17*1024*1024)
	var out, errOut bytes.Buffer
	code := RunSubAgentRPC(context.Background(), strings.NewReader(huge), &out, &errOut)
	if code == 0 {
		t.Error("exit code = 0 on scanner error, want non-zero")
	}
	if !strings.Contains(errOut.String(), "subagent-rpc stdin") {
		t.Errorf("stderr = %q, want it to mention 'subagent-rpc stdin'", errOut.String())
	}
}

type fakeRPCProvider struct {
	name      string
	requests  []provider.CompletionRequest
	turnIndex int
	turns     func(idx int, req provider.CompletionRequest) agentcore.AssistantMessage
}

func (p *fakeRPCProvider) Name() string             { return p.name }
func (p *fakeRPCProvider) Models() []provider.Model { return nil }
func (p *fakeRPCProvider) StreamCompletion(ctx context.Context, req provider.CompletionRequest) (*provider.AssistantMessageEventStream, error) {
	idx := p.turnIndex
	p.turnIndex++
	p.requests = append(p.requests, req)
	msg := p.turns(idx, req)
	s := provider.NewAssistantMessageEventStream(0)
	go func() {
		_ = s.Emit(ctx, provider.StreamDoneEvent{Message: msg})
		s.Close()
	}()
	return s, nil
}

func TestRunSubAgentRPCWorkingDirAndUsage(t *testing.T) {
	t.Setenv("SPARROW_HOME", t.TempDir())
	projDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(projDir, "AGENTS.md"), []byte("rpc-project-rule"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(projDir, "hello.txt"), []byte("from-proj-dir"), 0o644); err != nil {
		t.Fatal(err)
	}

	// File path (not a dir) as workingDir returns -32602.
	notDir := filepath.Join(projDir, "hello.txt")
	reqBad, _ := json.Marshal(jsonrpc.Request{
		JSONRPC: jsonrpc.Version,
		ID:      idPtr(10),
		Method:  runtime.SubAgentRPCMethod,
		Params:  mustMarshal(runtime.SubAgentRunParams{Prompt: "hi", Model: "m", WorkingDir: notDir}),
	})
	var badOut, badErr bytes.Buffer
	_ = RunSubAgentRPC(context.Background(), bytes.NewReader(append(reqBad, '\n')), &badOut, &badErr)
	var badResp jsonrpc.Response
	if err := json.Unmarshal(badOut.Bytes(), &badResp); err != nil {
		t.Fatalf("decode badResp: %v", err)
	}
	if badResp.Error == nil || badResp.Error.Code != -32602 {
		t.Fatalf("expected -32602 for file workingDir, got %+v", badResp.Error)
	}

	// Valid workingDir anchors BuiltinTools root, SystemPrompt, and returns aggregated Usage.
	var readResult string
	fp := &fakeRPCProvider{
		name: "fake-rpc",
		turns: func(idx int, req provider.CompletionRequest) agentcore.AssistantMessage {
			if idx == 0 {
				return agentcore.AssistantMessage{
					RoleField:  agentcore.RoleAssistant,
					StopReason: agentcore.StopReasonToolUse,
					Content:    agentcore.ContentList{agentcore.NewToolCallContent("c1", "read", json.RawMessage(`{"path":"hello.txt"}`))},
					Usage:      &agentcore.Usage{InputTokens: 20, OutputTokens: 5, CacheReadTokens: 4, CacheWriteTokens: 2, EstimatedCostUSD: 0.01},
				}
			}
			for _, m := range req.Context.Messages {
				if tr, ok := m.(agentcore.ToolResultMessage); ok {
					readResult = agentcore.ContentToText(tr.Content)
				}
			}
			return agentcore.AssistantMessage{
				RoleField:  agentcore.RoleAssistant,
				StopReason: agentcore.StopReasonEndTurn,
				Content:    agentcore.ContentList{agentcore.NewTextContent("rpc complete")},
				Usage:      &agentcore.Usage{InputTokens: 30, OutputTokens: 10, CacheReadTokens: 6, CacheWriteTokens: 3, EstimatedCostUSD: 0.02},
			}
		},
	}

	oldResolve := resolveSubAgentProvider
	oldModelID := resolveSubAgentModelID
	resolveSubAgentProvider = func(string, string, string, string, func(string) string) (provider.Provider, string, error) {
		return fp, "fake-rpc", nil
	}
	resolveSubAgentModelID = func(_ provider.Provider, _, m string) string { return m }
	t.Cleanup(func() {
		resolveSubAgentProvider = oldResolve
		resolveSubAgentModelID = oldModelID
	})

	reqOK, _ := json.Marshal(jsonrpc.Request{
		JSONRPC: jsonrpc.Version,
		ID:      idPtr(11),
		Method:  runtime.SubAgentRPCMethod,
		Params: mustMarshal(runtime.SubAgentRunParams{
			Prompt:       "read hello",
			SystemPrompt: "rpc child",
			Model:        "fake-m",
			Tools:        []string{"read"},
			WorkingDir:   projDir,
		}),
	})
	var okOut, okErr bytes.Buffer
	if code := RunSubAgentRPC(context.Background(), bytes.NewReader(append(reqOK, '\n')), &okOut, &okErr); code != 0 {
		t.Fatalf("exit code = %d, stderr = %s", code, okErr.String())
	}
	var resp jsonrpc.Response
	if err := json.Unmarshal(okOut.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal okResp: %v (%s)", err, okOut.String())
	}
	if resp.Error != nil {
		t.Fatalf("unexpected RPC error: %+v", resp.Error)
	}
	var res runtime.SubAgentRunResult
	if err := json.Unmarshal(resp.Result, &res); err != nil {
		t.Fatalf("unmarshal result: %v", err)
	}
	if res.Text != "rpc complete" {
		t.Fatalf("Text = %q, want 'rpc complete'", res.Text)
	}
	if res.Usage == nil || res.Usage.InputTokens != 50 || res.Usage.OutputTokens != 15 || res.Usage.CacheReadTokens != 10 || res.Usage.CacheWriteTokens != 5 || res.Usage.Turns != 2 {
		t.Fatalf("Usage = %+v, want in=50 out=15 cr=10 cw=5 turns=2", res.Usage)
	}
	if !strings.Contains(readResult, "from-proj-dir") {
		t.Fatalf("child read tool did not read from WorkingDir: %q", readResult)
	}
	sysPrompt := fp.requests[0].Context.SystemPrompt
	if !strings.Contains(sysPrompt, "Working directory: "+filepath.Clean(projDir)) || !strings.Contains(sysPrompt, "rpc-project-rule") {
		t.Fatalf("child SystemPrompt missing WorkingDir or AGENTS.md: %q", sysPrompt)
	}

	// Failed run after consuming tokens returns Error.Data containing usage.
	fpErr := &fakeRPCProvider{
		name: "fake-rpc",
		turns: func(_ int, _ provider.CompletionRequest) agentcore.AssistantMessage {
			return agentcore.AssistantMessage{
				RoleField:    agentcore.RoleAssistant,
				StopReason:   agentcore.StopReasonError,
				ErrorMessage: "upstream boom",
				Usage:        &agentcore.Usage{InputTokens: 17, OutputTokens: 8},
			}
		},
	}
	resolveSubAgentProvider = func(string, string, string, string, func(string) string) (provider.Provider, string, error) {
		return fpErr, "fake-rpc", nil
	}
	reqFail, _ := json.Marshal(jsonrpc.Request{
		JSONRPC: jsonrpc.Version,
		ID:      idPtr(12),
		Method:  runtime.SubAgentRPCMethod,
		Params:  mustMarshal(runtime.SubAgentRunParams{Prompt: "fail", Model: "fake-m", WorkingDir: projDir}),
	})
	var failOut, failErr bytes.Buffer
	_ = RunSubAgentRPC(context.Background(), bytes.NewReader(append(reqFail, '\n')), &failOut, &failErr)
	var fResp jsonrpc.Response
	if err := json.Unmarshal(failOut.Bytes(), &fResp); err != nil {
		t.Fatalf("unmarshal failResp: %v", err)
	}
	if fResp.Error == nil || fResp.Error.Code != -32000 || len(fResp.Error.Data) == 0 {
		t.Fatalf("expected -32000 with Error.Data usage, got %+v", fResp.Error)
	}
	var payload struct {
		Usage *runtime.SubAgentUsage `json:"usage"`
	}
	if err := json.Unmarshal(fResp.Error.Data, &payload); err != nil || payload.Usage == nil {
		t.Fatalf("Error.Data = %s (err=%v)", string(fResp.Error.Data), err)
	}
	if payload.Usage.InputTokens != 17 || payload.Usage.OutputTokens != 8 || payload.Usage.Turns != 1 {
		t.Fatalf("Error.Data usage = %+v, want in=17 out=8 turns=1", payload.Usage)
	}
}

func idPtr(n int64) *jsonrpc.ID {
	id := jsonrpc.NumID(n)
	return &id
}

func mustMarshal(v any) json.RawMessage {
	b, _ := json.Marshal(v)
	return b
}
