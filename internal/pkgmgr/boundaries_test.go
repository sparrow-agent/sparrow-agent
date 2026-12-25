package pkgmgr

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/sparrow-agent/sparrow-agent/internal/plugin"
)

func TestPackageBoundaries(t *testing.T) {
	home := t.TempDir()
	t.Setenv("SPARROW_HOME", home)
	t.Setenv("SPARROW_SKILLS_DIR", filepath.Join(home, "skills"))
	for _, ref := range []string{"npm:-a", "npm:@../bad", "npm:x@", "npm:x@--a", "npm:x@file:foo", "npm:x@a/b", "npm:x@a@b"} {
		if _, err := ParsePackageRef(ref); err == nil {
			t.Errorf("accepted %q", ref)
		}
	}
	for _, meta := range []string{
		`{"name":"other","bin":"server"}`, `{"name":"../other","pi":{"type":"theme"}}`, `{"name":"bad$","bin":"server"}`,
		`{"name":"demo","bin":"../server"}`, `{"name":"demo","bin":{"demo":"server","other":"/bad"}}`,
		`{"name":"demo","bin":"server","pi":{"extensions":["server","../bad"]}}`,
		`{"name":"demo","bin":"server","main":"../bad"}`, `{"name":"demo","bin":"server","main":"bad;name"}`,
	} {
		dir := writePkg(t, meta, map[string]string{"server": "ok"})
		if _, err := installFetched(dir, PackageRef{Name: "demo"}, filepath.Join(home, "lock"), t.Logf); err == nil {
			t.Errorf("accepted %s", meta)
		}
	}
	if entries, err := os.ReadDir(home); err != nil || len(entries) != 0 {
		t.Fatalf("unexpected writes %v %v", entries, err)
	}
}

func TestArchiveBudgets(t *testing.T) {
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, name := range []string{"a", "b"} {
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 07777, Size: 1024}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write(make([]byte, 1024)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		file, total int64
		count       int
		ok          bool
	}{{1023, 2048, 2, false}, {1024, 2047, 2, false}, {1024, 2048, 1, false}, {1024, 2048, 2, true}} {
		r, err := gzip.NewReader(bytes.NewReader(buf.Bytes()))
		if err != nil {
			t.Fatal(err)
		}
		dir := t.TempDir()
		err = extractEntries(r, dir, tc.file, tc.total, tc.count)
		r.Close()
		if (err == nil) != tc.ok {
			t.Fatalf("%+v: %v", tc, err)
		}
		if tc.ok {
			info, err := os.Stat(filepath.Join(dir, "a"))
			if err != nil || info.Mode()&0022 != 0 {
				t.Fatal(info, err)
			}
		}
	}
}

func TestScopedLifecycle(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX launcher")
	}
	home := t.TempDir()
	t.Setenv("SPARROW_HOME", home)
	lock := filepath.Join(home, "packages.json")
	const name = "@scope/demo"
	dir := writePkg(t, `{"name":"@scope/demo","version":"1","bin":{"demo":"./server"}}`, map[string]string{"server": `#!/bin/sh
read -r req
echo '{"jsonrpc":"2.0","id":1,"result":{"name":"demo"}}'
cat >/dev/null
`})
	ref, err := ParsePackageRef("npm:" + name)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := installFetched(dir, ref, lock, t.Logf); err != nil {
		t.Fatal(err)
	}
	var warns bytes.Buffer
	m, err := plugin.Discover(PluginsDir(), &warns, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	if len(m.Plugins()) != 1 {
		t.Fatal(warns.String())
	}
	fakeNPMForInstall(t, map[string]string{"package/package.json": `{"name":"@scope/demo","version":"2","bin":"../bad"}`}, "demo.tgz")
	if _, err := Update(name, lock, nil); err == nil {
		t.Fatal("accepted invalid update")
	}
	if _, err := os.Stat(filepath.Join(PluginsDir(), "@scope+demo")); err != nil {
		t.Fatal(err)
	}
	if err := Uninstall(name, lock, nil); err != nil {
		t.Fatal(err)
	}
	if files, err := os.ReadDir(PluginsDir()); err != nil || len(files) != 0 {
		t.Fatal(files, err)
	}
}
