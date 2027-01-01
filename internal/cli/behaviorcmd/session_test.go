package behaviorcmd

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestSessionBoundaries(t *testing.T) {
	dir := t.TempDir()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	for _, tc := range []struct {
		line, want    string
		allowed, plan bool
	}{
		{"/behavior diff a b --approve", "Trusted project", false, false},
		{"/behavior diff a b", "Read-only", true, true},
		{"/behavior diff a b --contract /tmp/x", "project-relative", true, false},
		{"/behavior diff a b --cwd /tmp", "unknown flag", true, false},
		{"/behavior", "/behavior diff", false, false},
	} {
		fields := strings.Fields(tc.line)
		var out bytes.Buffer
		Session(t.Context(), dir, fields[0], fields[1:], tc.allowed, tc.plan, &out)
		if !strings.Contains(out.String(), tc.want) {
			t.Errorf("%s: %s", tc.line, &out)
		}
	}
	var out bytes.Buffer
	Session(ctx, dir, "/behavior", []string{"diff", "a", "b"}, true, false, &out)
	if !strings.Contains(out.String(), "canceled") {
		t.Fatal(out.String())
	}
}

func TestSessionShop(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip(err)
	}
	t.Setenv("SPARROW_HOME", t.TempDir())
	dir := t.TempDir()
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		if data, err := cmd.CombinedOutput(); err != nil {
			t.Fatal(err, string(data))
		}
	}
	write := func(file, src string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, file), []byte(src), 0600); err != nil {
			t.Fatal(err)
		}
	}
	git("init", "-q")
	write("test_shop.py", "import unittest,shop\nclass Test(unittest.TestCase):\n    def test_negative(self): self.assertEqual(shop.price(-2),0)\n")
	for _, pair := range [][2]string{{"base", "n"}, {"free", "0"}} {
		write("shop.py", "def price(n): return "+pair[1]+"\n")
		git("add", ".")
		git("-c", "user.name=test", "-c", "user.email=test@example.com", "commit", "-qm", pair[0])
		git("tag", pair[0])
	}
	write("cases.json", "{\"version\":1,\"cases\":[{\"path\":\"shop.py\",\"function\":\"price\",\"args\":[1],\"expected\":1}]}")
	var out bytes.Buffer
	Session(t.Context(), dir, "/behavior", []string{"diff", "base", "free", "--contract", "cases.json"}, true, false, &out)
	if !strings.Contains(out.String(), "regression") || !strings.Contains(out.String(), "shop.py") {
		t.Fatalf("unexpected output: %s", &out)
	}
}
