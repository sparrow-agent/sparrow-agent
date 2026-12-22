package tui

import (
	"path/filepath"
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

func TestFileMenuAbsolutePathCompletion(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)

	workspaceEntries := []ui.FileEntry{{Path: "main.go"}, {Path: "README.md"}}
	dirMap := map[string][]ui.FileEntry{
		filepath.FromSlash("/abs/dir/"): {
			{Path: "sub/", IsDir: true},
			{Path: "report.txt"},
			{Path: ".hidden"},
		},
		filepath.FromSlash("/abs/dir/sub/"): {
			{Path: "nested.go"},
		},
		filepath.FromSlash("/tmp/my dir/"): {
			{Path: "child file.md"},
		},
		home: {
			{Path: "notes.md"},
		},
	}

	newModel := func() Model {
		m := newFileMenuTestModel(workspaceEntries)
		m.fileIndex = workspaceEntries
		m.fileIndexLoaded = true
		m.fileIndexAt = m.now()
		m.absDirListFn = func(dir string) ([]ui.FileEntry, error) {
			return dirMap[dir], nil
		}
		return m
	}

	t.Run("load, filter by basename, Tab drill down, Enter selects file", func(t *testing.T) {
		var model tea.Model = newModel()
		var cmd tea.Cmd
		for _, r := range "@/abs/dir/" {
			var c tea.Cmd
			model, c = model.Update(runeKey(r))
			if c != nil {
				cmd = c
			}
		}
		gm := model.(Model)
		if !gm.fileMenu.active || !gm.fileMenu.loading {
			t.Fatalf("expected loading fileMenu for @/abs/dir/, got active=%v loading=%v", gm.fileMenu.active, gm.fileMenu.loading)
		}
		gm = runSyncCmds(gm, cmd)
		if gm.fileMenu.loading || !gm.fileMenu.active {
			t.Fatalf("expected loaded abs fileMenu, got active=%v loading=%v", gm.fileMenu.active, gm.fileMenu.loading)
		}
		// Dotfile hidden by default; only sub/ and report.txt visible.
		if len(gm.fileMenu.filtered) != 2 {
			t.Fatalf("filtered = %+v, want 2 visible entries", gm.fileMenu.filtered)
		}

		// Stale workspace fileIndexMsg must not overwrite active absolute menu.
		stale, _ := gm.Update(fileIndexMsg{entries: workspaceEntries})
		gm = stale.(Model)
		if len(gm.fileMenu.filtered) == 0 || !strings.HasPrefix(gm.fileMenu.filtered[0].Path, "/abs/dir/") {
			t.Fatalf("stale fileIndexMsg overwrote abs menu: %+v", gm.fileMenu.filtered)
		}

		// Filter by basename "rep" (should match report.txt only).
		mRep := typeInto(t, gm, "rep").(Model)
		if len(mRep.fileMenu.filtered) != 1 || mRep.fileMenu.filtered[0].Path != "/abs/dir/report.txt" {
			t.Fatalf("filtered for rep = %+v", mRep.fileMenu.filtered)
		}

		// Backspace back to /abs/dir/ and Tab into sub/.
		mBack := mRep
		for i := 0; i < 3; i++ {
			next, _ := mBack.Update(tea.KeyPressMsg{Code: tea.KeyBackspace})
			mBack = next.(Model)
		}
		for i, c := range mBack.fileMenu.filtered {
			if c.IsDir {
				mBack.fileMenu.selected = i
				break
			}
		}
		afterTab, tabCmd := mBack.Update(tea.KeyPressMsg{Code: tea.KeyTab})
		gmSub := afterTab.(Model)
		if gmSub.input.Value() != "@/abs/dir/sub/" {
			t.Fatalf("after Tab on abs dir = %q, want %q", gmSub.input.Value(), "@/abs/dir/sub/")
		}
		gmSub = runSyncCmds(gmSub, tabCmd)
		if len(gmSub.fileMenu.filtered) != 1 || gmSub.fileMenu.filtered[0].Path != "/abs/dir/sub/nested.go" {
			t.Fatalf("sub dir entries = %+v", gmSub.fileMenu.filtered)
		}

		// Stale absDirListMsg for parent dir must not clobber child dir menu.
		afterStale, _ := gmSub.Update(absDirListMsg{
			fsDir:   filepath.FromSlash("/abs/dir/"),
			entries: dirMap[filepath.FromSlash("/abs/dir/")],
		})
		gmSub = afterStale.(Model)
		if len(gmSub.fileMenu.filtered) != 1 || gmSub.fileMenu.filtered[0].Path != "/abs/dir/sub/nested.go" {
			t.Fatalf("stale absDirListMsg clobbered sub dir menu: %+v", gmSub.fileMenu.filtered)
		}

		afterEnter, _ := gmSub.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
		gmDone := afterEnter.(Model)
		if gmDone.input.Value() != "@/abs/dir/sub/nested.go " {
			t.Errorf("after Enter = %q, want %q", gmDone.input.Value(), "@/abs/dir/sub/nested.go ")
		}
		if gmDone.fileMenu.active {
			t.Errorf("fileMenu should close after selecting file")
		}
	})

	t.Run("switch from abs back to relative restores workspace candidates", func(t *testing.T) {
		m := typeInto(t, newModel(), "@/").(Model)
		// Backspace the '/' so token is "@", then type "main".
		next, _ := m.Update(tea.KeyPressMsg{Code: tea.KeyBackspace})
		mRel := typeInto(t, next.(Model), "main").(Model)
		if len(mRel.fileMenu.filtered) == 0 || mRel.fileMenu.filtered[0].Path != "main.go" {
			t.Errorf("expected workspace main.go, got %+v", mRel.fileMenu.filtered)
		}
	})

	t.Run("quoted absolute directory with spaces stays open on Tab", func(t *testing.T) {
		var model tea.Model = newModel()
		var cmd tea.Cmd
		for _, r := range `@"/tmp/my dir/` {
			var c tea.Cmd
			model, c = model.Update(runeKey(r))
			if c != nil {
				cmd = c
			}
		}
		gm := runSyncCmds(model.(Model), cmd)
		if len(gm.fileMenu.filtered) != 1 || gm.fileMenu.filtered[0].Path != "/tmp/my dir/child file.md" {
			t.Fatalf("spaced dir entries = %+v", gm.fileMenu.filtered)
		}
		afterEnter, _ := gm.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
		gmDone := afterEnter.(Model)
		if gmDone.input.Value() != `@"/tmp/my dir/child file.md" ` {
			t.Errorf("after Enter = %q, want %q", gmDone.input.Value(), `@"/tmp/my dir/child file.md" `)
		}
		if gmDone.fileMenu.active {
			t.Errorf("fileMenu should close after Enter")
		}
	})

	t.Run("home dir ~ suggests ~/ and drills into home", func(t *testing.T) {
		m := typeInto(t, newModel(), "@~").(Model)
		if !m.fileMenu.active || len(m.fileMenu.filtered) != 1 || m.fileMenu.filtered[0].Path != "~/" {
			t.Fatalf("expected ~/ suggestion for @~, got active=%v filtered=%+v", m.fileMenu.active, m.fileMenu.filtered)
		}
		afterTab, tabCmd := m.Update(tea.KeyPressMsg{Code: tea.KeyTab})
		gm := runSyncCmds(afterTab.(Model), tabCmd)
		if gm.input.Value() != "@~/" {
			t.Errorf("after Tab = %q, want @~/", gm.input.Value())
		}
		if len(gm.fileMenu.filtered) != 1 || gm.fileMenu.filtered[0].Path != "~/notes.md" {
			t.Errorf("expected ~/notes.md, got %+v", gm.fileMenu.filtered)
		}
	})

	t.Run("long absolute path truncates prefix keeping filename visible", func(t *testing.T) {
		longPath := "/very/long/directory/hierarchy/with/many/segments/important_file.go"
		got := truncateFileMenuLine(longPath, 30)
		if !strings.HasPrefix(got, "@…") {
			t.Errorf("truncated = %q, want @… prefix", got)
		}
		if !strings.HasSuffix(got, "important_file.go") {
			t.Errorf("truncated = %q, want trailing filename preserved", got)
		}
		if ui.Width(got) > 30 {
			t.Errorf("ui.Width(%q) = %d > 30", got, ui.Width(got))
		}
	})
}
