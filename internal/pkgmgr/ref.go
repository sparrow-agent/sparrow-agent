// This file parses and validates the package reference a user passes to
// `sparrow install` (#155). pi packages are published to npm, so a reference looks
// like `npm:pi-mcp-adapter`, `npm:@scope/name`, or either form with a version
// suffix (`npm:pi-mcp-adapter@1.2.3`). Parsing is deliberately strict: an
// unsupported source prefix or an invalid npm package name is rejected up front,
// so the install command fails fast with a clear message rather than handing a
// bad name to npm.
//
// Only the `npm:` source is supported this release (PRD Non-Goals exclude
// github:/file:), so Registry is effectively always "npm"; it is kept explicit
// so a future source can be added without changing callers.
package pkgmgr

import (
	"fmt"
	"path/filepath"
	"regexp"
	"strings"
)

// Registry identifies where a package is fetched from. Only npm is supported.
type Registry string

// RegistryNPM is the npm registry, the only supported source this release.
const RegistryNPM Registry = "npm"

// PackageRef is a parsed, validated install reference.
type PackageRef struct {
	// Registry is the source registry (always RegistryNPM this release).
	Registry Registry
	// Name is the bare package name, e.g. "pi-mcp-adapter" or "@scope/name".
	Name string
	// Version is the requested version (the part after '@'), or "" for latest.
	Version string
	// Raw is the original reference as typed, e.g. "npm:pi-mcp-adapter@1.2.3".
	Raw string
}

// String returns the canonical reference, reconstructed from the parsed parts.
func (r PackageRef) String() string {
	s := string(r.Registry) + ":" + r.Name
	if r.Version != "" {
		s += "@" + r.Version
	}
	return s
}

// ParsePackageRef parses an install reference of the form `npm:<name>[@version]`,
// where <name> is a plain (`pi-mcp-adapter`) or scoped (`@scope/name`) npm
// package name. It returns an error when the source prefix is missing or
// unsupported, or when the package name is invalid.
func ParsePackageRef(ref string) (PackageRef, error) {
	raw := strings.TrimSpace(ref)
	prefix, rest, found := strings.Cut(raw, ":")
	if !found || prefix == "" {
		return PackageRef{}, fmt.Errorf("unsupported package source, expected npm:<name>")
	}
	if Registry(prefix) != RegistryNPM {
		return PackageRef{}, fmt.Errorf("unsupported package source %q, expected npm:<name>", prefix)
	}
	if rest == "" {
		return PackageRef{}, fmt.Errorf("missing package name, expected npm:<name>")
	}

	name, version := splitNameVersion(rest)
	if strings.HasSuffix(rest, "@") || !validVersion(version) {
		return PackageRef{}, fmt.Errorf("invalid npm version %q", version)
	}
	if err := validateNPMName(name); err != nil {
		return PackageRef{}, err
	}
	return PackageRef{
		Registry: RegistryNPM,
		Name:     name,
		Version:  version,
		Raw:      raw,
	}, nil
}

// splitNameVersion separates a name from an optional trailing "@version". A
// leading '@' (scoped package) is preserved: the split happens on the LAST '@'
// only when it is not the scope marker, so "@scope/name@1.2.3" yields
// ("@scope/name", "1.2.3") and "@scope/name" yields ("@scope/name", "").
func splitNameVersion(s string) (name, version string) {
	// For a scoped name, the first char is '@' and is not a version separator.
	searchFrom := 0
	if strings.HasPrefix(s, "@") {
		searchFrom = 1
	}
	if idx := strings.LastIndex(s[searchFrom:], "@"); idx >= 0 {
		at := searchFrom + idx
		return s[:at], s[at+1:]
	}
	return s, ""
}

var (
	npmName    = regexp.MustCompile(`^(@[a-z0-9][a-z0-9._-]*/)?[a-z0-9][a-z0-9._-]*$`)
	npmVersion = regexp.MustCompile(`^[~^]?[A-Za-z0-9*][A-Za-z0-9._+*-]*$`)
)

func validVersion(v string) bool {
	return v == "" || len(v) <= 214 && npmVersion.MatchString(v)
}

func validateNPMName(name string) error {
	if len(name) > 214 || !npmName.MatchString(name) || !filepath.IsLocal(name) || strings.HasSuffix(name, ".") {
		return fmt.Errorf("invalid npm package name %q", name)
	}
	return nil
}

// '+' cannot appear in a validated component, so flattening is reversible.
func packageLeaf(name string) (string, error) {
	if err := validateNPMName(name); err != nil {
		return "", err
	}
	return strings.Replace(name, "/", "+", 1), nil
}
