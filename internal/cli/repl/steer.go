package repl

import (
	"context"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"

	"github.com/muesli/cancelreader"
	"github.com/sparrow-agent/sparrow-agent/internal/agentcore"
	"github.com/sparrow-agent/sparrow-agent/internal/cli"
	"github.com/sparrow-agent/sparrow-agent/internal/runtime"
	"github.com/sparrow-agent/sparrow-agent/internal/trust"
)

type pendingInput struct {
	text     string
	remote   bool
	reminder bool
}

// While a run owns the prompt, only /steer is consumed immediately. Preserve
// the origin of queued input, including the remote shell and approval policy.
func (d *replDeps) watchRunInput(parent context.Context, out io.Writer, cfg *runtime.RunConfig, interrupt context.CancelFunc) func() {
	q := &cli.Steering{}
	q.Install(cfg)
	ctx, cancel := context.WithCancel(parent)
	var mu sync.Mutex
	accept := func(text string, remote bool) {
		line := strings.TrimSpace(text)
		if line == "" {
			return
		}
		if remote && d.routeAskRemoteInput(line) {
			return
		}
		if !remote && d.work.Interrupt(line) {
			interrupt()
			return
		}
		if cli.IsSteer(line) {
			fmt.Fprintln(out, q.Submit(line))
			return
		}
		mu.Lock()
		defer mu.Unlock()
		if len(d.pendingInputs) >= 64 {
			fmt.Fprintln(out, "input queue full; prompt not queued")
			return
		}
		d.pendingInputs = append(d.pendingInputs, pendingInput{text: text, remote: remote})
	}
	var remoteDone sync.WaitGroup
	if ch := d.remote.inputChan(); ch != nil {
		remoteDone.Go(func() {
			for {
				select {
				case <-ctx.Done():
					return
				case line, ok := <-ch:
					if !ok {
						return
					}
					accept(line, true)
				}
			}
		})
	}

	// The terminal is in canonical mode between editor calls. Never pre-read
	// scripts, and join the sole reader before lending stdin to a confirmation.
	var inputMu sync.Mutex
	stop := func() {}
	start := func() {
		if d.source == nil || ctx.Err() != nil {
			return
		}
		file, ok := d.source.Reader.(*os.File)
		if !ok {
			return
		}
		info, err := file.Stat()
		if err != nil || info.Mode()&os.ModeCharDevice == 0 {
			return
		}
		reader, err := cancelreader.NewReader(file)
		if err != nil {
			return
		}
		d.source.Reader = reader
		done := make(chan struct{})
		go func() {
			defer close(done)
			for ctx.Err() == nil {
				text, err := d.in.ReadString('\n')
				if text != "" {
					accept(text, false)
				}
				if err != nil {
					return
				}
			}
		}()
		stop = func() {
			reader.Cancel()
			<-done
			reader.Close()
			d.source.Reader = file
			stop = func() {}
		}
	}
	start()
	// readExclusive pauses the steer reader, hands stdin to fn, and resumes
	// steering afterwards. On an interactive terminal it wraps stdin in a
	// fresh cancelreader and forwards ctx cancellation to Cancel() so fn's
	// blocking ReadString is interrupted immediately; fn's signature receives
	// interruptible=true in that mode and must join its reader goroutine before
	// returning. On non-TTY input (pipes/buffers in tests) fn runs synchronously
	// with interruptible=false and must not leave background readers.
	d.setRunInputPause(func(fn func(bool, cancelreader.CancelReader)) {
		inputMu.Lock()
		defer inputMu.Unlock()
		stop()
		defer start()
		if ctx.Err() != nil {
			return
		}
		file, isFile := d.source.Reader.(*os.File)
		if !isFile {
			fn(false, nil)
			return
		}
		info, statErr := file.Stat()
		if statErr != nil || info.Mode()&os.ModeCharDevice == 0 {
			fn(false, nil)
			return
		}
		cr, crErr := cancelreader.NewReader(d.source.Reader)
		if crErr != nil {
			fn(false, nil)
			return
		}
		prev := d.source.Reader
		d.source.Reader = cr
		defer func() {
			d.source.Reader = prev
			_ = cr.Close()
		}()
		// fn must call cr.Cancel() on cancellation and join its reader before
		// returning so the input source is never restored mid-read.
		fn(true, cr)
	})
	if gate := cfg.Batch.BeforeToolCall; gate != nil {
		cfg.Batch.BeforeToolCall = func(c context.Context, call agentcore.AgentToolCall) *agentcore.BeforeToolCallDecision {
			if trust.SideEffectTools[call.Name] && (d.trust == nil || !d.trust.IsTrusted(d.cwd)) {
				if ctx.Err() != nil {
					// The parent turn ended (e.g. a detached worker captured this
					// hook and outlived the turn). The turn's cancelreader may
					// already be closed and the main editor now owns d.in — never
					// read stdin or run stop/start; fail closed instead of racing.
					msg := fmt.Sprintf("tool %q blocked: parent turn ended before interactive confirmation (use --approve, trust the directory, or run worker in foreground)", call.Name)
					return &agentcore.BeforeToolCallDecision{
						Block:   true,
						Content: &agentcore.ContentList{agentcore.NewTextContent(msg)},
					}
				}
				inputMu.Lock()
				defer inputMu.Unlock()
				stop()
				defer start()
			}
			return gate(c, call)
		}
	}
	return func() {
		cancel()
		inputMu.Lock()
		d.setRunInputPause(nil)
		stop()
		inputMu.Unlock()
		remoteDone.Wait()
		if n := q.Close(); n > 0 {
			fmt.Fprintf(out, "discarded %d pending steering messages\n", n)
		}
	}
}
