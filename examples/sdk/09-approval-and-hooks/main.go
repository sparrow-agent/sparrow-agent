// Command 09-approval-and-hooks shows how to gate side-effecting tools with a
// trust.Manager and an interactive ApprovalHandler, and how to observe or
// intercept the agent lifecycle in-process using agent.Hooks.
//
//	export ANTHROPIC_API_KEY=sk-...
//	go run ./examples/sdk/09-approval-and-hooks
package main

import (
	"context"
	"fmt"
	"log"
	"os"
	"strings"

	"github.com/sparrow-agent/sparrow-agent/agent"
	"github.com/sparrow-agent/sparrow-agent/trust"
)

func main() {
	ctx := context.Background()

	// Use an in-memory trust manager for this demo; pass trust.NewManager(trust.DefaultPath())
	// to share directory trust decisions with ~/.sparrow/trust.json.
	tm := trust.NewMemoryManager()

	sess, err := agent.New(
		agent.WithModel("claude-opus-4-8"),
		agent.WithAPIKey(os.Getenv("ANTHROPIC_API_KEY")),
		agent.WithTools("read", "bash"),
		agent.WithTrustManager(tm),
		agent.WithApprovalTools("bash"),
		agent.WithApprovalHandler(func(ctx context.Context, req agent.ApprovalRequest) (agent.ApprovalDecision, error) {
			fmt.Printf("[approval] tool=%s summary=%q dir=%s\n", req.ToolName, req.Summary, req.WorkingDir)
			// In a real UI/daemon, prompt the user and return ApprovalScopeOnce,
			// ApprovalScopeSession, or ApprovalScopeDirectory.
			return agent.ApprovalDecision{
				Allow: true,
				Scope: agent.ApprovalScopeOnce,
			}, nil
		}),
		agent.WithHooks(agent.Hooks{
			BeforeAgentStart: func(ctx context.Context, ev *agent.BeforeAgentStartEvent) (*agent.BeforeAgentStartResult, error) {
				fmt.Printf("[hook] BeforeAgentStart model=%s provider=%s\n", ev.Model, ev.Provider)
				return nil, nil
			},
			OnToolCall: func(ctx context.Context, ev *agent.ToolCallEvent) (*agent.ToolCallDecision, error) {
				// Example policy: block destructive shell commands before approval.
				if ev.ToolName == "bash" && strings.Contains(string(ev.Arguments), "rm -rf") {
					return &agent.ToolCallDecision{
						Block:  true,
						Reason: "rm -rf is blocked by host policy",
					}, nil
				}
				return nil, nil
			},
			OnToolResult: func(ctx context.Context, ev *agent.ToolResultEvent) (*agent.ToolResultOverride, error) {
				fmt.Printf("[hook] OnToolResult tool=%s isError=%v\n", ev.ToolName, ev.IsError)
				return nil, nil
			},
		}),
	)
	if err != nil {
		log.Fatalf("create session: %v", err)
	}
	defer sess.Close()

	reply, err := sess.Prompt(ctx, "Run `echo hello-from-sparrow` with bash and report the output.")
	if err != nil {
		log.Fatalf("prompt: %v", err)
	}
	fmt.Println("\nReply:", reply)
}
