// This file implements streamAssistantResponse (US-003): it shapes the context
// into a provider request, resolves the API key dynamically, drives the
// provider stream, and back-fills the partial assistant message into the
// context while emitting message_start / message_update / message_end events.
package runtime

import (
	"context"

	"github.com/sparrow-agent/sparrow-agent/internal/agentcore"
	"github.com/sparrow-agent/sparrow-agent/internal/compaction"
	"github.com/sparrow-agent/sparrow-agent/internal/provider"
)

// LoopConfig holds the pluggable behavior of the agent loop. Every hook is
// optional (nil = use the default). The pointer/func-field pattern mirrors pi's
// optional callbacks.
type LoopConfig struct {
	// Model is the model id passed to StreamFn.
	Model string
	// APIKey is the static fallback key when GetAPIKey is nil or returns "".
	APIKey string
	// ThinkingLevel is the reasoning effort for requests.
	ThinkingLevel agentcore.ThinkingLevel
	// Temperature and TopP optionally override sampling parameters when
	// reasoning/thinking is disabled.
	Temperature *float64
	TopP        *float64
	// Stream produces the provider stream. Required (defaults are wired by
	// callers/tests, e.g. a fake provider).
	Stream provider.StreamFn

	// TransformContext optionally rewrites the message list before conversion
	// (context trimming/injection). Contract: must not error; on failure return
	// a safe fallback. Runs first.
	TransformContext func(ctx context.Context, msgs agentcore.MessageList) agentcore.MessageList
	// TransformLLMContext optionally rewrites both the outbound system prompt
	// and message list for this turn only (runs after TransformContext and
	// before ConvertToLlm), without mutating agentCtx.
	TransformLLMContext func(ctx context.Context, sysPrompt string, msgs agentcore.MessageList) (string, agentcore.MessageList)
	// ConvertToLlm optionally filters UI-only messages. Defaults to identity.
	// Contract: must not error.
	ConvertToLlm func(msgs agentcore.MessageList) agentcore.MessageList
	// GetAPIKey optionally resolves a fresh key per request (handles short-lived
	// token expiry). Falls back to APIKey when nil or empty.
	GetAPIKey func(ctx context.Context, provider string) string
	// Provider is the provider name passed to GetAPIKey.
	Provider string

	// ContextWindow is the model's total context-token budget, used to decide
	// automatic compaction. When <= 0 the window is unknown and auto-compaction
	// is disabled (ShouldCompact returns false), so the loop behaves exactly as
	// before for callers that do not plumb it through.
	ContextWindow int
	// Compaction holds the thresholds/retention knobs for auto-compaction. Its
	// Enabled flag gates the feature independently of ContextWindow.
	Compaction compaction.CompactionSettings
	// SummaryStream produces the provider stream used to generate compaction
	// summaries. Defaults to Stream when nil.
	SummaryStream provider.StreamFn
	// SummaryModel is the model used for summarization. When zero, a model is
	// synthesized from Model/ContextWindow.
	SummaryModel provider.Model

	// Extra is forwarded to StreamConfig.Extra.
	Extra map[string]any
	// SessionID, when set, is attached to the forwarded Extra copy as
	// prompt_cache_key (unless Extra already has one) so every turn of one
	// session hashes to the same prompt-cache node on OpenAI / Responses.
	SessionID string
}

