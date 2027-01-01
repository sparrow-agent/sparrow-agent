// This file adapts the line-based REPL's terminal into the plugin ui/ask
// handler: the question and its numbered choices print above the prompt, and
// the next line from the shared input reader is the answer. An empty line
// cancels. A numeric answer selects that option; several numbers separated by
// commas select several options for a multiSelect question.
package repl

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"strconv"
	"strings"
	"sync"

	"github.com/muesli/cancelreader"
	"github.com/sparrow-agent/sparrow-agent/internal/plugin"
)

type askRemoteRoute struct {
	mu sync.Mutex
	ch chan string
}

// routeAskRemoteInput delivers a remote input line to the active ui/ask prompt
// only while a question is actually waiting for a reply (ch != nil). Outside
// an active prompt it returns false so /steer and follow-up prompts keep their
// normal handling.
func (d *replDeps) routeAskRemoteInput(line string) bool {
	if d.askRemote == nil {
		return false
	}
	d.askRemote.mu.Lock()
	ch := d.askRemote.ch
	d.askRemote.mu.Unlock()
	if ch == nil {
		return false
	}
	select {
	case ch <- line:
		return true
	default:
		return false
	}
}

func (d *replDeps) setAskRemoteRoute(ch chan string) {
	if d.askRemote == nil {
		d.askRemote = &askRemoteRoute{}
	}
	d.askRemote.mu.Lock()
	d.askRemote.ch = ch
	d.askRemote.mu.Unlock()
}

// replAsker builds a plugin.Asker for a REPL turn. runCtx bounds the question to
// the active turn (the JSON-RPC transport invokes host handlers with
// context.Background()). pauseFn pauses the steer reader while a local prompt
// owns stdin; on a TTY it supplies a fresh cancelreader-backed input and
// cr != nil so askLine can interrupt and join its reader goroutine on cancel.
// For remote-triggered turns (remoteCh != nil), remote answers arriving while a question is open are taken from remoteCh
// (registered via setRemoteRoute only for the duration of that prompt).
func replAsker(
	runCtx context.Context,
	in *bufio.Reader,
	out io.Writer,
	mu *sync.Mutex,
	pauseFn func() func(func(bool, cancelreader.CancelReader)),
	remoteCh chan string,
	remoteActive func() bool,
	setRemoteRoute func(chan string),
) plugin.Asker {
	return func(ctx context.Context, req plugin.AskRequest) (plugin.AskResponse, error) {
		if runCtx != nil {
			var cancel context.CancelFunc
			ctx, cancel = context.WithCancel(ctx)
			stop := context.AfterFunc(runCtx, cancel)
			defer func() { stop(); cancel() }()
		}
		if remoteCh != nil && remoteActive != nil && remoteActive() {
			return askRemote(ctx, out, remoteCh, setRemoteRoute, req)
		}
		var pause func(func(bool, cancelreader.CancelReader))
		if pauseFn != nil {
			pause = pauseFn()
		}
		if pause != nil {
			res := plugin.AskResponse{Cancelled: true}
			pause(func(interruptible bool, cr cancelreader.CancelReader) {
				res, _ = askLine(ctx, in, out, mu, req, interruptible, cr)
			})
			return res, nil
		}
		return askLine(ctx, in, out, mu, req, false, nil)
	}
}

func writeAskPrompt(out io.Writer, req plugin.AskRequest) {
	if req.Header != "" {
		fmt.Fprintf(out, "\n[%s]\n", req.Header)
	}
	fmt.Fprintf(out, "%s\n", req.Question)
	for i, opt := range req.Options {
		line := fmt.Sprintf("  %d. %s", i+1, opt.Label)
		if opt.Description != "" {
			line += " - " + opt.Description
		}
		fmt.Fprintln(out, line)
	}
}

