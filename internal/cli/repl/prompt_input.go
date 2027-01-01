package repl

import (
	"errors"
	"io"
	"time"

	"github.com/muesli/cancelreader"
)

// Keep one bufio.Reader for the whole session, including first-run trust,
// confirmations and /btw. Only switch its source while the editor owns stdin.
type promptSource struct{ io.Reader }
type promptResult struct {
	raw string
	err error
}

func (e *replLineEditor) nextPrompt(prompt string, source *promptSource, remote <-chan string) (string, bool, error) {
	raw, fromRemote, _, err := e.nextPromptRemind(prompt, source, remote, nil)
	return raw, fromRemote, err
}

// nextPromptRemind behaves like nextPrompt and additionally listens on remind
// (the next reminder timer channel). On a timer fire it returns remindFired=true
// after cancelling and joining the in-flight ReadLine, preserving any half-typed
// line in e.draft. Non-cancellable streams (pipes, scripted readers) only check
// remind non-blockingly up front so no abandoned ReadLine goroutine can race
// with tool confirmations or the next prompt.
func (e *replLineEditor) nextPromptRemind(prompt string, source *promptSource, remote <-chan string, remind <-chan time.Time) (string, bool, bool, error) {
	if e.queued != nil {
		r := e.queued
		e.queued = nil
		return r.raw, false, false, r.err
	}
	if (remote == nil && remind == nil) || source == nil {
		raw, err := e.ReadLine(prompt)
		return raw, false, false, err
	}
	// Never race two reads on a non-interruptible stream. Scripted input
	// consumes queued remote commands only between complete local lines.
	readNonCancellable := func() (string, bool, bool, error) {
		select {
		case line, ok := <-remote:
			if ok {
				return line, true, false, nil
			}
		default:
		}
		select {
		case <-remind:
			return "", false, true, nil
		default:
		}
		raw, err := e.ReadLine(prompt)
		return raw, false, false, err
	}
	select {
	case line, ok := <-remote:
		if ok {
			return line, true, false, nil
		}
	default:
	}
	file, ok := source.Reader.(cancelreader.File)
	if !ok {
		return readNonCancellable()
	}
	reader, err := cancelreader.NewReader(file)
	if err != nil {
		return readNonCancellable()
	}
	source.Reader = reader
	defer func() { source.Reader = file; reader.Close() }()
	local := make(chan promptResult, 1)
	go func() {
		raw, err := e.ReadLine(prompt)
		local <- promptResult{raw, err}
	}()
	cancelAndJoin := func() {
		// Join ReadLine before dispatch. Its defers restore stty and Kitty mode.
		reader.Cancel()
		r := <-local
		if errors.Is(r.err, cancelreader.ErrCanceled) {
			e.draft = r.raw
		} else {
			// Preserve a submission racing with the remote/reminder prompt.
			e.queued = &r
		}
	}
	select {
	case r := <-local:
		return r.raw, false, false, r.err
	case <-remind:
		cancelAndJoin()
		return "", false, true, nil
	case line, ok := <-remote:
		cancelAndJoin()
		if !ok {
			return "", false, false, errLineInterrupted
		}
		return line, true, false, nil
	}
}
