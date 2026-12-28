package semantic

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/sparrow-agent/sparrow-agent/internal/jsonrpc"
	"github.com/sparrow-agent/sparrow-agent/internal/provider"
)

const (
	defaultLSPDebounce = 150 * time.Millisecond
	defaultLSPTimeout  = 1500 * time.Millisecond
)

// LSPStats exposes observability metrics for the single-workspace LSP client
// (never relying on open-document count alone to reason about memory).
type LSPStats struct {
	Running       bool      `json:"running"`
	Command       string    `json:"command"`
	OpenDocuments int       `json:"open_documents"`
	StartedAt     time.Time `json:"started_at,omitempty"`
	Notifications int64     `json:"notifications"`
	LastError     string    `json:"last_error,omitempty"`
}

// LSPClient speaks LSP 3.17 over jsonrpc.FramingHeader to one dedicated
// workspace language server (typically gopls).
type LSPClient struct {
	root     string
	command  string
	args     []string
	debounce time.Duration
	timeout  time.Duration

	startMu     sync.Mutex // serializes EnsureStarted lifecycle with Close
	checkMu     sync.Mutex // serializes CheckFile version increments and wire order
	mu          sync.Mutex
	rpc         *jsonrpc.Client
	initialized bool
	startedAt   time.Time
	lastErr     string
	docVersions map[string]int64
	diagsByURI  map[string][]Diagnostic
	diagVer     map[string]int64
	diagHasVer  map[string]bool
	diagSeq     map[string]int64
	diagCh      map[string]chan struct{}
	notifyCount atomic.Int64
}

// NewGoplsClient builds a lazy LSPClient for root using `gopls` on PATH.
func NewGoplsClient(root string) *LSPClient {
	return &LSPClient{
		root:        root,
		command:     "gopls",
		args:        nil,
		debounce:    defaultLSPDebounce,
		timeout:     defaultLSPTimeout,
		docVersions: map[string]int64{},
		diagsByURI:  map[string][]Diagnostic{},
		diagCh:      map[string]chan struct{}{},
	}
}

// NewLSPClientWithRPC attaches an already-constructed jsonrpc.Client (used by
// tests with an in-process fake LSP server).
func NewLSPClientWithRPC(root string, rpc *jsonrpc.Client) *LSPClient {
	return &LSPClient{
		root:        root,
		command:     "custom",
		debounce:    20 * time.Millisecond,
		timeout:     500 * time.Millisecond,
		rpc:         rpc,
		docVersions: map[string]int64{},
		diagsByURI:  map[string][]Diagnostic{},
		diagCh:      map[string]chan struct{}{},
	}
}

// HandleNotification processes textDocument/publishDiagnostics notifications
// received from the server.
func (c *LSPClient) HandleNotification(method string, params json.RawMessage) {
	c.notifyCount.Add(1)
	if method != "textDocument/publishDiagnostics" {
		return
	}
	var payload struct {
		URI         string `json:"uri"`
		Version     *int64 `json:"version,omitempty"`
		Diagnostics []struct {
			Range struct {
				Start struct {
					Line      int `json:"line"`
					Character int `json:"character"`
				} `json:"start"`
			} `json:"range"`
			Severity int    `json:"severity"`
			Code     any    `json:"code,omitempty"`
			Source   string `json:"source,omitempty"`
			Message  string `json:"message"`
		} `json:"diagnostics"`
	}
	if err := json.Unmarshal(params, &payload); err != nil {
		return
	}

	c.mu.Lock()
	// Guard against out-of-order notifications when the server sends a version.
	if payload.Version != nil {
		if curVer, ok := c.docVersions[payload.URI]; ok && *payload.Version < curVer {
			c.mu.Unlock()
			return
		}
	}
	file := uriToPath(payload.URI)
	var lineTexts []string
	if data, err := os.ReadFile(file); err == nil {
		lineTexts = strings.Split(string(data), "\n")
	}
	diags := make([]Diagnostic, 0, len(payload.Diagnostics))
	for _, d := range payload.Diagnostics {
		sev := "info"
		switch d.Severity {
		case 1:
			sev = "error"
		case 2:
			sev = "warning"
		}
		lineText := ""
		if d.Range.Start.Line >= 0 && d.Range.Start.Line < len(lineTexts) {
			lineText = lineTexts[d.Range.Start.Line]
		}
		code := ""
		if d.Code != nil {
			code = fmt.Sprint(d.Code)
		}
		diags = append(diags, Diagnostic{
			File:     file,
			Line:     d.Range.Start.Line + 1,
			Col:      d.Range.Start.Character + 1,
			Severity: sev,
			Code:     code,
			Message:  d.Message,
			LineText: lineText,
			Source:   d.Source,
		})
	}
	c.diagsByURI[payload.URI] = diags
	if c.diagSeq == nil {
		c.diagSeq = map[string]int64{}
		c.diagVer = map[string]int64{}
		c.diagHasVer = map[string]bool{}
	}
	c.diagSeq[payload.URI]++
	c.diagHasVer[payload.URI] = payload.Version != nil
	if payload.Version != nil {
		c.diagVer[payload.URI] = *payload.Version
	}
	if ch, ok := c.diagCh[payload.URI]; ok {
		// Non-blocking signal on a persistent buffered channel (never close).
		select {
		case ch <- struct{}{}:
		default:
		}
	}
	c.mu.Unlock()
}

