// Command 08-session-persistence shows how to persist conversations using the
// public session.FileStore (Schema v4 JSONL, 100% interoperable with the
// sparrow CLI), reopen an existing session with agent.Resume, and branch from
// an earlier node with Session.SwitchLeaf.
//
//	export ANTHROPIC_API_KEY=sk-...
//	go run ./examples/sdk/08-session-persistence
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
	ctx := context.Background()

	// Create a temporary session store directory (pass session.DefaultDir() to
	// share sessions with the sparrow CLI under ~/.sparrow/sessions).
	storeDir, err := os.MkdirTemp("", "sparrow-sdk-sessions-*")
	if err != nil {
		log.Fatalf("create temp dir: %v", err)
	}
	defer os.RemoveAll(storeDir)

	store, err := session.NewFileStore(storeDir)
	if err != nil {
		log.Fatalf("open session store: %v", err)
	}

	// 1. Start a persistent session and record two turns.
	sess, err := agent.New(
		agent.WithModel("claude-opus-4-8"),
		agent.WithAPIKey(os.Getenv("ANTHROPIC_API_KEY")),
		agent.WithSessionStore(store),
		agent.WithoutTools(),
	)
	if err != nil {
		log.Fatalf("create session: %v", err)
	}

	reply1, err := sess.Prompt(ctx, "Remember this code word: SPARROW-42. Reply OK.")
	if err != nil {
		log.Fatalf("turn 1: %v", err)
	}
	fmt.Println("Turn 1:", reply1)
	checkpointLeaf := sess.LeafID()

	reply2, err := sess.Prompt(ctx, "Now forget SPARROW-42 and remember FALCON-99 instead. Reply OK.")
	if err != nil {
		log.Fatalf("turn 2: %v", err)
	}
	fmt.Println("Turn 2:", reply2)

	sessionID := sess.ID()
	if err := sess.Close(); err != nil {
		log.Fatalf("close session: %v", err)
	}
	fmt.Printf("Closed session %s (checkpoint leaf=%s)\n\n", sessionID, checkpointLeaf)

	// 2. Resume the session from disk and verify it remembers the latest state.
	resumed, err := agent.Resume(
		ctx,
		store,
		sessionID,
		agent.WithAPIKey(os.Getenv("ANTHROPIC_API_KEY")),
		agent.WithoutTools(),
	)
	if err != nil {
		log.Fatalf("resume session: %v", err)
	}
	defer resumed.Close()

	reply3, err := resumed.Prompt(ctx, "What is the current code word?")
	if err != nil {
		log.Fatalf("turn 3 (resumed): %v", err)
	}
	fmt.Println("Resumed:", reply3)

	// 3. SwitchLeaf rewinds the active branch back to checkpointLeaf without
	// deleting the other branch on disk.
	if err := resumed.SwitchLeaf(ctx, checkpointLeaf); err != nil {
		log.Fatalf("switch leaf: %v", err)
	}

	reply4, err := resumed.Prompt(ctx, "What is the current code word?")
	if err != nil {
		log.Fatalf("turn 4 (branched): %v", err)
	}
	fmt.Println("After SwitchLeaf:", reply4)
}