// streamAssistantResponse runs one assistant turn: it builds the request from
// agentCtx, streams the provider response, back-fills the partial into
// agentCtx.Messages, and returns the final assistant message. The sequence
// (transformContext → convertToLlm → resolve key → stream → drain) is kept
// identical to pi. It never returns an error for a request failure — such
// failures arrive as a terminal assistant message with stopReason error/aborted.
func streamAssistantResponse(ctx context.Context, agentCtx *agentcore.AgentContext, cfg LoopConfig, emit agentcore.EmitFunc) (agentcore.AssistantMessage, error) {
	// 1. transformContext (optional, must not error).
	msgs := agentCtx.Messages
	sysPrompt := agentCtx.SystemPrompt
	if cfg.TransformContext != nil {
		msgs = cfg.TransformContext(ctx, msgs)
	}
	if cfg.TransformLLMContext != nil {
		sysPrompt, msgs = cfg.TransformLLMContext(ctx, sysPrompt, msgs)
	}
	// 2. convertToLlm (filter UI-only; default identity).
	if cfg.ConvertToLlm != nil {
		msgs = cfg.ConvertToLlm(msgs)
	}
	// 3. shape the LLM context.
	llm := provider.LlmContext{
		SystemPrompt: sysPrompt,
		Messages:     msgs,
		Tools:        agentCtx.Tools,
	}
	// 4. resolve API key dynamically, fall back to static.
	key := cfg.APIKey
	if cfg.GetAPIKey != nil {
		if dyn := cfg.GetAPIKey(ctx, cfg.Provider); dyn != "" {
			key = dyn
		}
	}
	// 4b. Attach the session id as prompt_cache_key. A copy is used rather
	// than mutating cfg.Extra, which callers share across runs and sessions.
	// Tag it as auto-injected so drivers only send it to endpoints known to
	// accept prompt_cache_key (explicit caller keys are always forwarded).
	extra := cfg.Extra
	if cfg.SessionID != "" && extra["prompt_cache_key"] == nil {
		extra = make(map[string]any, len(cfg.Extra)+2)
		for k, v := range cfg.Extra {
			extra[k] = v
		}
		extra["prompt_cache_key"] = cfg.SessionID
		extra[provider.ExtraPromptCacheKeyAuto] = true
	}
	// 5. build the provider stream with a derived cancel so any early exit
	// stops the producer goroutine promptly.
	streamCtx, cancelStream := context.WithCancel(ctx)
	defer cancelStream()
	stream, err := cfg.Stream(streamCtx, cfg.Model, llm, provider.StreamConfig{
		APIKey:        key,
		ThinkingLevel: cfg.ThinkingLevel,
		Temperature:   cfg.Temperature,
		TopP:          cfg.TopP,
		Extra:         extra,
	})
	if err != nil {
		// Early "cannot build stream" failure: synthesize a terminal message so
		// the loop has a uniform assistant message to record.
		return newErrorAssistantMessage(cfg, err), nil
	}

	// 6. drain the stream. Keep the latest partial locally and write it into the
	// context only when the stream settles (or aborts). The partial is copied
	// into the Message interface on every write, so avoiding one write per delta
	// removes an allocation from the hottest streaming path.
	var partial agentcore.AssistantMessage
	havePartial := false
	storedPartial := false
	storePartial := func() {
		if !havePartial {
			return
		}
		if !storedPartial {
			agentCtx.Messages = append(agentCtx.Messages, partial)
		} else {
			agentCtx.Messages[len(agentCtx.Messages)-1] = partial
		}
		storedPartial = true
	}

	for ev := range stream.Events() {
		switch e := ev.(type) {
		case provider.StreamStartEvent:
			partial, havePartial = e.Partial, true
			if err := emit(ctx, agentcore.MessageStartEvent{Message: e.Partial}); err != nil {
				storePartial()
				markBackfilledAborted(agentCtx, storedPartial, ctx.Err())
				return agentcore.AssistantMessage{}, err
			}
		case provider.StreamTextEvent:
			partial, havePartial = e.Partial, true
			if err := emit(ctx, agentcore.MessageUpdateEvent{Message: e.Partial, AssistantMessageEvent: e}); err != nil {
				storePartial()
				markBackfilledAborted(agentCtx, storedPartial, ctx.Err())
				return agentcore.AssistantMessage{}, err
			}
		case provider.StreamThinkingEvent:
			partial, havePartial = e.Partial, true
			if err := emit(ctx, agentcore.MessageUpdateEvent{Message: e.Partial, AssistantMessageEvent: e}); err != nil {
				storePartial()
				markBackfilledAborted(agentCtx, storedPartial, ctx.Err())
				return agentcore.AssistantMessage{}, err
			}
		case provider.StreamToolCallEvent:
			partial, havePartial = e.Partial, true
			if err := emit(ctx, agentcore.MessageUpdateEvent{Message: e.Partial, AssistantMessageEvent: e}); err != nil {
				storePartial()
				markBackfilledAborted(agentCtx, storedPartial, ctx.Err())
				return agentcore.AssistantMessage{}, err
			}
		case provider.StreamDoneEvent:
			msg := tagAssistantMetadata(e.Message, cfg)
			finalizeMessage(agentCtx, msg, &storedPartial)
			if err := emit(ctx, agentcore.MessageEndEvent{Message: msg}); err != nil {
				return agentcore.AssistantMessage{}, err
			}
			return msg, nil
		case provider.StreamErrorEvent:
			storePartial()
			msg := tagAssistantMetadata(mergeErrorFinalMessage(agentCtx, e.Message, storedPartial, ctx.Err()), cfg)
			finalizeMessage(agentCtx, msg, &storedPartial)
			if err := emit(ctx, agentcore.MessageEndEvent{Message: msg}); err != nil {
				return agentcore.AssistantMessage{}, err
			}
			return msg, nil
		}
	}

	// 7. stream ended without done/error: fall back to the stream result.
	final, resErr := stream.Result(ctx)
	if resErr != nil {
		storePartial()
		errMsg := newErrorAssistantMessage(cfg, resErr)
		if ctx.Err() != nil {
			errMsg.StopReason = agentcore.StopReasonAborted
		}
		if storedPartial {
			msg := tagAssistantMetadata(mergeErrorFinalMessage(agentCtx, errMsg, storedPartial, ctx.Err()), cfg)
			finalizeMessage(agentCtx, msg, &storedPartial)
			return msg, nil
		}
		return errMsg, nil
	}
	if final.StopReason == agentcore.StopReasonError || final.StopReason == agentcore.StopReasonAborted {
		storePartial()
		final = mergeErrorFinalMessage(agentCtx, final, storedPartial, ctx.Err())
	}
	final = tagAssistantMetadata(final, cfg)
	finalizeMessage(agentCtx, final, &storedPartial)
	if err := emit(ctx, agentcore.MessageEndEvent{Message: final}); err != nil {
		return agentcore.AssistantMessage{}, err
	}
	return final, nil
}

