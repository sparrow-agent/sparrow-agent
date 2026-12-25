package repl

import (
	"errors"
	"io"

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
	if e.queued != nil {
		r := e.queued
		e.queued = nil
		return r.raw, false, r.err
	}
	if remote == nil || source == nil {
		raw, err := e.ReadLine(prompt)
		return raw, false, err
	}
	// Never race two reads on a non-interruptible stream. Scripted input
	// consumes queued remote commands only between complete local lines.
	select {
	case line, ok := <-remote:
		if ok {
			return line, true, nil
		}
	default:
	}
	file, ok := source.Reader.(cancelreader.File)
	if !ok {
		raw, err := e.ReadLine(prompt)
		return raw, false, err
	}
	reader, err := cancelreader.NewReader(file)
	if err != nil {
		return "", false, err
	}
	source.Reader = reader
	defer func() { source.Reader = file; reader.Close() }()
	local := make(chan promptResult, 1)
	go func() {
		raw, err := e.ReadLine(prompt)
		local <- promptResult{raw, err}
	}()
	select {
	case r := <-local:
		return r.raw, false, r.err
	case line, ok := <-remote:
		// Join ReadLine before dispatch. Its defers restore stty and Kitty mode.
		reader.Cancel()
		r := <-local
		if errors.Is(r.err, cancelreader.ErrCanceled) {
			if r.raw != "" {
				e.draft = newMLBuffer()
				e.draft.setString(r.raw)
			}
		} else {
			// Preserve a submission racing with the remote prompt.
			e.queued = &r
		}
		if !ok {
			return "", false, errLineInterrupted
		}
		return line, true, nil
	}
}