// askRemote answers from the paired browser's input channel. The remote input
// route is registered ONLY while this prompt is waiting and cleared on return,
// so remote /steer or follow-up prompts outside an active question never enter
// this channel. It never touches local stdin.
func askRemote(ctx context.Context, out io.Writer, remoteCh chan string, setRemoteRoute func(chan string), req plugin.AskRequest) (plugin.AskResponse, error) {
	if setRemoteRoute != nil {
		// Drop anything stale before opening the route.
		for {
			select {
			case <-remoteCh:
			default:
				goto drained
			}
		}
	drained:
		setRemoteRoute(remoteCh)
		defer setRemoteRoute(nil)
	}
	writeAskPrompt(out, req)
	fmt.Fprint(out, "(Answer from the paired browser, or press Ctrl+C here to cancel)\n")
	select {
	case <-ctx.Done():
		return plugin.AskResponse{Cancelled: true}, nil
	case answer := <-remoteCh:
		answer = strings.TrimSpace(answer)
		if answer == "" {
			return plugin.AskResponse{Cancelled: true}, nil
		}
		return plugin.AskResponse{Answer: resolveAskAnswer(answer, req.Options)}, nil
	}
}

// askLine reads one answer from in.
//   - interruptible=false (non-TTY stdin such as pipes/tests): reads synchronously
//     so no background goroutine ever outlives the read.
//   - interruptible=true (cr is a fresh cancelreader wrapping stdin used solely
//     by this paused prompt): reads on a goroutine and joins it before returning.
//     On ctx cancellation it calls cr.Cancel() to interrupt the blocking read
//     and waits for the reader to exit before releasing locks or letting pause
//     restore the previous input source — no lingering reader, no deadlock.
func askLine(ctx context.Context, in *bufio.Reader, out io.Writer, mu *sync.Mutex, req plugin.AskRequest, interruptible bool, cr cancelreader.CancelReader) (plugin.AskResponse, error) {
	if mu != nil {
		mu.Lock()
		defer mu.Unlock()
	}
	if err := ctx.Err(); err != nil {
		return plugin.AskResponse{Cancelled: true}, nil
	}
	writeAskPrompt(out, req)
	if req.MultiSelect {
		fmt.Fprint(out, "Answer with numbers or text, comma-separated (empty to cancel): ")
	} else {
		fmt.Fprint(out, "Answer with a number or text (empty to cancel): ")
	}
	if !interruptible || cr == nil {
		line, _ := in.ReadString('\n')
		if err := ctx.Err(); err != nil {
			return plugin.AskResponse{Cancelled: true}, nil
		}
		return formatAskAnswer(line, req.Options), nil
	}

	type readResult struct{ line string }
	done := make(chan readResult, 1)
	go func() {
		line, _ := in.ReadString('\n')
		done <- readResult{line: line}
	}()
	select {
	case rr := <-done:
		if ctx.Err() != nil {
			return plugin.AskResponse{Cancelled: true}, nil
		}
		return formatAskAnswer(rr.line, req.Options), nil
	case <-ctx.Done():
		cr.Cancel()
		// Join the reader goroutine before releasing locks/restoring input.
		<-done
		return plugin.AskResponse{Cancelled: true}, nil
	}
}

func formatAskAnswer(line string, options []plugin.AskOption) plugin.AskResponse {
	answer := strings.TrimSpace(line)
	if answer == "" {
		return plugin.AskResponse{Cancelled: true}
	}
	return plugin.AskResponse{Answer: resolveAskAnswer(answer, options)}
}

// resolveAskAnswer maps comma-separated option numbers to their labels; any
// other text (or a single out-of-range number) is returned unchanged.
func resolveAskAnswer(answer string, options []plugin.AskOption) string {
	if len(options) == 0 {
		return answer
	}
	parts := strings.Split(answer, ",")
	labels := make([]string, 0, len(parts))
	for _, part := range parts {
		n, err := strconv.Atoi(strings.TrimSpace(part))
		if err != nil || n < 1 || n > len(options) {
			return answer
		}
		labels = append(labels, options[n-1].Label)
	}
	return strings.Join(labels, ", ")
}
