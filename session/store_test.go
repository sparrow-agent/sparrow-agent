package session_test

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/sparrow-agent/sparrow-agent/session"
)

func runStoreConformance(t *testing.T, newStore func(t *testing.T) session.Store) {
	t.Helper()

	t.Run("Create_Get_Delete_UpdateHeader", func(t *testing.T) {
		s := newStore(t)
		now := time.Date(2026, 12, 18, 9, 0, 0, 0, time.UTC)

		hdr, err := s.Create(session.Header{
			ID:        "sess-1",
			CreatedAt: now,
			UpdatedAt: now,
			Cwd:       "/proj/one",
			Model:     "claude-opus-4-8",
			Provider:  "anthropic",
		})
		if err != nil {
			t.Fatalf("Create: %v", err)
		}
		if hdr.Version != session.SchemaVersion {
			t.Errorf("Version = %d, want %d", hdr.Version, session.SchemaVersion)
		}
		if _, err := s.Create(session.Header{ID: "sess-1"}); !errors.Is(err, session.ErrSessionExists) {
			t.Errorf("duplicate Create err = %v, want ErrSessionExists", err)
		}

		if err := session.UpdateTitle(s, "sess-1", "Renamed Title"); err != nil {
			t.Fatalf("UpdateTitle: %v", err)
		}
		tr, err := s.Get("sess-1")
		if err != nil {
			t.Fatalf("Get: %v", err)
		}
		if tr.Header.Title != "Renamed Title" {
			t.Errorf("Title = %q, want Renamed Title", tr.Header.Title)
		}

		if err := s.Delete("sess-1"); err != nil {
			t.Fatalf("Delete: %v", err)
		}
		if _, err := s.Get("sess-1"); !errors.Is(err, session.ErrSessionNotFound) {
			t.Errorf("Get after Delete err = %v, want ErrSessionNotFound", err)
		}
		if err := s.Delete("sess-1"); !errors.Is(err, session.ErrSessionNotFound) {
			t.Errorf("second Delete err = %v, want ErrSessionNotFound", err)
		}
	})

	t.Run("Append_ListFilter_Fork_ResolveBranch", func(t *testing.T) {
		s := newStore(t)
		projA := filepath.Join(t.TempDir(), "proj-a")
		projB := filepath.Join(t.TempDir(), "proj-b")
		if err := os.MkdirAll(projA, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(projB, 0o755); err != nil {
			t.Fatal(err)
		}

		base := time.Date(2026, 12, 18, 8, 0, 0, 0, time.UTC)
		hA, err := s.Create(session.Header{
			ID:            "sess-a",
			CreatedAt:     base,
			UpdatedAt:     base,
			Cwd:           projA,
			Model:         "m1",
			Provider:      "p1",
			ThinkingLevel: "medium",
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.Create(session.Header{
			ID:        "sess-b",
			CreatedAt: base.Add(time.Minute),
			UpdatedAt: base.Add(time.Minute),
			Cwd:       projB,
			Model:     "m2",
			Provider:  "p2",
		}); err != nil {
			t.Fatal(err)
		}

		appended, err := s.Append(hA.ID,
			session.Entry{
				Timestamp: base.Add(2 * time.Minute),
				Type:      session.EntryTypeMessage,
				Message:   &session.Message{Role: session.RoleUser, Content: []session.ContentBlock{{Type: session.ContentTypeText, Text: "Hello   world\nfrom   projA"}}},
			},
			session.Entry{
				Timestamp:   base.Add(3 * time.Minute),
				Type:        session.EntryTypeModelChange,
				ModelChange: &session.ModelChangeData{Provider: "openai", Model: "gpt-5.4"},
			},
			session.Entry{
				Timestamp: base.Add(4 * time.Minute),
				Type:      session.EntryTypeMessage,
				Message:   &session.Message{Role: session.RoleAssistant, Content: []session.ContentBlock{{Type: session.ContentTypeText, Text: "Hi!"}}},
			},
		)
		if err != nil {
			t.Fatalf("Append: %v", err)
		}
		if len(appended) != 3 || appended[1].ParentID != appended[0].ID || appended[2].ParentID != appended[1].ID {
			t.Fatalf("appended chaining = %+v", appended)
		}

		// List filtered by projA
		listA, err := s.List(session.ListFilter{Cwd: projA})
		if err != nil {
			t.Fatalf("List(projA): %v", err)
		}
		if len(listA) != 1 || listA[0].ID != "sess-a" {
			t.Fatalf("listA = %+v", listA)
		}
		if listA[0].Title != "Hello world from projA" {
			t.Errorf("derived Title = %q", listA[0].Title)
		}
		if listA[0].Model != "gpt-5.4" || listA[0].MessageCount != 2 || listA[0].EntryCount != 3 {
			t.Errorf("summary = %+v", listA[0])
		}

		// Fork at entry[1] (model_change) inheriting Cwd and active model
		forkSum, err := s.Fork("sess-a", appended[1].ID, session.ForkOptions{})
		if err != nil {
			t.Fatalf("Fork: %v", err)
		}
		if forkSum.ParentSession != "sess-a" || forkSum.Cwd != projA || forkSum.Model != "gpt-5.4" {
			t.Errorf("forkSum = %+v", forkSum)
		}
		forkTr, err := s.Get(forkSum.ID)
		if err != nil {
			t.Fatal(err)
		}
		if len(forkTr.Entries) != 2 || forkTr.Entries[0].ID != appended[0].ID {
			t.Errorf("fork entries = %+v", forkTr.Entries)
		}

		// Empty-fromEntryID fork with explicit Cwd & Title override
		emptyFork, err := s.Fork("sess-a", "", session.ForkOptions{Cwd: projB, Title: "Clean Fork"})
		if err != nil {
			t.Fatalf("empty Fork: %v", err)
		}
		if emptyFork.Cwd != projB || emptyFork.Title != "Clean Fork" || emptyFork.EntryCount != 0 {
			t.Errorf("emptyFork = %+v", emptyFork)
		}

		// Append to missing session -> ErrSessionNotFound
		if _, err := s.Append("missing", session.Entry{Type: session.EntryTypeMessage, Message: &session.Message{Role: session.RoleUser}}); !errors.Is(err, session.ErrSessionNotFound) {
			t.Errorf("Append missing err = %v, want ErrSessionNotFound", err)
		}

		// ResolveBranch
		res, err := s.ResolveBranch("sess-a", "")
		if err != nil {
			t.Fatalf("ResolveBranch: %v", err)
		}
		if res.LeafID != appended[2].ID || len(res.ContextEntries) != 2 {
			t.Errorf("res = %+v", res)
		}

		// Export via Store
		var mdBuf bytes.Buffer
		if err := s.Export("sess-a", &mdBuf, session.ExportOptions{Format: session.FormatMarkdown}); err != nil {
			t.Fatalf("Export: %v", err)
		}
		if mdBuf.Len() == 0 {
			t.Error("Export produced empty markdown")
		}
	})
}

func TestStoreConformance(t *testing.T) {
	t.Run("FileStore", func(t *testing.T) {
		runStoreConformance(t, func(t *testing.T) session.Store {
			fs, err := session.NewFileStore(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			return fs
		})
	})
	t.Run("MemoryStore", func(t *testing.T) {
		runStoreConformance(t, func(t *testing.T) session.Store {
			return session.NewMemoryStore()
		})
	})
}

func TestFileStoreMtimeCacheAndInvalidation(t *testing.T) {
	dir := t.TempDir()
	fs, err := session.NewFileStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 18, 9, 0, 0, 0, time.UTC)
	if _, err := fs.Create(session.Header{ID: "cached", CreatedAt: now, UpdatedAt: now}); err != nil {
		t.Fatal(err)
	}
	// First List populates cache
	sums, err := fs.List(session.ListFilter{IncludeAll: true})
	if err != nil || len(sums) != 1 || sums[0].Title != "cached" {
		t.Fatalf("first List = %+v, err=%v", sums, err)
	}

	// Simulate an external writer appending a user message to the file (size + mtime change)
	path := filepath.Join(dir, session.FileName("cached"))
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	line := `{"id":"e1","timestamp":"2026-12-18T09:05:00Z","type":"message","message":{"role":"user","content":[{"type":"text","text":"external append"}],"timestamp":1797584700000}}` + "\n"
	if _, err := f.WriteString(line); err != nil {
		f.Close()
		t.Fatal(err)
	}
	f.Close()

	sums2, err := fs.List(session.ListFilter{IncludeAll: true})
	if err != nil || len(sums2) != 1 {
		t.Fatalf("second List = %+v, err=%v", sums2, err)
	}
	if sums2[0].Title != "external append" || sums2[0].MessageCount != 1 {
		t.Errorf("cache did not invalidate on external write: %+v", sums2[0])
	}

	// External file deletion prunes cache
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	sums3, err := fs.List(session.ListFilter{IncludeAll: true})
	if err != nil || len(sums3) != 0 {
		t.Fatalf("third List after external delete = %+v, err=%v", sums3, err)
	}
}

func TestFileStoreConcurrentRace(t *testing.T) {
	fs, err := session.NewFileStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	const workers = 6
	const ops = 10

	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			id := fmt.Sprintf("worker-%d", w)
			if _, err := fs.Create(session.Header{ID: id, Cwd: "/proj"}); err != nil {
				t.Errorf("Create(%s): %v", id, err)
				return
			}
			var prev string
			for i := 0; i < ops; i++ {
				res, err := fs.Append(id, session.Entry{
					ParentID: prev,
					Type:     session.EntryTypeMessage,
					Message: &session.Message{
						Role:    session.RoleUser,
						Content: []session.ContentBlock{{Type: session.ContentTypeText, Text: fmt.Sprintf("msg-%d-%d", w, i)}},
					},
				})
				if err != nil {
					t.Errorf("Append(%s): %v", id, err)
					return
				}
				prev = res[0].ID
				if i%3 == 0 {
					if _, err := fs.List(session.ListFilter{Cwd: "/proj"}); err != nil {
						t.Errorf("List: %v", err)
					}
					if _, err := fs.Get(id); err != nil {
						t.Errorf("Get(%s): %v", id, err)
					}
				}
			}
			if _, err := fs.Fork(id, prev, session.ForkOptions{}); err != nil {
				t.Errorf("Fork(%s): %v", id, err)
			}
		}(w)
	}
	wg.Wait()

	all, err := fs.List(session.ListFilter{IncludeAll: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != workers*2 {
		t.Errorf("total sessions = %d, want %d", len(all), workers*2)
	}
}

func TestMissingCwdErrorContract(t *testing.T) {
	cause := os.ErrNotExist
	err := &session.MissingCwdError{
		SessionID:   "s1",
		OriginalCwd: "/gone/dir",
		Cause:       cause,
	}
	if !errors.Is(err, session.ErrMissingCwd) {
		t.Error("errors.Is(err, ErrMissingCwd) = false, want true")
	}
	if !errors.Is(err, os.ErrNotExist) {
		t.Error("errors.Is(err, os.ErrNotExist) = false, want true")
	}
	var target *session.MissingCwdError
	if !errors.As(err, &target) || target.OriginalCwd != "/gone/dir" {
		t.Errorf("errors.As failed: %+v", target)
	}
}

func TestDefaultDirRespectsSparrowHome(t *testing.T) {
	custom := filepath.Join(t.TempDir(), "custom-sparrow")
	t.Setenv("SPARROW_HOME", custom)
	dir, err := session.DefaultDir()
	if err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(custom, "sessions")
	if dir != want {
		t.Errorf("DefaultDir() = %q, want %q", dir, want)
	}
}

func TestFileStoreWriteTranscriptAtomic(t *testing.T) {
	fs, err := session.NewFileStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 18, 9, 0, 0, 0, time.UTC)
	if _, err := fs.Create(session.Header{ID: "atomic-1", CreatedAt: now, UpdatedAt: now, Title: "original"}); err != nil {
		t.Fatal(err)
	}
	if _, err := fs.Append("atomic-1", session.Entry{
		ID:      "e1",
		Type:    session.EntryTypeMessage,
		Message: &session.Message{Role: session.RoleUser, Content: []session.ContentBlock{{Type: session.ContentTypeText, Text: "keep me"}}},
	}); err != nil {
		t.Fatal(err)
	}

	// Attempting to overwrite with an invalid entry must fail BEFORE touching disk.
	err = fs.WriteTranscript(
		session.Header{ID: "atomic-1", CreatedAt: now, UpdatedAt: now, Title: "broken"},
		[]session.Entry{{ID: "bad", Type: session.EntryType("unknown")}},
	)
	if err == nil {
		t.Fatal("WriteTranscript with invalid entry succeeded, want error")
	}

	tr, err := fs.Get("atomic-1")
	if err != nil {
		t.Fatalf("Get after failed WriteTranscript: %v", err)
	}
	if tr.Header.Title != "original" || len(tr.Entries) != 1 || tr.Entries[0].ID != "e1" {
		t.Fatalf("existing session corrupted after failed WriteTranscript: %+v", tr)
	}

	// Valid WriteTranscript atomically replaces header & entries and refreshes List cache.
	if err := fs.WriteTranscript(
		session.Header{ID: "atomic-1", CreatedAt: now, UpdatedAt: now.Add(time.Minute), Title: "replaced"},
		[]session.Entry{
			{ID: "r1", Type: session.EntryTypeMessage, Message: &session.Message{Role: session.RoleUser, Content: []session.ContentBlock{{Type: session.ContentTypeText, Text: "new"}}}},
		},
	); err != nil {
		t.Fatalf("WriteTranscript valid: %v", err)
	}
	sums, err := fs.List(session.ListFilter{IncludeAll: true})
	if err != nil || len(sums) != 1 || sums[0].Title != "replaced" || sums[0].LeafID != "r1" {
		t.Fatalf("List after WriteTranscript = %+v, err=%v", sums, err)
	}
}

func TestFileStoreAppendMigratesLegacyV1V2AndDeterministicIDs(t *testing.T) {
	dir := t.TempDir()
	fs, err := session.NewFileStore(dir)
	if err != nil {
		t.Fatal(err)
	}

	v2 := `{"version":2,"id":"legacy-v2","createdAt":"2026-07-10T00:00:00Z","updatedAt":"2026-07-10T00:00:00Z"}` + "\n" +
		`{"role":"user","content":[{"type":"text","text":"first"}]}` + "\n" +
		`{"role":"assistant","content":[{"type":"text","text":"second"}],"stopReason":"end_turn"}` + "\n"
	if err := os.WriteFile(filepath.Join(dir, session.FileName("legacy-v2")), []byte(v2), 0o600); err != nil {
		t.Fatal(err)
	}

	// Repeated Get calls on an un-migrated v2 file must produce identical entry IDs.
	tr1, err := fs.Get("legacy-v2")
	if err != nil {
		t.Fatal(err)
	}
	tr2, err := fs.Get("legacy-v2")
	if err != nil {
		t.Fatal(err)
	}
	if len(tr1.Entries) != 2 || tr1.LeafID != tr2.LeafID || tr1.Entries[0].ID != tr2.Entries[0].ID {
		t.Fatalf("legacy IDs not deterministic: %+v vs %+v", tr1.Entries, tr2.Entries)
	}

	// Appending onto v2 atomically migrates the file to Schema v4 and keeps parent chain intact.
	appended, err := fs.Append("legacy-v2", session.Entry{
		ParentID: tr1.LeafID,
		Type:     session.EntryTypeMessage,
		Message: &session.Message{
			Role:    session.RoleUser,
			Content: []session.ContentBlock{{Type: session.ContentTypeText, Text: "third"}},
		},
	})
	if err != nil {
		t.Fatalf("Append onto v2: %v", err)
	}

	// Subsequent append uses fast v4 O_APPEND path cleanly.
	if _, err := fs.Append("legacy-v2", session.Entry{
		ParentID: appended[0].ID,
		Type:     session.EntryTypeMessage,
		Message: &session.Message{
			Role:    session.RoleAssistant,
			Content: []session.ContentBlock{{Type: session.ContentTypeText, Text: "fourth"}},
		},
	}); err != nil {
		t.Fatalf("second Append after migration: %v", err)
	}

	trAfter, err := fs.Get("legacy-v2")
	if err != nil {
		t.Fatalf("Get after migration: %v", err)
	}
	if trAfter.Header.Version != session.SchemaVersion {
		t.Errorf("migrated Version = %d, want %d", trAfter.Header.Version, session.SchemaVersion)
	}
	if len(trAfter.Entries) != 4 {
		t.Fatalf("entries = %d, want 4", len(trAfter.Entries))
	}
	res, err := fs.ResolveBranch("legacy-v2", "")
	if err != nil {
		t.Fatalf("ResolveBranch after migration: %v", err)
	}
	if len(res.ContextEntries) != 4 {
		t.Errorf("ContextEntries = %d, want 4 (broken parent chain?)", len(res.ContextEntries))
	}
}

func TestFileStoreHighConcurrencyAutoIDAndFork(t *testing.T) {
	dir := t.TempDir()
	fs1, err := session.NewFileStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	fs2, err := session.NewFileStore(dir)
	if err != nil {
		t.Fatal(err)
	}

	// Seed a source session for concurrent Fork stress testing.
	src, err := fs1.Create(session.Header{Model: "m", Provider: "p", Cwd: "/proj"})
	if err != nil {
		t.Fatal(err)
	}
	appended, err := fs1.Append(src.ID, session.Entry{
		Type: session.EntryTypeMessage,
		Message: &session.Message{
			Role:    session.RoleUser,
			Content: []session.ContentBlock{{Type: session.ContentTypeText, Text: "seed"}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	leafID := appended[0].ID

	const workers = 40
	var wg sync.WaitGroup
	ids := make(chan string, workers*2)
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			st := fs1
			if w%2 == 1 {
				st = fs2
			}
			created, err := st.Create(session.Header{Model: "m", Provider: "p"})
			if err != nil {
				t.Errorf("worker %d Create: %v", w, err)
				return
			}
			ids <- created.ID

			forked, err := st.Fork(src.ID, leafID, session.ForkOptions{})
			if err != nil {
				t.Errorf("worker %d Fork: %v", w, err)
				return
			}
			ids <- forked.ID
		}(w)
	}
	wg.Wait()
	close(ids)

	seen := make(map[string]bool, workers*2)
	for id := range ids {
		if id == "" {
			t.Error("allocated empty session id")
		}
		if seen[id] {
			t.Errorf("duplicate session id allocated: %s", id)
		}
		seen[id] = true
	}
	if len(seen) != workers*2 {
		t.Fatalf("unique ids = %d, want %d", len(seen), workers*2)
	}
}

func TestFileStoreCacheInvalidatedOnNonLinearBranchAppend(t *testing.T) {
	dir := t.TempDir()
	fs, err := session.NewFileStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	ms := session.NewMemoryStore()

	now := time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC)
	hdr := session.Header{
		ID:            "cache-branch-1",
		CreatedAt:     now,
		UpdatedAt:     now,
		Cwd:           "/proj",
		Model:         "model-A",
		Provider:      "anthropic",
		ThinkingLevel: "low",
	}
	seedEntries := []session.Entry{
		{
			ID:        "u1",
			Timestamp: now.Add(time.Second),
			Type:      session.EntryTypeMessage,
			Message: &session.Message{
				Role:    session.RoleUser,
				Content: []session.ContentBlock{{Type: session.ContentTypeText, Text: "root user"}},
			},
		},
		{
			ID:          "mc1",
			ParentID:    "u1",
			Timestamp:   now.Add(2 * time.Second),
			Type:        session.EntryTypeModelChange,
			ModelChange: &session.ModelChangeData{Provider: "openai", Model: "model-B"},
		},
		{
			ID:                  "tc1",
			ParentID:            "mc1",
			Timestamp:           now.Add(3 * time.Second),
			Type:                session.EntryTypeThinkingLevelChange,
			ThinkingLevelChange: &session.ThinkingLevelChangeData{Level: "high"},
		},
		{
			ID:        "a1",
			ParentID:  "tc1",
			Timestamp: now.Add(4 * time.Second),
			Type:      session.EntryTypeMessage,
			Message: &session.Message{
				Role:    session.RoleAssistant,
				Content: []session.ContentBlock{{Type: session.ContentTypeText, Text: "branch A reply"}},
			},
		},
	}

	for _, st := range []session.Store{fs, ms} {
		if _, err := st.Create(hdr); err != nil {
			t.Fatal(err)
		}
		if _, err := st.Append(hdr.ID, seedEntries...); err != nil {
			t.Fatal(err)
		}
	}

	// Warm the FileStore cache; active branch at a1 has model-B / openai / high.
	warmA, err := fs.List(session.ListFilter{IncludeAll: true})
	if err != nil || len(warmA) != 1 {
		t.Fatalf("warmA List = %+v, err=%v", warmA, err)
	}
	if warmA[0].Model != "model-B" || warmA[0].Provider != "openai" || warmA[0].ThinkingLevel != "high" || warmA[0].LeafID != "a1" {
		t.Fatalf("unexpected warmA summary: %+v", warmA[0])
	}

	// Branch off historical node u1 (before mc1/tc1); cached.summary.LeafID is a1 != u1.
	branchEntry := session.Entry{
		ID:        "b1",
		ParentID:  "u1",
		Timestamp: now.Add(5 * time.Second),
		Type:      session.EntryTypeMessage,
		Message: &session.Message{
			Role:    session.RoleUser,
			Content: []session.ContentBlock{{Type: session.ContentTypeText, Text: "switch back to u1 branch"}},
		},
	}
	for _, st := range []session.Store{fs, ms} {
		if _, err := st.Append(hdr.ID, branchEntry); err != nil {
			t.Fatal(err)
		}
	}

	warmB, err := fs.List(session.ListFilter{IncludeAll: true})
	if err != nil || len(warmB) != 1 {
		t.Fatalf("warmB List = %+v, err=%v", warmB, err)
	}
	cold, err := session.NewFileStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	coldB, err := cold.List(session.ListFilter{IncludeAll: true})
	if err != nil || len(coldB) != 1 {
		t.Fatalf("coldB List = %+v, err=%v", coldB, err)
	}
	memB, err := ms.List(session.ListFilter{IncludeAll: true})
	if err != nil || len(memB) != 1 {
		t.Fatalf("memB List = %+v, err=%v", memB, err)
	}
	if warmB[0].Model != "model-A" || warmB[0].Provider != "anthropic" || warmB[0].ThinkingLevel != "low" {
		t.Errorf("warm cache retained stale model/provider/thinking after branch switch: %+v", warmB[0])
	}
	if warmB[0].Model != coldB[0].Model || warmB[0].Provider != coldB[0].Provider || warmB[0].ThinkingLevel != coldB[0].ThinkingLevel ||
		warmB[0].Model != memB[0].Model || warmB[0].LeafID != memB[0].LeafID {
		t.Errorf("warm/cold/mem mismatch: warm=%+v cold=%+v mem=%+v", warmB[0], coldB[0], memB[0])
	}

	// Switch back onto branch A (mc1 -> tc1 -> a1) with a model_change, warm cache, then append a Reset (ParentID: "") root branch.
	if _, err := fs.Append(hdr.ID, session.Entry{
		ID:          "mc2",
		ParentID:    "b1",
		Timestamp:   now.Add(6 * time.Second),
		Type:        session.EntryTypeModelChange,
		ModelChange: &session.ModelChangeData{Provider: "openai", Model: "model-C"},
	}); err != nil {
		t.Fatal(err)
	}
	warmC, err := fs.List(session.ListFilter{IncludeAll: true})
	if err != nil || warmC[0].Model != "model-C" {
		t.Fatalf("warmC = %+v, err=%v", warmC, err)
	}

	if _, err := fs.Append(hdr.ID, session.Entry{
		ID:        "r2",
		ParentID:  "",
		Timestamp: now.Add(7 * time.Second),
		Type:      session.EntryTypeMessage,
		Message: &session.Message{
			Role:    session.RoleUser,
			Content: []session.ContentBlock{{Type: session.ContentTypeText, Text: "fresh reset root"}},
		},
	}); err != nil {
		t.Fatal(err)
	}
	warmRoot, err := fs.List(session.ListFilter{IncludeAll: true})
	if err != nil || len(warmRoot) != 1 {
		t.Fatal(err)
	}
	if warmRoot[0].Model != "model-A" || warmRoot[0].Provider != "anthropic" || warmRoot[0].ThinkingLevel != "low" || warmRoot[0].LeafID != "r2" {
		t.Errorf("warm cache after Reset append = %+v, want header config model-A/anthropic/low leaf=r2", warmRoot[0])
	}
}

func TestFileStoreListCachedNormalizedCwdAndSymlink(t *testing.T) {
	fs, err := session.NewFileStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	realDir := filepath.Join(t.TempDir(), "real-proj")
	otherDir := filepath.Join(t.TempDir(), "other-proj")
	if err := os.MkdirAll(realDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(otherDir, 0o755); err != nil {
		t.Fatal(err)
	}

	aliasDir := filepath.Join(t.TempDir(), "alias-proj")
	filterAlias := filepath.Join(realDir, ".", "")
	if err := os.Symlink(realDir, aliasDir); err == nil {
		filterAlias = aliasDir
	}

	if _, err := fs.Create(session.Header{ID: "cwd-sess", Cwd: realDir}); err != nil {
		t.Fatal(err)
	}

	// Cold cache List with alias / symlink Cwd.
	coldMatch, err := fs.List(session.ListFilter{Cwd: filterAlias})
	if err != nil || len(coldMatch) != 1 || coldMatch[0].ID != "cwd-sess" {
		t.Fatalf("cold List(Cwd=%q) = %+v, err=%v", filterAlias, coldMatch, err)
	}
	// Warm cache List with alias / symlink Cwd.
	warmMatch, err := fs.List(session.ListFilter{Cwd: filterAlias})
	if err != nil || len(warmMatch) != 1 || warmMatch[0].ID != "cwd-sess" {
		t.Fatalf("warm List(Cwd=%q) = %+v, err=%v", filterAlias, warmMatch, err)
	}

	// UpdateHeader changes Cwd; cached normalizedCwd must refresh accordingly.
	if err := fs.UpdateHeader("cwd-sess", func(h *session.Header) error {
		h.Cwd = otherDir
		return nil
	}); err != nil {
		t.Fatalf("UpdateHeader: %v", err)
	}
	afterOldFilter, err := fs.List(session.ListFilter{Cwd: filterAlias})
	if err != nil || len(afterOldFilter) != 0 {
		t.Fatalf("List with old Cwd after UpdateHeader = %+v, err=%v", afterOldFilter, err)
	}
	afterNewFilter, err := fs.List(session.ListFilter{Cwd: otherDir})
	if err != nil || len(afterNewFilter) != 1 || afterNewFilter[0].ID != "cwd-sess" {
		t.Fatalf("List with new Cwd after UpdateHeader = %+v, err=%v", afterNewFilter, err)
	}
}

func TestFileStoreCreateDeleteCycleConcurrentStripedLocks(t *testing.T) {
	fs, err := session.NewFileStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	const workers = 16
	const perWorker = 15 // 240 sessions total

	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < perWorker; i++ {
				id := fmt.Sprintf("cycle-%d-%d", w, i)
				if _, err := fs.Create(session.Header{ID: id, Cwd: "/proj"}); err != nil {
					t.Errorf("Create(%s): %v", id, err)
					return
				}
				if _, err := fs.Append(id, session.Entry{
					Type: session.EntryTypeMessage,
					Message: &session.Message{
						Role:    session.RoleUser,
						Content: []session.ContentBlock{{Type: session.ContentTypeText, Text: "ping"}},
					},
				}); err != nil {
					t.Errorf("Append(%s): %v", id, err)
					return
				}
				if err := fs.Delete(id); err != nil {
					t.Errorf("Delete(%s): %v", id, err)
					return
				}
			}
		}(w)
	}
	wg.Wait()

	remaining, err := fs.List(session.ListFilter{IncludeAll: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(remaining) != 0 {
		t.Errorf("remaining sessions = %d, want 0", len(remaining))
	}
}

func TestStoreForkPreservesModelAlias(t *testing.T) {
	run := func(t *testing.T, s session.Store) {
		t.Helper()
		now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
		hdr := session.Header{
			ID:         "alias-src",
			Connection: "primary", BaseURL: "https://primary.example", Protocol: "anthropic",
			Model:      "claude-fable-5-2",
			ModelAlias: "anthropic",
			Provider:   "anthropic",
			CreatedAt:  now,
			UpdatedAt:  now,
		}
		if _, err := s.Create(hdr); err != nil {
			t.Fatalf("Create: %v", err)
		}
		appended, err := s.Append("alias-src",
			session.Entry{
				ID:        "e1",
				Timestamp: now,
				Type:      session.EntryTypeMessage,
				Message:   &session.Message{Role: session.RoleUser, Content: []session.ContentBlock{{Type: session.ContentTypeText, Text: "hi"}}},
			},
			session.Entry{
				ID:        "mc1",
				ParentID:  "e1",
				Timestamp: now.Add(time.Second),
				Type:      session.EntryTypeModelChange,
				ModelChange: &session.ModelChangeData{
					Provider:   "minimax-cn",
					Model:      "custom-m",
					ModelAlias: "minimax-cn/custom-m",
				},
			},
			session.Entry{
				ID:        "mc2",
				ParentID:  "mc1",
				Timestamp: now.Add(2 * time.Second),
				Type:      session.EntryTypeModelChange,
				ModelChange: &session.ModelChangeData{
					Provider: "openai",
					Model:    "gpt-5.4",
				},
			},
		)
		if err != nil {
			t.Fatalf("Append: %v", err)
		}

		// Fork from empty inherits header ModelAlias.
		fEmpty, err := s.Fork("alias-src", "", session.ForkOptions{})
		if err != nil {
			t.Fatalf("Fork empty: %v", err)
		}
		trEmpty, err := s.Get(fEmpty.ID)
		if err != nil {
			t.Fatal(err)
		}
		if trEmpty.Header.Connection != "primary" || trEmpty.Header.BaseURL == "" || trEmpty.Header.Protocol == "" {
			t.Error("lost matching connection")
		}
		if trEmpty.Header.ModelAlias != "anthropic" {
			t.Errorf("empty fork ModelAlias = %q, want anthropic", trEmpty.Header.ModelAlias)
		}

		// Fork at mc1 preserves minimax-cn/custom-m alias.
		fAlias, err := s.Fork("alias-src", appended[1].ID, session.ForkOptions{})
		if err != nil {
			t.Fatalf("Fork mc1: %v", err)
		}
		trAlias, err := s.Get(fAlias.ID)
		if err != nil {
			t.Fatal(err)
		}
		if trAlias.Header.Connection != "" || trAlias.Header.BaseURL != "" || trAlias.Header.Protocol != "" {
			t.Error("kept stale connection")
		}
		if trAlias.Header.Model != "custom-m" || trAlias.Header.ModelAlias != "minimax-cn/custom-m" {
			t.Errorf("mc1 fork = (%q, %q), want (custom-m, minimax-cn/custom-m)", trAlias.Header.Model, trAlias.Header.ModelAlias)
		}

		// Fork at mc2 clears alias.
		fCanon, err := s.Fork("alias-src", appended[2].ID, session.ForkOptions{})
		if err != nil {
			t.Fatalf("Fork mc2: %v", err)
		}
		trCanon, err := s.Get(fCanon.ID)
		if err != nil {
			t.Fatal(err)
		}
		if trCanon.Header.Model != "gpt-5.4" || trCanon.Header.ModelAlias != "" {
			t.Errorf("mc2 fork = (%q, %q), want (gpt-5.4, \"\")", trCanon.Header.Model, trCanon.Header.ModelAlias)
		}
	}

	t.Run("FileStore", func(t *testing.T) {
		fs, err := session.NewFileStore(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		run(t, fs)
	})
	t.Run("MemoryStore", func(t *testing.T) {
		run(t, session.NewMemoryStore())
	})
}

func TestForkToolIsolation(t *testing.T) {
	disk, err := session.NewFileStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for name, s := range map[string]session.Store{"memory": session.NewMemoryStore(), "disk": disk} {
		t.Run(name, func(t *testing.T) {
			tools := []string{"read"}
			h, err := s.Create(session.Header{ID: "restricted", ActiveTools: tools, HasActiveTools: true})
			if err != nil {
				t.Fatal(err)
			}
			tools[0] = "bash"
			h.ActiveTools[0] = "write"
			tr, err := s.Get("restricted")
			if err != nil {
				t.Fatal(err)
			}
			if len(tr.Header.ActiveTools) != 1 || tr.Header.ActiveTools[0] != "read" {
				t.Fatalf("Create alias: %+v", tr.Header)
			}
			tr.Header.ActiveTools[0] = "edit"
			tools = []string{"read"}
			if err := s.UpdateHeader("restricted", func(h *session.Header) error {
				if h.ActiveTools[0] != "read" {
					t.Fatal("Get alias")
				}
				h.ActiveTools = tools
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			tools[0] = "bash"
			fork, err := s.Fork("restricted", "", session.ForkOptions{})
			if err != nil {
				t.Fatal(err)
			}
			copy, err := s.Get(fork.ID)
			if err != nil {
				t.Fatal(err)
			}
			if !copy.Header.HasActiveTools || len(copy.Header.ActiveTools) != 1 || copy.Header.ActiveTools[0] != "read" {
				t.Fatalf("fork permissions: %+v", copy.Header)
			}
		})
	}
}

func TestForkInheritsToolChangesAtLeaf(t *testing.T) {
	disk, err := session.NewFileStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for name, store := range map[string]session.Store{"memory": session.NewMemoryStore(), "disk": disk} {
		t.Run(name, func(t *testing.T) {
			if _, err := store.Create(session.Header{ID: "source", ActiveTools: []string{"bash", "read"}, HasActiveTools: true}); err != nil {
				t.Fatal(err)
			}
			for _, tc := range []struct {
				id, payload string
				want        []string
			}{
				{"readOnly", `{"tools":["read"]}`, []string{"read"}},
				{"none", `{"tools":[]}`, nil},
			} {
				if _, err := store.Append("source", session.Entry{ID: tc.id, Type: session.EntryTypeCustom, Custom: &session.CustomData{CustomType: session.ToolSetCustomType, Data: []byte(tc.payload)}}); err != nil {
					t.Fatal(err)
				}
				parent := "source"
				for _, leaf := range []string{tc.id, ""} {
					child, err := store.Fork(parent, leaf, session.ForkOptions{})
					if err != nil {
						t.Fatal(err)
					}
					tr, err := store.Get(child.ID)
					if err != nil {
						t.Fatal(err)
					}
					if !tr.Header.HasActiveTools || !slices.Equal(tr.Header.ActiveTools, tc.want) {
						t.Fatalf("fork %s at %q: %+v", parent, leaf, tr.Header)
					}
					parent = child.ID
				}
			}
		})
	}
}
