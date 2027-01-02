package config

import (
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BurntSushi/toml"
)

func floatPtr(v float64) *float64 { return &v }

func TestIntOrString_RoundTripTOMLAndJSON(t *testing.T) {
	type holder struct {
		CW  IntOrString `toml:"cw,omitempty" json:"cw,omitzero"`
		Pct IntOrString `toml:"pct,omitempty" json:"pct,omitzero"`
		Raw IntOrString `toml:"raw,omitempty" json:"raw,omitzero"`
		Un  IntOrString `toml:"un,omitempty" json:"un,omitzero"`
	}

	in := holder{
		CW:  StringVal("200K"),
		Pct: StringVal("10%"),
		Raw: IntVal(200000),
	}

	// TOML round-trip.
	var buf strings.Builder
	if err := toml.NewEncoder(&buf).Encode(in); err != nil {
		t.Fatalf("toml encode: %v", err)
	}
	var gotTOML holder
	if err := toml.Unmarshal([]byte(buf.String()), &gotTOML); err != nil {
		t.Fatalf("toml decode (%s): %v", buf.String(), err)
	}
	if !gotTOML.CW.Set || gotTOML.CW.IsInt || gotTOML.CW.Str != "200K" {
		t.Errorf("TOML CW = %+v", gotTOML.CW)
	}
	if !gotTOML.Pct.Set || gotTOML.Pct.IsInt || gotTOML.Pct.Str != "10%" {
		t.Errorf("TOML Pct = %+v", gotTOML.Pct)
	}
	if !gotTOML.Raw.Set || !gotTOML.Raw.IsInt || gotTOML.Raw.Int != 200000 {
		t.Errorf("TOML Raw = %+v", gotTOML.Raw)
	}
	if gotTOML.Un.Set {
		t.Errorf("TOML Un should be unset, got %+v", gotTOML.Un)
	}

	// JSON round-trip.
	jb, err := json.Marshal(in)
	if err != nil {
		t.Fatalf("json marshal: %v", err)
	}
	if strings.Contains(string(jb), `"un"`) {
		t.Errorf("unset IntOrString should be omitted with omitzero: %s", jb)
	}
	var gotJSON holder
	if err := json.Unmarshal(jb, &gotJSON); err != nil {
		t.Fatalf("json unmarshal (%s): %v", jb, err)
	}
	if gotJSON.CW.Str != "200K" || gotJSON.Pct.Str != "10%" || gotJSON.Raw.Int != 200000 || !gotJSON.Raw.IsInt {
		t.Errorf("JSON round-trip mismatch: %+v", gotJSON)
	}

	// Reject non-integral JSON number.
	var bad IntOrString
	if err := json.Unmarshal([]byte("12.5"), &bad); err == nil {
		t.Error("expected error for float JSON number 12.5")
	}
	if err := json.Unmarshal([]byte("true"), &bad); err == nil {
		t.Error("expected error for bool JSON value")
	}
	// null resets to unset.
	if err := bad.UnmarshalJSON([]byte("null")); err != nil || bad.Set {
		t.Errorf("null should reset to unset, got %+v, err=%v", bad, err)
	}
}

func TestIntOrString_ResolveContextWindow(t *testing.T) {
	cases := []struct {
		v       IntOrString
		want    int
		wantErr bool
	}{
		{IntOrString{}, 0, false},
		{IntVal(200000), 200000, false},
		{StringVal("200K"), 200000, false},
		{StringVal("1M"), 1_000_000, false},
		{StringVal("1.5m"), 1_500_000, false},
		{StringVal(""), 0, false},
		{StringVal("10%"), 0, true},
		{IntVal(-1), 0, true},
		{IntVal(0), 0, true},
		{StringVal("-50K"), 0, true},
	}
	for _, tc := range cases {
		got, err := tc.v.ResolveContextWindow()
		if (err != nil) != tc.wantErr {
			t.Errorf("ResolveContextWindow(%+v) err = %v, wantErr = %v", tc.v, err, tc.wantErr)
			continue
		}
		if !tc.wantErr && got != tc.want {
			t.Errorf("ResolveContextWindow(%+v) = %d, want %d", tc.v, got, tc.want)
		}
	}
}

func TestConfig_JSONOmitsAPIKey(t *testing.T) {
	cfg := Config{
		Model:  "gpt-6.3-astra",
		APIKey: "sk-super-secret-value",
	}
	data, err := json.Marshal(cfg)
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}
	if strings.Contains(string(data), "sk-super-secret-value") || strings.Contains(string(data), "api_key") || strings.Contains(string(data), "apiKey") {
		t.Fatalf("APIKey leaked into JSON: %s", data)
	}
}

