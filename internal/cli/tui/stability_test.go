package tui

import (
	"context"

	"image/color"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
)

func TestPanelLosslessWrap(t *testing.T) {
	for _, in := range []string{"abcdef", "你好🌈abc", "👨‍👩‍👦é好", "a b   c d"} {
		for width := 1; width <= 5; width++ {
			segs := wrapToWidth(in, width)
			if strings.Join(segs, "") != in {
				t.Errorf("wrap %q at %d: %q", in, width, segs)
			}
			for _, s := range segs {
				if !utf8.ValidString(s) {
					t.Fatal("broken UTF-8")
				}
			}
		}
	}
}
func TestPanelTruncation(t *testing.T) {
	p := subagentPanel{order: []string{"id"}, byID: map[string]*subagentRow{"id": {desc: "中🙂ab", activity: "working"}}}
	for w := 1; w <= 12; w++ {
		got := p.view(DefaultTheme(), w, time.Now())
		if ansi.StringWidth(got) > w || strings.Contains(ansi.Strip(got), "\x1b") {
			t.Fatalf("width %d: %q", w, got)
		}
	}
}
func TestThemeInvalidatesCache(t *testing.T) {
	defer SetMarkdownDark(true)
	m := NewModel(Options{})
	m.transcript.setSize(50, 10)
	m.transcript.blocks = []transcriptBlock{{role: roleAssistant, text: "**hello**", renderedValid: true, renderedWidth: 50, rendered: "stale", altValid: true, altWidth: 49, altRendered: "stale"}}
	out, _ := m.Update(tea.BackgroundColorMsg{Color: color.White})
	if out.(Model).transcript.blocks[0].rendered == "stale" {
		t.Fatal("stale render")
	}
}
func TestShellExitCancel(t *testing.T) {
	m := NewModel(Options{})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	m.running = true
	m.shellRunning = true
	m.shellCancel = cancel
	m.input.SetValue("/exit")
	m.enqueueFromComposer()
	if ctx.Err() == nil {
		t.Fatal("shell still running")
	}
}

func TestRunResultDuringPersist(t *testing.T) {
	s := new(runSession)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for range 1000 {
			s.persistMu.Lock()
			s.saved = !s.saved
			if s.saved {
				s.header.ID = "saved"
			} else {
				s.header.ID = "new"
			}
			s.persistMu.Unlock()
		}
	}()
	for range 1000 {
		r := s.runResult()
		if r.Resumable != (r.SessionID == "saved") {
			t.Fatalf("inconsistent result: %+v", r)
		}
	}
	<-done
}
func TestShellDoubleCtrlC(t *testing.T) {
	m := NewModel(Options{})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	m.shellCancel = cancel
	m.shellRunning = true
	m.running = true
	m.armQuit()
	m.handleCtrlC()
	if ctx.Err() == nil {
		t.Fatal("shell was not cancelled on quit")
	}
}
