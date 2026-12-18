// Package session provides the public, embeddable tree-structured JSONL session
// persistence SDK for sparrow-agent.
//
// Each session is stored as an append-only JSONL file (Schema v4) where line 1
// is a [Header] and every subsequent line is an [Entry] carrying a unique ID,
// optional ParentID (forming a conversation tree), UTC timestamp, and a typed
// payload ([EntryTypeMessage], [EntryTypeModelChange],
// [EntryTypeThinkingLevelChange], [EntryTypeCompaction],
// [EntryTypeBranchSummary], [EntryTypeUsage], [EntryTypeContextEdit], or
// [EntryTypeCustom]). Legacy v1, v2, and v3 session files remain readable and
// are transparently migrated on load.
//
// Storage is abstracted behind the [Store] interface, with two implementations:
//   - [FileStore]: persists sessions as <id>.jsonl under a directory (typically
//     $SPARROW_HOME/sessions or ~/.sparrow/sessions) using per-session mutexes,
//     O_APPEND writes for new entries, atomic temp-file + rename for creation
//     and header updates, and an mtime+size cache for fast [FileStore.List].
//   - [MemoryStore]: goroutine-safe in-memory store with deep-copy isolation
//     for tests and embedded hosts.
//
// Compaction and branch switching are non-destructive: appending a compaction
// or branch_summary entry never overwrites prior branches in the file.
// [Store.ResolveBranch] walks the root-to-leaf path and reconstructs the
// effective model/provider/thinking configuration and post-compaction context.
//
// Concurrency: [FileStore] and [MemoryStore] are safe for concurrent use by
// multiple goroutines within a single process. Cross-process session locking is
// intentionally out of scope until Stage 4.
package session
