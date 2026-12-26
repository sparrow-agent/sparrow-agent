package memory

import (
	"strings"
	"unicode"
)

const (
	maxFtsTerms     = 64
	maxFtsTermBytes = 256
)

// buildFtsQuery builds an FTS5 MATCH expression from a free-form user query.
//
// FTS5's MATCH grammar has its own operators and special characters
// (`"`, `(`, `)`, `*`, `:`, `^`, `-`, `.`, `{`, `}`). Passing a raw user string
// containing any of these crashes the parser. We tokenize on non-word runs,
// wrap each token in phrase quotes (which turn it into a literal-word search
// that ignores FTS5 special chars), and OR-join.
//
// OR (not AND): AND-join requires EVERY query word to appear in a document, so
// a single descriptive word the user added that is absent from the stored text
// zeroes the whole query even when most tokens match. OR lets BM25 rank by how
// many / how rare the matched tokens are; the caller applies a relative score
// floor to drop common-word-only noise (see Store.Search).
//
// Returns "" when no usable tokens are extracted. Callers treat that as "empty
// query, no results" and send no SQL.
func buildFtsQuery(raw string) string {
	var out strings.Builder
	seen := make(map[string]struct{}, maxFtsTerms)
	for tok := range strings.FieldsFuncSeq(raw, func(r rune) bool {
		return r != '_' && !unicode.IsLetter(r) && !unicode.IsNumber(r)
	}) {
		// Skip long opaque blobs without splitting UTF-8 or matching a prefix.
		if len(tok) > maxFtsTermBytes {
			continue
		}
		key := strings.ToLower(tok)
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		if out.Len() > 0 {
			out.WriteString(" OR ")
		}
		out.WriteByte('"')
		out.WriteString(tok)
		out.WriteByte('"')
		if len(seen) == maxFtsTerms {
			break
		}
	}
	return out.String()
}
