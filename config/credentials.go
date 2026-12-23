package config

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/kballard/go-shellquote"
	"gopkg.in/yaml.v3"

	"github.com/sparrow-agent/sparrow-agent/internal/provider"
)

// CredentialSource identifies where a resolved credential originates.
type CredentialSource string

const (
	SourceNone      CredentialSource = "none"
	SourceConfig    CredentialSource = "config"
	SourceFile      CredentialSource = "file"
	SourceEnv       CredentialSource = "env"
	SourceCommand   CredentialSource = "command"
	SourceNotNeeded CredentialSource = "not_needed"
)

const credentialCommandTimeout = 5 * time.Second

// CredentialStatus is a redacted summary safe for UI display and logging.
// It NEVER contains the plaintext secret value.
type CredentialStatus struct {
	Name       string           `json:"name"`
	Configured bool             `json:"configured"`
	Source     CredentialSource `json:"source"`
	MaskedKey  string           `json:"maskedKey,omitempty"`
	EnvVar     string           `json:"envVar,omitempty"`
	Warning    string           `json:"warning,omitempty"`
}

// ProviderCredentialStatus summarizes credential readiness for one provider so
// a settings UI can render every provider row in a single call.
type ProviderCredentialStatus struct {
	Provider   string           `json:"provider"`
	EnvVars    []string         `json:"envVars,omitempty"`
	Configured bool             `json:"configured"`
	NotNeeded  bool             `json:"notNeeded,omitempty"`
	Source     CredentialSource `json:"source"`
	MaskedKey  string           `json:"maskedKey,omitempty"`
	Warning    string           `json:"warning,omitempty"`
}

// CredentialManager manages named credentials in $SPARROW_HOME/.credentials.yaml
// (or an in-memory map for tests) and resolves env: / !command references.
type CredentialManager struct {
	mu       sync.RWMutex
	path     string
	mem      bool
	memCreds map[string]string
	getenv   func(string) string
}

// DefaultCredentialsPath returns $SPARROW_HOME/.credentials.yaml (or
// ~/.sparrow/.credentials.yaml when SPARROW_HOME is unset).
func DefaultCredentialsPath() string {
	return provider.CredentialFilePath()
}

// NewCredentialManager returns a file-backed CredentialManager for path.
func NewCredentialManager(path string) *CredentialManager {
	return &CredentialManager{
		path:   path,
		getenv: os.Getenv,
	}
}

// NewMemoryCredentialManager returns an in-memory CredentialManager for tests.
func NewMemoryCredentialManager() *CredentialManager {
	return &CredentialManager{
		mem:      true,
		memCreds: make(map[string]string),
		getenv:   os.Getenv,
	}
}

func (m *CredentialManager) env(name string) string {
	if m != nil && m.getenv != nil {
		return m.getenv(name)
	}
	return os.Getenv(name)
}

// Set stores or updates a named secret atomically (os.CreateTemp 0o600 +
// os.Rename). Values may be literal secrets, "env:VAR_NAME", or
// "!command args...".
func (m *CredentialManager) Set(name, value string) error {
	name = strings.TrimSpace(name)
	if name == "" {
		return fmt.Errorf("credential name must not be empty")
	}
	if strings.TrimSpace(value) == "" {
		return fmt.Errorf("credential %q value must not be empty", name)
	}
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.mem {
		m.memCreds[name] = value
		return nil
	}
	if strings.TrimSpace(m.path) == "" {
		return fmt.Errorf("credential path unavailable")
	}
	creds, err := m.loadFileLocked()
	if err != nil {
		return err
	}
	creds[name] = value
	return m.saveFileLocked(creds)
}

