package dream

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/sparrow-agent/sparrow-agent/internal/agentcore"
	"github.com/sparrow-agent/sparrow-agent/internal/provider"
)

// This file wires the llmConsolidator to a real provider (the main-session
// model, SPEC Q3) and holds the MEMORY.md index cleanup the Runner runs after
// writeback. The provider plumbing mirrors internal/cli/run.SetupEnv: resolve a
// Provider for the model/base-url/protocol/provider tuple, resolve the API key
// through a CredentialStore (--api-key override → env → config), and run a
// single StreamCompletion, draining the event stream to the final text.

// NewLLMConsolidator builds the production Consolidator backed by the given
// model configuration — the same tuple cmd/sparrow resolves for the main session
// (CLI flags overlaid with config.toml). It resolves the Provider once so every
// Consolidate call reuses it. A resolution failure (bad model / missing
// provider) is returned so the caller can decide whether to fall back to the
// no-op Consolidator or fail the run.
func NewLLMConsolidator(model, baseURL, protocol, providerName, apiKey string, thinking agentcore.ThinkingLevel) (Consolidator, error) {
	complete, err := newModelCompleter(model, baseURL, protocol, providerName, apiKey, thinking)
	if err != nil {
		return nil, err
	}
	return &llmConsolidator{complete: complete}, nil
}

// newModelCompleter resolves the provider and returns a completeFn that performs
// one non-streaming-consuming completion: it sends the system+user prompt as a
// single user turn (no tools — the dream agent only reasons and replies) and
// returns the concatenated assistant text. A hard "cannot build the stream"
// error is returned directly; a runtime failure rides the stream as a terminal
// error event whose message we convert to an error (so the Runner marks the run
// failed rather than silently deleting nothing, SPEC §5.5).
func newModelCompleter(model, baseURL, protocol, providerName, apiKey string, thinking agentcore.ThinkingLevel) (completeFn, error) {
	prov, resolvedName, err := provider.ResolveProvider(model, baseURL, protocol, providerName, os.Getenv)
	if err != nil {
		return nil, fmt.Errorf("dream: resolve provider: %w", err)
	}
	model = provider.ResolvedModelID(prov, resolvedName, model)
	creds := provider.NewCredentialStore(nil)
	creds.SetOverride(resolvedName, apiKey)

	return func(ctx context.Context, systemPrompt, userPrompt string) (string, error) {
		key := creds.GetAPIKey(ctx, resolvedName)
		llm := provider.LlmContext{
			SystemPrompt: systemPrompt,
			Messages: agentcore.MessageList{
				agentcore.UserMessage{
					RoleField: agentcore.RoleUser,
					Content:   agentcore.ContentList{agentcore.NewTextContent(userPrompt)},
				},
			},
		}
		stream, err := prov.StreamCompletion(ctx, provider.CompletionRequest{
			Model:   model,
			Context: llm,
			Config:  provider.StreamConfig{APIKey: key, ThinkingLevel: thinking},
		})
		if err != nil {
			return "", err
		}
		final, err := drainToMessage(ctx, stream)
		if err != nil {
			return "", err
		}
		if final.StopReason == agentcore.StopReasonError {
			if final.ErrorMessage != "" {
				return "", fmt.Errorf("model error: %s", final.ErrorMessage)
			}
			return "", fmt.Errorf("model returned an error response")
		}
		return agentcore.ContentToText(final.Content), nil
	}, nil
}

// drainToMessage consumes the provider event stream to completion and returns
// the terminal assistant message. It mirrors the loop's stream-drain contract:
// the done/error event carries the final message; if the stream closes without
// one, it falls back to the stream Result. Draining is required because the
// producer blocks on the event channel until consumed.
func drainToMessage(ctx context.Context, stream *provider.AssistantMessageEventStream) (agentcore.AssistantMessage, error) {
	for ev := range stream.Events() {
		switch e := ev.(type) {
		case provider.StreamDoneEvent:
			return e.Message, nil
		case provider.StreamErrorEvent:
			return e.Message, nil
		}
	}
	final, err := stream.Result(ctx)
	if err != nil {
		return agentcore.AssistantMessage{}, err
	}
	return final, nil
}

// updateScopeIndexes rewrites each affected scope's MEMORY.md to drop any line
// that references a now-deleted memory file, keeping the index consistent with
// the entries on disk and free of dangling links (PRD US-003). It is safe to
// call when no MEMORY.md exists (no-op) and when deleted is empty. Each rewrite
// is atomic (temp+rename) and guarded by withinScope, so it cannot escape the
// memory store.
func updateScopeIndexes(memoryRoot, projectDir string, deleted map[string]struct{}) error {
	if len(deleted) == 0 {
		return nil
	}
	scopes := []string{filepath.Join(memoryRoot, "global")}
	if projectDir != "" {
		scopes = append(scopes, filepath.Join(memoryRoot, "projects", projectID(projectDir)))
	}
	for _, scope := range scopes {
		index := filepath.Join(scope, "MEMORY.md")
		if _, err := os.Stat(index); err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return err
		}
		if !withinScope(memoryRoot, projectDir, index) {
			continue
		}
		tokens := indexRefTokens(memoryRoot, scope, deleted)
		if len(tokens) == 0 {
			continue
		}
		raw, err := os.ReadFile(index)
		if err != nil {
			return err
		}
		newBody, changed := stripDanglingIndexLines(string(raw), tokens)
		if changed {
			if err := atomicWrite(index, []byte(newBody)); err != nil {
				return err
			}
		}
	}
	return nil
}

// Match only full paths for this scope. A basename in another type or
// project may be identical.
func indexRefTokens(memoryRoot, scope string, deleted map[string]struct{}) map[string]struct{} {
	tokens := map[string]struct{}{}
	for p := range deleted {
		rel, err := filepath.Rel(scope, p)
		if err != nil || !filepath.IsLocal(rel) || rel == "." || isMemoryIndex(p) {
			continue
		}
		tokens[filepath.ToSlash(filepath.Clean(p))] = struct{}{}
		tokens[filepath.ToSlash(rel)] = struct{}{}
		if fromRoot, err := filepath.Rel(memoryRoot, p); err == nil {
			tokens[filepath.ToSlash(fromRoot)] = struct{}{}
		}
	}
	return tokens
}

var indexLink = regexp.MustCompile(`\[[^\]]*\]\(([^()]+)\)`)

// Remove a stale link without dropping adjacent live links or prose. A
// standalone index entry can disappear together with its list marker.
func stripDanglingIndexLines(body string, tokens map[string]struct{}) (string, bool) {
	matches := func(ref string) bool {
		ref = strings.ReplaceAll(ref, `\`, "/")
		_, ok := tokens[strings.TrimPrefix(ref, "./")]
		return ok
	}
	lines := strings.Split(body, "\n")
	kept := lines[:0]
	for _, line := range lines {
		clean := indexLink.ReplaceAllStringFunc(line, func(link string) string {
			if matches(indexLink.FindStringSubmatch(link)[1]) {
				return ""
			}
			return link
		})
		entry := strings.TrimSpace(clean)
		if len(entry) > 1 && strings.ContainsAny(entry[:1], "-*+") && entry[1] == ' ' {
			entry = strings.TrimSpace(entry[2:])
		}
		if clean != line && (entry == "" || entry == "-" || entry == "*" || entry == "+") {
			continue
		}
		if matches(strings.Trim(entry, "`")) {
			continue
		}
		kept = append(kept, clean)
	}
	result := strings.Join(kept, "\n")
	return result, result != body
}
