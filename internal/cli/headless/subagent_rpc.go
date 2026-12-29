// This file implements the subprocess side of process-isolated sub-agents
// (US-019, #135). Invoked as `sparrow --subagent-rpc`, sparrow speaks JSON-RPC 2.0
// over stdio: for each "subagent/run" request on stdin it runs a child agent
// loop and writes the result (or an error) to stdout, exiting when stdin
// closes. The parent (SubAgentTool in process mode, internal/runtime) drives it
// via internal/jsonrpc.
//
// It reuses internal/jsonrpc's message types (Request/Response/ID/Version) for
// (de)serialization so the wire format matches the client exactly; the agent
// execution itself is runtime.RunSubAgentOnceWithUsage.
package headless

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/sparrow-agent/sparrow-agent/internal/agentcore"
	"github.com/sparrow-agent/sparrow-agent/internal/agenttool"
	"github.com/sparrow-agent/sparrow-agent/internal/cli/run"
	"github.com/sparrow-agent/sparrow-agent/internal/jsonrpc"
	"github.com/sparrow-agent/sparrow-agent/internal/provider"
	"github.com/sparrow-agent/sparrow-agent/internal/runtime"
)

var (
	resolveSubAgentProvider = provider.ResolveProvider
	resolveSubAgentModelID  = provider.ResolvedModelID
)

// RunSubAgentRPC is the `sparrow --subagent-rpc` entry point. It reads
// newline-delimited JSON-RPC requests from in, runs each sub-agent request, and
// writes one response per request to out. It returns 0 (success) when stdin
// closes; a per-request failure is an RPC error response, not a non-zero exit,
// so the parent can distinguish "the child answered with an error" from "the
// child crashed" (the latter is detected by the parent's transport when stdout
// closes without a response).
func RunSubAgentRPC(ctx context.Context, in io.Reader, out, errOut io.Writer) int {
	scanner := bufio.NewScanner(in)
	// A sub-agent prompt can be large; match the jsonrpc client's line cap.
	scanner.Buffer(make([]byte, 0, 64*1024), 16*1024*1024)
	enc := json.NewEncoder(out)
	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		var req jsonrpc.Request
		if err := json.Unmarshal(line, &req); err != nil {
			// A parse error carries no id, so the response id is null. The
			// jsonrpc client drops responses with a null id (it cannot correlate
			// them), so this is only observable on the child's stderr; in
			// practice the parent always sends well-formed requests.
			writeSubAgentError(enc, nil, -32700, "parse error: "+err.Error(), nil)
			continue
		}
		handleSubAgentRequest(ctx, enc, &req)
	}
	// A scanner error (e.g. a request line exceeding the 16 MiB cap) ends the
	// stream abnormally: surface it on stderr and exit non-zero so the parent's
	// transport sees a diagnostic rather than a silent clean exit.
	if err := scanner.Err(); err != nil {
		fmt.Fprintf(errOut, "sparrow: subagent-rpc stdin: %v\n", err)
		return 1
	}
	return 0
}

