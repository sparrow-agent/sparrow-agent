// This file implements the subprocess JSON-RPC client (US-014/#116). A Client
// launches an external executable, writes requests to its stdin and reads
// newline-delimited JSON-RPC messages from its stdout on a background reader
// goroutine. Requests are correlated to responses by id through a pending-call
// map, so Call is safe for concurrent use: each caller blocks only on its own
// response channel until the reply arrives, the context is cancelled, or the
// child exits.
package jsonrpc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"sync"
	"sync/atomic"
	"time"

	"github.com/sparrow-agent/sparrow-agent/internal/procgroup"
)

// closeGrace bounds how long Close waits for a child to exit on its own after
// stdin is closed, before force-killing it.
const closeGrace = 5 * time.Second

// ErrClosed is returned by Call once the client has been closed or the child
// process has exited.
var ErrClosed = errors.New("jsonrpc: client closed")

// NotificationHandler receives server->client notifications (method, no id).
type NotificationHandler func(method string, params json.RawMessage)

// RequestHandler handles bidirectional server->client requests (method + id).
type RequestHandler func(ctx context.Context, method string, params json.RawMessage) (any, error)

type messageCodec interface {
	read() ([]byte, error)
	write(msg any) error
}

func makeCodec(framing Framing, r io.Reader, w io.Writer) messageCodec {
	if framing == FramingHeader {
		return newHeaderCodec(r, w)
	}
	return newLineCodec(r, w)
}

// Client is a JSON-RPC 2.0 client bound to a subprocess over its stdio (or a
// pipe pair via NewPipeClient in tests). Line framing is the default; LSP uses
// Content-Length header framing and bidirectional notifications/requests.
type Client struct {
	cmd     *exec.Cmd
	stdin   io.WriteCloser
	stdout  io.ReadCloser
	codec   messageCodec
	framing Framing

	onNotify  NotificationHandler
	onRequest RequestHandler

	writeMu sync.Mutex // serializes writes to the child's stdin
	nextID  atomic.Int64

	mu       sync.Mutex          // guards pending and closed
	pending  map[string]chan res // id -> waiter
	closed   bool
	closeErr error

	cleanup sync.Once
	done    chan struct{} // closed when the reader goroutine exits
}

// res carries a decoded response (or a transport-level error) to a waiter.
type res struct {
	resp *Response
	err  error
}

// Config describes the subprocess to launch.
type Config struct {
	// Command is the executable path.
	Command string
	// Args are the process arguments (excluding the command itself).
	Args []string
	// Env is the child's environment (os/exec form: "KEY=value"). When nil the
	// child inherits the parent environment.
	Env []string
	// Dir is the child's working directory; empty means the parent's.
	Dir string
	// Stderr optionally receives the child's stderr (e.g. for logging). When nil
	// the child's stderr is discarded.
	Stderr io.Writer
	// Framing selects newline-delimited (default, MCP/plugins/subagents) or LSP
	// Content-Length header framing.
	Framing Framing
	// OnNotification receives server notifications (e.g. LSP diagnostics).
	OnNotification NotificationHandler
	// OnRequest handles server->client requests; nil answers method-not-found.
	OnRequest RequestHandler
}

// NewClient starts the subprocess and begins reading its stdout. The caller must
// Close the client to terminate the child and release resources.
func NewClient(cfg Config) (*Client, error) {
	if cfg.Command == "" {
		return nil, errors.New("jsonrpc: empty command")
	}
	cmd := exec.Command(cfg.Command, cfg.Args...)
	procgroup.Configure(cmd)
	cmd.Env = cfg.Env
	cmd.Dir = cfg.Dir
	cmd.Stderr = cfg.Stderr

	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("jsonrpc: stdin pipe: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		stdin.Close()
		return nil, fmt.Errorf("jsonrpc: stdout pipe: %w", err)
	}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("jsonrpc: start %q: %w", cfg.Command, err)
	}

	c := &Client{
		cmd:       cmd,
		stdin:     stdin,
		stdout:    stdout,
		codec:     makeCodec(cfg.Framing, stdout, stdin),
		framing:   cfg.Framing,
		onNotify:  cfg.OnNotification,
		onRequest: cfg.OnRequest,
		pending:   make(map[string]chan res),
		done:      make(chan struct{}),
	}
	go c.readLoop()
	return c, nil
}

// NewPipeClient wraps an existing reader/writer pair (e.g. in-process io.Pipe
// tests or an already-spawned peer) with the requested framing and handlers.
// Close closes the pipe ends and waits for the reader goroutine to finish.
func NewPipeClient(r io.ReadCloser, w io.WriteCloser, framing Framing, onNotify NotificationHandler, onReq RequestHandler) *Client {
	c := &Client{
		stdin:     w,
		stdout:    r,
		codec:     makeCodec(framing, r, w),
		framing:   framing,
		onNotify:  onNotify,
		onRequest: onReq,
		pending:   make(map[string]chan res),
		done:      make(chan struct{}),
	}
	go c.readLoop()
	return c
}

