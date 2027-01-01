package repl

import (
	"bufio"
	"context"
	"strings"
	"sync"
	"testing"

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
		asker := replAsker(context.Background(), bufio.NewReader(strings.NewReader(tc.input)), &out, &sync.Mutex{}, nil, nil, nil)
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
	asker := replAsker(context.Background(), bufio.NewReader(strings.NewReader("answer\n")), &strings.Builder{}, &sync.Mutex{}, nil, nil, nil)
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
	asker := replAsker(context.Background(), in, &strings.Builder{}, nil, nil, remoteCh, func() bool { return true })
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
	asker = replAsker(ctx, in, &strings.Builder{}, nil, nil, make(chan string), func() bool { return true })
	got, err = asker(context.Background(), plugin.AskRequest{Question: "q"})
	if err != nil || !got.Cancelled {
		t.Fatalf("cancelled remote ask = %+v, %v", got, err)
	}
	line, _ = in.ReadString('\n')
	if strings.TrimSpace(line) != "second-line" {
		t.Fatalf("cancelled remote ask touched local reader: %q", line)
	}
}
