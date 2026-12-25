package selfupdate

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"golang.org/x/mod/semver"
)

const (
	maxMetadataBytes = 2 << 20
	maxArchiveBytes  = 128 << 20
	maxBinaryBytes   = 256 << 20
)

func validTag(tag string) bool {
	if len(tag) > 128 || !semver.IsValid(tag) {
		return false
	}
	// Go semver also accepts abbreviated v1 and v1.2. Assets use full versions.
	core, _, _ := strings.Cut(tag, "-")
	core, _, _ = strings.Cut(core, "+")
	_, ok := parseVersion(tag)
	return ok && strings.Count(core, ".") == 2
}

// Apply redirect policy to a copy so callers can reuse their own client.
// API requests can carry a bearer token and must stay on api.github.com.
func releaseClient(client *http.Client, api bool) *http.Client {
	if client == nil {
		client = &http.Client{Timeout: 60 * time.Second}
	}
	c := *client
	c.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		u := req.URL
		if len(via) >= 10 || u.Scheme != "https" || u.User != nil || (u.Port() != "" && u.Port() != "443") {
			return errors.New("selfupdate: unsafe release redirect")
		}
		host := strings.ToLower(u.Hostname())
		allowed := host == "api.github.com"
		if !api {
			allowed = host == "github.com" || host == "release-assets.githubusercontent.com" || host == "objects.githubusercontent.com"
		}
		if !allowed {
			return errors.New("selfupdate: unexpected release host")
		}
		if client.CheckRedirect != nil {
			return client.CheckRedirect(req, via)
		}
		return nil
	}
	return &c
}

func readLimited(r io.Reader, limit int64) ([]byte, error) {
	b, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > limit {
		return nil, fmt.Errorf("selfupdate: content exceeds %d bytes", limit)
	}
	return b, nil
}
func readBinary(r io.Reader, size int64) ([]byte, error) {
	if size <= 0 || size > maxBinaryBytes {
		return nil, errors.New("selfupdate: invalid binary size")
	}
	b, err := readLimited(r, size)
	if err == nil && int64(len(b)) != size {
		return nil, io.ErrUnexpectedEOF
	}
	return b, err
}
