package main

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sparrow-agent/sparrow-agent/internal/cli"
	"github.com/sparrow-agent/sparrow-agent/internal/session"
	"github.com/spf13/pflag"
)

func TestClearToPathLikeTitle(t *testing.T) {
	store, err := session.NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	h := session.SessionHeader{ID: "fresh", Cwd: t.TempDir()}
	for _, name := range []string{"fix/login", "notes.jsonl"} {
		if err := cli.TitleBeforeClear(store, h, name); err != nil {
			t.Fatal(err)
		}
		if id, err := cli.ResolveSavedID(store, h.Cwd, name); err != nil || id != h.ID {
			t.Fatal(id, err)
		}
		if s, _, ok, err := cli.ResolveSessionTarget(store, h.Cwd, "", name); err != nil || !ok || s.ID != h.ID {
			t.Fatal(s, err)
		}
	}
}

func TestSessionFlags(t *testing.T) {
	for _, tc := range []struct {
		args string
		want string
		bad  bool
	}{
		{"--resume", pickerTarget, false}, {"-r -c", "", true}, {"--resume abc", "abc", false}, {"--resume=abc --fork-session", "abc", false},
		{"--session-id=x --session-id=x", "", true}, {"--resume=abc --session-id=x", "", true},
		{"--session-id=../x", "", true}, {"--session-id=", "", true}, {"--fork-session", "", true}, {"-p --resume", "", false},
	} {
		var o cliOptions
		fs := pflag.NewFlagSet("", pflag.ContinueOnError)
		fs.StringVarP(&o.resumeID, "resume", "r", "", "")
		fs.StringVarP(&o.prompt, "prompt", "p", "", "")
		fs.StringVar(&o.start.ID, "session-id", "", "")
		fs.BoolVarP(&o.continueLast, "continue", "c", false, "")
		fs.BoolVar(&o.forkSession, "fork-session", false, "")
		err := parseSessionFlags(fs, strings.Fields(tc.args))
		if err == nil {
			err = validateSessionFlags(o)
		}
		if (err != nil) != tc.bad || !tc.bad && (o.resumeID != tc.want || strings.Contains(o.prompt, "\x00")) {
			t.Errorf("%s: %v %q", tc.args, err, o.resumeID)
		}
	}
}

func TestSelectAndForkWithoutSourceMutation(t *testing.T) {
	store, err := session.NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cwd, _ := os.Getwd()
	if err := store.Create(session.SessionHeader{ID: "orig", Title: "source", Cwd: cwd}); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(store.Dir(), "orig.jsonl")
	before, _ := os.ReadFile(p)
	input := bytes.NewBufferString("1\nrest")
	for _, arg := range []string{"source", p, pickerTarget} {
		id, h, err := selectSession(store, arg, cliOptions{}, input, io.Discard)
		if err != nil || id != "orig" || h.Title != "source" {
			t.Fatal(arg, id, h, err)
		}
	}
	if input.String() != "rest" {
		t.Fatal("unread input consumed")
	}
	id, h, err := selectSession(store, "source", cliOptions{forkSession: true, start: cli.SessionStartOptions{Name: "source"}}, input, io.Discard)
	if err != nil || id == "orig" || h.ParentSession != "orig" {
		t.Fatal(id, h, err)
	}
	if _, err := cli.ResolveSavedID(store, cwd, "source"); err == nil {
		t.Fatal("ambiguous")
	}
	after, _ := os.ReadFile(p)
	if !bytes.Equal(before, after) {
		t.Fatal("source changed")
	}
}

func TestForkArchiveOnlyCreatesOneSession(t *testing.T) {
	store, err := session.NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "saved.jsonl")
	var b bytes.Buffer
	if err := session.WriteJSONL(&b, session.SessionHeader{ID: "source"}, nil); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, b.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	_, h, err := selectSession(store, path, cliOptions{forkSession: true, start: cli.SessionStartOptions{Name: "copy"}}, nil, io.Discard)
	if err != nil || h.ParentSession != "source" || h.Title != "copy" {
		t.Fatal(h, err)
	}
	items, err := store.List()
	if err != nil || len(items) != 1 {
		t.Fatal(items, err)
	}
}