// Available reports whether the configured language server binary exists.
func (c *LSPClient) Available() bool {
	if c == nil {
		return false
	}
	c.mu.Lock()
	if c.rpc != nil {
		c.mu.Unlock()
		return true
	}
	cmd := c.command
	c.mu.Unlock()
	_, err := exec.LookPath(cmd)
	return err == nil
}

// EnsureStarted lazily launches and initializes the LSP subprocess.
func (c *LSPClient) EnsureStarted(ctx context.Context) error {
	c.startMu.Lock()
	defer c.startMu.Unlock()
	c.mu.Lock()
	if c.initialized {
		c.mu.Unlock()
		return nil
	}
	rpc := c.rpc
	cmd := c.command
	args := append([]string(nil), c.args...)
	root := c.root
	c.mu.Unlock()

	spawnedHere := rpc == nil
	if rpc == nil {
		if _, err := exec.LookPath(cmd); err != nil {
			c.setErr(err.Error())
			return fmt.Errorf("semantic/lsp: %s not found on PATH: %w", cmd, err)
		}
		var err error
		rpc, err = jsonrpc.NewClient(jsonrpc.Config{
			Command:        cmd,
			Args:           args,
			Dir:            root,
			Env:            lspEnv(),
			Framing:        jsonrpc.FramingHeader,
			OnNotification: c.HandleNotification,
			OnRequest: func(_ context.Context, method string, params json.RawMessage) (any, error) {
				if method == "workspace/configuration" {
					var p struct {
						Items []json.RawMessage `json:"items"`
					}
					_ = json.Unmarshal(params, &p)
					res := make([]map[string]any, len(p.Items))
					for i := range res {
						res[i] = map[string]any{}
					}
					return res, nil
				}
				return nil, nil
			},
		})
		if err != nil {
			c.setErr(err.Error())
			return err
		}
		c.mu.Lock()
		c.rpc = rpc
		c.startedAt = time.Now().UTC()
		c.mu.Unlock()
	}

	rootURI := pathToURI(root)
	cleanupFailedStart := func() {
		if spawnedHere {
			_ = rpc.Close()
			c.mu.Lock()
			if c.rpc == rpc {
				c.rpc = nil
			}
			c.mu.Unlock()
		}
	}
	if _, err := rpc.Call(ctx, "initialize", map[string]any{
		"processId":    os.Getpid(),
		"rootUri":      rootURI,
		"capabilities": map[string]any{},
	}); err != nil {
		c.setErr(err.Error())
		cleanupFailedStart()
		return fmt.Errorf("semantic/lsp initialize: %w", err)
	}
	if err := rpc.Notify("initialized", map[string]any{}); err != nil {
		c.setErr(err.Error())
		cleanupFailedStart()
		return fmt.Errorf("semantic/lsp initialized: %w", err)
	}
	c.mu.Lock()
	c.initialized = true
	c.mu.Unlock()
	return nil
}

