package semantic

import (
	"context"
	"encoding/json"

	"github.com/sparrow-agent/sparrow-agent/internal/agentcore"
	"github.com/sparrow-agent/sparrow-agent/internal/agenttool"
)

// Manager owns the optional semantic engine for one workspace: L0 parser
// outline, L1 go/types blast-radius, diagnostic tracker and lazy single-
// workspace gopls LSP client. Root is canonicalized and all inputs are checked
// with the shared agenttool root-boundary policy.
type Manager struct {
	Root    string
	Snap    *agenttool.FileSnapshotRecorder
	Tracker *DiagnosticTracker
	LSP     *LSPClient
}

// NewManager creates a Manager rooted at root with lazy gopls and subscribes to
// session file mutations to mark tracked diagnostics stale.
func NewManager(root string, snap *agenttool.FileSnapshotRecorder) *Manager {
	if resolved, err := agenttool.ResolveWithinRoot(root, ""); err == nil {
		root = resolved
	}
	m := &Manager{
		Root:    root,
		Snap:    snap,
		Tracker: NewDiagnosticTracker(),
		LSP:     NewGoplsClient(root),
	}
	if snap != nil {
		snap.AddChangeListener(func(path string) {
			m.OnPathChanged(path)
		})
	}
	return m
}

// OnPathChanged marks tracked diagnostics stale after a file change.
func (m *Manager) OnPathChanged(path string) {
	if m == nil || m.Tracker == nil || path == "" {
		return
	}
	m.Tracker.RecordEdit(path)
}

// Close shuts down the lazy LSP subprocess if it was started.
func (m *Manager) Close() error {
	if m == nil || m.LSP == nil {
		return nil
	}
	return m.LSP.Close()
}

// ReadOnlyTools returns the three L0/L1 read-only inspection tools.
func (m *Manager) ReadOnlyTools() []agentcore.AgentTool {
	return []agentcore.AgentTool{
		&repoMapTool{mgr: m},
		&symbolInspectTool{mgr: m},
		&blastRadiusTool{mgr: m},
	}
}

// Tools returns the semantic tools registered when [semantic].enabled = true
// (three read-only tools plus version-checked semantic_edit).
func (m *Manager) Tools() []agentcore.AgentTool {
	out := m.ReadOnlyTools()
	out = append(out, &semanticEditTool{mgr: m})
	return out
}

type repoMapTool struct{ mgr *Manager }

func (t *repoMapTool) Name() string           { return "repo_map" }
func (t *repoMapTool) ReadOnlySemantic() bool { return true }
func (t *repoMapTool) Description() string {
	return "Return a token-budgeted Go declaration outline (L0 go/parser) for a directory inside the workspace."
}
func (t *repoMapTool) Schema() json.RawMessage {
	return json.RawMessage(`{
  "type": "object",
  "properties": {
    "dir": {"type": "string", "description": "Directory relative to workspace root (default '.')."},
    "token_budget": {"type": "integer", "description": "Approximate token budget (default 1200)."}
  },
  "additionalProperties": false
}`)
}
func (t *repoMapTool) ExecutionMode() agentcore.ToolExecutionMode {
	return agentcore.ToolExecutionParallel
}
func (t *repoMapTool) Execute(ctx context.Context, id string, args json.RawMessage, onUpdate agentcore.ToolUpdateFunc) (agentcore.AgentToolResult, error) {
	var a struct {
		Dir         string `json:"dir"`
		TokenBudget int    `json:"token_budget"`
	}
	_ = json.Unmarshal(args, &a)
	if a.Dir == "" {
		a.Dir = "."
	}
	out, err := OutlineDir(t.mgr.Root, a.Dir, a.TokenBudget)
	if err != nil {
		return errToolResult("repo_map: " + err.Error()), nil
	}
	return textToolResult(out), nil
}

type symbolInspectTool struct{ mgr *Manager }

func (t *symbolInspectTool) Name() string           { return "symbol_inspect" }
func (t *symbolInspectTool) ReadOnlySemantic() bool { return true }
func (t *symbolInspectTool) Description() string {
	return "Inspect one Go symbol and return its implementation, behavioral constraints from docs, related same-package tests, unverified assumptions, and estimated token cost."
}
func (t *symbolInspectTool) Schema() json.RawMessage {
	return json.RawMessage(`{
  "type": "object",
  "properties": {
    "file": {"type": "string", "description": "Go file path relative to workspace root."},
    "symbol": {"type": "string", "description": "Symbol path (e.g. 'func:Run', 'func:(*Loop).Run', 'type:Config')."}
  },
  "required": ["file", "symbol"],
  "additionalProperties": false
}`)
}
func (t *symbolInspectTool) ExecutionMode() agentcore.ToolExecutionMode {
	return agentcore.ToolExecutionParallel
}
func (t *symbolInspectTool) Execute(ctx context.Context, id string, args json.RawMessage, onUpdate agentcore.ToolUpdateFunc) (agentcore.AgentToolResult, error) {
	var a struct {
		File   string `json:"file"`
		Symbol string `json:"symbol"`
	}
	if err := json.Unmarshal(args, &a); err != nil {
		return errToolResult("symbol_inspect: " + err.Error()), nil
	}
	res, err := InspectSymbol(t.mgr.Root, a.File, a.Symbol)
	if err != nil {
		return errToolResult("symbol_inspect: " + err.Error()), nil
	}
	raw, _ := json.MarshalIndent(res, "", "  ")
	return textToolResult(string(raw)), nil
}

type blastRadiusTool struct{ mgr *Manager }

func (t *blastRadiusTool) Name() string           { return "blast_radius" }
func (t *blastRadiusTool) ReadOnlySemantic() bool { return true }
func (t *blastRadiusTool) Description() string {
	return "Compute L1 (go/types) package-local references and test prioritization for changed Go symbols. Reports confidence and unresolved edges; never use alone to skip tests."
}
func (t *blastRadiusTool) Schema() json.RawMessage {
	return json.RawMessage(`{
  "type": "object",
  "properties": {
    "symbols": {
      "type": "array",
      "items": {
        "type": "object",
        "properties": {
          "file": {"type": "string"},
          "path": {"type": "string"}
        },
        "required": ["file", "path"]
      }
    }
  },
  "required": ["symbols"],
  "additionalProperties": false
}`)
}
func (t *blastRadiusTool) ExecutionMode() agentcore.ToolExecutionMode {
	return agentcore.ToolExecutionParallel
}
func (t *blastRadiusTool) Execute(ctx context.Context, id string, args json.RawMessage, onUpdate agentcore.ToolUpdateFunc) (agentcore.AgentToolResult, error) {
	var a struct {
		Symbols []SymbolRef `json:"symbols"`
	}
	if err := json.Unmarshal(args, &a); err != nil {
		return errToolResult("blast_radius: " + err.Error()), nil
	}
	rep, err := AnalyzeBlastRadius(t.mgr.Root, a.Symbols)
	if err != nil {
		return errToolResult("blast_radius: " + err.Error()), nil
	}
	raw, _ := json.MarshalIndent(rep, "", "  ")
	return textToolResult(string(raw)), nil
}

func textToolResult(s string) agentcore.AgentToolResult {
	return agentcore.AgentToolResult{Content: agentcore.ContentList{agentcore.NewTextContent(s)}}
}

func errToolResult(s string) agentcore.AgentToolResult {
	return agentcore.AgentToolResult{
		Content: agentcore.ContentList{agentcore.NewTextContent(s)},
		IsError: true,
	}
}
