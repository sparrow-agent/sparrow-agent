package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"github.com/sparrow-agent/sparrow-agent/config"
	"github.com/sparrow-agent/sparrow-agent/internal/provider"
	"github.com/sparrow-agent/sparrow-agent/internal/session"
	"github.com/spf13/pflag"
)

const diagnosticUsage = `usage: sparrow init [--model id]
       sparrow doctor [--fix]
       sparrow provider list
       sparrow provider status|models|check [provider | --connection name]
A provider name selects that built-in provider, ignoring named connections and model routes.
Only matching top-level settings without a default connection apply. An unrelated or absent default shows model="".
Use --connection for a named route. Omit both selectors to use the startup configuration.
Only provider check contacts the remote model catalog and may run a configured credential command.`

func configCommand(ctx context.Context, args []string, out, diag io.Writer) int {
	fail := func(msg string) int { fmt.Fprintln(diag, msg); return 1 }
	usage := func() int { fmt.Fprintln(diag, diagnosticUsage); return 2 }
	action := args[0]
	args = args[1:]
	fs := pflag.NewFlagSet(action, pflag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var model, connection string
	var fix bool
	switch action {
	case "init":
		fs.StringVar(&model, "model", "", "default model")
	case "doctor":
		fs.BoolVar(&fix, "fix", false, "create missing config and restrict file permissions")
	case "provider":
		if len(args) == 0 {
			return usage()
		}
		action, args = "provider "+args[0], args[1:]
		fs.StringVar(&connection, "connection", "", "named connection")
	}
	if action == "provider --help" || action == "provider -h" {
		fmt.Fprintln(out, diagnosticUsage)
		return 0
	}
	if err := fs.Parse(args); err != nil {
		if err == pflag.ErrHelp {
			fmt.Fprintln(out, diagnosticUsage)
			return 0
		}
		return usage()
	}
	path := config.DefaultPath()
	if path == "" {
		return fail("configuration path unavailable")
	}
	if action == "init" {
		if fs.NArg() != 0 || fs.Changed("model") && strings.TrimSpace(model) == "" {
			return usage()
		}
		if err := initialize(path, model, out); err != nil {
			return fail(err.Error())
		}
		return 0
	}
	if action == "doctor" {
		if fs.NArg() != 0 {
			return usage()
		}
		return doctor(path, fix, out)
	}
	loaded, err := config.NewStore(path).Load()
	if err != nil {
		return fail("cannot read configuration; check TOML syntax")
	}
	cfg := loaded.Config
	if action == "provider list" {
		if fs.NArg() != 0 || fs.Changed("connection") {
			return usage()
		}
		for _, p := range provider.ProviderSpecs() {
			fmt.Fprintf(out, "%s\t%s\n", p.Name, p.Protocol)
		}
		for _, n := range slices.Sorted(maps.Keys(cfg.Connections)) {
			fmt.Fprintf(out, "connection %q\n", n)
		}
		return 0
	}
	if action != "provider models" && action != "provider status" && action != "provider check" {
		return usage()
	}
	if fs.NArg() > 1 || fs.Changed("connection") && (connection == "" || fs.NArg() > 0) {
		return usage()
	}
	o := cliOptions{connection: connection}
	if fs.NArg() == 1 {
		name := strings.ToLower(strings.TrimSpace(fs.Arg(0)))
		if name == "" {
			return usage()
		}
		if _, ok := provider.LookupProviderSpec(name); !ok {
			return fail("unknown provider")
		}
		applyFileConfig(&o, diagnosticProviderConfig(cfg, name), fs.Changed)
	} else {
		o.model = "openrouter/free"
		applyFileConfig(&o, cfg, fs.Changed)
		if err := selectConnection(&o, session.SessionHeader{}, fs.Changed); err != nil {
			return fail("invalid connection or model selector")
		}
		applySelectedModelConfig(&o, fs.Changed, os.Getenv)
	}
	_, name, err := provider.ResolveProvider(o.model, o.baseURL, o.protocol, o.provider, os.Getenv)
	if err != nil {
		return fail("cannot resolve provider route")
	}
	base, proto := provider.EffectiveEndpoint(name, o.baseURL, o.protocol, os.Getenv)
	if action == "provider models" {
		ids := map[string]bool{}
		for _, m := range o.models {
			if o.connection != "" && m.Connection == o.connection || o.connection == "" && m.Connection == "" && (m.Provider == name || m.ID == o.model) {
				ids[m.RequestModel()] = true
			}
		}
		if o.connection == "" {
			for _, p := range provider.PresetsByProvider(name) {
				ids[p.ID] = true
			}
		}
		for _, id := range slices.Sorted(maps.Keys(ids)) {
			fmt.Fprintf(out, "%q\n", id)
		}
		return 0
	}
	store := provider.NewCredentialStore(nil)
	info := store.InspectCredential(ctx, name, os.Getenv)
	ref := o.activeCredential
	if o.connection != "" {
		o.apiKey = ""
		info.Set = false
	} else if ref == "" {
		ref = o.credentialRef
	}
	if ref != "" {
		info = provider.InspectNamedCredential(provider.CredentialFilePath(), ref)
	} else if o.apiKey != "" {
		info.Set = true
	}
	if action == "provider status" {
		fmt.Fprintf(out, "provider=%q protocol=%q model=%q credential_set=%t local=%t\n", name, proto, o.model, info.Set, info.NotNeeded)
		return 0
	}
	key := o.apiKey
	if ref != "" {
		key, err = provider.ResolveCredentialReference(provider.CredentialFilePath(), ref)
		if err != nil || strings.TrimSpace(key) == "" {
			return fail("credential unavailable")
		}
	} else if key == "" && o.connection == "" {
		key = store.GetAPIKey(ctx, name)
	}
	ids, err := provider.FetchRemoteModels(ctx, base, proto, key)
	if err != nil {
		return fail("model catalog request failed; verify endpoint, protocol and credential")
	}
	fmt.Fprintf(out, "catalog reachable (%d models)\n", len(ids))
	return 0
}

// diagnosticProviderConfig keeps a matching provider's top-level endpoint
// and credentials together. Never resolve a model or connection to choose
// the route for an explicitly requested built-in provider.
func diagnosticProviderConfig(cfg config.Config, name string) config.Config {
	selected := config.Config{Provider: name}
	if !strings.EqualFold(strings.TrimSpace(cfg.Provider), name) || cfg.Connection != "" {
		return selected
	}
	selected.BaseURL, selected.Protocol = cfg.BaseURL, cfg.Protocol
	selected.APIKey, selected.Credential = cfg.APIKey, cfg.Credential

	// A plain default is useful for status only when it belongs to this route.
	model := strings.TrimSpace(cfg.Model)
	if prefix, _, ok := strings.Cut(model, ":"); ok {
		if _, named := cfg.Connections[prefix]; named {
			return selected
		}
	}
	for _, m := range cfg.Models {
		if strings.TrimSpace(m.ID) != model {
			continue
		}
		if m.Connection != "" || m.BaseURL != "" || m.Protocol != "" || m.Credential != "" || (m.Provider != "" && m.Provider != name) {
			return selected
		}
	}
	// Shared preset IDs may have multiple owners. Prefer the provider the
	// user actually requested before inferring an owner from the model ID.
	if provider.IsBuiltinModelID(model, nil) && !slices.ContainsFunc(provider.PresetsByProvider(name), func(p provider.PresetModel) bool { return p.ID == model }) {
		if _, owner, err := provider.ResolveProvider(model, "", "", "", nil); err != nil || owner != name {
			return selected
		}
	}
	selected.Model = model
	return selected
}

func initialize(path, model string, out io.Writer) error {
	info, err := os.Lstat(path)
	if os.IsNotExist(err) {
		if model == "" {
			model = "openrouter/free"
		}
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			return fmt.Errorf("cannot create config directory")
		}
		f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if err != nil {
			return fmt.Errorf("cannot create config")
		}
		b, _ := json.Marshal(model)
		_, err = fmt.Fprintf(f, "# Sparrow. Keep credentials in the environment or .credentials.yaml.\nmodel = %s\napprove = false\n", b)
		closeErr := f.Close()
		if err != nil || closeErr != nil {
			return fmt.Errorf("cannot write config")
		}
		fmt.Fprintln(out, "created", path)
		return nil
	}
	if err != nil || !info.Mode().IsRegular() {
		return fmt.Errorf("refusing to replace non-regular config")
	}
	if model == "" {
		fmt.Fprintln(out, "existing config unchanged", path)
		return nil
	}
	store := config.NewStore(path)
	if _, err := store.Load(); err != nil {
		return fmt.Errorf("invalid config; left unchanged")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("cannot read config")
	}
	backup, err := os.CreateTemp(filepath.Dir(path), "config.toml.bak-*")
	if err != nil {
		return fmt.Errorf("cannot create backup")
	}
	_, err = backup.Write(data)
	closeErr := backup.Close()
	if err != nil || closeErr != nil {
		return fmt.Errorf("backup failed; left config unchanged")
	}
	fmt.Fprintln(out, "backup", backup.Name())
	if err := store.SetDefaultModel(model); err != nil {
		return fmt.Errorf("could not set default model")
	}
	fmt.Fprintln(out, "updated", path)
	return nil
}

