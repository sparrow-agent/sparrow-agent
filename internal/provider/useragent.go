// This file carries the User-Agent sparrow sends to every provider it talks to.
//
// It matters at the far end: a gateway in front of the provider (magpie, a
// LiteLLM proxy, a coding plan that serves only the agents it names, or an
// organization's own relay) tells its callers apart by it and attributes usage
// to sparrow. Go's default value (`Go-http-client/1.1`) says nothing about the
// caller.
package provider

import (
	"strings"
	"sync/atomic"
)

// defaultVersion is what the User-Agent reports before main records the build
// version: a `go build`/`go run` from source, or a test.
const defaultVersion = "dev"

// userAgent stores the header value sent on every provider request. main records
// the build version once, at start-up, with SetVersion.
var userAgent atomic.Value

func init() {
	userAgent.Store("sparrow/" + defaultVersion)
}

// SetVersion records the build version in the User-Agent sparrow sends
// ("sparrow/<version>"). An empty version falls back to "dev" rather than
// producing a bare "sparrow/".
func SetVersion(version string) {
	v := strings.TrimSpace(version)
	if v == "" {
		v = defaultVersion
	}
	userAgent.Store("sparrow/" + v)
}

// UserAgent returns the User-Agent header value sparrow sends to providers.
func UserAgent() string {
	if v, ok := userAgent.Load().(string); ok && v != "" {
		return v
	}
	return "sparrow/" + defaultVersion
}
