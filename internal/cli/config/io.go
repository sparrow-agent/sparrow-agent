package config

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/BurntSushi/toml"
)

// WriteFile writes data atomically to path with 0600 permissions, creating the
// parent directory with 0700 permissions when it does not exist. The config file
// may contain credential references, so the restrictive mode is intentional.
func WriteFile(path string, data []byte) error {
	if path == "" {
		return fmt.Errorf("config path is empty")
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create config directory %s: %w", dir, err)
	}
	tmp, err := os.CreateTemp(dir, ".sparrow-config-*.tmp")
	if err != nil {
		return fmt.Errorf("create temp config: %w", err)
	}
	tmpPath := tmp.Name()
	cleanup := func() {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
	}
	if err := tmp.Chmod(0o600); err != nil {
		cleanup()
		return fmt.Errorf("set config permissions: %w", err)
	}
	if _, err := tmp.Write(data); err != nil {
		cleanup()
		return fmt.Errorf("write config: %w", err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("close config: %w", err)
	}
	if err := os.Rename(tmpPath, path); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("replace config %s: %w", path, err)
	}
	return nil
}

// BackupFile writes data to the first unused path of the form
// <path>.bak, <path>.bak.1, <path>.bak.2, ... and returns the chosen path.
func BackupFile(path string, data []byte) (string, error) {
	if path == "" {
		return "", fmt.Errorf("config path is empty")
	}
	backup := path + ".bak"
	for i := 1; ; i++ {
		if _, err := os.Stat(backup); os.IsNotExist(err) {
			break
		} else if err != nil {
			return "", fmt.Errorf("inspect backup path %s: %w", backup, err)
		}
		backup = fmt.Sprintf("%s.bak.%d", path, i)
	}
	if err := os.WriteFile(backup, data, 0o600); err != nil {
		return "", fmt.Errorf("write backup %s: %w", backup, err)
	}
	return backup, nil
}

var tomlTableHeader = regexp.MustCompile(`^\s*\[`)

// UpdateTheme sets the top-level `theme` key in the config file while
// preserving all other content (comments, ordering, nested tables). A missing
// file is created with just that key. The file is validated before writing so a
// malformed config is reported rather than overwritten.
func UpdateTheme(path, theme string) error {
	if path == "" {
		return fmt.Errorf("config path is empty")
	}
	name := strings.TrimSpace(theme)
	if name == "" {
		return fmt.Errorf("theme must not be empty")
	}
	assignment := "theme = " + strconv.Quote(name)

	existing, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return WriteFile(path, []byte(assignment+"\n"))
		}
		return fmt.Errorf("read config %s: %w", path, err)
	}
	if err := validateFileConfig(existing); err != nil {
		return fmt.Errorf("parse config %s: %w", path, err)
	}
	updated := setTopLevelTOMLKey(string(existing), "theme", assignment)
	if err := validateFileConfig([]byte(updated)); err != nil {
		return fmt.Errorf("updated config %s is invalid: %w", path, err)
	}
	return WriteFile(path, []byte(updated))
}

// setTopLevelTOMLKey replaces key's assignment in the root table, or inserts
// it before the first table header so it stays at the top level. Lines are
// matched only before any `[table]` header, so a same-named key inside a table
// is left alone. Quoted keys (e.g. "theme") and trailing comments are handled.
func setTopLevelTOMLKey(content, key, assignment string) string {
	lines := strings.Split(strings.TrimRight(content, "\n"), "\n")
	if content == "" {
		lines = nil
	}
	insertAt := len(lines)
	replaced := false
	for i, line := range lines {
		if tomlTableHeader.MatchString(line) {
			insertAt = i
			break
		}
		if tomlAssignmentMatches(line, key) {
			lines[i] = assignment + tomlTrailingComment(line)
			replaced = true
			break
		}
	}
	if !replaced {
		lines = append(lines, "")
		copy(lines[insertAt+1:], lines[insertAt:])
		lines[insertAt] = assignment
	}
	return strings.Join(lines, "\n") + "\n"
}

func findTOMLEquals(s string) int {
	var quote byte
	for i := 0; i < len(s); i++ {
		c := s[i]
		if quote != 0 {
			if quote == '"' && c == '\\' {
				i++
				continue
			}
			if c == quote {
				quote = 0
			}
			continue
		}
		switch c {
		case '"', '\'':
			quote = c
		case '=':
			return i
		case '#':
			return -1
		}
	}
	return -1
}

func tomlKeyName(raw string) string {
	raw = strings.TrimSpace(raw)
	if len(raw) >= 2 {
		if raw[0] == '"' && raw[len(raw)-1] == '"' {
			if unq, err := strconv.Unquote(raw); err == nil {
				return unq
			}
		} else if raw[0] == '\'' && raw[len(raw)-1] == '\'' {
			return raw[1 : len(raw)-1]
		}
	}
	return raw
}

func tomlAssignmentMatches(line, key string) bool {
	trimmed := strings.TrimSpace(line)
	if trimmed == "" || strings.HasPrefix(trimmed, "#") {
		return false
	}
	eq := findTOMLEquals(trimmed)
	return eq > 0 && tomlKeyName(trimmed[:eq]) == key
}

func tomlTrailingComment(line string) string {
	var quote byte
	for i := 0; i < len(line); i++ {
		c := line[i]
		if quote != 0 {
			if quote == '"' && c == '\\' {
				i++
				continue
			}
			if c == quote {
				quote = 0
			}
			continue
		}
		switch c {
		case '"', '\'':
			quote = c
		case '#':
			j := i
			for j > 0 && (line[j-1] == ' ' || line[j-1] == '\t') {
				j--
			}
			if j == i {
				return " " + line[i:]
			}
			return line[j:]
		}
	}
	return ""
}

