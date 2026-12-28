package tui

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sparrow-agent/sparrow-agent/internal/cli/config"
)

func TestPredictionLifecycleAndDraftProtection(t *testing.T) {
	m, _ := newBtwTestModel(t, "下一步：运行测试")
	// Session-less model has no startPredictFn; withSession wired it above.
	m.prediction.enabled = true
	m.prediction.historyEnabled = false

	cmd := m.schedulePromptPrediction()
	if cmd == nil {
		t.Fatal("expected non-nil prediction cmd when enabled with session")
	}
	doneCh := make(chan teaMsgBox, 1)
	go func() { doneCh <- teaMsgBox{cmd()} }()
	var msg predictionDoneMsg
	select {
	case box := <-doneCh:
		var ok bool
		msg, ok = box.v.(predictionDoneMsg)
		if !ok {
			t.Fatalf("expected predictionDoneMsg, got %T", box.v)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("prediction cmd timed out")
	}
	if msg.err != nil || msg.text != "下一步：运行测试" {
		t.Fatalf("prediction msg = %+v", msg)
	}
	tm, _ := m.Update(msg)
	m = tm.(Model)
	if m.input.Value() != "下一步：运行测试" || m.running {
		t.Fatalf("prefill not applied or auto-submitted: input=%q running=%v", m.input.Value(), m.running)
	}

	// New draft after prediction is never overwritten by a later prediction.
	m.input.SetValue("手写草稿")
	seq := m.prediction.seq
	m.prediction.prefill = ""
	tm, _ = m.handlePredictionDone(predictionDoneMsg{text: "别的预测", seq: seq})
	m = tm.(Model)
	if m.input.Value() != "手写草稿" {
		t.Fatalf("draft overwritten: %q", m.input.Value())
	}

	// clearPrefilledPrediction never removes user-edited text.
	m.input.SetValue("未改动")
	m.prediction.prefill = "未改动"
	m.clearPrefilledPrediction()
	if m.input.Value() != "" {
		t.Fatalf("untouched prefill should clear, got %q", m.input.Value())
	}
	m.prediction.prefill = "预测文本"
	m.input.SetValue("预测文本（用户修改）")
	m.clearPrefilledPrediction()
	if m.input.Value() != "预测文本（用户修改）" || m.prediction.prefill != "" {
		t.Fatalf("edited prefill mishandled: %q prefill=%q", m.input.Value(), m.prediction.prefill)
	}

	// Stale seq and session switch discard late results.
	m.prediction.enabled = true
	m.prediction.seq = 10
	tm, _ = m.handlePredictionDone(predictionDoneMsg{text: "过期结果", seq: 9})
	m = tm.(Model)
	if strings.Contains(m.input.Value(), "过期结果") {
		t.Fatal("stale prediction was applied")
	}
	m.prediction.seq = 11
	preSwitchSeq := m.prediction.seq
	m.resetTranscriptForSession()
	m.input.Clear()
	tm, _ = m.handlePredictionDone(predictionDoneMsg{text: "切换后迟到", seq: preSwitchSeq})
	m = tm.(Model)
	if m.input.Value() != "" {
		t.Fatal("pre-switch prediction landed after session reset")
	}
}

type teaMsgBox struct{ v interface{} }

func TestPredictionShellStyleSyncsComposerMode(t *testing.T) {
	m, _ := newBtwTestModel(t, "x")
	m.prediction.enabled = true
	m.prediction.seq = 3
	m.input.Clear()

	tm, _ := m.handlePredictionDone(predictionDoneMsg{text: "!git status", seq: 3})
	m = tm.(Model)
	if m.input.shellMode != shellModeContext {
		t.Fatalf("expected shellModeContext for ! prediction, got %v", m.input.shellMode)
	}
}

func TestPredictionDisabledAndPlanModeSkip(t *testing.T) {
	m, s := newBtwTestModel(t, "x")
	if m.schedulePromptPrediction() != nil {
		t.Fatal("prediction should be disabled by default")
	}
	m.prediction.enabled = true
	s.work.Plan = true
	if m.schedulePromptPrediction() != nil {
		t.Fatal("plan mode should not schedule prediction")
	}
	s.work.Plan = false
	m.input.SetValue("已有草稿")
	if cmd := m.schedulePromptPrediction(); cmd != nil {
		// schedule allows starting while composer later fills; handlePredictionDone gates on empty input.
		tm, _ := m.handlePredictionDone(predictionDoneMsg{text: "晚到预测", seq: m.prediction.seq})
		m = tm.(Model)
		if m.input.Value() != "已有草稿" {
			t.Fatal("non-empty composer modified by prediction")
		}
	}
}

func TestConfigCommandPredictPromptKeys(t *testing.T) {
	m := NewModel(Options{PredictPromptHistory: true})
	m.prediction.historyEnabled = true
	path := filepath.Join(t.TempDir(), "config.toml")
	m.configPath = path

	tm, _ := m.runConfigCommand("/config predict_prompt on")
	m = tm.(Model)
	if !m.prediction.enabled {
		t.Fatal("/config predict_prompt on did not enable live")
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("config file not saved: %v", err)
	}
	cfg, err := config.LoadFileConfig(path)
	if err != nil || !cfg.IsPredictPrompt() || !cfg.IsPredictPromptHistory() {
		t.Fatalf("saved config readback: %+v err=%v", cfg, err)
	}

	// Populate untouched prefill, then disable predict_prompt -> prefill removed.
	m.input.SetValue("")
	m.prediction.prefill = "自动预测内容"
	m.input.SetValue("自动预测内容")
	tm, _ = m.runConfigCommand("/config predict_prompt off")
	m = tm.(Model)
	if m.prediction.enabled || m.input.Value() != "" {
		t.Fatalf("disabling predict_prompt should clear untouched prefill, enabled=%v input=%q", m.prediction.enabled, m.input.Value())
	}

	tm, _ = m.runConfigCommand("/config predict_prompt_history off")
	m = tm.(Model)
	if m.prediction.historyEnabled {
		t.Fatal("predict_prompt_history off did not apply live")
	}
	tm, _ = m.runConfigCommand("/config list")
	m = tm.(Model)
	if !strings.Contains(stripANSI(m.transcript.renderAll()), "predict_prompt") {
		t.Fatal("/config list missing predict_prompt")
	}
}