// CheckFile sends didOpen/didChange with a monotonically increasing document
// version and waits for publishDiagnostics matching that version (or, when the
// server omits version, a quiet debounce window). Timeout or cancellation
// returns DiagnosticPending, never "0 errors".
func (c *LSPClient) CheckFile(ctx context.Context, absPath string, content []byte) ([]Diagnostic, DiagnosticState, error) {
	// Serialize version assignment and wire send order for concurrent callers.
	c.checkMu.Lock()
	defer c.checkMu.Unlock()
	if err := c.EnsureStarted(ctx); err != nil {
		return nil, DiagnosticUnknown, err
	}
	uri := pathToURI(absPath)

	c.mu.Lock()
	prevVer, opened := c.docVersions[uri]
	ver := prevVer + 1
	c.docVersions[uri] = ver
	if c.diagCh == nil {
		c.diagCh = map[string]chan struct{}{}
	}
	ch := c.diagCh[uri]
	if ch == nil {
		ch = make(chan struct{}, 1)
		c.diagCh[uri] = ch
	}
	startSeq := c.diagSeq[uri]
	rpc := c.rpc
	timeout := c.timeout
	debounce := c.debounce
	c.mu.Unlock()

	var nerr error
	if !opened {
		nerr = rpc.Notify("textDocument/didOpen", map[string]any{
			"textDocument": map[string]any{
				"uri": uri, "languageId": "go", "version": ver, "text": string(content),
			},
		})
	} else {
		nerr = rpc.Notify("textDocument/didChange", map[string]any{
			"textDocument":   map[string]any{"uri": uri, "version": ver},
			"contentChanges": []map[string]any{{"text": string(content)}},
		})
	}
	if nerr != nil {
		return nil, DiagnosticUnknown, nerr
	}

	timer := time.NewTimer(timeout)
	defer timer.Stop()
	var debTimer *time.Timer
	var debC <-chan time.Time
	stopDeb := func() {
		if debTimer != nil {
			if !debTimer.Stop() {
				select {
				case <-debTimer.C:
				default:
				}
			}
			debTimer = nil
			debC = nil
		}
	}
	defer stopDeb()

	for {
		// Fast-path check under lock before blocking.
		c.mu.Lock()
		seq := c.diagSeq[uri]
		ready := false
		if seq > startSeq {
			if c.diagHasVer[uri] {
				ready = c.diagVer[uri] >= ver
			} else if debounce <= 0 {
				ready = true
			}
		}
		diags := append([]Diagnostic(nil), c.diagsByURI[uri]...)
		c.mu.Unlock()
		if ready {
			return diags, DiagnosticComplete, nil
		}

		select {
		case <-ch:
			c.mu.Lock()
			needDebounce := c.diagSeq[uri] > startSeq && !c.diagHasVer[uri] && debounce > 0
			c.mu.Unlock()
			if needDebounce {
				stopDeb()
				debTimer = time.NewTimer(debounce)
				debC = debTimer.C
			}
		case <-debC:
			c.mu.Lock()
			diags := append([]Diagnostic(nil), c.diagsByURI[uri]...)
			c.mu.Unlock()
			return diags, DiagnosticComplete, nil
		case <-timer.C:
			return nil, DiagnosticPending, nil
		case <-ctx.Done():
			return nil, DiagnosticPending, ctx.Err()
		}
	}
}

// Stats returns live observability metrics for the LSP client.
func (c *LSPClient) Stats() LSPStats {
	c.mu.Lock()
	defer c.mu.Unlock()
	return LSPStats{
		Running:       c.rpc != nil && c.initialized,
		Command:       c.command,
		OpenDocuments: len(c.docVersions),
		StartedAt:     c.startedAt,
		Notifications: c.notifyCount.Load(),
		LastError:     c.lastErr,
	}
}

// Close sends shutdown + exit best-effort within a bounded timeout, then always
// closes the transport with a short grace so a wedged pipe write cannot hang
// session shutdown indefinitely.
func (c *LSPClient) Close() error {
	c.startMu.Lock()
	defer c.startMu.Unlock()
	c.mu.Lock()
	rpc := c.rpc
	c.rpc = nil
	c.initialized = false
	c.mu.Unlock()
	if rpc == nil {
		return nil
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
		defer cancel()
		_, _ = rpc.Call(ctx, "shutdown", nil)
		_ = rpc.Notify("exit", nil)
	}()
	select {
	case <-done:
	case <-time.After(1800 * time.Millisecond):
	}
	return rpc.CloseWithGrace(500 * time.Millisecond)
}

func lspEnv() []string {
	// Scrub credential-shaped variables (API keys/tokens) while keeping PATH,
	// HOME, GOPATH and GOCACHE needed by gopls.
	return provider.ScrubEnv(os.Environ(), nil)
}

func (c *LSPClient) setErr(msg string) {
	c.mu.Lock()
	c.lastErr = msg
	c.mu.Unlock()
}

func pathToURI(p string) string {
	abs, err := filepath.Abs(p)
	if err == nil {
		p = abs
	}
	return pathToFileURISlash(filepath.ToSlash(p))
}

// pathToFileURISlash converts a slash-separated path into an RFC 8089 / LSP
// file URI path: Windows drive paths "C:/x" become "file:///C:/x" (never
// host="C:"). Kept OS-agnostic so behavior is unit-testable on any host.
func pathToFileURISlash(slash string) string {
	slash = strings.ReplaceAll(slash, `\`, "/")
	if len(slash) >= 2 && slash[1] == ':' {
		slash = "/" + slash
	}
	u := url.URL{Scheme: "file", Path: slash}
	return u.String()
}

func uriToPath(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "file" {
		return raw
	}
	p := u.Path
	// Strip leading slash of file:///C:/... on drive-letter paths; map host-only
	// file://C:/... forms as well.
	if u.Host != "" && strings.HasSuffix(u.Host, ":") {
		return filepath.FromSlash(u.Host + p)
	}
	if len(p) >= 3 && p[0] == '/' && p[2] == ':' {
		p = p[1:]
	}
	return filepath.FromSlash(p)
}
