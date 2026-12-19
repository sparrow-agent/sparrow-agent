// Command 10-interactive-runtime demonstrates Stage 2 runtime capabilities:
//
//   - Subscribe to push-based v2 lifecycle events (panic-isolated, concurrent-safe)
//
//   - Send multimodal ContentPart input with StreamContent
//
//   - Queue FollowUp messages concurrently from another goroutine while running
//
//   - Dynamically adjust tools and thinking level between runs (see also SetModel / Compact)
//
//     export ANTHROPIC_API_KEY=sk-...
//     go run ./examples/sdk/10-interactive-runtime
package main

import (
	"context"
	"fmt"
	"log"
	"os"
	"time"

	"github.com/sparrow-agent/sparrow-agent/agent"
)

func main() {
	ctx := context.Background()

	sess, err := agent.New(
		agent.WithModel("claude-opus-4-8"),
		agent.WithAPIKey(os.Getenv("ANTHROPIC_API_KEY")),
		agent.WithTools("read", "grep", "find"),
		agent.WithThinkingLevel("low"),
	)
	if err != nil {
		log.Fatalf("create session: %v", err)
	}
	defer sess.Close()

	// 1. Register a persistent v2 event subscriber across all runs.
	unsubscribe := sess.Subscribe(func(ev agent.Event) {
		switch e := ev.(type) {
		case agent.AgentStartEvent:
			fmt.Printf("\n[event] agent_start session=%s\n", e.SessionID)
		case agent.MessageDeltaEvent:
			fmt.Print(e.Text)
		case agent.QueueUpdateEvent:
			fmt.Printf("\n[event] queue kind=%s action=%s steer=%d follow_up=%d\n",
				e.Kind, e.Action, e.SteerCount, e.FollowUpCount)
		case agent.UsageEvent:
			fmt.Printf("\n[event] usage in=%d out=%d cache_read=%d ctx=%d\n",
				e.Usage.InputTokens, e.Usage.OutputTokens, e.Usage.CacheReadTokens, e.Usage.ContextUsedTokens)
		case agent.AgentEndEvent:
			fmt.Printf("\n[event] agent_end turns=%d reason=%s\n", e.TurnCount, e.Reason)
		case agent.CompactionEndEvent:
			fmt.Printf("\n[event] compaction_end before=%d after=%d err=%q\n",
				e.TokensBefore, e.TokensAfter, e.ErrorMessage)
		}
	})
	defer unsubscribe()

	// 2. Run StreamContent in a goroutine and queue a FollowUp concurrently.
	runErr := make(chan error, 1)
	go func() {
		_, err := sess.StreamContent(ctx, []agent.ContentPart{
			agent.TextPart("Name one benefit of Go interfaces in one sentence."),
		}, nil)
		runErr <- err
	}()

	// Wait briefly for the run to enter the running state, then enqueue a follow-up.
	deadline := time.Now().Add(2 * time.Second)
	for !sess.IsRunning() && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if sess.IsRunning() {
		if err := sess.FollowUp(ctx, "Now give a 3-line Go example."); err != nil {
			log.Printf("follow-up skipped: %v", err)
		}
	}

	if err := <-runErr; err != nil {
		log.Fatalf("stream content: %v", err)
	}
	if err := sess.WaitForIdle(ctx); err != nil {
		log.Fatalf("wait for idle: %v", err)
	}

	// 3. Dynamically adjust tools and thinking level while idle.
	if err := sess.SetTools("-grep", "+bash"); err != nil {
		log.Fatalf("set tools: %v", err)
	}
	if err := sess.SetThinkingLevel("medium"); err != nil {
		log.Fatalf("set thinking level: %v", err)
	}
	fmt.Printf("\nActive tools: %v | Thinking: %s | Model: %s\n",
		sess.ToolNames(), sess.ThinkingLevel(), sess.Model())
}
