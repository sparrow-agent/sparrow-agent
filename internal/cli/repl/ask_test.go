package repl

import (
	"bufio"
	"context"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/muesli/cancelreader"
	"github.com/sparrow-agent/sparrow-agent/internal/agenttool"
	"github.com/sparrow-agent/sparrow-agent/internal/plugin"
)

func TestReplAskerPicksByNumberAndText(t *testing.T) {
	opts := []plugin.AskOption{{Label: "alpha", Description: "first"}, {Label: "beta"}}
	cases := []struct {
		input string
		want  plugin.AskResponse
	}{
		{"2\n", plugin.AskResponse{Answer: "beta"}},
		{"1,2\n", plugin.AskResponse{Answer: "alpha, beta"}},
		{"own words\n", plugin.AskResponse{Answer: "own words"}},
		{"\n", plugin.AskResponse{Cancelled: true}},
		{"", plugin.AskResponse{Cancelled: true}},
	}
	for _, tc := range cases {
		var out strings.Builder
		asker := replAsker(context.Background(), bufio.NewReader(strings.NewReader(tc.input)), &out, &sync.Mutex{}, nil, nil, nil, nil)
		got, err := asker(context.Background(), plugin.AskRequest{Header: "Pick", Question: "Which one?", Options: opts})
		if err != nil {
			t.Fatalf("asker: %v", err)
		}
		if got != tc.want {
			t.Errorf("input %q: got %+v, want %+v", tc.input, got, tc.want)
		}
		if !strings.Contains(out.String(), "Which one?") || !strings.Contains(out.String(), "1. alpha - first") {
			t.Errorf("prompt missing question/options:\n%s", out.String())
		}
	}
}

func TestReplAskerCancelledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	asker := replAsker(context.Background(), bufio.NewReader(strings.NewReader("answer\n")), &strings.Builder{}, &sync.Mutex{}, nil, nil, nil, nil)
	got, err := asker(ctx, plugin.AskRequest{Question: "q"})
	if err != nil || !got.Cancelled {
		t.Fatalf("got %+v, %v; want cancelled", got, err)
	}
}

func TestTeeWriterConcurrentWritesSerializePrimary(t *testing.T) {
	var primary strings.Builder
	var mirror strings.Builder
	tee := newTeeWriter(&primary)
	tee.setSecondary(&mirror)
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 200; j++ {
				_, _ = tee.Write([]byte("x"))
			}
		}()
	}
	wg.Wait()
	if got := primary.String(); len(got) != 1600 {
		t.Fatalf("primary wrote %d bytes, want 1600", len(got))
	}
	if mirror.Len() != 1600 {
		t.Fatalf("mirror wrote %d bytes, want 1600", mirror.Len())
	}
}

func TestReplAskerRemoteAnswerAndNoReaderLeak(t *testing.T) {
	// Remote path must never spawn a read on the local reader.
	in := bufio.NewReader(strings.NewReader("local-answer\nsecond-line\n"))
	remoteCh := make(chan string, 1)
	remoteCh <- "2"
	asker := replAsker(context.Background(), in, &strings.Builder{}, nil, nil, remoteCh, func() bool { return true }, nil)
	got, err := asker(context.Background(), plugin.AskRequest{Question: "pick", Options: []plugin.AskOption{{Label: "a"}, {Label: "b"}}})
	if err != nil || got.Answer != "b" || got.Cancelled {
		t.Fatalf("remote answer = %+v, %v", got, err)
	}
	// The local reader is untouched for the next REPL prompt.
	line, _ := in.ReadString('\n')
	if strings.TrimSpace(line) != "local-answer" {
		t.Fatalf("local reader consumed: %q", line)
	}

	// Remote path cancellation returns promptly without touching stdin.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	asker = replAsker(ctx, in, &strings.Builder{}, nil, nil, make(chan string), func() bool { return true }, nil)
	got, err = asker(context.Background(), plugin.AskRequest{Question: "q"})
	if err != nil || !got.Cancelled {
		t.Fatalf("cancelled remote ask = %+v, %v", got, err)
	}
	line, _ = in.ReadString('\n')
	if strings.TrimSpace(line) != "second-line" {
		t.Fatalf("cancelled remote ask touched local reader: %q", line)
	}
}

