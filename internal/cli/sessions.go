package cli

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/sparrow-agent/sparrow-agent/internal/session"
	pubsession "github.com/sparrow-agent/sparrow-agent/session"
)

// ListSessionSummaries returns session summaries ordered by UpdatedAt descending.
// When includeAll is false and cwd is non-empty, it prefers sessions matching cwd
// and falls back to all sessions if none exist for that directory; showingAll
// reports whether the returned slice covers all projects.
func ListSessionSummaries(store *session.Store, cwd string, includeAll bool) (items []pubsession.Summary, showingAll bool, err error) {
	if store == nil || store.Public() == nil {
		return nil, false, fmt.Errorf("session store unavailable")
	}
	if !includeAll && cwd != "" {
		scoped, err := store.Public().List(pubsession.ListFilter{Cwd: cwd})
		if err != nil {
			return nil, false, err
		}
		if len(scoped) > 0 {
			return scoped, false, nil
		}
	}
	all, err := store.Public().List(pubsession.ListFilter{IncludeAll: true})
	if err != nil {
		return nil, false, err
	}
	return all, true, nil
}

// FilterSessionSummaries keeps summaries where every whitespace-separated token
// in query appears (case-insensitively) in the title, id, model, or cwd.
func FilterSessionSummaries(items []pubsession.Summary, query string) []pubsession.Summary {
	tokens := strings.Fields(strings.ToLower(query))
	if len(tokens) == 0 {
		out := make([]pubsession.Summary, len(items))
		copy(out, items)
		return out
	}
	var out []pubsession.Summary
	for _, s := range items {
		hay := strings.ToLower(s.Title + "\n" + s.ID + "\n" + s.Model + "\n" + s.Cwd)
		match := true
		for _, tok := range tokens {
			if !strings.Contains(hay, tok) {
				match = false
				break
			}
		}
		if match {
			out = append(out, s)
		}
	}
	return out
}

