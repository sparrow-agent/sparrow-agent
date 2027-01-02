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
	"github.com/sparrow-agent/sparrow-agent/internal/agenttool"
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

// replAskUserHandler builds an agenttool.UserInputAskFunc for a REPL turn. It
// reuses the exact pauseFn / cancelreader / askRemote synchronization as
// replAsker so prompts never race with watchRunInput or steer readers.
func replAskUserHandler(
	runCtx context.Context,
	in *bufio.Reader,
	out io.Writer,
	mu *sync.Mutex,
	pauseFn func() func(func(bool, cancelreader.CancelReader)),
	remoteCh chan string,
	remoteActive func() bool,
	setRemoteRoute func(chan string),
) agenttool.UserInputAskFunc {
	return func(callCtx context.Context, req agenttool.UserInputRequest) (agenttool.UserInputResponse, error) {
		ctx := callCtx
		if ctx == nil {
			ctx = context.Background()
		}
		if runCtx != nil {
			var cancel context.CancelFunc
			ctx, cancel = context.WithCancel(ctx)
			stop := context.AfterFunc(runCtx, cancel)
			defer func() { stop(); cancel() }()
		}
		if remoteCh != nil && remoteActive != nil && remoteActive() {
			return askUserRemote(ctx, out, remoteCh, setRemoteRoute, req)
		}
		var pause func(func(bool, cancelreader.CancelReader))
		if pauseFn != nil {
			pause = pauseFn()
		}
		if pause != nil {
			res := agenttool.UserInputResponse{Cancelled: true, Reason: "cancelled"}
			pause(func(interruptible bool, cr cancelreader.CancelReader) {
				res = askUserQuestionsLocal(ctx, in, out, mu, req, interruptible, cr)
			})
			return res, nil
		}
		return askUserQuestionsLocal(ctx, in, out, mu, req, false, nil), nil
	}
}

func writeAskUserQuestion(out io.Writer, idx, total int, q agenttool.UserInputQuestion) {
	if total > 1 {
		fmt.Fprintf(out, "\n[Question %d/%d]\n", idx+1, total)
	}
	fmt.Fprintf(out, "%s\n", q.Question)
	for i, opt := range q.Options {
		line := fmt.Sprintf("  %d. %s", i+1, opt.Label)
		if opt.Description != "" {
			line += " - " + opt.Description
		}
		fmt.Fprintln(out, line)
	}
}

func parseAskUserLine(line string, q agenttool.UserInputQuestion) (ans agenttool.UserInputAnswer, cancelled, invalid bool) {
	trimmed := strings.TrimSpace(line)
	if trimmed == "" || strings.EqualFold(trimmed, "c") {
		return agenttool.UserInputAnswer{}, true, false
	}
	if n, err := strconv.Atoi(trimmed); err == nil && n >= 1 && n <= len(q.Options) {
		return agenttool.UserInputAnswer{ID: q.ID, Selected: q.Options[n-1].Label}, false, false
	}
	if q.AllowOther {
		return agenttool.UserInputAnswer{ID: q.ID, OtherText: trimmed}, false, false
	}
	return agenttool.UserInputAnswer{}, false, true
}

func readOneLine(ctx context.Context, in *bufio.Reader, interruptible bool, cr cancelreader.CancelReader) (line string, eof, canceled bool) {
	if err := ctx.Err(); err != nil {
		return "", false, true
	}
	if !interruptible || cr == nil {
		s, err := in.ReadString('\n')
		if ctx.Err() != nil {
			return "", false, true
		}
		return s, err != nil && s == "", false
	}
	type readResult struct {
		line string
		err  error
	}
	done := make(chan readResult, 1)
	go func() {
		s, err := in.ReadString('\n')
		done <- readResult{line: s, err: err}
	}()
	select {
	case rr := <-done:
		if ctx.Err() != nil {
			return "", false, true
		}
		return rr.line, rr.err != nil && rr.line == "", false
	case <-ctx.Done():
		cr.Cancel()
		<-done
		return "", false, true
	}
}

func askUserQuestionsLocal(ctx context.Context, in *bufio.Reader, out io.Writer, mu *sync.Mutex, req agenttool.UserInputRequest, interruptible bool, cr cancelreader.CancelReader) agenttool.UserInputResponse {
	if mu != nil {
		mu.Lock()
		defer mu.Unlock()
	}
	answers := make([]agenttool.UserInputAnswer, 0, len(req.Questions))
	total := len(req.Questions)
	for i, q := range req.Questions {
		if ctx.Err() != nil {
			return agenttool.UserInputResponse{Cancelled: true, Reason: "cancelled"}
		}
		writeAskUserQuestion(out, i, total, q)
		for {
			if q.AllowOther {
				fmt.Fprintf(out, "Answer with 1-%d, custom text, or 'c'/empty to cancel: ", len(q.Options))
			} else {
				fmt.Fprintf(out, "Answer with 1-%d, or 'c'/empty to cancel: ", len(q.Options))
			}
			line, eof, canceled := readOneLine(ctx, in, interruptible, cr)
			if canceled {
				return agenttool.UserInputResponse{Cancelled: true, Reason: "cancelled"}
			}
			if eof {
				return agenttool.UserInputResponse{Cancelled: true, Reason: "eof"}
			}
			ans, isCancel, invalid := parseAskUserLine(line, q)
			if isCancel {
				return agenttool.UserInputResponse{Cancelled: true, Reason: "user_cancelled"}
			}
			if invalid {
				fmt.Fprintf(out, "Please enter a number between 1 and %d, or 'c'/empty to cancel.\n", len(q.Options))
				continue
			}
			answers = append(answers, ans)
			break
		}
	}
	return agenttool.UserInputResponse{Answers: answers}
}

func askUserRemote(ctx context.Context, out io.Writer, remoteCh chan string, setRemoteRoute func(chan string), req agenttool.UserInputRequest) (agenttool.UserInputResponse, error) {
	if setRemoteRoute != nil {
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
	answers := make([]agenttool.UserInputAnswer, 0, len(req.Questions))
	total := len(req.Questions)
	for i, q := range req.Questions {
		writeAskUserQuestion(out, i, total, q)
		fmt.Fprint(out, "(Answer from the paired browser with 1-N, 'c'/empty to cancel, or press Ctrl+C here)\n")
		for {
			select {
			case <-ctx.Done():
				return agenttool.UserInputResponse{Cancelled: true, Reason: "cancelled"}, ctx.Err()
			case raw := <-remoteCh:
				ans, isCancel, invalid := parseAskUserLine(raw, q)
				if isCancel {
					return agenttool.UserInputResponse{Cancelled: true, Reason: "user_cancelled"}, nil
				}
				if invalid {
					fmt.Fprintf(out, "Please enter a number between 1 and %d, or 'c'/empty to cancel.\n", len(q.Options))
					continue
				}
				answers = append(answers, ans)
				goto nextQuestion
			}
		}
	nextQuestion:
	}
	return agenttool.UserInputResponse{Answers: answers}, nil
}