// readLoop reads framed messages and dispatches responses by id, server
// notifications to OnNotification and server requests to OnRequest handlers.
// It exits on EOF/codec error and fails all outstanding calls.
func (c *Client) readLoop() {
	defer close(c.done)
	for {
		raw, err := c.codec.read()
		if err != nil {
			c.failAll(fmt.Errorf("jsonrpc: reader stopped: %w", err))
			return
		}
		var env struct {
			ID     *ID             `json:"id,omitempty"`
			Method string          `json:"method,omitempty"`
			Params json.RawMessage `json:"params,omitempty"`
			Result json.RawMessage `json:"result,omitempty"`
			Error  *Error          `json:"error,omitempty"`
		}
		if err := json.Unmarshal(raw, &env); err != nil {
			continue
		}
		if env.Method != "" {
			if env.ID == nil {
				if c.onNotify != nil {
					c.onNotify(env.Method, env.Params)
				}
				continue
			}
			go c.handleServerRequest(*env.ID, env.Method, env.Params)
			continue
		}
		if env.ID == nil {
			continue
		}
		c.deliver(env.ID.String(), res{resp: &Response{
			JSONRPC: Version, ID: env.ID, Result: env.Result, Error: env.Error,
		}})
	}
}

func (c *Client) handleServerRequest(id ID, method string, params json.RawMessage) {
	resp := Response{JSONRPC: Version, ID: &id}
	if c.onRequest == nil {
		resp.Error = &Error{Code: -32601, Message: "method not found: " + method}
	} else {
		result, err := c.onRequest(context.Background(), method, params)
		if err != nil {
			resp.Error = &Error{Code: -32000, Message: err.Error()}
		} else if result != nil {
			if raw, merr := json.Marshal(result); merr == nil {
				resp.Result = raw
			} else {
				resp.Error = &Error{Code: -32603, Message: merr.Error()}
			}
		} else {
			resp.Result = json.RawMessage("null")
		}
	}
	_ = c.write(resp)
}

// deliver hands a response to its waiter (if still registered).
func (c *Client) deliver(id string, r res) {
	c.mu.Lock()
	ch, ok := c.pending[id]
	if ok {
		delete(c.pending, id)
	}
	c.mu.Unlock()
	if ok {
		ch <- r
	}
}

// failAll completes every outstanding call with err and marks the client closed.
func (c *Client) failAll(err error) {
	c.mu.Lock()
	if c.closeErr == nil {
		c.closeErr = err
	}
	c.closed = true
	pending := c.pending
	c.pending = make(map[string]chan res)
	c.mu.Unlock()
	for _, ch := range pending {
		ch <- res{err: err}
	}
}

// Call sends a request and waits for the matching response. It returns the
// decoded Result on success, the server Error as error on an error response, or
// a transport/context error. Call is safe for concurrent use.
func (c *Client) Call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	id := NumID(c.nextID.Add(1))
	req, err := newRequest(&id, method, params)
	if err != nil {
		return nil, err
	}

	ch := make(chan res, 1)
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil, c.closedErr()
	}
	c.pending[id.String()] = ch
	c.mu.Unlock()

	if err := c.write(req); err != nil {
		c.mu.Lock()
		delete(c.pending, id.String())
		c.mu.Unlock()
		return nil, err
	}

	select {
	case <-ctx.Done():
		c.mu.Lock()
		delete(c.pending, id.String())
		c.mu.Unlock()
		if c.framing == FramingHeader {
			_ = c.Notify("$/cancelRequest", map[string]any{"id": id})
		}
		return nil, ctx.Err()
	case r := <-ch:
		if r.err != nil {
			return nil, r.err
		}
		if r.resp.Error != nil {
			return nil, r.resp.Error
		}
		return r.resp.Result, nil
	}
}

// Notify sends a notification (no id, no response expected).
func (c *Client) Notify(method string, params any) error {
	req, err := newRequest(nil, method, params)
	if err != nil {
		return err
	}
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return c.closedErr()
	}
	c.mu.Unlock()
	return c.write(req)
}

// write serializes a message through the framing codec. Writes are serialized
// so concurrent callers don't interleave bytes on stdin.
func (c *Client) write(msg any) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if err := c.codec.write(msg); err != nil {
		return fmt.Errorf("jsonrpc: write: %w", err)
	}
	return nil
}

// closedErr reports why the client is closed, defaulting to ErrClosed.
func (c *Client) closedErr() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closeErr != nil {
		return c.closeErr
	}
	return ErrClosed
}

// Close closes the child's stdin (signalling graceful shutdown), waits briefly
// for the process to exit, and kills it if it does not. It is idempotent.
func (c *Client) Close() error {
	return c.CloseWithGrace(closeGrace)
}

// CloseWithGrace closes the child's stdin, waits up to grace for it to exit
// cleanly, and kills it if it does not. It is idempotent.
func (c *Client) CloseWithGrace(grace time.Duration) error {
	// Reader EOF makes the transport unusable but never owns process cleanup.
	c.cleanup.Do(func() {
		c.failAll(ErrClosed)
		// A writer may already be blocked on a full pipe. Do not wait for it
		// before starting the grace timer.
		closed := make(chan struct{})
		go func() { defer close(closed); _ = c.stdin.Close() }()
		if grace > 0 {
			timer := time.NewTimer(grace)
			defer timer.Stop()
			select {
			case <-c.done:
			case <-timer.C:
			}
		}
		if c.cmd == nil {
			// Pipe-backed test/peer client: closing stdout ends readLoop.
			_ = c.stdout.Close()
			<-c.done
			<-closed
			return
		}
		// Signal the group before reaping the leader so its PID cannot be reused.
		// Descendants may keep stdout open even after the leader has exited.
		_ = procgroup.Kill(c.cmd)
		_ = c.stdout.Close()
		<-c.done
		_ = c.cmd.Wait()
		<-closed
	})
	return nil
}
