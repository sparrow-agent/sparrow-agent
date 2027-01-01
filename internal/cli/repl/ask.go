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

	"github.com/sparrow-agent/sparrow-agent/internal/plugin"
)

type askRemoteRoute struct {
	mu sync.Mutex
	ch chan string
}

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
// owns stdin so bufio.Reader is only ever read by one goroutine. Remote answers
// arriving while remoteActive() reports a paired browser are taken from the
// steer input path (registered as remoteCh) instead of local stdin.
func replAsker(
	runCtx context.Context,
	in *bufio.Reader,
	out io.Writer,
	mu *sync.Mutex,
	pauseFn func() func(func()),
	remoteCh chan string,
	remoteActive func() bool,
) plugin.Asker {
	return func(ctx context.Context, req plugin.AskRequest) (plugin.AskResponse, error) {
		if runCtx != nil {
			var cancel context.CancelFunc
			ctx, cancel = context.WithCancel(ctx)
			stop := context.AfterFunc(runCtx, cancel)
			defer func() { stop(); cancel() }()
		}
		if remoteCh != nil && remoteActive != nil && remoteActive() {
			return askRemote(ctx, out, remoteCh, req)
		}
		var pause func(func())
		if pauseFn != nil {
			pause = pauseFn()
		}
		if pause != nil {
			res := plugin.AskResponse{Cancelled: true}
			pause(func() { res, _ = askLine(ctx, in, out, mu, req) })
			return res, nil
		}
		return askLine(ctx, in, out, mu, req)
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

// askRemote answers from the paired browser's input channel. It never spawns a
// goroutine reading local stdin, so cancellation leaves no lingering reader.
func askRemote(ctx context.Context, out io.Writer, remoteCh <-chan string, req plugin.AskRequest) (plugin.AskResponse, error) {
	writeAskPrompt(out, req)
	fmt.Fprint(out, "(Answer from the paired browser, or press Esc/Ctrl+C here to cancel)\n")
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

// askLine reads one answer synchronously from in. It is only called while the
// caller holds exclusive ownership of in (the steer reader is paused via
// pause), mirroring trust.ConfirmToolCall's synchronous stdin read so no
// background goroutine can outlive cancellation and race the next REPL read.
func askLine(ctx context.Context, in *bufio.Reader, out io.Writer, mu *sync.Mutex, req plugin.AskRequest) (plugin.AskResponse, error) {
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
	line, _ := in.ReadString('\n')
	if err := ctx.Err(); err != nil {
		return plugin.AskResponse{Cancelled: true}, nil
	}
	answer := strings.TrimSpace(line)
	if answer == "" {
		return plugin.AskResponse{Cancelled: true}, nil
	}
	return plugin.AskResponse{Answer: resolveAskAnswer(answer, req.Options)}, nil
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
