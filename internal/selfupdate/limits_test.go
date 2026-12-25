package selfupdate

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

func TestUpdateFlags(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, `{"tag_name":"v1.2.3"}`) }))
	defer srv.Close()
	client := srv.Client()
	client.Transport = rewriteHost{base: srv.URL, rt: client.Transport}
	var out bytes.Buffer
	if code := runUpdate(t.Context(), "v1.0.0", &out, &out, []string{"--check"}, client); code != 0 || !strings.Contains(out.String(), "latest release: v1.2.3") {
		t.Fatal(code, out.String())
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if code := Run(ctx, "dev", io.Discard, io.Discard, "--unknown"); code != 2 {
		t.Fatal(code)
	}
}
func TestReleaseLimits(t *testing.T) {
	for _, tag := range []string{"v1", "v1.2", "v01.2.3", "v1.2.3/other", "v1.2.3?", "v1.2.3#x", " v1.2.3", "../v1.2.3"} {
		if validTag(tag) {
			t.Error(tag)
		}
	}
	if !validTag("v1.2.3-rc.1+build.2") {
		t.Fatal("valid tag rejected")
	}
	for _, url := range []string{"http://github.com/file", "https://example.org/file", "https://github.com:8443/file"} {
		req, _ := http.NewRequest("GET", url, nil)
		if releaseClient(nil, false).CheckRedirect(req, nil) == nil {
			t.Error(url)
		}
	}
	req, _ := http.NewRequest("GET", "https://release-assets.githubusercontent.com/file", nil)
	if releaseClient(nil, false).CheckRedirect(req, nil) != nil || releaseClient(nil, true).CheckRedirect(req, nil) == nil {
		t.Fatal("incorrect host policy")
	}
	if _, err := readLimited(strings.NewReader("abcd"), 3); err == nil {
		t.Fatal("oversize")
	}
	if _, err := readBinary(nil, maxBinaryBytes+1); err == nil {
		t.Fatal("oversize binary")
	}
	if _, err := checksumFor([]byte("abc file\n"+strings.Repeat("x", 70000)), "file"); err == nil {
		t.Fatal("scanner error lost")
	}
	for _, mode := range []os.FileMode{os.ModeSymlink, os.ModeDir, 0} {
		var buf bytes.Buffer
		zw := zip.NewWriter(&buf)
		h := &zip.FileHeader{Name: "sparrow.exe"}
		h.SetMode(mode)
		w, err := zw.CreateHeader(h)
		if err != nil {
			t.Fatal(err)
		}
		if mode == os.ModeSymlink {
			io.WriteString(w, "target")
		}
		if err := zw.Close(); err != nil {
			t.Fatal(err)
		}
		if _, err := extractFromZip(buf.Bytes(), "sparrow.exe"); err == nil {
			t.Fatal(mode)
		}
	}
}
func TestFutureCacheIsStale(t *testing.T) {
	t.Setenv("SPARROW_HOME", t.TempDir())
	data, _ := json.Marshal(updateCache{CheckedAt: time.Now().Add(time.Hour), Latest: "v1.0.0"})
	if err := os.WriteFile(cachePath(), data, 0600); err != nil {
		t.Fatal(err)
	}
	if _, fresh := CachedLatest(); fresh {
		t.Fatal("future cache marked fresh")
	}
}
