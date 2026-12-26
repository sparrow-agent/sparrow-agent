// Tests for the `sparrow session` subcommand dispatch (issue #570): the export
// path redacts by default against a real store, the file-format inference, and
// the usage/validation error paths.
package sessioncmd

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sparrow-agent/sparrow-agent/internal/agentcore"
	"github.com/sparrow-agent/sparrow-agent/internal/session"
	pubsession "github.com/sparrow-agent/sparrow-agent/session"
)

func seedSession(t *testing.T) (string, string) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("SPARROW_HOME", home)
	store, err := session.NewStore(filepath.Join(home, "sessions"))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 9, 12, 12, 0, 0, 0, time.UTC)
	header := session.SessionHeader{ID: "20260912-120000-x", CreatedAt: now, UpdatedAt: now, Model: "m", Provider: "p"}
	msgs := agentcore.MessageList{agentcore.UserMessage{RoleField: agentcore.RoleUser,
		Content: agentcore.ContentList{agentcore.NewTextContent("leak me: sk-" + strings.Repeat("l", 24))}}}
	if err := store.Save(header, msgs); err != nil {
		t.Fatal(err)
	}
	return home, header.ID
}

// TestRunExportRedactsByDefault drives the CLI path end to end: the exported
// file must not contain the secret material even though the session does.
func TestRunExportRedactsByDefault(t *testing.T) {
	_, id := seedSession(t)
	out := filepath.Join(t.TempDir(), "share.md")

	var stdout, stderr bytes.Buffer
	code := Run("export", []string{id, "--output", out}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("exit = %d, stderr = %q", code, stderr.String())
	}
	raw, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "sk-"+"lllll") {
		t.Fatalf("export leaks the secret:\n%s", raw)
	}
	if !strings.Contains(string(raw), "[REDACTED]") {
		t.Errorf("export missing redaction placeholder:\n%s", raw)
	}
}

