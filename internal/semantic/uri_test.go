package semantic

import (
	"strings"
	"testing"
)

func TestFileURIWindowsDrivePaths(t *testing.T) {
	u := pathToFileURISlash("C:/repo/a.go")
	if u != "file:///C:/repo/a.go" || strings.Contains(u, "file://C:") {
		t.Fatalf("windows drive URI = %q, want file:///C:/repo/a.go", u)
	}
	back := uriToPath(u)
	if !strings.HasPrefix(strings.ToLower(back), "c:") {
		t.Fatalf("uriToPath roundtrip = %q, want C:/... form", back)
	}
	// Backslash input normalized.
	if got := pathToFileURISlash(`C:\repo\sub\a.go`); got != "file:///C:/repo/sub/a.go" {
		t.Fatalf("backslash path URI = %q", got)
	}
	// POSIX path unaffected (no extra leading slash).
	if got := pathToFileURISlash("/tmp/a.go"); got != "file:///tmp/a.go" {
		t.Fatalf("posix URI = %q", got)
	}
	if got := uriToPath("file:///tmp/a.go"); got != "/tmp/a.go" {
		t.Fatalf("posix uriToPath = %q", got)
	}
}