// Delete removes a named credential atomically. Deleting a missing name is a
// no-op.
func (m *CredentialManager) Delete(name string) error {
	name = strings.TrimSpace(name)
	if name == "" {
		return fmt.Errorf("credential name must not be empty")
	}
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.mem {
		delete(m.memCreds, name)
		return nil
	}
	if strings.TrimSpace(m.path) == "" {
		return fmt.Errorf("credential path unavailable")
	}
	creds, err := m.loadFileLocked()
	if err != nil {
		return err
	}
	if _, ok := creds[name]; !ok {
		return nil
	}
	delete(creds, name)
	return m.saveFileLocked(creds)
}

// Status returns a redacted status for a single named credential without
// executing !command references.
func (m *CredentialManager) Status(name string) CredentialStatus {
	name = strings.TrimSpace(name)
	if name == "" {
		return CredentialStatus{Source: SourceNone}
	}
	m.mu.RLock()
	defer m.mu.RUnlock()

	var warn string
	var raw string
	var ok bool
	if m.mem {
		raw, ok = m.memCreds[name]
	} else {
		warn = m.filePermWarningLocked()
		creds, err := m.loadFileLocked()
		if err == nil {
			raw, ok = creds[name]
		}
	}
	if !ok || strings.TrimSpace(raw) == "" {
		return CredentialStatus{
			Name:    name,
			Source:  SourceNone,
			Warning: warn,
		}
	}
	return m.classifyValue(name, raw, warn)
}

// List returns redacted statuses for all stored credentials sorted by Name.
// !command references are never executed.
func (m *CredentialManager) List() []CredentialStatus {
	m.mu.RLock()
	defer m.mu.RUnlock()

	var warn string
	var creds map[string]string
	if m.mem {
		creds = m.memCreds
	} else {
		warn = m.filePermWarningLocked()
		loaded, err := m.loadFileLocked()
		if err == nil {
			creds = loaded
		}
	}
	if len(creds) == 0 {
		return nil
	}
	names := make([]string, 0, len(creds))
	for k := range creds {
		names = append(names, k)
	}
	sort.Strings(names)
	out := make([]CredentialStatus, 0, len(names))
	for _, name := range names {
		raw := creds[name]
		if strings.TrimSpace(raw) == "" {
			continue
		}
		out = append(out, m.classifyValue(name, raw, warn))
	}
	return out
}

func (m *CredentialManager) classifyValue(name, raw, warn string) CredentialStatus {
	switch {
	case strings.HasPrefix(raw, "env:"):
		varName := strings.TrimSpace(strings.TrimPrefix(raw, "env:"))
		val := ""
		if varName != "" {
			val = m.env(varName)
		}
		return CredentialStatus{
			Name:       name,
			Configured: val != "",
			Source:     SourceEnv,
			EnvVar:     varName,
			MaskedKey:  provider.MaskAPIKey(val),
			Warning:    warn,
		}
	case strings.HasPrefix(raw, "!"):
		cmdStr := strings.TrimSpace(strings.TrimPrefix(raw, "!"))
		return CredentialStatus{
			Name:       name,
			Configured: cmdStr != "",
			Source:     SourceCommand,
			Warning:    warn,
		}
	default:
		return CredentialStatus{
			Name:       name,
			Configured: true,
			Source:     SourceFile,
			MaskedKey:  provider.MaskAPIKey(raw),
			Warning:    warn,
		}
	}
}

