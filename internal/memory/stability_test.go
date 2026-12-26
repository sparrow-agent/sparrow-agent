package memory

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func TestReconcileSharedIndex(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "index.db")
	var stores []*Store
	for range 2 {
		st, err := Open(path, root, "")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { st.Close() })
		stores = append(stores, st)
		for key, want := range map[string]string{"journal_mode": "wal", "busy_timeout": "5000", "synchronous": "1"} {
			var got string
			if err := st.DB().QueryRow("PRAGMA " + key).Scan(&got); err != nil || got != want {
				t.Errorf("%s=%s, %v, want %s", key, got, err, want)
			}
		}
	}
	writeFile(t, root, "anchor", "global", "notes", "a.md")
	var wg sync.WaitGroup
	for _, st := range stores {
		for range 2 {
			wg.Go(func() {
				for range 10 {
					hits, err := st.Search("anchor", SearchOptions{ReconcileFirst: true})
					if err != nil || len(hits) != 1 {
						t.Errorf("search: %v, %v", hits, err)
						return
					}
				}
			})
		}
	}
	for i := range 10 {
		writeFile(t, root, "new", "global", "notes", fmt.Sprintf("%d.md", i))
		if _, err := stores[1].Reconcile(); err != nil {
			t.Error(err)
		}
	}
	wg.Wait()
}

func TestReconcileRollback(t *testing.T) {
	st, root, _ := openTempWithRoots(t)
	old := writeFile(t, root, "original", "global", "old.md")
	if _, err := st.Reconcile(); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(old); err != nil {
		t.Fatal(err)
	}
	writeFile(t, root, "inserted", "global", "a.md")
	writeFile(t, root, "fail", "global", "b.md")
	if _, err := st.DB().Exec("CREATE TRIGGER reject BEFORE INSERT ON memory_index WHEN new.body='fail' BEGIN SELECT RAISE(ABORT,'fail'); END"); err != nil {
		t.Fatal(err)
	}
	if res, err := st.Reconcile(); err == nil || res != (Result{}) {
		t.Errorf("rollback: %+v, %v", res, err)
	}
	for query, want := range map[string]int{"original": 1, "inserted": 0} {
		if hits, err := st.Search(query, SearchOptions{}); err != nil || len(hits) != want {
			t.Errorf("%s after rollback: %v, %v", query, hits, err)
		}
	}
}

func TestReconcileCheckpointType(t *testing.T) {
	root := t.TempDir()
	st, err := Open(":memory:", root, "")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	p := writeFile(t, root, "---\nmetadata:\n  type: checkpoint\n---\nmarker", "sessions", "one", "checkpoint.md")
	writeFile(t, root, "---\ntype: checkpoint\n---\nmarker", "global", "notes", "typed.md")
	info, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	// A previous release already indexed the file as free.
	if _, err := st.DB().Exec("INSERT INTO memory_index(path,scope,type,body,fingerprint,last_indexed_at) VALUES(?, 'sessions','free','marker',?,0)", p, fmt.Sprintf("%d-%d", info.Size(), info.ModTime().UnixNano())); err != nil {
		t.Fatal(err)
	}
	hits, err := st.Search("marker", SearchOptions{ReconcileFirst: true, Type: "checkpoint"})
	if err != nil || len(hits) != 1 || hits[0].Path != p {
		t.Fatalf("checkpoint hits: %v, %v", hits, err)
	}
}

func TestFtsBudget(t *testing.T) {
	if got := buildFtsQuery("Alpha ALPHA alpha 配置 配置"); got != `"Alpha" OR "配置"` {
		t.Errorf("dedup: %s", got)
	}
	var raw strings.Builder
	for i := range 100 {
		fmt.Fprintf(&raw, "item%d ", i)
	}
	if got := strings.Count(buildFtsQuery(raw.String()), " OR "); got != 63 {
		t.Errorf("got %d separators", got)
	}
	if got := buildFtsQuery(strings.Repeat("x", 200<<10) + " end"); got != `"end"` {
		t.Errorf("oversized token: got %d bytes", len(got))
	}
}

func BenchmarkFts200KB(b *testing.B) {
	input := strings.Repeat("test TEST ", 20480)
	b.ReportAllocs()
	for b.Loop() {
		buildFtsQuery(input)
	}
}
