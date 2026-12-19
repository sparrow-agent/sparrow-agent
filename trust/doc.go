// Package trust provides a concurrency-safe, stdlib-only directory trust store
// compatible with ~/.sparrow/trust.json.
//
// Decisions are stored as a JSON map of cleaned directory paths to nullable
// booleans (true = Trusted, false = Untrusted, null = explicit Undecided),
// persisted atomically via temporary file creation and rename.
package trust