func doctor(path string, fix bool, out io.Writer) int {
	issues := 0
	report := func(msg string) { issues++; fmt.Fprintln(out, msg) }
	if _, err := os.Lstat(path); os.IsNotExist(err) {
		if !fix {
			report("missing config; run sparrow init")
		} else if err := initialize(path, "", out); err != nil {
			report(err.Error())
		}
	}
	for _, p := range []string{path, provider.CredentialFilePath()} {
		info, err := os.Lstat(p)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil || !info.Mode().IsRegular() {
			report("expected a regular file: " + p)
			return 1
		}
		if runtime.GOOS != "windows" && info.Mode().Perm()&0077 != 0 {
			if !fix || restrictFile(p, info) != nil {
				report("group/other access: " + p)
			} else {
				fmt.Fprintln(out, "restricted permissions", p)
			}
		}
	}
	loaded, err := config.NewStore(path).Load()
	if err != nil {
		report("cannot parse config; check TOML syntax")
	} else {
		for _, d := range loaded.Diagnostics {
			// Diagnostic messages may contain user-supplied values.
			fmt.Fprintf(out, "%s: %q\n", d.Severity, d.Field)
			if d.Severity == config.SeverityError {
				issues++
			}
		}
		c := loaded.Config
		refs := []string{c.Credential}
		for _, m := range c.Models {
			refs = append(refs, m.Credential)
		}
		for _, conn := range c.Connections {
			refs = append(refs, conn.Credential)
		}
		for _, ref := range refs {
			if ref != "" && !provider.InspectNamedCredential(provider.CredentialFilePath(), ref).Set {
				report("missing named credential or environment reference")
			}
		}
		if c.Semantic.IsEnabled() {
			if _, err := exec.LookPath("gopls"); err != nil {
				fmt.Fprintln(out, "warning: semantic.enabled=true but gopls not found on PATH; parser tools still work and diagnostics are marked unavailable")
			}
		}
	}
	if issues > 0 {
		return 1
	}
	fmt.Fprintln(out, "OK (offline)")
	return 0
}

func restrictFile(path string, expected os.FileInfo) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !os.SameFile(expected, info) {
		return fmt.Errorf("file changed")
	}
	return f.Chmod(info.Mode().Perm() & 0600)
}
