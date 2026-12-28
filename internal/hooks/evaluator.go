package hooks

import (
	"context"
	"encoding/json"
	"strings"
)

// Evaluator runs a model-backed hook and returns its decision. The hooks
// package stays provider-agnostic; the CLI wires the concrete implementation.
type Evaluator interface {
	Evaluate(ctx context.Context, h HookConfig, input HookInput) (HookOutput, error)
}

func dispatchesModelBacked(h HookConfig) bool {
	switch h.EffectiveType() {
	case PromptType, AgentType:
		return true
	default:
		return false
	}
}

// ParseModelOutput extracts a HookOutput decision from a raw model answer,
// tolerating code fences or surrounding prose around one balanced JSON object.
func ParseModelOutput(text string) (HookOutput, bool) {
	trimmed := strings.TrimSpace(text)
	if out, ok := parseHookOutput([]byte(trimmed)); ok {
		return out, true
	}
	if stripped, ok := stripCodeFence(trimmed); ok {
		if out, ok := parseHookOutput([]byte(stripped)); ok {
			return out, true
		}
	}
	if obj, ok := firstJSONObject(trimmed); ok {
		return parseHookOutput([]byte(obj))
	}
	return HookOutput{}, false
}

func stripCodeFence(text string) (string, bool) {
	start := strings.Index(text, "```")
	if start < 0 {
		return "", false
	}
	rest := text[start+3:]
	if nl := strings.IndexAny(rest, "\r\n"); nl >= 0 {
		rest = rest[nl+1:]
	} else {
		rest = strings.TrimSpace(rest)
		if strings.HasPrefix(strings.ToLower(rest), "json") {
			rest = strings.TrimSpace(rest[4:])
		}
	}
	end := strings.LastIndex(rest, "```")
	if end < 0 {
		return "", false
	}
	return strings.TrimSpace(rest[:end]), true
}

func firstJSONObject(text string) (string, bool) {
	start := strings.IndexByte(text, '{')
	if start < 0 {
		return "", false
	}
	depth := 0
	inString := false
	escaped := false
	for i := start; i < len(text); i++ {
		c := text[i]
		if inString {
			if escaped {
				escaped = false
				continue
			}
			switch c {
			case '\\':
				escaped = true
			case '"':
				inString = false
			}
			continue
		}
		switch c {
		case '"':
			inString = true
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				return text[start : i+1], true
			}
		}
	}
	return "", false
}

// MarshalHookInput renders the event payload as the JSON a model hook receives.
func MarshalHookInput(input HookInput) string {
	b, err := json.Marshal(input)
	if err != nil {
		return "{}"
	}
	return string(b)
}
