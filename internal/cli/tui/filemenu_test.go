package tui

import (
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

	"github.com/sparrow-agent/sparrow-agent/internal/cli/ui"
)

func TestFileTokenAtCursor(t *testing.T) {
	cases := []struct {
		name      string
		value     string
		row       int
		col       int
		wantOK    bool
		wantQuery string
		wantStart int
		wantEnd   int
	}{
		{"start of line bare @", "@", 0, 1, true, "", 0, 1},
		{"start of line query", "@mod", 0, 4, true, "mod", 0, 4},
		{"mid-line after space", "check @main.go please", 0, 14, true, "main.go", 6, 14},
		{"after CJK with space", "看看 @README", 0, 10, true, "README", 3, 10},
		{"second line", "first line\nopen @tui/in", 1, 12, true, "tui/in", 5, 12},
		{"open quoted with space", `read @"my doc`, 0, 13, true, "my doc", 5, 13},
		{"closed quoted at end", `read @"my doc.md"`, 0, 17, false, "", 0, 0},
		{"email address ignored", "user@example.com", 0, 16, false, "", 0, 0},
		{"@image prefix ignored", "see @image:pic.png", 0, 18, false, "", 0, 0},
		{"after space no token", "@main.go ", 0, 9, false, "", 0, 0},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			q, start, end, ok := fileTokenAtCursor(tc.value, tc.row, tc.col)
			if ok != tc.wantOK || q != tc.wantQuery || start != tc.wantStart || end != tc.wantEnd {
				t.Errorf("fileTokenAtCursor(%q, %d, %d) = (%q, %d, %d, %v), want (%q, %d, %d, %v)",
					tc.value, tc.row, tc.col, q, start, end, ok, tc.wantQuery, tc.wantStart, tc.wantEnd, tc.wantOK)
			}
		})
	}
}

func newFileMenuTestModel(entries []ui.FileEntry) Model {
	m := NewModel(Options{})
	m.width = 80
	m.height = 24
	m.fileIndexFn = func(string) ([]ui.FileEntry, error) {
		return entries, nil
	}
	return m
}

func runSyncCmds(m Model, cmd tea.Cmd) Model {
	if cmd == nil {
		return m
	}
	msg := cmd()
	switch v := msg.(type) {
	case tea.BatchMsg:
		for _, sub := range v {
			m = runSyncCmds(m, sub)
		}
	case nil:
		return m
	default:
		next, _ := m.Update(v)
		return next.(Model)
	}
	return m
}

func TestFileMenuAsyncLoadAndFilter(t *testing.T) {
	entries := []ui.FileEntry{
		{Path: "README.md"},
		{Path: "internal/cli/tui/", IsDir: true},
		{Path: "internal/cli/tui/model.go"},
		{Path: "internal/cli/tui/input.go"},
		{Path: "my doc.md"},
	}
	m := newFileMenuTestModel(entries)
	var model tea.Model = m
	var cmd tea.Cmd
	model, cmd = model.Update(runeKey('@'))
	gm := model.(Model)
	if !gm.fileMenu.active || !gm.fileMenu.loading {
		t.Fatalf("expected loading fileMenu after '@', got active=%v loading=%v", gm.fileMenu.active, gm.fileMenu.loading)
	}
	if !strings.Contains(gm.fileMenu.view(80), "Searching files") {
		t.Errorf("expected Searching files placeholder, got %q", gm.fileMenu.view(80))
	}

	gm = runSyncCmds(gm, cmd)
	if !gm.fileMenu.active || gm.fileMenu.loading {
		t.Fatalf("expected populated fileMenu after fileIndexMsg, got active=%v loading=%v", gm.fileMenu.active, gm.fileMenu.loading)
	}
	if len(gm.fileMenu.filtered) != len(entries) {
		t.Errorf("filtered len = %d, want %d", len(gm.fileMenu.filtered), len(entries))
	}

	next := typeInto(t, gm, "mod").(Model)
	if len(next.fileMenu.filtered) == 0 || next.fileMenu.filtered[0].Path != "internal/cli/tui/model.go" {
		t.Errorf("expected model.go top match, got %+v", next.fileMenu.filtered)
	}
}

