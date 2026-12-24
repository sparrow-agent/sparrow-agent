// Command 12-schedule-runner demonstrates the pure-stdlib schedule SDK:
//
//   - Persistent JSON FileStore (in a temporary directory here)
//
//   - Parsing a 5-field cron expression with an explicit IANA timezone
//
//   - Creating one-shot and cron jobs
//
//   - Running schedule.Runner until the one-shot job fires and exits cleanly
//
//     go run ./examples/sdk/12-schedule-runner
package main

import (
	"context"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"time"

	"github.com/sparrow-agent/sparrow-agent/schedule"
)

func main() {
	tmpDir, err := os.MkdirTemp("", "sparrow-schedule-example-*")
	if err != nil {
		log.Fatalf("create temp dir: %v", err)
	}
	defer os.RemoveAll(tmpDir)

	// 1. Open a schema-v1 FileStore.
	storePath := filepath.Join(tmpDir, "schedules.json")
	store, err := schedule.NewFileStore(storePath)
	if err != nil {
		log.Fatalf("open schedule store: %v", err)
	}

	// 2. Parse a 5-field cron expression in UTC and preview its next fire time.
	expr, err := schedule.ParseCron("*/15 * * * *", "UTC")
	if err != nil {
		log.Fatalf("parse cron: %v", err)
	}
	fmt.Printf("Next cron fire after now: %s\n", expr.Next(time.Now().UTC()).Format(time.RFC3339))

	// 3. Create one recurring cron job and one immediate one-shot job.
	if _, err := store.Create(schedule.CreateJobInput{
		Name:     "quarterly-check",
		Prompt:   "Summarize repository status.",
		Kind:     schedule.KindCron,
		Cron:     "*/15 * * * *",
		TimeZone: "UTC",
	}); err != nil {
		log.Fatalf("create cron job: %v", err)
	}

	fireAt := time.Now().UTC().Add(100 * time.Millisecond)
	oneShot, err := store.Create(schedule.CreateJobInput{
		Name:   "welcome-reminder",
		Prompt: "Print a short greeting.",
		Kind:   schedule.KindOneShot,
		At:     &fireAt,
	})
	if err != nil {
		log.Fatalf("create oneshot job: %v", err)
	}

	// 4. Start Runner and cancel once the one-shot job has been dispatched.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	runner, err := schedule.NewRunner(schedule.RunnerOptions{
		Store:         store,
		TickInterval:  50 * time.Millisecond,
		OverlapPolicy: schedule.OverlapSkip,
		MisfirePolicy: schedule.MisfireSkip,
		Dispatch: func(_ context.Context, job schedule.Job) schedule.RunOutcome {
			fmt.Printf("Dispatched job %q (%s): %s\n", job.Name, job.Kind, job.Prompt)
			if job.ID == oneShot.ID {
				cancel()
			}
			return schedule.RunOutcome{SessionID: "demo-session"}
		},
		OnError: func(job schedule.Job, err error) {
			log.Printf("job %s error: %v", job.ID, err)
		},
	})
	if err != nil {
		log.Fatalf("new runner: %v", err)
	}

	if err := runner.Run(ctx); err != nil {
		log.Fatalf("runner: %v", err)
	}

	// 5. Inspect persisted job states and bounded RunRecord history.
	for _, job := range store.List() {
		fmt.Printf("Job %q: kind=%s status=%s runs=%d history=%d\n",
			job.Name, job.Kind, job.Status(time.Now().UTC()), job.RunCount, len(job.History))
	}
}
