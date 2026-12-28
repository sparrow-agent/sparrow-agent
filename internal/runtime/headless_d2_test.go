package runtime

import (
	"bytes"
	"strings"
	"testing"

	"github.com/sparrow-agent/sparrow-agent/internal/agentcore"
)

func TestWriteProgressLineModelAndDone(t *testing.T) {
	var b bytes.Buffer
	writeProgressLine(&b, agentcore.SubAgentProgressEvent{Description: "task A", Model: "m-x", Activity: "Reading"})
	if got := b.String(); got != "  ⏺ task A [m-x] · Reading\n" {
		t.Fatalf("progress line = %q", got)
	}
	b.Reset()
	writeProgressLine(&b, agentcore.SubAgentProgressEvent{Description: "task A", Model: "m-x", Done: true})
	if got := b.String(); !strings.Contains(got, "m-x") || !strings.Contains(got, "Done") {
		t.Fatalf("done line = %q", got)
	}
}