// TestRunExportStdoutJSONLRequiresNoRedact verifies the pipeline-friendly
// stdout path and the redacted-JSONL guard.
func TestRunExportStdoutJSONLRequiresNoRedact(t *testing.T) {
	_, id := seedSession(t)

	var stdout, stderr bytes.Buffer
	if code := Run("export", []string{id, "--format", "json"}, &stdout, &stderr); code != 2 {
		t.Fatalf("redacted jsonl exit = %d, want 2", code)
	}

	stdout.Reset()
	stderr.Reset()
	if code := Run("export", []string{id, "--format", "json", "--no-redact"}, &stdout, &stderr); code != 0 {
		t.Fatalf("no-redact jsonl exit = %d, stderr = %q", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "sk-"+"lllll") {
		t.Error("--no-redact jsonl should keep the raw transcript for archival")
	}
}

// TestRunExportUsageErrors verifies the usage guardrails: unknown subcommand,
// missing id, unknown flag.
func TestRunExportUsageErrors(t *testing.T) {
	var stdout, stderr bytes.Buffer
	cases := [][]string{
		{},
		{"--format", "md"},
		{"some-id", "--bogus"},
	}
	for _, args := range cases {
		if code := Run("export", args, &stdout, &stderr); code != 2 {
			t.Errorf("args %v exit = %d, want 2", args, code)
		}
	}
	if code := Run("frobnicate", nil, &stdout, &stderr); code != 2 {
		t.Errorf("unknown subcommand exit = %d, want 2", code)
	}
}

func TestRunExportStdoutJSONLLosslessV4(t *testing.T) {
	home := t.TempDir()
	t.Setenv("SPARROW_HOME", home)
	store, err := session.NewStore(filepath.Join(home, "sessions"))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	if _, err := store.Public().Create(pubsession.Header{
		Version: pubsession.SchemaVersion, ID: "v4-cli-export", CreatedAt: now, UpdatedAt: now, Model: "m", Provider: "p",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Public().Append("v4-cli-export",
		pubsession.Entry{ID: "mc1", Timestamp: now, Type: pubsession.EntryTypeModelChange, ModelChange: &pubsession.ModelChangeData{Provider: "openai", Model: "gpt-5.4"}},
		pubsession.Entry{ID: "u1", ParentID: "mc1", Timestamp: now.Add(time.Second), Type: pubsession.EntryTypeUsage, Usage: &pubsession.UsageEntryData{Source: "branch_summary", InputTokens: 42, OutputTokens: 8}},
	); err != nil {
		t.Fatal(err)
	}

	var stdout, stderr bytes.Buffer
	if code := Run("export", []string{"v4-cli-export", "--format", "json", "--no-redact"}, &stdout, &stderr); code != 0 {
		t.Fatalf("exit = %d, stderr = %q", code, stderr.String())
	}
	_, entries, err := pubsession.ReadJSONL(strings.NewReader(stdout.String()))
	if err != nil {
		t.Fatalf("ReadJSONL: %v", err)
	}
	if len(entries) != 2 || entries[0].Type != pubsession.EntryTypeModelChange || entries[1].Type != pubsession.EntryTypeUsage {
		t.Fatalf("stdout JSONL did not preserve v4 metadata entries losslessly: %+v", entries)
	}
}

func TestRunExportStdoutHTMLAndInvalidFormat(t *testing.T) {
	_, id := seedSession(t)

	var stdout, stderr bytes.Buffer
	if code := Run("export", []string{id, "--format", "html"}, &stdout, &stderr); code != 0 {
		t.Fatalf("stdout html exit = %d, stderr = %q", code, stderr.String())
	}
	doc := stdout.String()
	if !strings.Contains(doc, "<!DOCTYPE html>") || !strings.Contains(doc, "[REDACTED]") || strings.Contains(doc, "sk-"+"lllll") {
		t.Fatalf("unexpected stdout HTML export:\n%s", doc)
	}

	for _, bad := range []string{"invalid", "yaml"} {
		stdout.Reset()
		stderr.Reset()
		if code := Run("export", []string{id, "--format", bad}, &stdout, &stderr); code != 2 {
			t.Errorf("--format %s exit = %d, want 2 (stderr=%q)", bad, code, stderr.String())
		}
		if !strings.Contains(stderr.String(), "unknown export format") {
			t.Errorf("--format %s stderr = %q, want unknown export format message", bad, stderr.String())
		}
	}
}

func TestExportEqualsAndHelp(t *testing.T) {
	_, id := seedSession(t)
	path := filepath.Join(t.TempDir(), "file=1.md")
	var out, errs bytes.Buffer
	if code := Run("export", []string{"--help"}, &out, &errs); code != 0 || !strings.Contains(out.String(), "--format") {
		t.Errorf("help: %d %s", code, &errs)
	}
	if code := Run("export", []string{"--format=md", id, "--output=" + path, "--no-redact=false"}, &out, &errs); code != 0 {
		t.Fatal(&errs)
	}
	if data, err := os.ReadFile(path); err != nil || !bytes.Contains(data, []byte("[REDACTED]")) {
		t.Fatal("redacted output missing", err)
	}
}

func TestNamedAndArchiveExportAndProjectList(t *testing.T) {
	home, id := seedSession(t)
	dir := filepath.Join(home, "sessions")
	store, err := session.NewStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Public().UpdateTitle(id, "weekly review"); err != nil {
		t.Fatal(err)
	}
	var out, errs bytes.Buffer
	input := filepath.Join(dir, id+".jsonl")
	archive := filepath.Join(t.TempDir(), "different.jsonl")
	if _, err := store.Export(id, archive); err != nil {
		t.Fatal(err)
	}
	for _, arg := range []string{"weekly review", input, archive} {
		out.Reset()
		if Run("export", []string{arg}, &out, &errs) != 0 || !strings.Contains(out.String(), "[REDACTED]") {
			t.Fatal(arg, out.String(), errs.String())
		}
	}
	if Run("export", []string{archive, "-o", archive}, &out, &errs) == 0 {
		t.Fatal("source overwritten")
	}
	for _, opt := range []string{"--project", "--all"} {
		out.Reset()
		if Run("list", []string{opt}, &out, &errs) != 0 || strings.Contains(out.String(), "weekly review") != (opt == "--all") {
			t.Fatal(out.String(), errs.String())
		}
	}
	if Run("list", []string{"--all", "--project"}, &out, &errs) != 2 {
		t.Fatal("conflicting scopes")
	}
	items, err := store.List()
	if err != nil || len(items) != 1 {
		t.Fatal(items, err)
	}
}