func tagAssistantMetadata(msg agentcore.AssistantMessage, cfg LoopConfig) agentcore.AssistantMessage {
	if msg.Model == "" && cfg.Model != "" {
		msg.Model = cfg.Model
	}
	// Always stamp the runtime's authoritative logical provider name when set,
	// overriding wire-protocol defaults like "anthropic"/"openai" set by
	// generic SSE decoders so providers such as minimax/bedrock/openrouter
	// preserve their true provider identity for Clean Model Switching.
	if cfg.Provider != "" {
		msg.Provider = cfg.Provider
	}
	return msg
}

func markBackfilledAborted(agentCtx *agentcore.AgentContext, addedPartial bool, ctxErr error) {
	if !addedPartial || len(agentCtx.Messages) == 0 {
		return
	}
	am, ok := agentCtx.Messages[len(agentCtx.Messages)-1].(agentcore.AssistantMessage)
	if !ok {
		return
	}
	if am.StopReason == "" {
		am.StopReason = agentcore.StopReasonAborted
	}
	if am.ErrorMessage == "" && ctxErr != nil {
		am.ErrorMessage = ctxErr.Error()
	}
	agentCtx.Messages[len(agentCtx.Messages)-1] = am
}

// mergeErrorFinalMessage preserves any partial content already streamed into
// agentCtx.Messages when a terminal error/abort event carries an empty payload,
// and normalizes StopReasonError to StopReasonAborted when ctx is canceled.
func mergeErrorFinalMessage(agentCtx *agentcore.AgentContext, final agentcore.AssistantMessage, addedPartial bool, ctxErr error) agentcore.AssistantMessage {
	if addedPartial && len(agentCtx.Messages) > 0 {
		if prev, ok := agentCtx.Messages[len(agentCtx.Messages)-1].(agentcore.AssistantMessage); ok {
			if len(final.Content) == 0 && len(prev.Content) > 0 {
				final.Content = prev.Content
			}
			if final.Model == "" {
				final.Model = prev.Model
			}
			if final.Provider == "" {
				final.Provider = prev.Provider
			}
			if final.API == "" {
				final.API = prev.API
			}
			if final.Usage == nil {
				final.Usage = prev.Usage
			}
		}
	}
	if ctxErr != nil && (final.StopReason == "" || final.StopReason == agentcore.StopReasonError) {
		final.StopReason = agentcore.StopReasonAborted
	}
	return final
}

// finalizeMessage replaces the placeholder partial with the final message, or
// appends it if the provider sent done/error without a prior start.
func finalizeMessage(agentCtx *agentcore.AgentContext, final agentcore.AssistantMessage, addedPartial *bool) {
	if *addedPartial {
		agentCtx.Messages[len(agentCtx.Messages)-1] = final
	} else {
		agentCtx.Messages = append(agentCtx.Messages, final)
		*addedPartial = true
	}
}

// newErrorAssistantMessage builds a terminal assistant message for an early
// failure that never produced a provider stream.
func newErrorAssistantMessage(cfg LoopConfig, err error) agentcore.AssistantMessage {
	return agentcore.AssistantMessage{
		RoleField:    agentcore.RoleAssistant,
		Model:        cfg.Model,
		Provider:     cfg.Provider,
		StopReason:   agentcore.StopReasonError,
		ErrorMessage: err.Error(),
	}
}
