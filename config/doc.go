// Package config provides the public configuration, model catalog, online model
// discovery, redacted credential management, and pure-Go image scaling APIs for
// sparrow-agent hosts and UIs.
//
// # Storage and Compatibility
//
// [DefaultPath] preserves compatibility with existing CLI installations: when
// SPARROW_HOME is set and $SPARROW_HOME/config.toml already exists it is used;
// otherwise $XDG_CONFIG_HOME/sparrow/config.toml (defaulting to
// ~/.config/sparrow/config.toml) is returned. Passing an explicit path to
// [NewStore] reads and writes only that path.
//
// Existing config.toml files remain 100% compatible:
//   - [ModelEntry.Label] retains its human display-name semantics; category
//     classification uses [ModelEntry.Badge] ("preset" | "local" | "draft" | "custom").
//   - [IntOrString] accepts both integers (e.g. 200000) and suffixed strings
//     (e.g. "200K", "1M", "10%") in TOML and JSON.
//   - [Store.SetDefaultModel] performs a comment-preserving surgical update of
//     the top-level `model` key.
//
// # Security
//
// Exported status structs ([CredentialStatus], [ProviderCredentialStatus]) and
// JSON serialization of [Config] ([Config.APIKey] carries json:"-") never emit
// plaintext secrets. Secret files are written atomically with mode 0o600;
// [Store.Save] also forces mode 0o600 whenever [Config.APIKey] is non-empty.
//
// Command-based credential references ("!command args...") are never executed
// during read-only status calls ([CredentialManager.Status],
// [CredentialManager.List], [CredentialManager.ProviderStatuses]). Only
// [CredentialManager.Resolve] executes them, using go-shellquote argument
// splitting without a shell, a 5-second timeout, trimmed stdout, and error
// messages that never echo stdout.
//
// # Image Scaling
//
// [ScaleImage] uses only the Go standard library (no CGO) to downscale and
// compress JPEG/PNG images to satisfy [ImageInputLimits] on outbound in-memory
// copies without modifying persisted session logs.
//
// # Extensions Management
//
// [ListSkills] discovers project, user, and embedded built-in skills by
// streaming only YAML frontmatter (64 KiB cap) without loading bodies into
// memory; [LoadSkillBody] loads a skill's body on demand (including read-only
// "builtin://" paths). [ListTemplates], [LoadTemplateBody], and [ExpandTemplate]
// expose prompt-template discovery across priority tiers and expansion.
// [ListPlugins] performs zero-subprocess static scanning while respecting
// [Config.DisabledPlugins]; [ProbePlugin] executes a single plugin under a
// scrubbed environment and bounded timeout to inspect its manifest.
package config