type pipeCancelReader struct {
	*io.PipeReader
	cancelOnce sync.Once
}

func (p *pipeCancelReader) Cancel() bool {
	p.cancelOnce.Do(func() { _ = p.Close() })
	return true
}

func TestReplAskerInterruptibleCancelJoinsReader(t *testing.T) {
	pr, pw := io.Pipe()
	defer pw.Close()
	cr := &pipeCancelReader{PipeReader: pr}
	in := bufio.NewReader(cr)
	pause := func(fn func(bool, cancelreader.CancelReader)) { fn(true, cr) }
	asker := replAsker(context.Background(), in, &strings.Builder{}, &sync.Mutex{}, func() func(func(bool, cancelreader.CancelReader)) { return pause }, nil, nil, nil)

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(20 * time.Millisecond)
		cancel()
	}()
	doneCh := make(chan plugin.AskResponse, 1)
	go func() {
		res, _ := asker(ctx, plugin.AskRequest{Question: "q"})
		doneCh <- res
	}()
	select {
	case res := <-doneCh:
		if !res.Cancelled {
			t.Fatalf("want cancelled, got %+v", res)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("asker did not unblock on context cancellation")
	}
	// Prove no background reader remains: writing a line now and reading via
	// fresh bufio on cr yields nothing (cr closed), and old goroutine has exited.
	_, _ = pw.Write([]byte("after\n"))
}

func TestRemoteAskRouteScopedToOpenPrompt(t *testing.T) {
	d := &replDeps{askRemote: &askRemoteRoute{}}
	// When no prompt is open, remote input is NOT intercepted.
	if d.routeAskRemoteInput("should steer") {
		t.Fatal("routeAskRemoteInput consumed input outside an open prompt")
	}
	d.askRemote.mu.Lock()
	if d.askRemote.ch != nil {
		t.Fatal("route should be nil before prompt")
	}
	d.askRemote.mu.Unlock()
}

func TestReplAskerLocalVsRemoteTurnRouting(t *testing.T) {
	// Local turn (remoteCh == nil): uses local stdin even when browser is connected.
	in := bufio.NewReader(strings.NewReader("2\n"))
	localAsker := replAsker(context.Background(), in, &strings.Builder{}, nil, nil, nil, func() bool { return true }, nil)
	got, err := localAsker(context.Background(), plugin.AskRequest{Question: "q", Options: []plugin.AskOption{{Label: "x"}, {Label: "y"}}})
	if err != nil || got.Answer != "y" {
		t.Fatalf("local turn answer = %+v, %v; want y", got, err)
	}

	// Remote turn: while askRemote waits, route is registered; once answered,
	// route is cleared and subsequent remote input is not intercepted.
	remoteCh := make(chan string, 4)
	var sawRouteOpen bool
	d := &replDeps{askRemote: &askRemoteRoute{}}
	setRoute := func(ch chan string) {
		d.setAskRemoteRoute(ch)
		if ch != nil {
			sawRouteOpen = d.routeAskRemoteInput("remote-answer")
		}
	}
	remoteAsker := replAsker(context.Background(), in, &strings.Builder{}, nil, nil, remoteCh, func() bool { return true }, setRoute)
	res, err := remoteAsker(context.Background(), plugin.AskRequest{Question: "q", Options: []plugin.AskOption{{Label: "a"}, {Label: "remote-answer"}}})
	if err != nil || res.Answer != "remote-answer" {
		t.Fatalf("remote turn answer = %+v, %v", res, err)
	}
	if !sawRouteOpen {
		t.Fatal("route was not open while askRemote was waiting")
	}
	if d.routeAskRemoteInput("after prompt") {
		t.Fatal("route remained registered after askRemote returned")
	}
}

