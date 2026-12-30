package ui

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestClassifyDiffLine(t *testing.T) {
	cases := []struct {
		line string
		want DiffLineKind
	}{
		{"diff --git a/a.go b/a.go", DiffLineMeta},
		{"--- a/a.go", DiffLineMeta},
		{"+++ b/a.go", DiffLineMeta},
		{"@@ -1,2 +1,3 @@", DiffLineHunk},
		{"-old", DiffLineDel},
		{"+new", DiffLineAdd},
		{" ctx", DiffLineContext},
		{"plain", DiffLineContext},
	}
	for _, tc := range cases {
		if got := ClassifyDiffLine(tc.line); got != tc.want {
			t.Errorf("ClassifyDiffLine(%q) = %v, want %v", tc.line, got, tc.want)
		}
	}
}

func TestOneLineDisplayWidthAndTabs(t *testing.T) {
	if got := OneLine("  first\nsecond  "); got != "first …" {
		t.Errorf("multiline OneLine = %q, want %q", got, "first …")
	}
	if got := OneLine("a\tb"); got != "a    b" {
		t.Errorf("tab OneLine = %q, want %q", got, "a    b")
	}
	wide := strings.Repeat("界", 80)
	got := OneLine(wide)
	if !utf8.ValidString(got) {
		t.Fatalf("truncated CJK string is invalid UTF-8: %q", got)
	}
	if Width(got) > OneLineMaxWidth {
		t.Fatalf("OneLine width = %d, want <= %d: %q", Width(got), OneLineMaxWidth, got)
	}
	if !strings.HasSuffix(got, "…") {
		t.Fatalf("truncated OneLine should end with ellipsis: %q", got)
	}
}