func TestRecapSettings_IdleDelayAndTOML(t *testing.T) {
	if got := (RecapSettings{}).IdleDelay(); got != DefaultRecapIdleSeconds*time.Second {
		t.Fatalf("absent idle_seconds = %v, want %ds", got, DefaultRecapIdleSeconds)
	}
	zero, negative := 0, -5
	for _, v := range []*int{&zero, &negative} {
		if got := (RecapSettings{IdleSeconds: v}).IdleDelay(); got != DefaultRecapIdleSeconds*time.Second {
			t.Fatalf("non-positive idle_seconds = %v, want default", got)
		}
	}
	path := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(path, []byte("[recap]\nidle_seconds = 45\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	res, err := NewStore(path).Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(res.Diagnostics) != 0 {
		t.Fatalf("unexpected diagnostics: %+v", res.Diagnostics)
	}
	if got := res.Config.Recap.IdleDelay(); got != 45*time.Second {
		t.Fatalf("idle_seconds = 45 resolved to %v, want 45s", got)
	}
	if !res.Config.Recap.IsEnabled() {
		t.Fatal("idle_seconds alone must leave auto recap enabled")
	}
}

func TestCloneConfig_RecapPointersDeepCopied(t *testing.T) {
	enabled := false
	secs := 45
	orig := Config{Recap: RecapSettings{Enabled: &enabled, IdleSeconds: &secs}}
	cloned := cloneConfig(orig)
	*cloned.Recap.Enabled = true
	*cloned.Recap.IdleSeconds = 99
	if orig.Recap.IsEnabled() {
		t.Fatal("mutating cloned Recap.Enabled leaked into original")
	}
	if orig.Recap.IdleDelay() != 45*time.Second {
		t.Fatalf("mutating cloned Recap.IdleSeconds leaked into original: %v", orig.Recap.IdleDelay())
	}
}

func TestValidate_Diagnostics(t *testing.T) {
	cfg := Config{
		APIKey:          "sk-plaintext-leak",
		ThinkingLevel:   "ultra",
		Protocol:        "grpc",
		OutputFormat:    "yaml",
		ContextWindow:   StringVal("50%"),
		AllowedTools:    []string{"Read", "Bash"},
		DisallowedTools: []string{"bash"},
		Checkpoint: CheckpointSettings{
			Reserved: StringVal("150%"),
		},
		Compaction: CompactionSettings{
			MaxContext: IntVal(-10),
		},
		Models: []ModelEntry{
			{ID: ""},
			{
				ID:            "m1",
				Provider:      "openai",
				Badge:         "unknown-badge",
				Protocol:      "bogus",
				ThinkingLevel: "turbo",
				ContextWindow: IntVal(-5),
				SamplingParamsByThinkingLevel: map[string]SamplingParams{
					"high": {Temperature: floatPtr(2.5), TopP: floatPtr(0)},
					"bad":  {Temperature: floatPtr(math.NaN()), TopP: floatPtr(1.5)},
				},
				Compaction: &CompactionBudget{
					MaxContext: StringVal("0%"),
					Reserved:   StringVal("nope"),
				},
				ImageLimits: &ImageInputLimits{
					MaxWidthPx:  -1,
					MaxHeightPx: -2,
					MaxBytes:    -3,
				},
			},
			{ID: "m1", Provider: "OpenAI"},
		},
	}

	diags := Validate(cfg)
	hasDiag := func(sev DiagnosticSeverity, field, substr string) bool {
		for _, d := range diags {
			if d.Severity == sev && d.Field == field && strings.Contains(d.Message, substr) {
				return true
			}
		}
		return false
	}

	want := []struct {
		sev    DiagnosticSeverity
		field  string
		substr string
	}{
		{SeverityError, "thinking_level", "invalid level"},
		{SeverityError, "protocol", "unknown --protocol"},
		{SeverityError, "output_format", "invalid value"},
		{SeverityError, "context_window", "percentage"},
		{SeverityError, "checkpoint.reserved", "out of range"},
		{SeverityError, "compaction.max_context", "must be positive"},
		{SeverityWarning, "api_key", "plaintext"},
		{SeverityWarning, "allowed_tools", "bash"},
		{SeverityWarning, "models[0].id", "empty"},
		{SeverityWarning, "models[2].id", "duplicate"},
		{SeverityWarning, "models[1].badge", "unknown badge"},
		{SeverityError, "models[1].protocol", "unknown --protocol"},
		{SeverityError, "models[1].thinking_level", "invalid level"},
		{SeverityError, "models[1].context_window", "must be positive"},
		{SeverityError, "models[1].sampling_params_by_thinking_level.high.temperature", "[0, 2]"},
		{SeverityError, "models[1].sampling_params_by_thinking_level.high.top_p", "(0, 1]"},
		{SeverityError, "models[1].sampling_params_by_thinking_level.bad", "invalid thinking level"},
		{SeverityError, "models[1].sampling_params_by_thinking_level.bad.temperature", "[0, 2]"},
		{SeverityError, "models[1].sampling_params_by_thinking_level.bad.top_p", "(0, 1]"},
		{SeverityError, "models[1].compaction.max_context", "out of range"},
		{SeverityError, "models[1].compaction.reserved", "invalid token count"},
		{SeverityError, "models[1].image_limits.max_width_px", "non-negative"},
		{SeverityError, "models[1].image_limits.max_height_px", "non-negative"},
		{SeverityError, "models[1].image_limits.max_bytes", "non-negative"},
	}

	for _, w := range want {
		if !hasDiag(w.sev, w.field, w.substr) {
			t.Errorf("missing diagnostic (%s, %s, %q); got: %+v", w.sev, w.field, w.substr, diags)
		}
	}
}

func TestModelEntry_DisplayLabelAndResolveSamplingParams(t *testing.T) {
	m := ModelEntry{
		ID:    "m1",
		Label: "  My Model  ",
		SamplingParamsByThinkingLevel: map[string]SamplingParams{
			"HIGH": {Temperature: floatPtr(0.2)},
		},
	}
	if got := m.DisplayLabel(); got != "My Model" {
		t.Errorf("DisplayLabel = %q, want My Model", got)
	}
	if got := (ModelEntry{ID: "m2"}).DisplayLabel(); got != "m2" {
		t.Errorf("DisplayLabel fallback = %q, want m2", got)
	}
	sp, ok := m.ResolveSamplingParams(" high ")
	if !ok || sp.Temperature == nil || *sp.Temperature != 0.2 {
		t.Errorf("ResolveSamplingParams(high) = (%+v, %v)", sp, ok)
	}
	if _, ok := m.ResolveSamplingParams("low"); ok {
		t.Error("expected false for unconfigured thinking level")
	}
}

func TestMemoryScoreFloorValidation(t *testing.T) {
	for _, tc := range []struct {
		value, want float64
		invalid     bool
	}{
		{math.NaN(), DefaultMemorySearchScoreFloor, true}, {math.Inf(1), DefaultMemorySearchScoreFloor, true}, {math.Inf(-1), DefaultMemorySearchScoreFloor, true},
		{-0.2, 0, false}, {1.2, 1, false}, {0.7, 0.7, false},
	} {
		m := MemorySettings{SearchScoreFloor: &tc.value}
		if got := m.Resolve().SearchScoreFloor; got != tc.want {
			t.Errorf("Resolve(%v)=%v want %v", tc.value, got, tc.want)
		}
		invalid := false
		for _, d := range Validate(Config{Memory: m}) {
			if d.Field == "memory.search_score_floor" && d.Severity == SeverityError {
				invalid = true
			}
		}
		if invalid != tc.invalid {
			t.Errorf("Validate(%v): invalid=%v", tc.value, invalid)
		}
	}
}

func TestToolProfileValidation(t *testing.T) {
	for _, valid := range []string{"", "full", "FULL", "coding", "minimal", "four-tools", "bash-only", "bash", " Coding "} {
		for _, d := range Validate(Config{ToolProfile: valid}) {
			if d.Field == "tool_profile" && d.Severity == SeverityError {
				t.Errorf("Validate(tool_profile=%q) unexpected error: %+v", valid, d)
			}
		}
	}
	diags := Validate(Config{ToolProfile: "bogus"})
	found := false
	for _, d := range diags {
		if d.Field == "tool_profile" && d.Severity == SeverityError && strings.Contains(d.Message, "invalid tool_profile") {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected tool_profile error diagnostic, got %+v", diags)
	}
}

func TestPlanSettingsValidationAndSerialization(t *testing.T) {
	valid := Config{
		Plan: PlanSettings{
			Model:             "claude-opus-4-8",
			ThinkingLevel:     "high",
			ExecModel:         "gpt-4o",
			ExecThinkingLevel: "medium",
		},
	}
	if diags := Validate(valid); len(diags) != 0 {
		t.Fatalf("expected no diagnostics for valid [plan], got %+v", diags)
	}
	data, err := json.Marshal(valid.Plan)
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}
	var decoded PlanSettings
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatalf("json.Unmarshal: %v", err)
	}
	if decoded != valid.Plan {
		t.Fatalf("json round-trip = %+v, want %+v", decoded, valid.Plan)
	}
	var tomlCfg Config
	if _, err := toml.Decode("[plan]\nmodel = \"claude-opus-4-8\"\nthinking_level = \"high\"\nexec_model = \"gpt-4o\"\nexec_thinking_level = \"medium\"\n", &tomlCfg); err != nil {
		t.Fatalf("toml.Decode: %v", err)
	}
	if tomlCfg.Plan != valid.Plan {
		t.Fatalf("toml decode = %+v, want %+v", tomlCfg.Plan, valid.Plan)
	}

	cases := []struct {
		name      string
		plan      PlanSettings
		wantField string
	}{
		{
			name:      "invalid plan thinking_level",
			plan:      PlanSettings{ThinkingLevel: "turbo"},
			wantField: "plan.thinking_level",
		},
		{
			name:      "invalid plan exec_thinking_level",
			plan:      PlanSettings{ExecThinkingLevel: "extreme"},
			wantField: "plan.exec_thinking_level",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			diags := Validate(Config{Plan: tc.plan})
			found := false
			for _, d := range diags {
				if d.Field == tc.wantField && d.Severity == SeverityError {
					found = true
				}
			}
			if !found {
				t.Fatalf("expected error diagnostic on %s, got %+v", tc.wantField, diags)
			}
		})
	}
}