// handleSubAgentRequest dispatches one JSON-RPC request to the sub-agent runner
// and writes the response. Unknown methods, bad params, provider-resolution
// failures, and failed child runs are all RPC errors so the parent surfaces them
// as tool errors; only a successful run yields a result with the child's text.
func handleSubAgentRequest(ctx context.Context, enc *json.Encoder, req *jsonrpc.Request) {
	if req.Method != runtime.SubAgentRPCMethod {
		writeSubAgentError(enc, req.ID, -32601, "method not found: "+req.Method, nil)
		return
	}
	var params runtime.SubAgentRunParams
	if len(req.Params) > 0 {
		if err := json.Unmarshal(req.Params, &params); err != nil {
			writeSubAgentError(enc, req.ID, -32602, "invalid params: "+err.Error(), nil)
			return
		}
	}
	if params.Prompt == "" || params.Model == "" {
		writeSubAgentError(enc, req.ID, -32602, "invalid params: prompt and model are required", nil)
		return
	}
	cwd := ""
	if params.WorkingDir != "" {
		abs, err := filepath.Abs(params.WorkingDir)
		if err != nil {
			writeSubAgentError(enc, req.ID, -32602, "invalid params: workingDir: "+err.Error(), nil)
			return
		}
		info, err := os.Stat(abs)
		if err != nil {
			writeSubAgentError(enc, req.ID, -32602, "invalid params: workingDir: "+err.Error(), nil)
			return
		}
		if !info.IsDir() {
			writeSubAgentError(enc, req.ID, -32602, fmt.Sprintf("invalid params: workingDir %q is not a directory", params.WorkingDir), nil)
			return
		}
		cwd = filepath.Clean(abs)
	} else {
		cwd, _ = os.Getwd()
	}
	sysPrompt, err := runtime.BuildSubAgentSystemPrompt(params.SystemPrompt, cwd)
	if err != nil {
		writeSubAgentError(enc, req.ID, -32603, "build system prompt: "+err.Error(), nil)
		return
	}
	// Resolve the provider the same way the CLI does, so the subprocess targets
	// the same gateway the parent's NewRunConfig encoded. Credentials come from
	// the inherited environment (the parent's env vars). Bare provider names and
	// "<provider>/<model>" shorthands preserve provider identity before
	// normalizing the wire model id.
	prov, providerName, err := resolveSubAgentProvider(params.Model, params.BaseURL, params.Protocol, "", os.Getenv)
	if err != nil {
		writeSubAgentError(enc, req.ID, -32603, "resolve provider: "+err.Error(), nil)
		return
	}
	model := resolveSubAgentModelID(prov, providerName, params.Model)
	allBuiltin := run.BuiltinTools(cwd, false)
	if jobs := run.BashJobStoreFromTools(allBuiltin); jobs != nil {
		defer jobs.KillAll()
	}
	tools := run.SyncBashBackgroundMode(filterBuiltinTools(allBuiltin, params.Tools))
	reg := run.ToolRegistry(tools)
	creds := provider.NewCredentialStore(nil) // env-resolved
	runCfg := runtime.RunConfig{
		LoopConfig: runtime.LoopConfig{
			Model:     model,
			Provider:  providerName,
			Stream:    provider.StreamFnFromProvider(prov),
			GetAPIKey: creds.GetAPIKey,
		},
		Batch: agenttool.BatchConfig{ToolExecutorConfig: agenttool.ToolExecutorConfig{Registry: reg}},
	}
	// Wire hooks uniformly with every other driver (#425): the child sub-agent runs
	// its own PreToolUse/PostToolUse (and SubagentStop) hooks from the trust-gated hook set
	// rooted at its working directory. It has no backing session, so SessionID is
	// empty (omitted from HookInput). A malformed hook layer disables hooks with a
	// warning rather than failing the child run.
	if set, herr := run.ResolveHookSet(cwd, run.Trusted(cwd)); herr != nil {
		fmt.Fprintf(os.Stderr, "sparrow: hooks disabled: %v\n", herr)
	} else {
		deps := run.HookDeps{
			ProjectDir: cwd, WarnLog: os.Stderr,
			ModelSettings: func() run.HookModelSettings {
				return run.HookModelSettings{
					Model:        model,
					ProviderName: providerName,
					Provider:     prov,
					GetAPIKey:    creds.GetAPIKey,
					ProjectDir:   cwd,
					Tools:        tools,
				}
			},
		}
		run.InstallChildSeams(&runCfg, run.BuildDispatcher(set, deps), deps)
	}
	text, usage, err := runtime.RunSubAgentOnceWithUsage(ctx, sysPrompt, params.Prompt, tools, runCfg)
	if err != nil {
		// A failed child run is an RPC error so the parent's defaultProcessCall
		// returns a Go error and executeProcess marks the tool result IsError,
		// matching goroutine mode's "failed run -> tool error" behavior. Attach
		// any consumed usage in Error.Data so the parent can still record it.
		var data json.RawMessage
		if !usage.IsZero() {
			data, _ = json.Marshal(struct {
				Usage *runtime.SubAgentUsage `json:"usage,omitempty"`
			}{Usage: &usage})
		}
		writeSubAgentError(enc, req.ID, -32000, err.Error(), data)
		return
	}
	result, _ := json.Marshal(runtime.SubAgentRunResult{Text: text, Usage: &usage})
	_ = enc.Encode(jsonrpc.Response{JSONRPC: jsonrpc.Version, ID: req.ID, Result: result})
}

// writeSubAgentError writes a JSON-RPC error response with the given id (which
// may be nil for a parse error on an unidentifiable request), code/message, and
// optional data payload.
func writeSubAgentError(enc *json.Encoder, id *jsonrpc.ID, code int, msg string, data json.RawMessage) {
	_ = enc.Encode(jsonrpc.Response{
		JSONRPC: jsonrpc.Version,
		ID:      id,
		Error:   &jsonrpc.Error{Code: code, Message: msg, Data: data},
	})
}

// filterBuiltinTools returns the subset of tools whose Name is in names. An
// empty names list keeps all tools. It lets a process-isolated sub-agent
// restrict the child to a subset (e.g. a read-only researcher), matching
// goroutine mode's Tools filtering, without serializing in-process tool objects
// across the process boundary.
func filterBuiltinTools(tools []agentcore.AgentTool, names []string) []agentcore.AgentTool {
	if len(names) == 0 {
		return tools
	}
	want := make(map[string]bool, len(names))
	for _, n := range names {
		want[n] = true
	}
	var out []agentcore.AgentTool
	for _, t := range tools {
		if want[t.Name()] {
			out = append(out, t)
		}
	}
	return out
}
