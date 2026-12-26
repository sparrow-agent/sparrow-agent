package agenttool

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"unicode/utf8"
)

// Only the Go walker chooses paths. rg eliminates files missing a required
// literal, then Go applies the original RE2 pattern, line limits and ordering.
// This avoids dialect differences (notably \w, Unicode and CRLF).
type grepSearch struct {
	ctx        context.Context
	re         *regexp.Regexp
	matches    *[]string
	buf        []byte
	rg, prefix string
	files      []grepFile
	argBytes   int
}
type grepFile struct {
	path, display string
	info          os.FileInfo
}

func newGrepSearch(ctx context.Context, re *regexp.Regexp, matches *[]string) *grepSearch {
	s := &grepSearch{ctx: ctx, re: re, matches: matches, buf: make([]byte, 0, scanBufInit)}
	prefix, _ := re.LiteralPrefix()
	if prefix != "" && !strings.ContainsAny(prefix, "\x00\n\r") && !strings.ContainsRune(prefix, utf8.RuneError) {
		if path, err := exec.LookPath("rg"); err == nil && filepath.IsAbs(path) {
			s.rg, s.prefix = path, prefix
		}
	}
	return s
}

func (s *grepSearch) add(path, display string) error {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() {
		return nil
	}
	file := grepFile{path, display, info}
	if s.rg == "" {
		return s.scan(file)
	}
	s.files = append(s.files, file)
	s.argBytes += len(path) + 3
	if s.argBytes >= 24000 || len(s.files) >= 512 {
		return s.flush()
	}
	return nil
}

func (s *grepSearch) flush() error {
	if len(s.files) == 0 {
		return nil
	}
	hits := s.candidates()
	if err := s.ctx.Err(); err != nil {
		return err
	}
	for _, file := range s.files {
		if hits == nil || hits[file.path] {
			if err := s.scan(file); err != nil {
				return err
			}
		}
	}
	s.files = s.files[:0]
	s.argBytes = 0
	return nil
}

// nil means retry the complete batch in Go. Never use rg output as an
// authority to open a path, even on success.
func (s *grepSearch) candidates() map[string]bool {
	args := []string{"--no-config", "--no-ignore", "--text", "--encoding", "none", "--files-with-matches", "--null", "--fixed-strings", "-e", s.prefix, "--"}
	allowed := make(map[string]bool, len(s.files))
	for _, f := range s.files {
		if info, err := os.Lstat(f.path); err != nil || !os.SameFile(info, f.info) {
			return nil
		}
		args = append(args, f.path)
		allowed[f.path] = false
	}
	cmd := exec.CommandContext(s.ctx, s.rg, args...)
	// rg is an absolute executable with --no-config. It needs no inherited
	// credentials or application environment (os/exec supplies SystemRoot on Windows).
	cmd.Env = []string{}
	out, err := cmd.Output()
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 1 && len(out) == 0 {
		return allowed
	}
	if err != nil || len(out) == 0 || out[len(out)-1] != 0 {
		s.rg = ""
		return nil
	}
	for name := range strings.SplitSeq(string(out[:len(out)-1]), "\x00") {
		if _, ok := allowed[name]; !ok {
			return nil
		}
		allowed[name] = true
	}
	return allowed
}

func (s *grepSearch) scan(file grepFile) error {
	if err := s.ctx.Err(); err != nil {
		return err
	}
	f, err := os.Open(file.path)
	if err != nil {
		return nil
	}
	defer f.Close()
	if info, err := f.Stat(); err != nil || !os.SameFile(file.info, info) {
		return nil
	}
	sc := bufio.NewScanner(f)
	sc.Buffer(s.buf, grepScanBufMax)
	for n := 1; sc.Scan(); n++ {
		if err := s.ctx.Err(); err != nil {
			return err
		}
		if s.re.Match(sc.Bytes()) {
			*s.matches = append(*s.matches, fmt.Sprintf("%s:%d:%s", file.display, n, sc.Text()))
			if len(*s.matches) >= searchMaxResults {
				return filepath.SkipAll
			}
		}
	}
	return s.ctx.Err()
}