func TestFileMenuNavigationTabDirAndEnter(t *testing.T) {
	entries := []ui.FileEntry{
		{Path: "internal/cli/tui/", IsDir: true},
		{Path: "internal/cli/tui/model.go"},
		{Path: "my doc.md"},
	}
	newModel := func() Model {
		m := newFileMenuTestModel(entries)
		m.fileIndex = entries
		m.fileIndexLoaded = true
		m.fileIndexAt = m.now()
		return m
	}

	t.Run("navigation wraps", func(t *testing.T) {
		m1 := typeInto(t, newModel(), "check @").(Model)
		n := len(m1.fileMenu.filtered)
		if n != 3 {
			t.Fatalf("expected 3 candidates, got %d", n)
		}
		m2, _ := m1.Update(tea.KeyPressMsg{Code: tea.KeyDown})
		if m2.(Model).fileMenu.selected != 1 {
			t.Errorf("selected after Down = %d, want 1", m2.(Model).fileMenu.selected)
		}
		m3, _ := m2.Update(tea.KeyPressMsg{Code: tea.KeyUp})
		m4, _ := m3.Update(tea.KeyPressMsg{Code: tea.KeyUp})
		if m4.(Model).fileMenu.selected != n-1 {
			t.Errorf("selected after Up wrap = %d, want %d", m4.(Model).fileMenu.selected, n-1)
		}
	})

	t.Run("Tab on directory drills down without trailing space", func(t *testing.T) {
		mDir := typeInto(t, newModel(), "read @tui").(Model)
		for i, c := range mDir.fileMenu.filtered {
			if c.IsDir {
				mDir.fileMenu.selected = i
				break
			}
		}
		afterTabDir, _ := mDir.Update(tea.KeyPressMsg{Code: tea.KeyTab})
		gmDir := afterTabDir.(Model)
		if gmDir.input.Value() != "read @internal/cli/tui/" {
			t.Errorf("buffer after dir Tab = %q, want %q", gmDir.input.Value(), "read @internal/cli/tui/")
		}
		if !gmDir.fileMenu.active {
			t.Errorf("fileMenu should remain active after Tab on directory")
		}
	})

	t.Run("Tab on directory with spaces keeps picker open inside quotes", func(t *testing.T) {
		spacedEntries := []ui.FileEntry{
			{Path: "my dir/", IsDir: true},
			{Path: "my dir/sub file.txt"},
		}
		ms := newFileMenuTestModel(spacedEntries)
		ms.fileIndex = spacedEntries
		ms.fileIndexLoaded = true
		ms.fileIndexAt = ms.now()

		m1 := typeInto(t, ms, "open @my").(Model)
		for i, c := range m1.fileMenu.filtered {
			if c.IsDir {
				m1.fileMenu.selected = i
				break
			}
		}
		afterTab, _ := m1.Update(tea.KeyPressMsg{Code: tea.KeyTab})
		gm := afterTab.(Model)
		if gm.input.Value() != `open @"my dir/"` {
			t.Errorf("buffer after spaced dir Tab = %q, want %q", gm.input.Value(), `open @"my dir/"`)
		}
		if !gm.fileMenu.active {
			t.Fatalf("fileMenu should stay active inside spaced dir quotes")
		}
		// Typing inside the directory filters and selects the child file cleanly.
		mChild := typeInto(t, gm, "sub")
		afterEnter, _ := mChild.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
		gmChild := afterEnter.(Model)
		if gmChild.input.Value() != `open @"my dir/sub file.txt" ` {
			t.Errorf("buffer after child Enter = %q, want %q", gmChild.input.Value(), `open @"my dir/sub file.txt" `)
		}
		if gmChild.fileMenu.active {
			t.Errorf("fileMenu should close after selecting child file")
		}
	})

	t.Run("Enter on path with spaces quotes and does not submit", func(t *testing.T) {
		mSpace := typeInto(t, newModel(), "看看 @my").(Model)
		afterEnter, _ := mSpace.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
		gmSpace := afterEnter.(Model)
		if gmSpace.input.Value() != `看看 @"my doc.md" ` {
			t.Errorf("buffer after Enter = %q, want %q", gmSpace.input.Value(), `看看 @"my doc.md" `)
		}
		if gmSpace.fileMenu.active {
			t.Errorf("fileMenu should close after Enter file selection")
		}
		if len(gmSpace.transcript.blocks) != 0 {
			t.Errorf("Enter on fileMenu must not submit prompt, got %d transcript blocks", len(gmSpace.transcript.blocks))
		}
	})
}

