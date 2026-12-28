package programstatus

import (
	"bytes"
	"encoding/base64"
	"os"
	"strings"
	"testing"
)

func TestEncodeAndSequenceSanitizes(t *testing.T) {
	seq := Sequence(Root(StateWorking, "line1\n\t\x07line2"))
	if !strings.HasPrefix(seq, OSCStart) || !strings.HasSuffix(seq, ST) {
		t.Fatalf("unexpected sequence wrapper: %q", seq)
	}
	// Find msg= field and verify sanitized base64 content.
	parts := strings.Split(strings.TrimSuffix(strings.TrimPrefix(seq, OSCStart), ST), ":")
	var msgVal string
	for _, kv := range parts {
		if strings.HasPrefix(kv, "msg=") {
			msgVal = strings.TrimPrefix(kv, "msg=")
		}
	}
	dec, err := base64.StdEncoding.DecodeString(msgVal)
	if err != nil || string(dec) != "line1 line2" {
		t.Fatalf("decoded msg = %q (err=%v)", string(dec), err)
	}

	if Sequence(Report{State: "not-a-state"}) != "" {
		t.Fatal("invalid state should yield empty Sequence")
	}
	if _, err := Encode(Root("bad", "")); err == nil {
		t.Fatal("Encode should reject invalid state")
	}
	clearSeq := Sequence(Root(StateClear, "ignored"))
	if clearSeq != OSCStart+"state=clear"+ST {
		t.Fatalf("clear sequence = %q", clearSeq)
	}
	// Raw Encode rejects oversize title; Sequence truncates title to budget.
	if _, err := Encode(Report{State: StateIdle, Title: strings.Repeat("x", MaxTitleBytes+10)}); err == nil {
		t.Fatal("Encode should reject oversize title")
	}
	if longSeq := Sequence(Report{State: StateIdle, Title: strings.Repeat("x", MaxTitleBytes+10)}); len(longSeq) == 0 || len(longSeq) > MaxSequenceBytes {
		t.Fatalf("Sequence should sanitize/truncate oversize title, got len %d", len(longSeq))
	}
}

func TestIsTerminalAndReporter(t *testing.T) {
	if IsTerminal(&bytes.Buffer{}) || IsTerminal(nil) {
		t.Fatal("bytes.Buffer/nil must not be terminal")
	}
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer w.Close()
	if IsTerminal(w) {
		t.Fatal("os.Pipe must not be terminal")
	}
	NewWriter(w).Working("hi") // no-op on non-terminal without panic

	var got []string
	rep := New(func(s string) { got = append(got, s) })
	if !rep.Enabled() {
		t.Fatal("reporter with emit should be enabled")
	}
	rep.Working("Thinking")
	rep.Done("Done")
	rep.Clear()
	if len(got) != 3 || !strings.Contains(got[0], "state=working") || !strings.Contains(got[2], "state=clear") {
		t.Fatalf("reporter emissions = %v", got)
	}
	var nilRep *Reporter
	nilRep.Working("ignored") // nil receiver safe
}
