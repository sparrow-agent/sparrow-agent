package semantic

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"

	"github.com/sparrow-agent/sparrow-agent/internal/agentcore"
)

type semanticEditTool struct{ mgr *Manager }

func (t *semanticEditTool) Name() string { return "semantic_edit" }
func (t *semanticEditTool) Description() string {
	return "Replace one Go top-level declaration by symbol path (syntax-checked before write, root-bounded, version-checked via A3 snapshots). Never runs in read-only plan mode."
}
func (t *semanticEditTool) Schema() json.RawMessage {
	return json.RawMessage(`{
  "type": "object",
  "properties": {
    "file": {"type": "string", "description": "Go file path relative to workspace root."},
    "symbol_path": {"type": "string", "description": "Symbol path (e.g. 'func:Add', 'func:(*Svc).Run', 'type:Config')."},
    "replacement": {"type": "string", "description": "Full replacement declaration source."},
    "expected_digest": {"type": "string", "description": "Optional expected SHA-256 digest of the file before editing (without sha256: prefix)."}
  },
  "required": ["file", "symbol_path", "replacement"],
  "additionalProperties": false
}`)
}
func (t *semanticEditTool) ExecutionMode() agentcore.ToolExecutionMode {
	return agentcore.ToolExecutionSequential
}
func (t *semanticEditTool) Execute(ctx context.Context, id string, args json.RawMessage, onUpdate agentcore.ToolUpdateFunc) (agentcore.AgentToolResult, error) {
	var a struct {
		File           string `json:"file"`
		SymbolPath     string `json:"symbol_path"`
		Replacement    string `json:"replacement"`
		ExpectedDigest string `json:"expected_digest"`
	}
	if err := json.Unmarshal(args, &a); err != nil {
		return errToolResult("semantic_edit: " + err.Error()), nil
	}
	res, err := ApplySemanticEdit(ctx, t.mgr.Root, t.mgr.Snap, SemanticEditRequest{
		File:           a.File,
		SymbolPath:     a.SymbolPath,
		Replacement:    a.Replacement,
		ExpectedDigest: a.ExpectedDigest,
	})
	if err != nil {
		return errToolResult("semantic_edit: " + err.Error()), nil
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Updated %s (%s)\n", a.File, a.SymbolPath)
	if t.mgr.LSP == nil || !t.mgr.LSP.Available() {
		b.WriteString("[diagnostics: unknown (gopls unavailable; syntax checked via parser only)]\n")
		return textToolResult(b.String()), nil
	}
	full := res.Path
	if content, rerr := os.ReadFile(full); rerr == nil {
		diags, state, derr := t.mgr.LSP.CheckFile(ctx, full, content)
		switch state {
		case DiagnosticComplete:
			fmt.Fprintf(&b, "[diagnostics: complete, %d item(s)]\n", len(diags))
			count := 0
			for _, d := range diags {
				if d.Severity == "error" {
					count++
					if count <= 30 {
						fmt.Fprintf(&b, "- %s:%d:%d [%s]: %s\n", d.File, d.Line, d.Col, d.Severity, d.Message)
					}
				}
			}
			if count > 30 {
				fmt.Fprintf(&b, "... (%d more errors)\n", count-30)
			}
		case DiagnosticPending:
			b.WriteString("[diagnostics: pending (language server did not confirm this version before timeout; not verified clean)]\n")
		default:
			fmt.Fprintf(&b, "[diagnostics: %s (not complete%s)]\n", state, errSuffix(derr))
		}
	} else {
		b.WriteString("[diagnostics: unknown (could not re-read edited file)]\n")
	}
	return textToolResult(b.String()), nil
}

func errSuffix(err error) string {
	if err == nil {
		return ""
	}
	return ": " + err.Error()
}
