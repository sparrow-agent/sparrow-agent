package semantic

import (
	"context"
	"encoding/json"
	"io"
	"path/filepath"
	"testing"
	"time"

	"github.com/sparrow-agent/sparrow-agent/internal/jsonrpc"
)

func TestLSPStaleVersionDiagnosticNeverReportedComplete(t *testing.T) {
	c2sR, c2sW := io.Pipe()
	s2cR, s2cW := io.Pipe()

	var client *LSPClient
	rpc := jsonrpc.NewPipeClient(s2cR, c2sW, jsonrpc.FramingHeader,
		func(method string, params json.RawMessage) { client.HandleNotification(method, params) },
		nil,
	)
	client = NewLSPClientWithRPC(t.TempDir(), rpc)
	client.timeout = 120 * time.Millisecond
	client.debounce = 0
	defer client.Close()

	// Fake LSP: on didOpen sends version 1 diagnostics with 0 items. On didChange
	// (version 2) sends ONLY a stale version=1 notification with 0 items and
	// never a version=2 notification. Must NOT be treated as complete for v2.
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
				_ = dec.Write(&jsonrpc.Response{JSONRPC: "2.0", ID: msg.ID, Result: json.RawMessage(`{}`)})
			case "textDocument/didOpen":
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
			case "textDocument/didChange":
				var p struct {
					TextDocument struct {
						URI string `json:"uri"`
					} `json:"textDocument"`
				}
				_ = json.Unmarshal(msg.Params, &p)
				_ = dec.Write(map[string]any{
					"jsonrpc": "2.0", "method": "textDocument/publishDiagnostics",
					"params": map[string]any{"uri": p.TextDocument.URI, "version": 1, "diagnostics": []any{}},
				})
			case "shutdown":
				_ = dec.Write(&jsonrpc.Response{JSONRPC: "2.0", ID: msg.ID, Result: json.RawMessage(`null`)})
			}
		}
	}()

	f := filepath.Join(client.root, "a.go")
	if _, state, err := client.CheckFile(context.Background(), f, []byte("package p\n")); err != nil || state != DiagnosticComplete {
		t.Fatalf("initial didOpen should complete: state=%s err=%v", state, err)
	}
	_, state2, err := client.CheckFile(context.Background(), f, []byte("package p\nvar x = 1\n"))
	if state2 != DiagnosticPending {
		t.Fatalf("stale version=1 diagnostics for version=2 must NOT be complete: state=%s err=%v", state2, err)
	}
}
