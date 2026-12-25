package agenttool

import (
	"strings"
	"testing"
)

func TestChunkStreamWriterBounded(t *testing.T) {
	n := 0
	w := chunkStreamWriter{buf: newBoundedOutput(100, nil), onChunk: func(s string) { n += len(s) }}
	chunk := []byte(strings.Repeat("z", 10000))
	for range 100 {
		w.Write(chunk)
	}
	if got := w.buf.Flush(); n != 1000000 || len(got) > 150 || !strings.Contains(got, "truncated") {
		t.Fatalf("streamed=%d retained=%d", n, len(got))
	}
}
