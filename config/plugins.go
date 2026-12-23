package config

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/sparrow-agent/sparrow-agent/internal/jsonrpc"
	"github.com/sparrow-agent/sparrow-agent/internal/plugin"
	"github.com/sparrow-agent/sparrow-agent/internal/provider"
)

const (
	defaultPluginProbeTimeout = 5 * time.Second
	pluginShutdownNotifyWait  = 500 * time.Millisecond
	pluginGracefulCloseWait   = 2 * time.Second
	pluginAbortCloseWait      = 200 * time.Millisecond
)

// PluginSummary is returned by zero-subprocess static directory scanning.
type PluginSummary struct {
	Name       string    `json:"name"`
	Path       string    `json:"path"`
	Executable bool      `json:"executable"`
	Enabled    bool      `json:"enabled"` // false when Name or Path is listed in Config.DisabledPlugins
	Size       int64     `json:"size"`
	ModTime    time.Time `json:"modTime"`
}

// PluginToolSummary is redacted tool metadata returned by ProbePlugin.
type PluginToolSummary struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
}

// PluginCommandSummary is redacted command metadata returned by ProbePlugin.
type PluginCommandSummary struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
}

// PluginDetail contains the manifest returned by a bounded JSON-RPC initialize
// probe of a single plugin executable.
type PluginDetail struct {
	PluginSummary
	ManifestName string                 `json:"manifestName,omitempty"`
	Version      string                 `json:"version,omitempty"`
	Tools        []PluginToolSummary    `json:"tools,omitempty"`
	Commands     []PluginCommandSummary `json:"commands,omitempty"`
	Events       []string               `json:"events,omitempty"`
}

// ListPluginsOptions configures static plugin discovery.
type ListPluginsOptions struct {
	PluginsDir      string   // defaults to $SPARROW_HOME/plugins (or ~/.sparrow/plugins)
	DisabledPlugins []string // typically Config.DisabledPlugins
}

// ListPlugins scans PluginsDir WITHOUT spawning any subprocesses. Directories
// and non-regular entries are skipped; regular non-executable files are
// included with Executable=false so UIs can explain why they are not loaded.
func ListPlugins(opts ListPluginsOptions) ([]PluginSummary, []ResourceWarning) {
	dir := strings.TrimSpace(opts.PluginsDir)
	if dir == "" {
		if home := sparrowHomeDir(); home != "" {
			dir = filepath.Join(home, "plugins")
		}
	}
	if dir == "" {
		return nil, nil
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, []ResourceWarning{{Path: dir, Reason: fmt.Sprintf("read plugins dir: %v", err)}}
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })

	var out []PluginSummary
	var warnings []ResourceWarning
	for _, e := range entries {
		fullPath := filepath.Join(dir, e.Name())
		info, err := os.Stat(fullPath)
		if err != nil {
			warnings = append(warnings, ResourceWarning{Path: fullPath, Reason: fmt.Sprintf("stat plugin: %v", err)})
			continue
		}
		if info.IsDir() || !info.Mode().IsRegular() {
			continue
		}
		out = append(out, PluginSummary{
			Name:       e.Name(),
			Path:       fullPath,
			Executable: plugin.IsExecutable(e.Name(), info.Mode()),
			Enabled:    !plugin.IsPluginDisabled(e.Name(), fullPath, opts.DisabledPlugins),
			Size:       info.Size(),
			ModTime:    info.ModTime().UTC(),
		})
	}
	return out, warnings
}

// ProbePlugin launches a single plugin executable under strict safeguards:
//   - scrubbed environment via provider.ScrubEnv (no ambient secrets leaked);
//   - bounded timeout (defaults to 5s when ctx has no earlier deadline);
//   - JSON-RPC initialize handshake followed immediately by shutdown + Close.
func ProbePlugin(ctx context.Context, pluginPath string) (PluginDetail, error) {
	cleanPath := strings.TrimSpace(pluginPath)
	if cleanPath == "" {
		return PluginDetail{}, fmt.Errorf("probe plugin: empty path")
	}
	info, err := os.Stat(cleanPath)
	if err != nil {
		return PluginDetail{}, fmt.Errorf("probe plugin %q: %w", cleanPath, err)
	}
	if info.IsDir() || !info.Mode().IsRegular() {
		return PluginDetail{}, fmt.Errorf("probe plugin %q: not a regular file", cleanPath)
	}
	name := filepath.Base(cleanPath)
	executable := plugin.IsExecutable(name, info.Mode())
	if !executable {
		return PluginDetail{}, fmt.Errorf("probe plugin %q: file is not executable", cleanPath)
	}

	if ctx == nil {
		ctx = context.Background()
	}
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, defaultPluginProbeTimeout)
		defer cancel()
	}

	client, err := jsonrpc.NewClient(jsonrpc.Config{
		Command: cleanPath,
		Env:     provider.ScrubEnv(os.Environ(), nil),
	})
	if err != nil {
		return PluginDetail{}, fmt.Errorf("probe plugin %q: launch: %w", cleanPath, err)
	}

	cleanShutdown := false
	defer func() {
		if cleanShutdown {
			done := make(chan struct{})
			go func() {
				_ = client.Notify("shutdown", nil)
				close(done)
			}()
			select {
			case <-done:
			case <-time.After(pluginShutdownNotifyWait):
			}
			_ = client.CloseWithGrace(pluginGracefulCloseWait)
			return
		}
		_ = client.CloseWithGrace(pluginAbortCloseWait)
	}()

	raw, err := client.Call(ctx, "initialize", nil)
	if err != nil {
		return PluginDetail{}, fmt.Errorf("probe plugin %q: initialize: %w", cleanPath, err)
	}
	var m plugin.Manifest
	if err := json.Unmarshal(raw, &m); err != nil {
		return PluginDetail{}, fmt.Errorf("probe plugin %q: decode manifest: %w", cleanPath, err)
	}
	if strings.TrimSpace(m.Name) == "" {
		return PluginDetail{}, fmt.Errorf("probe plugin %q: manifest has empty name", cleanPath)
	}
	cleanShutdown = true

	detail := PluginDetail{
		PluginSummary: PluginSummary{
			Name:       name,
			Path:       cleanPath,
			Executable: executable,
			Enabled:    true,
			Size:       info.Size(),
			ModTime:    info.ModTime().UTC(),
		},
		ManifestName: m.Name,
		Version:      m.Version,
	}
	if len(m.Tools) > 0 {
		detail.Tools = make([]PluginToolSummary, len(m.Tools))
		for i, t := range m.Tools {
			detail.Tools[i] = PluginToolSummary{Name: t.Name, Description: t.Description}
		}
	}
	if len(m.Commands) > 0 {
		detail.Commands = make([]PluginCommandSummary, len(m.Commands))
		for i, c := range m.Commands {
			detail.Commands[i] = PluginCommandSummary{Name: c.Name, Description: c.Description}
		}
	}
	if len(m.Events) > 0 {
		detail.Events = append([]string(nil), m.Events...)
	}
	return detail, nil
}
