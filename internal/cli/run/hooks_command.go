package run

import (
	"fmt"
	"sort"
	"strings"

	"github.com/sparrow-agent/sparrow-agent/internal/hooks"
	"github.com/sparrow-agent/sparrow-agent/internal/runtime"
)

// RegisterHooksCommand installs /hooks on reg. isTrusted is consulted on every
// invocation so /trust changes are reflected in the reported project layer.
func RegisterHooksCommand(reg *runtime.SlashRegistry, cwd string, isTrusted func() bool) {
	if reg == nil {
		return
	}
	reg.AddBuiltin(runtime.SlashCommand{
		Name:         "hooks",
		ArgumentHint: "[event|text]",
		Description:  "list effective lifecycle hooks, filters and source layers",
		Action: func(args string) string {
			trusted := false
			if isTrusted != nil {
				trusted = isTrusted()
			}
			return FormatHooksReport(cwd, trusted, args)
		},
	})
}

// FormatHooksReport renders effective hooks for cwd, optionally filtered by a
// case-insensitive substring across event, matcher, type, body or source.
func FormatHooksReport(cwd string, trusted bool, filter string) string {
	layers, err := ResolveHookLayers(cwd, trusted)
	if err != nil {
		return fmt.Sprintf("hooks: %v", err)
	}
	lines := formatHookLines(layers, filter)
	if len(lines) == 0 {
		if strings.TrimSpace(filter) != "" {
			return fmt.Sprintf("No hooks match %q.", strings.TrimSpace(filter))
		}
		return "No hooks configured.\nConfigure hooks under [hooks] in config.toml or a \"hooks\" object in ~/.sparrow/config.json (project hooks in ./.sparrow/config.json apply only in a trusted directory)."
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Effective hooks (%d):\n", len(lines))
	for _, line := range lines {
		b.WriteString("  ")
		b.WriteString(line)
		b.WriteByte('\n')
	}
	return strings.TrimRight(b.String(), "\n")
}

func formatHookLines(layers []HookLayer, filter string) []string {
	needle := strings.ToLower(strings.TrimSpace(filter))
	order := make(map[string]int, len(hooks.EventTypes))
	for i, ev := range hooks.EventTypes {
		order[ev] = i
	}
	rank := func(ev string) int {
		if r, ok := order[ev]; ok {
			return r
		}
		return len(order)
	}
	type entry struct {
		event string
		line  string
	}
	var entries []entry
	for _, layer := range layers {
		for eventType, matchers := range layer.Hooks {
			for _, m := range matchers {
				for _, h := range m.Hooks {
					if !hookMatchesFilter(needle, eventType, m.Matcher, h, layer.Source) {
						continue
					}
					entries = append(entries, entry{event: eventType, line: formatHookLine(eventType, m.Matcher, h, layer.Source)})
				}
			}
		}
	}
	sort.SliceStable(entries, func(i, j int) bool {
		ri, rj := rank(entries[i].event), rank(entries[j].event)
		if ri != rj {
			return ri < rj
		}
		return entries[i].event < entries[j].event
	})
	out := make([]string, len(entries))
	for i, e := range entries {
		out[i] = e.line
	}
	return out
}

func formatHookLine(eventType, matcher string, h hooks.HookConfig, source string) string {
	var b strings.Builder
	b.WriteString(eventType)
	if m := strings.TrimSpace(matcher); m != "" && m != "*" {
		fmt.Fprintf(&b, " [matcher=%s]", m)
	}
	fmt.Fprintf(&b, " %s (%ds)", h.EffectiveType(), h.TimeoutSeconds())
	body := h.Command
	if h.EffectiveType() != hooks.CommandType {
		body = h.Prompt
	}
	if body := compactHookLine(body, 80); body != "" {
		b.WriteString(": ")
		b.WriteString(body)
	}
	if source != "" {
		b.WriteString(" — from ")
		b.WriteString(source)
	}
	return b.String()
}

func hookMatchesFilter(needle, eventType, matcher string, h hooks.HookConfig, source string) bool {
	if needle == "" {
		return true
	}
	for _, field := range []string{eventType, matcher, h.EffectiveType(), h.Command, h.Prompt, source} {
		if strings.Contains(strings.ToLower(field), needle) {
			return true
		}
	}
	return false
}

func compactHookLine(s string, maxRunes int) string {
	compact := strings.Join(strings.Fields(s), " ")
	if maxRunes > 0 {
		runes := []rune(compact)
		if len(runes) > maxRunes {
			return string(runes[:maxRunes]) + "…"
		}
	}
	return compact
}