// ProviderStatuses returns redacted readiness for every built-in provider (in
// PresetProviders order) plus any custom providers declared in cfg.Provider or
// cfg.Models. Resolution precedence matches runtime:
// cfg.APIKey > named credential ref > env vars.
// !command references are never executed.
func (m *CredentialManager) ProviderStatuses(cfg Config) []ProviderCredentialStatus {
	seen := make(map[string]bool)
	providers := make([]string, 0, len(provider.PresetProviders)+len(cfg.Models))
	addProvider := func(name string) {
		n := strings.TrimSpace(name)
		if n == "" {
			return
		}
		k := strings.ToLower(n)
		if seen[k] {
			return
		}
		seen[k] = true
		providers = append(providers, n)
	}
	for _, p := range provider.PresetProviders {
		addProvider(p.Name)
	}
	addProvider(cfg.Provider)
	for _, entry := range cfg.Models {
		addProvider(entry.Provider)
	}

	topProv := strings.ToLower(strings.TrimSpace(cfg.Provider))
	out := make([]ProviderCredentialStatus, 0, len(providers))
	for _, prov := range providers {
		provLower := strings.ToLower(prov)
		envVars := providerEnvVars(prov)
		row := ProviderCredentialStatus{
			Provider: prov,
			EnvVars:  envVars,
			Source:   SourceNone,
		}

		// 1. Plaintext cfg.APIKey when cfg.Provider matches.
		if strings.TrimSpace(cfg.APIKey) != "" && topProv != "" && topProv == provLower {
			row.Configured = true
			row.Source = SourceConfig
			row.MaskedKey = provider.MaskAPIKey(cfg.APIKey)
			out = append(out, row)
			continue
		}

		// 2. Named credential reference (cfg.Credential or first matching [[models]]).
		credRef := ""
		if topProv != "" && topProv == provLower && strings.TrimSpace(cfg.Credential) != "" {
			credRef = strings.TrimSpace(cfg.Credential)
		} else {
			for _, entry := range cfg.Models {
				if strings.ToLower(strings.TrimSpace(entry.Provider)) == provLower && strings.TrimSpace(entry.Credential) != "" {
					credRef = strings.TrimSpace(entry.Credential)
					break
				}
			}
		}
		if credRef != "" && m != nil {
			st := m.Status(credRef)
			row.Configured = st.Configured
			row.Source = st.Source
			row.MaskedKey = st.MaskedKey
			row.Warning = st.Warning
			if st.Configured || st.Source == SourceCommand || st.Warning != "" {
				out = append(out, row)
				continue
			}
		}

		// 3. Environment variables.
		if val, _ := lookupProviderEnvWithVar(prov, m.env); val != "" {
			row.Configured = true
			row.Source = SourceEnv
			row.MaskedKey = provider.MaskAPIKey(val)
			out = append(out, row)
			continue
		}

		// 4. Local providers need no API key.
		if isLocalProvider(prov) {
			row.NotNeeded = true
			row.Configured = false
			row.Source = SourceNotNeeded
			out = append(out, row)
			continue
		}

		out = append(out, row)
	}
	return out
}

// Resolve returns the plaintext secret for runtime provider construction.
// For host/runtime wiring only — never serialize or log its return value.
func (m *CredentialManager) Resolve(ctx context.Context, name string) (string, CredentialSource, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	name = strings.TrimSpace(name)
	if name == "" {
		return "", SourceNone, fmt.Errorf("empty credential name")
	}

	m.mu.RLock()
	var raw string
	var ok bool
	if m.mem {
		raw, ok = m.memCreds[name]
	} else {
		creds, err := m.loadFileLocked()
		if err != nil {
			m.mu.RUnlock()
			return "", SourceNone, err
		}
		raw, ok = creds[name]
	}
	m.mu.RUnlock()

	if !ok || strings.TrimSpace(raw) == "" {
		return "", SourceNone, fmt.Errorf("credential %q not found", name)
	}

	switch {
	case strings.HasPrefix(raw, "env:"):
		varName := strings.TrimSpace(strings.TrimPrefix(raw, "env:"))
		if varName == "" {
			return "", SourceEnv, fmt.Errorf("credential %q: empty env var name", name)
		}
		val := m.env(varName)
		if val == "" {
			return "", SourceEnv, fmt.Errorf("credential %q: environment variable %q is unset or empty", name, varName)
		}
		return val, SourceEnv, nil

	case strings.HasPrefix(raw, "!"):
		cmdStr := strings.TrimSpace(strings.TrimPrefix(raw, "!"))
		argv, err := shellquote.Split(cmdStr)
		if err != nil || len(argv) == 0 {
			return "", SourceCommand, fmt.Errorf("credential %q: invalid command reference", name)
		}
		cmdCtx, cancel := context.WithTimeout(ctx, credentialCommandTimeout)
		defer cancel()
		cmd := exec.CommandContext(cmdCtx, argv[0], argv[1:]...)
		var stdout, stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		if err := cmd.Run(); err != nil {
			return "", SourceCommand, fmt.Errorf("credential %q command failed: %w", name, err)
		}
		secret := strings.TrimSpace(stdout.String())
		if secret == "" {
			return "", SourceCommand, fmt.Errorf("credential %q command produced empty output", name)
		}
		return secret, SourceCommand, nil

	default:
		return raw, SourceFile, nil
	}
}

