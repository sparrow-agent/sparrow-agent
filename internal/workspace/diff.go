package workspace

import (
	"fmt"
	"strings"
	"time"
)

func nowUTCString() string { return time.Now().UTC().Format(time.RFC3339Nano) }

// FormatPatch renders a deterministic human-readable unified-style preview of
// a PatchSet (full-context line diff for text changes, explicit notes for
// binary/mode/symlink/type/rename changes).
func FormatPatch(ps *PatchSet) string {
	if ps.IsEmpty() {
		return "(no changes)\n"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Baseline: %s\nCandidate: %s\nPatch digest: %s\n\n", ps.BaselineID, ps.CandidateID, ps.Digest())
	for _, c := range ps.Changes {
		switch c.Kind {
		case ChangeRename:
			fmt.Fprintf(&b, "rename %s -> %s\n", c.OldPath, c.Path)
			if string(c.BeforeBytes) != string(c.AfterBytes) {
				writeLineDiff(&b, c.Path, string(c.BeforeBytes), string(c.AfterBytes), c.Binary)
			}
		case ChangeModeChange:
			fmt.Fprintf(&b, "mode %s: %o -> %o\n", c.Path, c.BeforeMode, c.AfterMode)
		case ChangeSymlink, ChangeTypeChange:
			fmt.Fprintf(&b, "%s %s (%s -> %s)\n", c.Kind, c.Path, c.BeforeKind, c.AfterKind)
			if c.BeforeKind == KindSymlink || c.AfterKind == KindSymlink {
				fmt.Fprintf(&b, "- link: %s\n+ link: %s\n", c.BeforeLink, c.AfterLink)
			} else {
				writeLineDiff(&b, c.Path, string(c.BeforeBytes), string(c.AfterBytes), c.Binary)
			}
		case ChangeAdd:
			if c.AfterKind == KindSymlink {
				fmt.Fprintf(&b, "add symlink %s -> %s\n", c.Path, c.AfterLink)
			} else {
				fmt.Fprintf(&b, "new file %s (mode %o)\n", c.Path, c.AfterMode)
				writeLineDiff(&b, c.Path, "", string(c.AfterBytes), c.Binary)
			}
		case ChangeDelete:
			fmt.Fprintf(&b, "deleted file %s\n", c.Path)
			writeLineDiff(&b, c.Path, string(c.BeforeBytes), "", c.Binary)
		default:
			fmt.Fprintf(&b, "modified %s\n", c.Path)
			writeLineDiff(&b, c.Path, string(c.BeforeBytes), string(c.AfterBytes), c.Binary)
		}
		b.WriteByte('\n')
	}
	return b.String()
}

func writeLineDiff(b *strings.Builder, path, before, after string, binary bool) {
	if binary {
		b.WriteString("  (binary content change)\n")
		return
	}
	if before == after {
		return
	}
	fmt.Fprintf(b, "--- %s\n+++ %s\n", "a/"+path, "b/"+path)
	aLines := splitLines(before)
	bLines := splitLines(after)
	// Bounded LCS (cap table cells to avoid quadratic blowup on huge files).
	const maxCells = 4_000_000
	if len(aLines)*len(bLines) > maxCells || len(aLines) > 20000 || len(bLines) > 20000 {
		writePrefixed(b, "-", aLines)
		writePrefixed(b, "+", bLines)
		return
	}
	n, m := len(aLines), len(bLines)
	dp := make([]int, (n+1)*(m+1))
	idx := func(i, j int) int { return i*(m+1) + j }
	for i := n - 1; i >= 0; i-- {
		for j := m - 1; j >= 0; j-- {
			if aLines[i] == bLines[j] {
				dp[idx(i, j)] = dp[idx(i+1, j+1)] + 1
			} else if dp[idx(i+1, j)] >= dp[idx(i, j+1)] {
				dp[idx(i, j)] = dp[idx(i+1, j)]
			} else {
				dp[idx(i, j)] = dp[idx(i, j+1)]
			}
		}
	}
	i, j := 0, 0
	for i < n && j < m {
		if aLines[i] == bLines[j] {
			fmt.Fprintf(b, " %s\n", aLines[i])
			i++
			j++
		} else if dp[idx(i+1, j)] >= dp[idx(i, j+1)] {
			fmt.Fprintf(b, "-%s\n", aLines[i])
			i++
		} else {
			fmt.Fprintf(b, "+%s\n", bLines[j])
			j++
		}
	}
	writePrefixed(b, "-", aLines[i:])
	writePrefixed(b, "+", bLines[j:])
}

func writePrefixed(b *strings.Builder, prefix string, lines []string) {
	for _, l := range lines {
		fmt.Fprintf(b, "%s%s\n", prefix, l)
	}
}

func splitLines(s string) []string {
	if s == "" {
		return nil
	}
	lines := strings.Split(s, "\n")
	if lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	return lines
}
