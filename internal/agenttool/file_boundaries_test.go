package agenttool

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestEmptyRootWritesInCWD(t *testing.T) {
	t.Chdir(t.TempDir())
	extra := t.TempDir()
	target := filepath.Join(extra, "note")
	if err := os.WriteFile(target, []byte("first"), 0600); err != nil {
		t.Fatal(err)
	}
	roots := []string{extra}
	write := runWrite(t, &WriteTool{ExtraRoots: roots}, map[string]any{"path": "note", "content": "new"})
	edit := runEdit(t, &EditTool{ExtraRoots: roots}, map[string]any{"path": "note", "old_string": "new", "new_string": "edited"})
	if write.IsError || edit.IsError {
		t.Fatal(write, edit)
	}
	for name, want := range map[string]string{"note": "edited", target: "first"} {
		if got, err := os.ReadFile(name); err != nil || string(got) != want {
			t.Errorf("%s: %q %v", name, got, err)
		}
	}
}
func TestRejectInvalidFileArguments(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "note")
	if err := os.WriteFile(file, []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	edit := runEdit(t, &EditTool{Root: dir}, map[string]any{"path": "note", "old_string": "", "new_string": "bad", "replace_all": true})
	if got, err := os.ReadFile(file); !edit.IsError || err != nil || string(got) != "keep" {
		t.Errorf("empty replacement: %q %v", got, err)
	}
	grep := runSearch(t, &GrepTool{Root: dir}, map[string]any{"pattern": "foo", "glob": "["})
	find := runSearch(t, &FindTool{Root: dir}, map[string]any{"glob": "["})
	if !grep.IsError || !find.IsError {
		t.Error("accepted malformed glob")
	}
}
func TestReadBoundaries(t *testing.T) {
	dir := t.TempDir()
	for _, tc := range []struct {
		body string
		fail bool
	}{
		{strings.Repeat("x", readToolMaxLineLen-1) + "界\nnext", false},
		{"first\n" + strings.Repeat("x", readScanBufMax+1), true},
	} {
		if err := os.WriteFile(filepath.Join(dir, "note"), []byte(tc.body), 0600); err != nil {
			t.Fatal(err)
		}
		r, _ := runRead(t, &ReadTool{Root: dir}, map[string]any{"path": "note", "limit": 1})
		text := resultText(r)
		if r.IsError != tc.fail || !utf8.ValidString(text) || (!tc.fail && !strings.Contains(text, "truncated at 1 line")) {
			t.Errorf("unexpected read result: error=%v valid=%v length=%d", r.IsError, utf8.ValidString(text), len(text))
		}
	}
}
func TestWebFetchTruncationBoundaries(t *testing.T) {
	for _, body := range []string{strings.Repeat("a", webFetchMaxMarkdown-1) + "界", "body" + strings.Repeat(" ", webFetchMaxBytes)} {
		res := execWebFetch(t, func(*http.Request) (*http.Response, error) { return makeResp(200, "text/plain", body), nil }, `{"url":"https://example.com"}`)
		if text := resultText(res); !utf8.ValidString(text) || !strings.Contains(text, "content truncated") {
			t.Errorf("invalid truncation: length %d", len(text))
		}
	}
}
