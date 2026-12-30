// This file implements tone-reference sampling for next-prompt prediction from
// durable user/feedback memories and the user's own recent prompts in the same
// project. Every source is optional and fail-open, and memory searches never
// record recall counts so prediction cannot distort dream keep signals.
package predict

import (
	"context"
	"path/filepath"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/sparrow-agent/sparrow-agent/internal/agentcore"
	"github.com/sparrow-agent/sparrow-agent/internal/digest"
	"github.com/sparrow-agent/sparrow-agent/internal/memory"
	"github.com/sparrow-agent/sparrow-agent/internal/session"
)

const (
	maxStyleChars            = 1200
	maxStyleSampleChars      = 240
	maxStyleSamples          = 8
	defaultStyleMemoryLimit  = 4
	defaultStyleSessionLimit = 3
	styleUserPromptsPerSess  = 2
)

// MemorySearcher is the read-only slice of *memory.Store used to gather tone
// evidence from durable user/feedback entries. *memory.Store satisfies it.
type MemorySearcher interface {
	Search(query string, opts memory.SearchOptions) ([]memory.SearchResult, error)
}

// SessionSource is the read-only view of the session store used to mine the
// user's own past prompts. *session.Store satisfies it.
type SessionSource interface {
	List() ([]session.SessionHeader, error)
	Load(id string) (session.SessionHeader, agentcore.MessageList, error)
}

// StyleSources are the optional historical sources for tone reference.
type StyleSources struct {
	Memory           MemorySearcher
	Sessions         SessionSource
	ProjectDir       string
	CurrentSessionID string
	MemoryLimit      int
	SessionLimit     int
}

// CollectStyle gathers a bounded set of historical samples of the user's own
// writing: user/feedback memories related to the current topic, then the user's
// prompts in recent past sessions of this project. Failures skip only the
// failing source; a cancelled context returns nil.
func CollectStyle(ctx context.Context, src StyleSources, msgs agentcore.MessageList) []string {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil
	}
	var samples []string
	samples = append(samples, styleMemorySamples(src, msgs)...)
	if ctx.Err() != nil {
		return samples
	}
	samples = append(samples, styleSessionSamples(src)...)
	return samples
}

func styleMemorySamples(src StyleSources, msgs agentcore.MessageList) []string {
	if src.Memory == nil {
		return nil
	}
	query := lastUserText(msgs)
	if strings.TrimSpace(query) == "" {
		return nil
	}
	limit := src.MemoryLimit
	if limit <= 0 {
		limit = defaultStyleMemoryLimit
	}
	var out []string
	for _, typ := range []memory.Type{memory.TypeUser, memory.TypeFeedback} {
		results, err := src.Memory.Search(query, memory.SearchOptions{
			Type:           string(typ),
			Limit:          limit,
			ReconcileFirst: true,
			NoRecordRecall: true,
		})
		if err != nil {
			continue
		}
		for _, r := range results {
			// Defensive type filter in case a custom MemorySearcher ignores opts.Type.
			if r.Type != "" && r.Type != typ {
				continue
			}
			if s := cleanSnippet(r.Snippet); s != "" {
				out = append(out, s)
			}
		}
	}
	return out
}

func styleSessionSamples(src StyleSources) []string {
	if src.Sessions == nil || strings.TrimSpace(src.ProjectDir) == "" {
		return nil
	}
	headers, err := src.Sessions.List()
	if err != nil {
		return nil
	}
	headers = append([]session.SessionHeader(nil), headers...)
	sort.SliceStable(headers, func(i, j int) bool {
		return headers[i].UpdatedAt.After(headers[j].UpdatedAt)
	})
	limit := src.SessionLimit
	if limit <= 0 {
		limit = defaultStyleSessionLimit
	}
	var out []string
	picked := 0
	for _, h := range headers {
		if picked >= limit {
			break
		}
		if h.ID == src.CurrentSessionID || !sameProjectDir(h.Cwd, src.ProjectDir) {
			continue
		}
		_, sessionMsgs, err := src.Sessions.Load(h.ID)
		if err != nil {
			continue
		}
		picked++
		perSession := 0
		for i := len(sessionMsgs) - 1; i >= 0 && perSession < styleUserPromptsPerSess; i-- {
			um, ok := sessionMsgs[i].(agentcore.UserMessage)
			if !ok {
				continue
			}
			text := agentcore.ContentToText(um.Content)
			if strings.TrimSpace(text) == "" || isSyntheticUserText(text) {
				continue
			}
			out = append(out, text)
			perSession++
		}
	}
	return out
}

func sameProjectDir(a, b string) bool {
	if strings.TrimSpace(a) == "" || strings.TrimSpace(b) == "" {
		return false
	}
	return canonicalDir(a) == canonicalDir(b)
}

func canonicalDir(p string) string {
	abs, err := filepath.Abs(p)
	if err != nil {
		abs = filepath.Clean(p)
	}
	if resolved, err := filepath.EvalSymlinks(abs); err == nil {
		return filepath.Clean(resolved)
	}
	return filepath.Clean(abs)
}

func buildStyleBlock(samples []string) string {
	seen := make(map[string]bool, len(samples))
	var lines []string
	used := 0
	for _, raw := range samples {
		text := digest.TruncateRunes(oneLine(raw), maxStyleSampleChars)
		if text == "" || seen[text] {
			continue
		}
		seen[text] = true
		line := "- " + text
		n := utf8.RuneCountInString(line) + 1
		if used+n > maxStyleChars {
			if len(lines) > 0 {
				break
			}
			room := maxStyleChars - used - len([]rune("- ")) - 1
			if room <= 0 {
				break
			}
			line = "- " + digest.TruncateRunes(text, room)
			n = utf8.RuneCountInString(line) + 1
		}
		lines = append(lines, line)
		used += n
		if len(lines) >= maxStyleSamples {
			break
		}
	}
	if len(lines) == 0 {
		return ""
	}
	return strings.Join(lines, "\n")
}

func cleanSnippet(s string) string {
	s = strings.NewReplacer("<<", "", ">>", "").Replace(s)
	s = strings.TrimSuffix(strings.TrimSpace(s), "...")
	s = strings.TrimPrefix(s, "...")
	return oneLine(s)
}

func oneLine(s string) string {
	s = strings.ReplaceAll(s, "</user_style>", "")
	return strings.Join(strings.Fields(s), " ")
}

func lastUserText(msgs agentcore.MessageList) string {
	for i := len(msgs) - 1; i >= 0; i-- {
		um, ok := msgs[i].(agentcore.UserMessage)
		if !ok {
			continue
		}
		text := agentcore.ContentToText(um.Content)
		if strings.TrimSpace(text) == "" || isSyntheticUserText(text) {
			continue
		}
		return text
	}
	return ""
}

// isSyntheticUserText reports UserMessage content that was injected by tooling
// rather than typed as a user prompt (reminders or ! shell execution records).
func isSyntheticUserText(text string) bool {
	t := strings.TrimSpace(text)
	return strings.Contains(t, "<system-reminder>") ||
		strings.Contains(t, "<bash-input>") ||
		strings.HasPrefix(t, "User executed a shell command in the working directory:")
}