func TestFileMenuMultiLineReplaceAndCJKCursor(t *testing.T) {
	entries := []ui.FileEntry{{Path: "main.go"}}
	m := newFileMenuTestModel(entries)
	m.fileIndex = entries
	m.fileIndexLoaded = true
	m.fileIndexAt = m.now()

	var model tea.Model = m
	model = typeInto(t, model, "第一行")
	model, _ = model.Update(tea.KeyPressMsg{Code: tea.KeyEnter, Mod: tea.ModShift})
	model = typeInto(t, model, "检查 @ma 后面的内容")
	gm := model.(Model)

	// Move cursor back right after "@ma" (runes: 检查 @ma -> col 6).
	gm.input.ta.SetCursorColumn(6)
	_ = gm.syncComposerState()
	if !gm.fileMenu.active {
		t.Fatalf("expected fileMenu active mid-line")
	}
	next, _ := gm.Update(tea.KeyPressMsg{Code: tea.KeyTab})
	got := next.(Model)
	want := "第一行\n检查 @main.go  后面的内容"
	if got.input.Value() != want {
		t.Errorf("Value() = %q, want %q", got.input.Value(), want)
	}
	if got.input.Line() != 1 {
		t.Errorf("cursor line = %d, want 1", got.input.Line())
	}
	// "@main.go " is 9 runes starting at col 3 -> cursor should sit at col 12.
	if got.input.Column() != 12 {
		t.Errorf("cursor col = %d, want 12", got.input.Column())
	}
}

func TestFileMenuEscDismissAndPasteNoPopup(t *testing.T) {
	entries := []ui.FileEntry{{Path: "main.go"}}
	m := newFileMenuTestModel(entries)
	m.fileIndex = entries
	m.fileIndexLoaded = true
	m.fileIndexAt = m.now()

	m1 := typeInto(t, m, "@ma").(Model)
	if !m1.fileMenu.active {
		t.Fatal("expected fileMenu active")
	}
	m2, _ := m1.Update(tea.KeyPressMsg{Code: tea.KeyEscape})
	gm2 := m2.(Model)
	if gm2.fileMenu.active {
		t.Fatal("Esc should dismiss fileMenu")
	}
	// Typing another rune in the same token keeps it dismissed.
	m3 := typeInto(t, gm2, "i").(Model)
	if m3.fileMenu.active {
		t.Fatal("same token after Esc should remain dismissed")
	}
	// Starting a new @ token re-enables the picker.
	m4 := typeInto(t, m3, " @m").(Model)
	if !m4.fileMenu.active {
		t.Fatal("new @ token should re-open fileMenu")
	}

	// Pasting text with @ should not pop the fileMenu.
	mFresh := newFileMenuTestModel(entries)
	mPaste, _ := mFresh.Update(tea.PasteMsg{Content: "@Override"})
	if mPaste.(Model).fileMenu.active {
		t.Fatal("pasting @Override must not open fileMenu")
	}
}
