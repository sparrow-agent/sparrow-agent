// Package schedule provides a pure standard-library scheduler SDK for
// one-shot, fixed-interval, and 5-field cron jobs.
//
// It embeds the IANA timezone database via _ "time/tzdata" so cron evaluation
// and wall-clock target parsing work consistently on every platform (including
// Windows). All stored instants are normalized to UTC.
//
// # Job Kinds
//
//   - [KindOneShot]: fires once at an absolute UTC instant [Job.At].
//   - [KindInterval]: fires at fixed intervals of [Job.IntervalSeconds]
//     (minimum [MinIntervalSeconds], explicitly typed as int64 seconds to avoid
//     Go's time.Duration nanosecond JSON serialization pitfall).
//   - [KindCron]: fires according to a 5-field cron expression [Job.Cron]
//     evaluated in [Job.TimeZone] (default "UTC"; "Local" is rejected).
//
// # Persistence and Execution
//
// [Store] has two concurrency-safe implementations: [MemoryStore] for
// session-local reminders and [FileStore] for atomic schema-v1 JSON persistence
// (mode 0o600, bounded per-job [RunRecord] history). [Runner] polls a [Store],
// prevents overlapping executions of the same job, applies [MisfirePolicy]
// recovery after downtime, records run outcomes automatically, and waits for
// in-flight dispatches when its context is canceled.
package schedule