func tomlTableHeaderMatches(line string, section []string) bool {
	trimmed := strings.TrimSpace(line)
	if !strings.HasPrefix(trimmed, "[") || strings.HasPrefix(trimmed, "[[") {
		return false
	}
	var quote byte
	end := -1
	for i := 1; i < len(trimmed); i++ {
		c := trimmed[i]
		if quote != 0 {
			if quote == '"' && c == '\\' {
				i++
				continue
			}
			if c == quote {
				quote = 0
			}
			continue
		}
		switch c {
		case '"', '\'':
			quote = c
		case ']':
			end = i
		}
		if end >= 0 {
			break
		}
	}
	if end < 0 {
		return false
	}
	if rest := strings.TrimSpace(trimmed[end+1:]); rest != "" && !strings.HasPrefix(rest, "#") {
		return false
	}
	inner := strings.TrimSpace(trimmed[1:end])
	parts := strings.Split(inner, ".")
	if len(parts) != len(section) {
		return false
	}
	for i, part := range parts {
		if tomlKeyName(part) != section[i] {
			return false
		}
	}
	return true
}

// UpdateBool sets a boolean setting in config.toml. keyPath is a dot-separated
// path whose last segment is the key and the preceding segments name the TOML
// table, e.g. "no_tools", "recap.enabled", "memory.reconcile_on_search". The
// file is edited in place so comments, ordering and unrelated keys survive; a
// missing file or table is created. Malformed existing TOML is rejected rather
// than overwritten.
func UpdateBool(path, keyPath string, value bool) error {
	if path == "" {
		return fmt.Errorf("config path is empty")
	}
	parts := strings.Split(strings.TrimSpace(keyPath), ".")
	for _, part := range parts {
		if !validTOMLKeyPart(part) {
			return fmt.Errorf("invalid config key %q", keyPath)
		}
	}
	key := parts[len(parts)-1]
	section := parts[:len(parts)-1]
	assignment := key + " = " + strconv.FormatBool(value)

	existing, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			content := assignment + "\n"
			if len(section) > 0 {
				content = "[" + strings.Join(section, ".") + "]\n" + assignment + "\n"
			}
			return WriteFile(path, []byte(content))
		}
		return fmt.Errorf("read config %s: %w", path, err)
	}
	if err := validateFileConfig(existing); err != nil {
		return fmt.Errorf("parse config %s: %w", path, err)
	}
	updated := setTOMLKey(string(existing), section, key, assignment)
	if err := validateFileConfig([]byte(updated)); err != nil {
		return fmt.Errorf("updated config %s is invalid: %w", path, err)
	}
	return WriteFile(path, []byte(updated))
}

// UpdateString persists a string setting while preserving comments and
// unrelated keys in the existing config file.
func UpdateString(path, keyPath, value string) error {
	if path == "" {
		return fmt.Errorf("config path is empty")
	}
	parts := strings.Split(strings.TrimSpace(keyPath), ".")
	for _, part := range parts {
		if !validTOMLKeyPart(part) {
			return fmt.Errorf("invalid config key %q", keyPath)
		}
	}
	key := parts[len(parts)-1]
	section := parts[:len(parts)-1]
	assignment := key + " = " + strconv.Quote(value)
	existing, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			content := assignment + "\n"
			if len(section) > 0 {
				content = "[" + strings.Join(section, ".") + "]\n" + assignment + "\n"
			}
			return WriteFile(path, []byte(content))
		}
		return fmt.Errorf("read config %s: %w", path, err)
	}
	if err := validateFileConfig(existing); err != nil {
		return fmt.Errorf("parse config %s: %w", path, err)
	}
	updated := setTOMLKey(string(existing), section, key, assignment)
	if err := validateFileConfig([]byte(updated)); err != nil {
		return fmt.Errorf("updated config %s is invalid: %w", path, err)
	}
	return WriteFile(path, []byte(updated))
}

func validateFileConfig(data []byte) error {
	var cfg FileConfig
	_, err := toml.Decode(string(data), &cfg)
	return err
}

func validTOMLKeyPart(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '-' {
			continue
		}
		return false
	}
	return true
}

func setTOMLKey(content string, section []string, key, assignment string) string {
	if len(section) == 0 {
		return setTopLevelTOMLKey(content, key, assignment)
	}
	header := "[" + strings.Join(section, ".") + "]"
	lines := strings.Split(strings.TrimRight(content, "\n"), "\n")
	if content == "" {
		lines = nil
	}
	headerIdx := -1
	for i, line := range lines {
		if tomlTableHeaderMatches(line, section) {
			headerIdx = i
			break
		}
	}
	if headerIdx < 0 {
		if len(lines) > 0 && strings.TrimSpace(lines[len(lines)-1]) != "" {
			lines = append(lines, "")
		}
		lines = append(lines, header, assignment)
		return strings.Join(lines, "\n") + "\n"
	}
	end := len(lines)
	for i := headerIdx + 1; i < len(lines); i++ {
		if tomlTableHeader.MatchString(lines[i]) {
			end = i
			break
		}
	}
	lastKeyLine := headerIdx
	for i := headerIdx + 1; i < end; i++ {
		trimmed := strings.TrimSpace(lines[i])
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		if tomlAssignmentMatches(lines[i], key) {
			lines[i] = assignment + tomlTrailingComment(lines[i])
			return strings.Join(lines, "\n") + "\n"
		}
		lastKeyLine = i
	}
	insertAt := lastKeyLine + 1
	lines = append(lines, "")
	copy(lines[insertAt+1:], lines[insertAt:])
	lines[insertAt] = assignment
	return strings.Join(lines, "\n") + "\n"
}
