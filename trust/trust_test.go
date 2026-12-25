package trust_test

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/sparrow-agent/sparrow-agent/trust"
)

func TestDecisionJSONRoundTrip(t *testing.T) {
	cases := []struct {
		dec  trust.Decision
		want string
	}{
		{trust.Undecided, `"undecided"`},
		{trust.Trusted, `"trusted"`},
		{trust.Untrusted, `"untrusted"`},
	}
	for _, tc := range cases {
		b, err := json.Marshal(tc.dec)
		if err != nil {
			t.Fatalf("Marshal(%v): %v", tc.dec, err)
		}
		if string(b) != tc.want {
			t.Fatalf("Marshal(%v) = %s, want %s", tc.dec, b, tc.want)
		}
		var got trust.Decision
		if err := json.Unmarshal(b, &got); err != nil {
			t.Fatalf("Unmarshal(%s): %v", b, err)
		}
		if got != tc.dec {
			t.Fatalf("Unmarshal(%s) = %v, want %v", b, got, tc.dec)
		}
	}

	var fromNull trust.Decision
	if err := json.Unmarshal([]byte("null"), &fromNull); err != nil || fromNull != trust.Undecided {
		t.Fatalf("Unmarshal(null) = (%v, %v), want (Undecided, nil)", fromNull, err)
	}
	var fromBad trust.Decision
	if err := json.Unmarshal([]byte(`"bogus"`), &fromBad); err == nil {
		t.Fatal("Unmarshal(bogus) should fail")
	}
}

func TestManagerDiskAndLegacyCompat(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "trust.json")

	// Seed legacy CLI trust.json with true, false, and explicit null.
	root := filepath.Join(dir, "proj")
	sub := filepath.Join(root, "sub")
	other := filepath.Join(dir, "other")
	raw := fmt.Sprintf(`{%q:true,%q:false,%q:null}`, root, sub, other)
	if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}

	mgr, err := trust.NewManager(path)
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}

	// Ancestor lookup: sub overrides root; deep under root inherits root.
	if got := mgr.NearestDecision(filepath.Join(root, "deep", "dir")); !got.Found || got.Decision != trust.Trusted || got.Path != root {
		t.Fatalf("NearestDecision(deep) = %+v, want Trusted at %s", got, root)
	}
	if !mgr.IsTrusted(filepath.Join(root, "deep")) {
		t.Fatal("IsTrusted(deep) = false, want true")
	}
	if got := mgr.NearestDecision(filepath.Join(sub, "child")); !got.Found || got.Decision != trust.Untrusted || got.Path != sub {
		t.Fatalf("NearestDecision(sub/child) = %+v, want Untrusted at %s", got, sub)
	}
	if mgr.IsTrusted(sub) {
		t.Fatal("IsTrusted(sub) = true, want false")
	}

	// Exact lookup.
	if dec, ok := mgr.DecisionFor(other); !ok || dec != trust.Undecided {
		t.Fatalf("DecisionFor(other) = (%v, %v), want (Undecided, true)", dec, ok)
	}
	if _, ok := mgr.DecisionFor(filepath.Join(root, "deep")); ok {
		t.Fatal("DecisionFor(deep) should not walk ancestors")
	}

	// List must be sorted ascending by Path and include explicit null as Undecided.
	entries := mgr.List()
	if len(entries) != 3 {
		t.Fatalf("List len = %d, want 3: %+v", len(entries), entries)
	}
	for i := 1; i < len(entries); i++ {
		if entries[i-1].Path >= entries[i].Path {
			t.Fatalf("List not sorted: %+v", entries)
		}
	}

	// Forget removes entry and persists cleanly.
	if err := mgr.Forget(sub); err != nil {
		t.Fatalf("Forget(sub): %v", err)
	}
	if !mgr.IsTrusted(sub) {
		t.Fatal("after Forget(sub), sub should inherit Trusted from root")
	}

	// Reload from disk verifies persistence.
	reloaded, err := trust.NewManager(path)
	if err != nil {
		t.Fatalf("reload NewManager: %v", err)
	}
	if !reloaded.IsTrusted(sub) {
		t.Fatal("reloaded manager should reflect Forget(sub)")
	}
}

func TestManagerConcurrentAtomicWrites(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "trust.json")
	mgr, err := trust.NewManager(path)
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}

	var wg sync.WaitGroup
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			p := filepath.Join(dir, fmt.Sprintf("repo-%d", idx))
			if err := mgr.SetDecision(p, trust.Trusted); err != nil {
				t.Errorf("SetDecision(%s): %v", p, err)
			}
			_ = mgr.IsTrusted(p)
			_ = mgr.List()
		}(i)
	}
	wg.Wait()

	reloaded, err := trust.NewManager(path)
	if err != nil {
		t.Fatalf("reloaded NewManager after concurrent writes: %v", err)
	}
	if got := len(reloaded.List()); got != 12 {
		t.Fatalf("reloaded entry count = %d, want 12", got)
	}
}

func TestMemoryManagerZeroDiskIO(t *testing.T) {
	mgr := trust.NewMemoryManager()
	if err := mgr.SetDecision("/tmp/project-a", trust.Trusted); err != nil {
		t.Fatalf("SetDecision: %v", err)
	}
	if !mgr.IsTrusted("/tmp/project-a/sub") {
		t.Fatal("expected /tmp/project-a/sub to be trusted in memory")
	}
	if err := mgr.Forget("/tmp/project-a"); err != nil {
		t.Fatalf("Forget: %v", err)
	}
	if mgr.IsTrusted("/tmp/project-a") {
		t.Fatal("expected /tmp/project-a to be forgotten")
	}
}

func TestFailedSavePreservesDecisions(t *testing.T) {
	path := filepath.Join(t.TempDir(), "trust.json")
	m, err := trust.NewManager(path)
	if err != nil {
		t.Fatal(err)
	}
	if err = m.SetDecision("blocked", trust.Untrusted); err != nil {
		t.Fatal(err)
	}
	if err = os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err = os.Mkdir(path, 0700); err != nil {
		t.Fatal(err)
	}
	if m.SetDecision("new", trust.Trusted) == nil || m.SetDecision("blocked", trust.Trusted) == nil || m.Forget("blocked") == nil {
		t.Fatal("expected save failure")
	}
	if _, ok := m.DecisionFor("new"); ok {
		t.Fatal("failed grant became visible")
	}
	if d, ok := m.DecisionFor("blocked"); !ok || d != trust.Untrusted {
		t.Fatal(d, ok)
	}
}
