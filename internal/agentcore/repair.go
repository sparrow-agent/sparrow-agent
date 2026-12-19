package agentcore

import "time"

// RepairUnclosedToolCalls ensures every AssistantMessage containing tool calls
// is immediately followed by matching ToolResultMessages for all its tool call
// IDs, and trims any trailing empty aborted AssistantMessage placeholder.
//
// The function is idempotent and safe to call on both active runtime contexts
// and persisted session histories.
func RepairUnclosedToolCalls(msgs MessageList, now int64) MessageList {
	if len(msgs) == 0 {
		return msgs
	}
	if now == 0 {
		now = time.Now().UnixMilli()
	}

	// 1. Trim trailing empty aborted assistant placeholder(s) so an abort before
	// any model content does not leave an empty assistant turn.
	end := len(msgs)
	for end > 0 {
		am, ok := msgs[end-1].(AssistantMessage)
		if !ok || am.StopReason != StopReasonAborted || assistantHasMeaningfulContent(am) {
			break
		}
		end--
	}

	// 2. Fast-path check: scan whether any AssistantMessage has unclosed tool calls.
	needsRepair := end != len(msgs)
	if !needsRepair {
		for i := 0; i < end; i++ {
			am, ok := msgs[i].(AssistantMessage)
			if !ok {
				continue
			}
			calls := am.ToolCalls()
			if len(calls) == 0 {
				continue
			}
			answered := make(map[string]bool, len(calls))
			j := i + 1
			for j < end {
				tr, ok := msgs[j].(ToolResultMessage)
				if !ok {
					break
				}
				answered[tr.ToolCallID] = true
				j++
			}
			for _, c := range calls {
				if !answered[c.ID] {
					needsRepair = true
					break
				}
			}
			if needsRepair {
				break
			}
			i = j - 1
		}
	}
	if !needsRepair {
		return msgs
	}

	// 3. Rebuild with missing ToolResultMessages inserted immediately after any
	// existing contiguous ToolResultMessages for each AssistantMessage.
	out := make(MessageList, 0, end+4)
	for i := 0; i < end; i++ {
		am, ok := msgs[i].(AssistantMessage)
		if !ok {
			out = append(out, msgs[i])
			continue
		}
		calls := am.ToolCalls()
		out = append(out, am)
		if len(calls) == 0 {
			continue
		}
		answered := make(map[string]bool, len(calls))
		j := i + 1
		for j < end {
			tr, ok := msgs[j].(ToolResultMessage)
			if !ok {
				break
			}
			answered[tr.ToolCallID] = true
			out = append(out, tr)
			j++
		}
		for _, c := range calls {
			if answered[c.ID] {
				continue
			}
			answered[c.ID] = true
			out = append(out, ToolResultMessage{
				RoleField:  RoleToolResult,
				ToolCallID: c.ID,
				ToolName:   c.Name,
				Content:    ContentList{NewTextContent("Tool execution was aborted before completion.")},
				Details:    map[string]any{"aborted": true},
				IsError:    true,
				Timestamp:  now,
			})
		}
		i = j - 1
	}
	return out
}

func assistantHasMeaningfulContent(am AssistantMessage) bool {
	for _, block := range am.Content {
		switch b := block.(type) {
		case TextContent:
			if b.Text != "" {
				return true
			}
		case ThinkingContent:
			if b.Thinking != "" {
				return true
			}
		case ToolCallContent:
			return true
		case ImageContent:
			if b.Data != "" {
				return true
			}
		}
	}
	return false
}