// ResolveSessionTarget resolves a /resume argument against the store.
// Precedence:
//  1. Exact ID match across all sessions.
//  2. "last" or "-": most recent session other than currentID (preferring cwd).
//  3. 1-based index into the cwd-scoped list (with fallback to all when cwd has none).
//  4. Exact title within scope, then unique ID prefix across all sessions.
//  5. Query match across scoped list, falling back to all sessions when empty.
//
// When matched is false and err is nil, matches holds ambiguous candidates (>1)
// or is nil when nothing matched.
func ResolveSessionTarget(store *session.Store, cwd, currentID, rawArg string) (target pubsession.Summary, matches []pubsession.Summary, matched bool, err error) {
	if store == nil || store.Public() == nil {
		return pubsession.Summary{}, nil, false, fmt.Errorf("session store unavailable")
	}
	arg := strings.TrimSpace(rawArg)
	all, err := store.Public().List(pubsession.ListFilter{IncludeAll: true})
	if err != nil {
		return pubsession.Summary{}, nil, false, err
	}
	scoped, _, err := ListSessionSummaries(store, cwd, false)
	if err != nil {
		return pubsession.Summary{}, nil, false, err
	}

	// 1. Exact ID match across all sessions.
	for _, s := range all {
		if s.ID == arg {
			return s, nil, true, nil
		}
	}

	// A managed transcript identifies its exact session. For external
	// archives create an independent copy so the input is never overwritten.
	if IsTranscriptPath(arg) {
		id, err := OpenTranscript(store, arg)
		return pubsession.Summary{ID: id}, nil, err == nil, err
	}

	// 2. "last" / "-": most recent session other than currentID.
	if strings.EqualFold(arg, "last") || arg == "-" {
		for _, s := range scoped {
			if s.ID != currentID {
				return s, nil, true, nil
			}
		}
		for _, s := range all {
			if s.ID != currentID {
				return s, nil, true, nil
			}
		}
		return pubsession.Summary{}, nil, false, fmt.Errorf("no previous session to resume")
	}

	// 3. 1-based index into the scoped list.
	if n, convErr := strconv.Atoi(arg); convErr == nil {
		if n >= 1 && n <= len(scoped) {
			return scoped[n-1], nil, true, nil
		}
	}

	if names := exactTitles(scoped, arg); len(names) == 1 {
		return names[0], nil, true, nil
	} else if len(names) > 1 {
		return target, names, false, nil
	}

	// A missing archive may still be an exact title, never a fuzzy query.
	if strings.ContainsAny(arg, `/\`) || strings.HasSuffix(arg, ".jsonl") {
		names := exactTitles(all, arg)
		if len(names) == 1 {
			return names[0], nil, true, nil
		}
		return target, names, false, nil
	}

	// 4. Case-insensitive ID prefix match across all sessions.
	lowerArg := strings.ToLower(arg)
	var prefixMatches []pubsession.Summary
	for _, s := range all {
		if strings.HasPrefix(strings.ToLower(s.ID), lowerArg) {
			prefixMatches = append(prefixMatches, s)
		}
	}
	if len(prefixMatches) == 1 {
		return prefixMatches[0], nil, true, nil
	}
	if len(prefixMatches) > 1 {
		return pubsession.Summary{}, prefixMatches, false, nil
	}

	// 5. Query match across scoped list, falling back to all sessions.
	qMatches := FilterSessionSummaries(scoped, arg)
	if len(qMatches) == 0 {
		qMatches = FilterSessionSummaries(all, arg)
	}
	if len(qMatches) == 1 {
		return qMatches[0], nil, true, nil
	}
	if len(qMatches) > 1 {
		return pubsession.Summary{}, qMatches, false, nil
	}
	return pubsession.Summary{}, nil, false, nil
}

// NextUniqueSessionID generates a time-ordered session ID distinct from prevID
// and not yet present in store.
func NextUniqueSessionID(store *session.Store, prevID string, now time.Time) string {
	t := now.UTC()
	for i := 0; i < 64; i++ {
		cand := session.NewID(t)
		if cand != prevID {
			if store == nil || store.Public() == nil {
				return cand
			}
			if _, err := store.Public().Get(cand); errors.Is(err, pubsession.ErrSessionNotFound) {
				return cand
			}
		}
		t = t.Add(time.Microsecond)
	}
	return session.NewID(now) + "-" + pubsession.NewEntryID()
}

// FormatSessionAge renders t relative to now in a compact human-readable form.
func FormatSessionAge(t, now time.Time) string {
	if t.IsZero() {
		return ""
	}
	d := now.Sub(t)
	if d < 0 {
		d = 0
	}
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", int(d/time.Minute))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh ago", int(d/time.Hour))
	case d < 7*24*time.Hour:
		return fmt.Sprintf("%dd ago", int(d/(24*time.Hour)))
	default:
		return t.Local().Format("2006-01-02 15:04")
	}
}

// PathCommandArg extracts the path argument for a "/cmd <path>" line, enforcing
// a command-token boundary (so "/exporter x" is NOT "/export" with arg "x") and
// stripping a single layer of surrounding double quotes (so a path with spaces
// can be given as /export "my session.html"). It returns "" when line is not the
// given command or carries no argument.
func PathCommandArg(line, cmd string) string {
	if line != cmd && !strings.HasPrefix(line, cmd+" ") {
		return ""
	}
	arg := strings.TrimSpace(strings.TrimPrefix(line, cmd))
	if len(arg) >= 2 && strings.HasPrefix(arg, `"`) && strings.HasSuffix(arg, `"`) {
		arg = arg[1 : len(arg)-1]
	}
	return arg
}

// SessionStartOptions applies only to fresh sessions. Explicit IDs are
// claimed with O_EXCL before hooks or the first prompt can run.
type SessionStartOptions struct{ ID, Name string }

var sessionIDPattern = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,127}$`)

func (o SessionStartOptions) Validate() error {
	if o.ID != "" && (!sessionIDPattern.MatchString(o.ID) || strings.HasSuffix(o.ID, ".") || strings.HasSuffix(strings.ToLower(o.ID), ".jsonl") || !filepath.IsLocal(o.ID)) {
		return fmt.Errorf("invalid --session-id %q", o.ID)
	}
	return nil
}

func (o SessionStartOptions) Apply(store *session.Store, h *session.SessionHeader) error {
	if err := o.Validate(); err != nil {
		return err
	}
	h.Title = o.Name
	if o.ID == "" {
		return nil
	}
	h.ID = o.ID
	return store.Create(*h)
}

// IsTranscriptPath gives an existing archive precedence over a title.
func IsTranscriptPath(s string) bool {
	if !strings.HasSuffix(s, ".jsonl") {
		return false
	}
	fi, err := os.Stat(s)
	return err == nil && fi.Mode().IsRegular()
}

// TitleBeforeClear saves even a fresh session that has no messages yet.
func TitleBeforeClear(store *session.Store, h session.SessionHeader, name string) error {
	if store == nil {
		return fmt.Errorf("session store unavailable")
	}
	err := store.Public().UpdateTitle(h.ID, name)
	if errors.Is(err, pubsession.ErrSessionNotFound) {
		h.Title = name
		return store.Create(h)
	}
	return err
}

func OpenTranscript(store *session.Store, path string) (string, error) {
	info, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() || !strings.HasSuffix(path, ".jsonl") {
		return "", fmt.Errorf("expected a regular .jsonl transcript")
	}
	id := strings.TrimSuffix(filepath.Base(path), ".jsonl")
	managed := filepath.Join(store.Dir(), session.FileName(id))
	if other, err := os.Stat(managed); err == nil && os.SameFile(info, other) {
		tr, err := store.Public().Get(id)
		if err != nil {
			return "", err
		}
		if tr.Header.ID != id {
			return "", fmt.Errorf("transcript ID does not match filename")
		}
		return id, nil
	}
	h, _, err := store.Import(path, time.Now().UTC())
	return h.ID, err
}

func exactTitles(items []pubsession.Summary, name string) []pubsession.Summary {
	var matches []pubsession.Summary
	for _, s := range items {
		if name != "" && strings.EqualFold(s.Title, name) {
			matches = append(matches, s)
		}
	}
	return matches
}

// ResolveSavedID avoids fuzzy search, list indices and special slash command
// aliases for non-interactive use. A typo must never select another session.
func ResolveSavedID(store *session.Store, cwd, arg string) (string, error) {
	if arg == "" {
		return "", fmt.Errorf("empty session target")
	}
	if !strings.ContainsAny(arg, `/\`) && filepath.IsLocal(arg) {
		if tr, err := store.Public().Get(arg); err == nil {
			if tr.Header.ID != arg {
				return "", fmt.Errorf("transcript ID does not match filename")
			}
			return arg, nil
		} else if !errors.Is(err, pubsession.ErrSessionNotFound) {
			return "", err
		}
	}
	if IsTranscriptPath(arg) {
		return OpenTranscript(store, arg)
	}
	for _, filter := range []pubsession.ListFilter{{Cwd: cwd}, {IncludeAll: true}} {
		items, err := store.Public().List(filter)
		if err != nil {
			return "", err
		}
		matches := exactTitles(items, arg)
		if len(matches) == 1 {
			return matches[0].ID, nil
		}
		if len(matches) > 1 {
			return "", fmt.Errorf("multiple sessions named %q; specify an ID or transcript path", arg)
		}
	}
	return "", fmt.Errorf("session not found: %q", arg)
}