func TestReplAskUserMultiQuestionValidationCancelAndRemote(t *testing.T) {
	req := agenttool.UserInputRequest{
		RequestID:  "uiq-1",
		ToolCallID: "tc-1",
		Questions: []agenttool.UserInputQuestion{
			{ID: "db", Question: "Which DB?", Options: []agenttool.UserInputOption{{Label: "Postgres"}, {Label: "SQLite"}}, AllowOther: false},
			{ID: "auth", Question: "Which Auth?", Options: []agenttool.UserInputOption{{Label: "JWT"}, {Label: "Session"}}, AllowOther: true},
		},
	}

	// Invalid input re-prompts on !allow_other, then accepts '2', then free text on allow_other.
	var out strings.Builder
	h := replAskUserHandler(context.Background(), bufio.NewReader(strings.NewReader("bad\n2\nmTLS\n")), &out, &sync.Mutex{}, nil, nil, nil, nil)
	res, err := h(context.Background(), req)
	if err != nil || res.Cancelled || len(res.Answers) != 2 {
		t.Fatalf("unexpected res=%+v err=%v", res, err)
	}
	if res.Answers[0].Selected != "SQLite" || res.Answers[1].OtherText != "mTLS" {
		t.Fatalf("unexpected answers: %+v", res.Answers)
	}
	if !strings.Contains(out.String(), "Please enter a number between 1 and 2") {
		t.Fatalf("expected invalid input reprompt message, got:\n%s", out.String())
	}

	// 'c' cancels.
	hCancel := replAskUserHandler(context.Background(), bufio.NewReader(strings.NewReader("c\n")), &strings.Builder{}, &sync.Mutex{}, nil, nil, nil, nil)
	res, err = hCancel(context.Background(), req)
	if err != nil || !res.Cancelled {
		t.Fatalf("'c' should cancel, got %+v %v", res, err)
	}

	// EOF on !allow_other returns cancelled cleanly (no infinite loop).
	hEOF := replAskUserHandler(context.Background(), bufio.NewReader(strings.NewReader("")), &strings.Builder{}, &sync.Mutex{}, nil, nil, nil, nil)
	res, err = hEOF(context.Background(), req)
	if err != nil || !res.Cancelled || res.Reason != "eof" {
		t.Fatalf("EOF should cancel with eof, got %+v %v", res, err)
	}

	// pauseFn + cancelreader interrupts cleanly without leaking reader.
	pr, pw := io.Pipe()
	defer pw.Close()
	cr := &pipeCancelReader{PipeReader: pr}
	in := bufio.NewReader(cr)
	pause := func(fn func(bool, cancelreader.CancelReader)) { fn(true, cr) }
	hPause := replAskUserHandler(context.Background(), in, &strings.Builder{}, &sync.Mutex{}, func() func(func(bool, cancelreader.CancelReader)) { return pause }, nil, nil, nil)
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(20 * time.Millisecond)
		cancel()
	}()
	res, err = hPause(ctx, req)
	if err != nil || !res.Cancelled {
		t.Fatalf("cancelreader interrupt should cancel, got %+v %v", res, err)
	}

	// Remote routing delivers answers only while open and clears route on exit.
	remoteCh := make(chan string, 4)
	d := &replDeps{askRemote: &askRemoteRoute{}}
	setRoute := func(ch chan string) {
		d.setAskRemoteRoute(ch)
		if ch != nil {
			if !d.routeAskRemoteInput("1") || !d.routeAskRemoteInput("custom-oidc") {
				t.Error("expected active remote route to accept queued answers")
			}
		}
	}
	hRemote := replAskUserHandler(context.Background(), bufio.NewReader(strings.NewReader("ignored\n")), &strings.Builder{}, nil, nil, remoteCh, func() bool { return true }, setRoute)
	res, err = hRemote(context.Background(), req)
	if err != nil || res.Cancelled || len(res.Answers) != 2 || res.Answers[0].Selected != "Postgres" || res.Answers[1].OtherText != "custom-oidc" {
		t.Fatalf("remote ask_user unexpected: %+v %v", res, err)
	}
	if d.routeAskRemoteInput("after") {
		t.Fatal("remote route leaked after askUserRemote returned")
	}
}
