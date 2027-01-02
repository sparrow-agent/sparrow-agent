package main

import (
	"context"
	"fmt"
	"log"
	"os"

	"github.com/sparrow-agent/sparrow-agent/agent"
	"github.com/sparrow-agent/sparrow-agent/session"
)

func main() {
	store, err := session.DefaultStore()
	if err != nil {
		log.Fatal(err)
	}

	planner, err := agent.New(
		agent.WithModel("openrouter/free"),
		agent.WithAPIKey(os.Getenv("OPENROUTER_API_KEY")),
		agent.WithSessionStore(store),
		agent.WithPlan(),
	)
	if err != nil {
		log.Fatal(err)
	}

	unsub := planner.Subscribe(func(ev agent.Event) {
		switch e := ev.(type) {
		case agent.CollaborationModeChangedEvent:
			fmt.Printf("[mode] %s -> %s\n", e.Old, e.New)
		case agent.PlanDraftUpdatedEvent:
			fmt.Printf("[draft] stale=%v toolCallID=%q len=%d\n", e.Stale, e.ToolCallID, len(e.Draft))
		}
	})
	defer unsub()

	ctx := context.Background()
	if _, err := planner.RequestPlan(ctx, "Outline how to add a --version flag."); err != nil {
		_ = planner.Close()
		log.Fatal(err)
	}

	handoff, err := planner.ApprovePlan(ctx, agent.ApprovePlanOptions{
		Target: agent.ApprovalFreshSession,
	})
	if err != nil {
		_ = planner.Close()
		log.Fatal(err)
	}

	// Close the archived planning session once execution moves to the new sibling.
	// The planning transcript remains persisted in store and can be resumed later.
	_ = planner.Close()
	defer func() { _ = handoff.Session.Close() }()

	fmt.Printf("Executing approved plan in fresh session %s (from %s)\n", handoff.Session.ID(), handoff.OldSessionID)
	reply, err := handoff.Run(ctx, func(ev agent.Event) {
		if d, ok := ev.(agent.MessageDeltaEvent); ok {
			fmt.Print(d.Text)
		}
	})
	if err != nil {
		log.Fatal(err)
	}
	fmt.Printf("\nDone (%d bytes)\n", len(reply))
}
