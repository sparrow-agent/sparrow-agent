package memory

import (
	"database/sql"
	"path/filepath"
	"testing"
)

func TestLegacyMemoryIndexMigratesRecallColumns(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "index.db")
	raw, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	_, err = raw.Exec(`CREATE TABLE memory_index (
  id INTEGER PRIMARY KEY,
  path TEXT NOT NULL UNIQUE,
  scope TEXT NOT NULL,
  scope_id TEXT NOT NULL DEFAULT '',
  type TEXT NOT NULL,
  body TEXT NOT NULL,
  fingerprint TEXT NOT NULL,
  last_indexed_at INTEGER NOT NULL
)`)
	if err != nil {
		t.Fatal(err)
	}
	if err := raw.Close(); err != nil {
		t.Fatal(err)
	}

	for pass := 0; pass < 2; pass++ {
		st, err := Open(dbPath, dir, "")
		if err != nil {
			t.Fatalf("Open pass %d: %v", pass, err)
		}
		var rowsCount int
		if err := st.db.QueryRow(`SELECT COUNT(*) FROM memory_index`).Scan(&rowsCount); err != nil {
			t.Fatal(err)
		}
		stats, err := st.RecallStats()
		if err != nil || len(stats) != 0 {
			t.Fatalf("RecallStats on fresh columns = %v, %v", stats, err)
		}
		st.Close()
	}
}

func TestSearchRecallStatsAndNoRecordRecall(t *testing.T) {
	st, root, _ := openTempWithRoots(t)
	p := seedSearchCorpus(t, st, root)

	res, err := st.Search("permission deadlock", SearchOptions{ScoreFloor: -1})
	if err != nil {
		t.Fatal(err)
	}
	if len(res) == 0 {
		t.Fatal("expected hits")
	}
	stats, err := st.RecallStats()
	if err != nil {
		t.Fatal(err)
	}
	rarePath := filepath.Clean(p["rare"])
	stEntry, ok := stats[rarePath]
	if !ok || stEntry.Count != 1 || stEntry.LastRecalledAt.IsZero() {
		t.Fatalf("expected 1 recall for %s, got %+v (ok=%v)", rarePath, stEntry, ok)
	}

	// Reconcile updates must not reset recall counters on unchanged content.
	if _, err := st.Reconcile(); err != nil {
		t.Fatal(err)
	}
	res, err = st.Search("permission deadlock", SearchOptions{ScoreFloor: -1, NoRecordRecall: true})
	if err != nil || len(res) == 0 {
		t.Fatalf("NoRecordRecall search: %v, %v", res, err)
	}
	stats, err = st.RecallStats()
	if err != nil {
		t.Fatal(err)
	}
	if got := stats[rarePath].Count; got != 1 {
		t.Fatalf("NoRecordRecall changed count to %d, want 1", got)
	}

	if _, err := st.Search("permission deadlock", SearchOptions{ScoreFloor: -1}); err != nil {
		t.Fatal(err)
	}
	stats, _ = st.RecallStats()
	if got := stats[rarePath].Count; got != 2 {
		t.Fatalf("second normal search count = %d, want 2", got)
	}

	var nilStore *Store
	empty, err := nilStore.RecallStats()
	if err != nil || len(empty) != 0 {
		t.Fatalf("nil store RecallStats = %v, %v", empty, err)
	}
}
