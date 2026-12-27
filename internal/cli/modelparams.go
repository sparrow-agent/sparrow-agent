package cli

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"math"

	pubconfig "github.com/sparrow-agent/sparrow-agent/config"
	"github.com/sparrow-agent/sparrow-agent/internal/agentcore"
	"github.com/sparrow-agent/sparrow-agent/internal/cli/config"
	"github.com/sparrow-agent/sparrow-agent/internal/compaction"
	"github.com/sparrow-agent/sparrow-agent/internal/provider"
)

// CloneFloatPtr returns a copy of p, or nil when p is nil.
func CloneFloatPtr(p *float64) *float64 {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

// CloneImageLimits returns a copy of l, or nil when l is nil.
func CloneImageLimits(l *pubconfig.ImageInputLimits) *pubconfig.ImageInputLimits {
	if l == nil {
		return nil
	}
	cp := *l
	return &cp
}

// HasActiveImageLimits reports whether l enforces at least one positive bound.
func HasActiveImageLimits(l *pubconfig.ImageInputLimits) bool {
	return l != nil && (l.MaxWidthPx > 0 || l.MaxHeightPx > 0 || l.MaxBytes > 0)
}

// CloneModelEntry returns a deep copy of e, or nil when e is nil.
func CloneModelEntry(e *config.ModelConfig) *config.ModelConfig {
	if e == nil {
		return nil
	}
	cp := *e
	if e.Tags != nil {
		cp.Tags = append([]string(nil), e.Tags...)
	}
	if e.SamplingParamsByThinkingLevel != nil {
		cp.SamplingParamsByThinkingLevel = make(map[string]pubconfig.SamplingParams, len(e.SamplingParamsByThinkingLevel))
		for k, sp := range e.SamplingParamsByThinkingLevel {
			cp.SamplingParamsByThinkingLevel[k] = pubconfig.SamplingParams{
				Temperature: CloneFloatPtr(sp.Temperature),
				TopP:        CloneFloatPtr(sp.TopP),
			}
		}
	}
	if e.Compaction != nil {
		c := *e.Compaction
		cp.Compaction = &c
	}
	if e.ImageLimits != nil {
		l := *e.ImageLimits
		cp.ImageLimits = &l
	}
	return &cp
}

// ResolveCompactionSettings builds effective CompactionSettings following:
//
//	[[models]].compaction > global [compaction]/[checkpoint] > built-in default
//
// When contextWindow <= 0, DefaultCompactionSettings is returned unchanged so
// auto-compaction stays disabled on an unknown window.
func ResolveCompactionSettings(
	contextWindow int,
	globalMaxContext config.MaxContext,
	globalReserved config.IntOrString,
	entryCompaction *pubconfig.CompactionBudget,
) compaction.CompactionSettings {
	s := compaction.DefaultCompactionSettings
	if contextWindow <= 0 {
		return s
	}
	if globalMaxContext.IsSet() {
		if tok := globalMaxContext.Resolve(contextWindow); tok > 0 {
			s.MaxContext = tok
		}
	}
	if globalReserved.Set {
		if rv, err := pubconfig.ResolveTokenBudget("checkpoint.reserved", globalReserved); err == nil && rv.IsSet() {
			if tok := rv.Resolve(contextWindow); tok > 0 {
				s.ReserveTokens = tok
			}
		}
	}
	if entryCompaction != nil {
		if entryCompaction.MaxContext.Set {
			if mc, err := pubconfig.ResolveTokenBudget("model.compaction.max_context", entryCompaction.MaxContext); err == nil && mc.IsSet() {
				if tok := mc.Resolve(contextWindow); tok > 0 {
					s.MaxContext = tok
				}
			}
		}
		if entryCompaction.Reserved.Set {
			if rv, err := pubconfig.ResolveTokenBudget("model.compaction.reserved", entryCompaction.Reserved); err == nil && rv.IsSet() {
				if tok := rv.Resolve(contextWindow); tok > 0 {
					s.ReserveTokens = tok
				}
			}
		}
	}
	return s
}

// SanitizeSamplingParams validates Temperature in [0, 2] and TopP in (0, 1]
// (omitting NaN/Inf and out-of-range values) and returns cloned pointers.
func SanitizeSamplingParams(rawTemp, rawTopP *float64) (temp *float64, topP *float64) {
	if rawTemp != nil {
		t := *rawTemp
		if !math.IsNaN(t) && !math.IsInf(t, 0) && t >= 0 && t <= 2 {
			temp = CloneFloatPtr(rawTemp)
		}
	}
	if rawTopP != nil {
		p := *rawTopP
		if !math.IsNaN(p) && !math.IsInf(p, 0) && p > 0 && p <= 1 {
			topP = CloneFloatPtr(rawTopP)
		}
	}
	return temp, topP
}

// ResolveEntrySamplingParams returns cloned Temperature and TopP overrides for
// the given thinking level, omitting any value outside config.Validate bounds.
func ResolveEntrySamplingParams(entry *config.ModelConfig, thinking agentcore.ThinkingLevel) (temp *float64, topP *float64) {
	if entry == nil {
		return nil, nil
	}
	sp, ok := entry.ResolveSamplingParams(string(thinking))
	if !ok {
		return nil, nil
	}
	return SanitizeSamplingParams(sp.Temperature, sp.TopP)
}

// WrapStreamWithImageLimits returns a StreamFn that enforces limits on outbound
// in-memory copies of message images without mutating agentCtx.Messages or
// persisted JSONL history. Zero/nil limits return base directly (zero cost).
func WrapStreamWithImageLimits(base provider.StreamFn, limits *pubconfig.ImageInputLimits) provider.StreamFn {
	if base == nil || !HasActiveImageLimits(limits) {
		return base
	}
	lim := *limits
	return func(ctx context.Context, model string, llm provider.LlmContext, cfg provider.StreamConfig) (*provider.AssistantMessageEventStream, error) {
		scaledMsgs, err := scaleOutboundMessages(llm.Messages, lim)
		if err != nil {
			return nil, err
		}
		llm.Messages = scaledMsgs
		return base(ctx, model, llm, cfg)
	}
}

func scaleOutboundMessages(msgs agentcore.MessageList, lim pubconfig.ImageInputLimits) (agentcore.MessageList, error) {
	if len(msgs) == 0 {
		return msgs, nil
	}
	var out agentcore.MessageList
	for i, m := range msgs {
		var (
			nextMsg agentcore.Message
			changed bool
			err     error
		)
		switch msg := m.(type) {
		case agentcore.UserMessage:
			var content agentcore.ContentList
			content, changed, err = scaleContentList(msg.Content, lim)
			if changed {
				cp := msg
				cp.Content = content
				nextMsg = cp
			}
		case agentcore.ToolResultMessage:
			var content agentcore.ContentList
			content, changed, err = scaleContentList(msg.Content, lim)
			if changed {
				cp := msg
				cp.Content = content
				nextMsg = cp
			}
		}
		if err != nil {
			return nil, err
		}
		if changed {
			if out == nil {
				out = make(agentcore.MessageList, len(msgs))
				copy(out, msgs)
			}
			out[i] = nextMsg
		}
	}
	if out == nil {
		return msgs, nil
	}
	return out, nil
}

func scaleContentList(content agentcore.ContentList, lim pubconfig.ImageInputLimits) (agentcore.ContentList, bool, error) {
	if len(content) == 0 {
		return content, false, nil
	}
	var out agentcore.ContentList
	for i, block := range content {
		img, ok := block.(agentcore.ImageContent)
		if !ok {
			continue
		}
		raw, err := base64.StdEncoding.DecodeString(img.Data)
		if err != nil {
			return nil, false, fmt.Errorf("image scale: invalid base64 image data: %w", err)
		}
		scaled, outMIME, err := pubconfig.ScaleImage(raw, img.MimeType, lim)
		if err != nil {
			return nil, false, err
		}
		if bytes.Equal(scaled, raw) && outMIME == img.MimeType {
			continue
		}
		if out == nil {
			out = make(agentcore.ContentList, len(content))
			copy(out, content)
		}
		cp := img
		cp.Data = base64.StdEncoding.EncodeToString(scaled)
		cp.MimeType = outMIME
		out[i] = cp
	}
	if out == nil {
		return content, false, nil
	}
	return out, true, nil
}

// WithOutputSettings snapshots model parameters at the same boundary as
// sampling and image limits, so later switches cannot mutate in-flight calls.
func WithOutputSettings(base provider.StreamFn, entry *pubconfig.ModelEntry) provider.StreamFn {
	if base == nil || entry == nil || (entry.MaxOutputTokens == 0 && entry.ServiceTier == "") {
		return base
	}
	n, tier, err := entry.MaxOutputTokens, entry.ServiceTier, entry.ValidateOutput()
	return func(ctx context.Context, model string, llm provider.LlmContext, cfg provider.StreamConfig) (*provider.AssistantMessageEventStream, error) {
		if err != nil {
			return nil, err
		}
		cfg.MaxOutputTokens, cfg.ServiceTier = n, tier
		return base(ctx, model, llm, cfg)
	}
}
