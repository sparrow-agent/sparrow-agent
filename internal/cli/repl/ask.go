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

// runCtx bounds the question to the active REPL turn (the JSON-RPC transport
// invokes host handlers with context.Background(), so the turn's cancellation
// must be captured here rather than taken from the request context).
func replAsker(runCtx context.Context, in *bufio.Reader, out io.Writer, mu *sync.Mutex, pauseFn func() func(func())) plugin.Asker {
	return func(ctx context.Context, req plugin.AskRequest) (plugin.AskResponse, error) {
		if runCtx != nil && ctx != runCtx {
			var cancel context.CancelFunc
			ctx, cancel = context.WithCancel(ctx)
			stop := context.AfterFunc(runCtx, cancel)
			defer func() { stop(); cancel() }()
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

func askLine(ctx context.Context, in *bufio.Reader, out io.Writer, mu *sync.Mutex, req plugin.AskRequest) (plugin.AskResponse, error) {
	if mu != nil {
		mu.Lock()
		defer mu.Unlock()
	}
	if err := ctx.Err(); err != nil {
		return plugin.AskResponse{Cancelled: true}, nil
	}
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
	if req.MultiSelect {
		fmt.Fprint(out, "Answer with numbers or text, comma-separated (empty to cancel): ")
	} else {
		fmt.Fprint(out, "Answer with a number or text (empty to cancel): ")
	}
	type readResult struct {
		line string
	}
	ch := make(chan readResult, 1)
	go func() {
		line, _ := in.ReadString('\n')
		ch <- readResult{line: line}
	}()
	select {
	case <-ctx.Done():
		return plugin.AskResponse{Cancelled: true}, nil
	case rr := <-ch:
		answer := strings.TrimSpace(rr.line)
		if answer == "" {
			return plugin.AskResponse{Cancelled: true}, nil
		}
		return plugin.AskResponse{Answer: resolveAskAnswer(answer, req.Options)}, nil
	}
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