func (m *CredentialManager) loadFileLocked() (map[string]string, error) {
	if strings.TrimSpace(m.path) == "" {
		return make(map[string]string), nil
	}
	raw, err := os.ReadFile(m.path)
	if err != nil {
		if os.IsNotExist(err) {
			return make(map[string]string), nil
		}
		return nil, fmt.Errorf("read credential file %s: %w", m.path, err)
	}
	out := make(map[string]string)
	if len(bytes.TrimSpace(raw)) == 0 {
		return out, nil
	}
	if err := yaml.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("parse credential file %s: %w", m.path, err)
	}
	return out, nil
}

func (m *CredentialManager) saveFileLocked(creds map[string]string) error {
	data, err := yaml.Marshal(creds)
	if err != nil {
		return fmt.Errorf("encode credential file: %w", err)
	}
	dir := filepath.Dir(m.path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create credential dir %s: %w", dir, err)
	}
	tmp, err := os.CreateTemp(dir, ".credentials-*.yaml")
	if err != nil {
		return fmt.Errorf("write credential file %s: %w", m.path, err)
	}
	tmpName := tmp.Name()
	cleanup := func() { _ = os.Remove(tmpName) }
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		cleanup()
		return fmt.Errorf("chmod credential file %s: %w", m.path, err)
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		cleanup()
		return fmt.Errorf("write credential file %s: %w", m.path, err)
	}
	if err := tmp.Close(); err != nil {
		cleanup()
		return fmt.Errorf("close credential file %s: %w", m.path, err)
	}
	if err := os.Rename(tmpName, m.path); err != nil {
		cleanup()
		return fmt.Errorf("rename credential file %s: %w", m.path, err)
	}
	return nil
}

func (m *CredentialManager) filePermWarningLocked() string {
	if strings.TrimSpace(m.path) == "" {
		return ""
	}
	if provider.CredentialFilePermissionsWarn(m.path) {
		return fmt.Sprintf("credential file %s is readable by group/other; chmod 600 recommended", m.path)
	}
	return ""
}

func providerEnvVars(prov string) []string {
	if spec, ok := provider.LookupProviderSpec(prov); ok && len(spec.EnvVars) > 0 {
		out := make([]string, len(spec.EnvVars))
		copy(out, spec.EnvVars)
		return out
	}
	if isLocalProvider(prov) {
		return nil
	}
	n := strings.ReplaceAll(strings.TrimSpace(prov), "-", "_")
	return []string{strings.ToUpper(n) + "_API_KEY"}
}

func lookupProviderEnvKey(prov string, getenv func(string) string) string {
	val, _ := lookupProviderEnvWithVar(prov, getenv)
	return val
}

func lookupProviderEnvWithVar(prov string, getenv func(string) string) (string, string) {
	if getenv == nil {
		getenv = os.Getenv
	}
	if spec, ok := provider.LookupProviderSpec(prov); ok {
		for _, v := range spec.EnvVars {
			if val := getenv(v); val != "" {
				return val, v
			}
		}
	}
	n := strings.ReplaceAll(strings.TrimSpace(prov), "-", "_")
	generic := strings.ToUpper(n) + "_API_KEY"
	if val := getenv(generic); val != "" {
		return val, generic
	}
	return "", ""
}
