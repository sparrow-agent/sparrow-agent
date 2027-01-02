package config

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/sparrow-agent/sparrow-agent/internal/hooks"
	"github.com/sparrow-agent/sparrow-agent/internal/provider"
)

// Built-in defaults for the [memory] table.
const (
	DefaultMemoryEnabled           = true
	DefaultMemoryReconcileOnSearch = true
	DefaultMemorySearchScoreFloor  = 0.15
	DefaultMemoryCCIndex           = false
)

// DefaultCheckpointThresholds returns the built-in compaction trigger ladder
// as percentage strings.
func DefaultCheckpointThresholds() []string {
	return []string{"40%", "60%", "80%"}
}

// IntOrString accepts either a TOML/JSON integer (e.g. 200000) or string
// (e.g. "200K", "1M", "10%") so existing config.toml files remain valid.
type IntOrString struct {
	Set   bool
	IsInt bool
	Int   int
	Str   string
}

// IntVal constructs an IntOrString holding an integer value.
func IntVal(n int) IntOrString {
	return IntOrString{Set: true, IsInt: true, Int: n}
}

// StringVal constructs an IntOrString holding a string value.
func StringVal(s string) IntOrString {
	return IntOrString{Set: true, IsInt: false, Str: s}
}

// IsZero reports whether v is unset. Used by encoding/json omitzero.
func (v IntOrString) IsZero() bool { return !v.Set }

// String formats v as an integer or string representation ("" when unset).
func (v IntOrString) String() string {
	if !v.Set {
		return ""
	}
	if v.IsInt {
		return strconv.Itoa(v.Int)
	}
	return v.Str
}

// UnmarshalTOML decodes a TOML integer, integral float, or string into v.
func (v *IntOrString) UnmarshalTOML(data any) error {
	v.Set = true
	switch t := data.(type) {
	case int64:
		v.IsInt, v.Int, v.Str = true, int(t), ""
	case int:
		v.IsInt, v.Int, v.Str = true, t, ""
	case float64:
		if math.IsNaN(t) || math.IsInf(t, 0) || math.Trunc(t) != t {
			return fmt.Errorf("unsupported float value %v (want integer or string)", t)
		}
		v.IsInt, v.Int, v.Str = true, int(t), ""
	case string:
		v.IsInt, v.Int, v.Str = false, 0, t
	default:
		return fmt.Errorf("unsupported type %T (want int or string)", data)
	}
	return nil
}

// MarshalTOML encodes v as a bare TOML integer or basic string.
func (v IntOrString) MarshalTOML() ([]byte, error) {
	if !v.Set {
		return []byte(`""`), nil
	}
	if v.IsInt {
		return []byte(strconv.Itoa(v.Int)), nil
	}
	return []byte(tomlBasicString(v.Str)), nil
}

// MarshalJSON encodes v as null (when unset), a JSON number, or a JSON string.
func (v IntOrString) MarshalJSON() ([]byte, error) {
	if !v.Set {
		return []byte("null"), nil
	}
	if v.IsInt {
		return json.Marshal(v.Int)
	}
	return json.Marshal(v.Str)
}

// UnmarshalJSON decodes null, a JSON string, or a JSON integral number into v.
func (v *IntOrString) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		*v = IntOrString{}
		return nil
	}
	if trimmed[0] == '"' {
		var s string
		if err := json.Unmarshal(trimmed, &s); err != nil {
			return err
		}
		*v = IntOrString{Set: true, IsInt: false, Str: s}
		return nil
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	var num json.Number
	if err := dec.Decode(&num); err != nil {
		return fmt.Errorf("unsupported JSON value %s (want integer or string)", string(trimmed))
	}
	if dec.More() {
		return fmt.Errorf("unexpected trailing data in IntOrString")
	}
	if i, err := num.Int64(); err == nil {
		if i > math.MaxInt || i < math.MinInt {
			return fmt.Errorf("integer value %s out of range", num.String())
		}
		*v = IntOrString{Set: true, IsInt: true, Int: int(i)}
		return nil
	}
	f, err := num.Float64()
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) || math.Trunc(f) != f {
		return fmt.Errorf("unsupported JSON number %s (want integer or string)", num.String())
	}
	if f > float64(math.MaxInt) || f < float64(math.MinInt) {
		return fmt.Errorf("integer value %s out of range", num.String())
	}
	*v = IntOrString{Set: true, IsInt: true, Int: int(f)}
	return nil
}

// ResolveContextWindow decodes an integer or K/M-suffixed positive token count
// (0 when unset or empty). Percentages are rejected because a context window is
// an absolute capacity.
func (v IntOrString) ResolveContextWindow() (int, error) {
	if !v.Set {
		return 0, nil
	}
	if v.IsInt {
		if v.Int <= 0 {
			return 0, fmt.Errorf("context_window: must be positive (%d)", v.Int)
		}
		if int64(v.Int) > math.MaxInt32 {
			return 0, fmt.Errorf("context_window: value out of range (%d)", v.Int)
		}
		return v.Int, nil
	}
	return ParseContextWindow(v.Str)
}

// ParseThinkingLevel validates a configured reasoning-effort level
// (off|minimal|low|medium|high|xhigh|max). Empty/whitespace input returns
// ("", nil) so callers can treat an absent field as "use default".
func ParseThinkingLevel(s string) (string, error) {
	v := strings.TrimSpace(s)
	if v == "" {
		return "", nil
	}
	switch v {
	case "off", "minimal", "low", "medium", "high", "xhigh", "max":
		return v, nil
	default:
		return "", fmt.Errorf("thinking_level: invalid level %q (want off|minimal|low|medium|high|xhigh|max)", v)
	}
}

// ParseContextWindow parses an integer ("200000") or K/M-suffixed ("200K",
// "1M", case-insensitive, fractions like "1.5M" allowed) context-window size.
// An empty string returns (0, nil). Percentages ("50%") are rejected because a
// context window defines the model's total capacity rather than a fraction.
func ParseContextWindow(s string) (int, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, nil
	}
	if strings.HasSuffix(s, "%") {
		return 0, fmt.Errorf("context_window: percentage %q is not supported; use an integer or K/M suffix", s)
	}
	return parseTokenCount("context_window", s)
}

// parseTokenCount parses a positive integer or K/M-suffixed token count
// (e.g. "200000", "200K", "1.5M", case-insensitive). Rejects NaN, Inf,
// non-positive values, fractional counts without a K/M suffix, and values
// exceeding math.MaxInt32.
func parseTokenCount(field, s string) (int, error) {
	mult := 1.0
	body := s
	switch s[len(s)-1] {
	case 'k', 'K':
		mult, body = 1_000, s[:len(s)-1]
	case 'm', 'M':
		mult, body = 1_000_000, s[:len(s)-1]
	}
	n, err := strconv.ParseFloat(strings.TrimSpace(body), 64)
	if err != nil || math.IsNaN(n) || math.IsInf(n, 0) {
		return 0, fmt.Errorf("%s: invalid token count %q", field, s)
	}
	if n <= 0 {
		return 0, fmt.Errorf("%s: must be positive %q", field, s)
	}
	if mult == 1.0 && math.Trunc(n) != n {
		return 0, fmt.Errorf("%s: fractional token count without K/M suffix %q", field, s)
	}
	scaled := n * mult
	if math.IsNaN(scaled) || math.IsInf(scaled, 0) || scaled > float64(math.MaxInt32) {
		return 0, fmt.Errorf("%s: value out of range %q", field, s)
	}
	tokens := int(scaled + 0.5)
	if tokens <= 0 {
		return 0, fmt.Errorf("%s: must be positive %q", field, s)
	}
	return tokens, nil
}

// ParseThresholdFraction parses a percentage string like "80%" into a fraction
// in (0,1]. Values outside that range (<=0, >100%) or lacking a % suffix are
// rejected with ok=false so callers fall back to a default.
func ParseThresholdFraction(s string) (float64, bool) {
	s = strings.TrimSpace(s)
	if !strings.HasSuffix(s, "%") {
		return 0, false
	}
	n, err := strconv.ParseFloat(strings.TrimSpace(strings.TrimSuffix(s, "%")), 64)
	if err != nil || math.IsNaN(n) || math.IsInf(n, 0) {
		return 0, false
	}
	f := n / 100
	if f <= 0 || f > 1 {
		return 0, false
	}
	return f, true
}

// GenericBaseURLEnvVar derives the generic base-url override env var name for a
// provider: uppercased with hyphens rewritten to underscores, suffixed with
// _BASE_URL (e.g. "zai-coding-cn" -> "ZAI_CODING_CN_BASE_URL").
func GenericBaseURLEnvVar(providerName string) string {
	return provider.GenericBaseURLEnvVar(providerName)
}

// MemorySettings is the [memory] TOML table. Pointer fields distinguish an
// absent key (nil -> default) from an explicit false/0.
type MemorySettings struct {
	Enabled           *bool    `toml:"enabled,omitempty" json:"enabled,omitempty"`
	ReconcileOnSearch *bool    `toml:"reconcile_on_search,omitempty" json:"reconcileOnSearch,omitempty"`
	SearchScoreFloor  *float64 `toml:"search_score_floor,omitempty" json:"searchScoreFloor,omitempty"`
	CCIndex           bool     `toml:"cc_index,omitempty" json:"ccIndex,omitempty"`
}

// ResolvedMemory is MemorySettings with defaults applied and SearchScoreFloor
// clamped to [0,1].
type ResolvedMemory struct {
	Enabled           bool
	ReconcileOnSearch bool
	SearchScoreFloor  float64
	CCIndex           bool
}

// Resolve applies [memory] defaults and clamps SearchScoreFloor to [0,1].
func (m MemorySettings) Resolve() ResolvedMemory {
	r := ResolvedMemory{
		Enabled:           DefaultMemoryEnabled,
		ReconcileOnSearch: DefaultMemoryReconcileOnSearch,
		SearchScoreFloor:  DefaultMemorySearchScoreFloor,
		CCIndex:           m.CCIndex,
	}
	if m.Enabled != nil {
		r.Enabled = *m.Enabled
	}
	if m.ReconcileOnSearch != nil {
		r.ReconcileOnSearch = *m.ReconcileOnSearch
	}
	if m.SearchScoreFloor != nil {
		f := *m.SearchScoreFloor
		switch {
		case math.IsNaN(f) || math.IsInf(f, 0):
			f = DefaultMemorySearchScoreFloor
		case f < 0:
			f = 0
		case f > 1:
			f = 1
		}
		r.SearchScoreFloor = f
	}
	return r
}

// CheckpointSettings is the [checkpoint] TOML table.
type CheckpointSettings struct {
	Thresholds []string       `toml:"thresholds,omitempty" json:"thresholds,omitempty"`
	Reserved   IntOrString    `toml:"reserved,omitempty" json:"reserved,omitzero"`
	PushCaps   map[string]int `toml:"push_caps,omitempty" json:"pushCaps,omitempty"`
}

// ResolveThresholds parses configured threshold percentage strings into
// fractions in (0,1], skipping invalid entries and falling back to defaults
// when empty or all invalid.
func (c CheckpointSettings) ResolveThresholds() []float64 {
	src := c.Thresholds
	if len(src) == 0 {
		src = DefaultCheckpointThresholds()
	}
	out := parseThresholds(src)
	if len(out) == 0 {
		out = parseThresholds(DefaultCheckpointThresholds())
	}
	return out
}

func parseThresholds(ss []string) []float64 {
	var out []float64
	for _, s := range ss {
		if f, ok := ParseThresholdFraction(s); ok {
			out = append(out, f)
		}
	}
	return out
}

// CompactionSettings is the [compaction] TOML table.
type CompactionSettings struct {
	MaxContext IntOrString `toml:"max_context,omitempty" json:"maxContext,omitzero"`
}

// ResolveMaxContext parses MaxContext as a positive token count, K/M suffix, or
// percentage in (0%,100%]. An unset or empty value returns a zero MaxContext.
func (c CompactionSettings) ResolveMaxContext() (MaxContext, error) {
	return ResolveTokenBudget("max_context", c.MaxContext)
}

// MaxContext is a parsed token budget: either an absolute token count or a
// fraction of the provider window. The zero value is unset and Resolve returns 0.
type MaxContext struct {
	set      bool
	fraction float64 // >0 for a "N%" form
	tokens   int     // absolute token count when fraction == 0
}

// IsSet reports whether the budget was configured.
func (m MaxContext) IsSet() bool { return m.set }

// Resolve returns the token budget for the given provider window (unclamped).
func (m MaxContext) Resolve(window int) int {
	if !m.set {
		return 0
	}
	if m.fraction > 0 {
		return int(float64(window)*m.fraction + 0.5)
	}
	return m.tokens
}

// ResolveTokenBudget decodes an IntOrString representing a positive token
// budget (plain integer, K/M-suffixed string, or percentage in (0%,100%]).
// An unset or empty value yields a zero MaxContext with nil error.
func ResolveTokenBudget(field string, v IntOrString) (MaxContext, error) {
	if !v.Set {
		return MaxContext{}, nil
	}
	if v.IsInt {
		if v.Int <= 0 {
			return MaxContext{}, fmt.Errorf("%s: must be positive (%d)", field, v.Int)
		}
		if int64(v.Int) > math.MaxInt32 {
			return MaxContext{}, fmt.Errorf("%s: value out of range (%d)", field, v.Int)
		}
		return MaxContext{set: true, tokens: v.Int}, nil
	}
	return parseTokenBudgetString(field, v.Str)
}

// ParseMaxContext parses an accepted max_context string form: plain token count,
// K/M-suffixed count, or percentage of the provider window ("50%").
func ParseMaxContext(s string) (MaxContext, error) {
	return parseTokenBudgetString("max_context", s)
}

func parseTokenBudgetString(field, s string) (MaxContext, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return MaxContext{}, nil
	}
	if strings.HasSuffix(s, "%") {
		n, err := strconv.ParseFloat(strings.TrimSpace(strings.TrimSuffix(s, "%")), 64)
		if err != nil || math.IsNaN(n) || math.IsInf(n, 0) {
			return MaxContext{}, fmt.Errorf("%s: invalid percent %q", field, s)
		}
		f := n / 100
		if f <= 0 || f > 1 {
			return MaxContext{}, fmt.Errorf("%s: percent out of range %q (want (0%%,100%%])", field, s)
		}
		return MaxContext{set: true, fraction: f}, nil
	}
	tokens, err := parseTokenCount(field, s)
	if err != nil {
		return MaxContext{}, err
	}
	return MaxContext{set: true, tokens: tokens}, nil
}

// DreamSettings is the [dream] TOML table for /dream memory consolidation.
type DreamSettings struct {
	Enabled        *bool  `toml:"enabled,omitempty" json:"enabled,omitempty"`
	IntervalDays   int    `toml:"interval_days,omitempty" json:"intervalDays,omitempty"`
	RecentSessions int    `toml:"recent_sessions,omitempty" json:"recentSessions,omitempty"`
	Model          string `toml:"model,omitempty" json:"model,omitempty"`
}

// DefaultRecapIdleSeconds is how long the model must stay idle after a finished
// turn before an automatic recap is requested, unless [recap] idle_seconds
// overrides it.
const DefaultRecapIdleSeconds = 60

// RecapSettings controls optional automatic TUI recaps. Manual /recap remains
// available regardless of this setting. Enabled is a pointer so an absent key
// (nil) stays distinct from an explicit false: nil is treated as true, only
// enabled = false turns auto-recap off. IdleSeconds debounces the trigger:
// automatic recaps only run once a finished turn has sat idle that long, so
// typing the next prompt right away does not spend a provider request.
type RecapSettings struct {
	Enabled     *bool `toml:"enabled,omitempty" json:"enabled,omitempty"`
	IdleSeconds *int  `toml:"idle_seconds,omitempty" json:"idleSeconds,omitempty"`
}

// IsEnabled reports the default-on automatic recap setting.
func (r RecapSettings) IsEnabled() bool {
	return r.Enabled == nil || *r.Enabled
}

// IdleDelay returns how long the model must stay idle after a finished turn
// before an automatic recap is requested. An absent or non-positive
// idle_seconds falls back to DefaultRecapIdleSeconds.
func (r RecapSettings) IdleDelay() time.Duration {
	secs := DefaultRecapIdleSeconds
	if r.IdleSeconds != nil && *r.IdleSeconds > 0 {
		secs = *r.IdleSeconds
	}
	return time.Duration(secs) * time.Second
}

// ResolvedMemorySettings bundles the resolved [memory]/[checkpoint]/[compaction]
// settings with defaults applied and string forms pre-parsed.
type ResolvedMemorySettings struct {
	Memory               ResolvedMemory
	CheckpointThresholds []float64
	CheckpointReserved   IntOrString
	CheckpointPushCaps   map[string]int
	MaxContext           MaxContext
}

// SamplingParams holds per-thinking-level generation overrides.
type SamplingParams struct {
	Temperature *float64 `toml:"temperature,omitempty" json:"temperature,omitempty"`
	TopP        *float64 `toml:"top_p,omitempty" json:"topP,omitempty"`
}

// CompactionBudget overrides compaction trigger/reserve settings for one model.
type CompactionBudget struct {
	MaxContext IntOrString `toml:"max_context,omitempty" json:"maxContext,omitzero"`
	Reserved   IntOrString `toml:"reserved,omitempty" json:"reserved,omitzero"`
}

// ImageInputLimits bounds image payload size/dimensions sent to one model.
type ImageInputLimits struct {
	MaxWidthPx  int `toml:"max_width_px,omitempty" json:"maxWidthPx,omitempty"`
	MaxHeightPx int `toml:"max_height_px,omitempty" json:"maxHeightPx,omitempty"`
	MaxBytes    int `toml:"max_bytes,omitempty" json:"maxBytes,omitempty"`
}

// ModelEntry is one selectable model in the catalog or config.toml [[models]].
type ModelEntry struct {
	Connection      string `toml:"connection,omitempty" json:"connection,omitempty"`
	WireID          string `toml:"-" json:"-"`
	MaxOutputTokens int    `toml:"max_output_tokens,omitempty" json:"maxOutputTokens,omitempty"`
	ServiceTier     string `toml:"service_tier,omitempty" json:"serviceTier,omitempty"`

	ID string `toml:"id" json:"id"`
	// InputPricePerMillion / OutputPricePerMillion are optional estimated USD
	// prices per 1M tokens used for budget estimation (e.g. swarm max_cost_usd)
	// when the provider does not report EstimatedCostUSD. 0 means use default.
	InputPricePerMillion  float64     `toml:"input_price_per_million,omitempty" json:"inputPricePerMillion,omitempty"`
	OutputPricePerMillion float64     `toml:"output_price_per_million,omitempty" json:"outputPricePerMillion,omitempty"`
	Label                 string      `toml:"label,omitempty" json:"label,omitempty"`
	Badge                 string      `toml:"badge,omitempty" json:"badge,omitempty"`
	Tags                  []string    `toml:"tags,omitempty" json:"tags,omitempty"`
	Rank                  int         `toml:"rank,omitempty" json:"rank,omitempty"`
	Provider              string      `toml:"provider,omitempty" json:"provider,omitempty"`
	BaseURL               string      `toml:"base_url,omitempty" json:"baseUrl,omitempty"`
	Protocol              string      `toml:"protocol,omitempty" json:"protocol,omitempty"`
	Credential            string      `toml:"credential,omitempty" json:"credential,omitempty"`
	ThinkingLevel         string      `toml:"thinking_level,omitempty" json:"thinkingLevel,omitempty"`
	ContextWindow         IntOrString `toml:"context_window,omitempty" json:"contextWindow,omitzero"`

	SamplingParamsByThinkingLevel map[string]SamplingParams `toml:"sampling_params_by_thinking_level,omitempty" json:"samplingParamsByThinkingLevel,omitempty"`
	Compaction                    *CompactionBudget         `toml:"compaction,omitempty" json:"compaction,omitempty"`
	ImageLimits                   *ImageInputLimits         `toml:"image_limits,omitempty" json:"imageLimits,omitempty"`
}

// DisplayLabel returns Label (trimmed) when set, falling back to ID.
func (m ModelEntry) DisplayLabel() string {
	if lbl := strings.TrimSpace(m.Label); lbl != "" {
		return lbl
	}
	return m.ID
}

// ResolveSamplingParams looks up sampling overrides for the given thinking
// level (case-insensitive, trimmed).
func (m ModelEntry) ResolveSamplingParams(thinkingLevel string) (SamplingParams, bool) {
	if len(m.SamplingParamsByThinkingLevel) == 0 {
		return SamplingParams{}, false
	}
	target := strings.ToLower(strings.TrimSpace(thinkingLevel))
	if target == "" {
		return SamplingParams{}, false
	}
	if p, ok := m.SamplingParamsByThinkingLevel[target]; ok {
		return p, true
	}
	for k, p := range m.SamplingParamsByThinkingLevel {
		if strings.ToLower(strings.TrimSpace(k)) == target {
			return p, true
		}
	}
	return SamplingParams{}, false
}

// Config is the public representation of config.toml. All TOML tags match
// existing snake_case keys for 100% CLI compatibility. APIKey is excluded from
// JSON serialization.
type Config struct {
	Connections   map[string]Connection `toml:"connections,omitempty" json:"connections,omitempty"`
	Connection    string                `toml:"connection,omitempty" json:"connection,omitempty"`
	Model         string                `toml:"model,omitempty" json:"model,omitempty"`
	BaseURL       string                `toml:"base_url,omitempty" json:"baseUrl,omitempty"`
	APIKey        string                `toml:"api_key,omitempty" json:"-"`
	Credential    string                `toml:"credential,omitempty" json:"credential,omitempty"`
	Protocol      string                `toml:"protocol,omitempty" json:"protocol,omitempty"`
	Provider      string                `toml:"provider,omitempty" json:"provider,omitempty"`
	ThinkingLevel string                `toml:"thinking_level,omitempty" json:"thinkingLevel,omitempty"`
	OutputFormat  string                `toml:"output_format,omitempty" json:"outputFormat,omitempty"`
	Theme         string                `toml:"theme,omitempty" json:"theme,omitempty"`
	ShowThinking  *bool                 `toml:"show_thinking,omitempty" json:"showThinking,omitempty"`
	ShowToolCalls *bool                 `toml:"show_tool_calls,omitempty" json:"showToolCalls,omitempty"`
	PredictPrompt *bool                 `toml:"predict_prompt,omitempty" json:"predictPrompt,omitempty"`
	// PredictPromptHistory controls whether next-prompt prediction also samples
	// user/feedback memories and same-project recent user prompts for tone.
	// Defaults to true when predict_prompt is enabled and this key is omitted.
	PredictPromptHistory *bool `toml:"predict_prompt_history,omitempty" json:"predictPromptHistory,omitempty"`
	// InlineScroll switches TUI to optional primary-screen inline scrollback
	// mode (default false keeps the existing full-screen AltScreen mode).
	InlineScroll  bool        `toml:"inline_scroll,omitempty" json:"inlineScroll,omitempty"`
	ContextWindow IntOrString `toml:"context_window,omitempty" json:"contextWindow,omitzero"`
	NoTools       bool        `toml:"no_tools,omitempty" json:"noTools,omitempty"`
	NoSkills      bool        `toml:"no_skills,omitempty" json:"noSkills,omitempty"`
	Approve       bool        `toml:"approve,omitempty" json:"approve,omitempty"`
	SystemPrompt  string      `toml:"system_prompt,omitempty" json:"systemPrompt,omitempty"`
	// ToolProfile selects a named tool preset (full|coding|minimal|bash-only).
	// Empty means full (no restriction). AllowedTools overrides the preset allow
	// list; DisallowedTools always applies on top (fail-closed).
	ToolProfile     string       `toml:"tool_profile,omitempty" json:"toolProfile,omitempty"`
	AllowedTools    []string     `toml:"allowed_tools,omitempty" json:"allowedTools,omitempty"`
	DisallowedTools []string     `toml:"disallowed_tools,omitempty" json:"disallowedTools,omitempty"`
	Prompts         []string     `toml:"prompts,omitempty" json:"prompts,omitempty"`
	DisabledPlugins []string     `toml:"disabled_plugins,omitempty" json:"disabledPlugins,omitempty"`
	Models          []ModelEntry `toml:"models,omitempty" json:"models,omitempty"`

	Memory     MemorySettings     `toml:"memory,omitempty" json:"memory,omitempty"`
	Checkpoint CheckpointSettings `toml:"checkpoint,omitempty" json:"checkpoint,omitempty"`
	Compaction CompactionSettings `toml:"compaction,omitempty" json:"compaction,omitempty"`
	Dream      DreamSettings      `toml:"dream,omitempty" json:"dream,omitempty"`
	Recap      RecapSettings      `toml:"recap,omitempty" json:"recap,omitempty"`
	StatusLine StatusLineConfig   `toml:"status_line,omitempty" json:"statusLine,omitempty"`
	Hooks      hooks.HookSet      `toml:"hooks,omitempty" json:"hooks,omitempty"`
	Swarm      SwarmSettings      `toml:"swarm,omitempty" json:"swarm,omitempty"`
	Workspace  WorkspaceConfig    `toml:"workspace,omitempty" json:"workspace,omitempty"`
	Semantic   SemanticConfig     `toml:"semantic,omitempty" json:"semantic,omitempty"`
	Review     ReviewConfig       `toml:"review,omitempty" json:"review,omitempty"`
	Plan       PlanSettings       `toml:"plan,omitempty" json:"plan,omitempty"`
}

// PlanSettings is the [plan] TOML table for dual-phase Plan/Exec model and
// reasoning-effort overrides.
type PlanSettings struct {
	Model             string `toml:"model,omitempty" json:"model,omitempty"`
	ThinkingLevel     string `toml:"thinking_level,omitempty" json:"thinkingLevel,omitempty"`
	ExecModel         string `toml:"exec_model,omitempty" json:"execModel,omitempty"`
	ExecThinkingLevel string `toml:"exec_thinking_level,omitempty" json:"execThinkingLevel,omitempty"`
}

// ReviewConfig is the [review] TOML table for automatic delivery verification
// of changed Go packages at run end. Disabled by default; level defaults to
// "standard" when omitted.
type ReviewConfig struct {
	Enabled *bool  `toml:"enabled,omitempty" json:"enabled,omitempty"`
	Level   string `toml:"level,omitempty" json:"level,omitempty"`
}

// IsEnabled reports whether automatic delivery verification is enabled.
func (r ReviewConfig) IsEnabled() bool { return r.Enabled != nil && *r.Enabled }

// EffectiveLevel returns minimal|standard|thorough (default standard).
func (r ReviewConfig) EffectiveLevel() string {
	l := strings.ToLower(strings.TrimSpace(r.Level))
	if l == "" {
		return "standard"
	}
	return l
}

// SemanticConfig is the [semantic] TOML table. Disabled (nil/false) by default;
// enabling registers repo_map, symbol_inspect, blast_radius and semantic_edit
// and may lazily start a single gopls process for edit diagnostics.
type SemanticConfig struct {
	Enabled *bool `toml:"enabled,omitempty" json:"enabled,omitempty"`
}

// IsEnabled reports whether semantic tools are enabled.
func (s SemanticConfig) IsEnabled() bool { return s.Enabled != nil && *s.Enabled }

// WorkspaceConfig is the [workspace] TOML table selecting candidate isolation
// ("direct" default, or "worktree").
type WorkspaceConfig struct {
	Mode string `toml:"mode,omitempty" json:"mode,omitempty"`
}

// SwarmSettings is the [swarm] TOML table. Models maps worker/task alias names
// to model specs (model id, connection:model and optional @effort suffix).
type SwarmSettings struct {
	MaxWorkers   int               `toml:"max_workers,omitempty" json:"maxWorkers,omitempty"`
	DefaultModel string            `toml:"default_model,omitempty" json:"defaultModel,omitempty"`
	Models       map[string]string `toml:"models,omitempty" json:"models,omitempty"`
	// MaxTokens bounds aggregate worker input+output tokens per swarm manager
	// session (0 = unlimited). MaxCostUSD bounds aggregate estimated USD cost.
	MaxTokens  int64   `toml:"max_tokens,omitempty" json:"maxTokens,omitempty"`
	MaxCostUSD float64 `toml:"max_cost_usd,omitempty" json:"maxCostUsd,omitempty"`
}

// Status line defaults and bounds.
const (
	DefaultStatusLineRefreshMs = 2000
	DefaultStatusLineTimeoutMs = 5000
)

// StatusLineConfig is the [status_line] TOML table. When type is empty or
// "command" and command is non-empty, the TUI runs command through the shell
// with a Claude Code-style JSON payload on stdin and renders stdout as the
// bottom status line. MirrorTranscript opts into writing a Claude Code-format
// session transcript mirror for tools such as claude-powerline; it is off by default.
type StatusLineConfig struct {
	Type             string `toml:"type,omitempty" json:"type,omitempty"`
	Command          string `toml:"command,omitempty" json:"command,omitempty"`
	RefreshMs        int    `toml:"refresh_ms,omitempty" json:"refreshMs,omitempty"`
	TimeoutMs        int    `toml:"timeout_ms,omitempty" json:"timeoutMs,omitempty"`
	MirrorTranscript bool   `toml:"mirror_transcript,omitempty" json:"mirrorTranscript,omitempty"`
}

// Enabled reports whether an external status line command should run.
func (c StatusLineConfig) Enabled() bool {
	t := strings.ToLower(strings.TrimSpace(c.Type))
	return (t == "" || t == "command") && strings.TrimSpace(c.Command) != ""
}

// EffectiveCommand returns the trimmed command to run, or "" when disabled.
func (c StatusLineConfig) EffectiveCommand() string {
	if !c.Enabled() {
		return ""
	}
	return strings.TrimSpace(c.Command)
}

// RefreshInterval returns the status command refresh interval (default 2s,
// clamped to at least 250ms).
func (c StatusLineConfig) RefreshInterval() time.Duration {
	if c.RefreshMs <= 0 {
		return DefaultStatusLineRefreshMs * time.Millisecond
	}
	d := time.Duration(c.RefreshMs) * time.Millisecond
	if d < 250*time.Millisecond {
		return 250 * time.Millisecond
	}
	return d
}

// Timeout returns the per-invocation command timeout (default 5s, clamped to
// 100ms..60s).
func (c StatusLineConfig) Timeout() time.Duration {
	if c.TimeoutMs <= 0 {
		return DefaultStatusLineTimeoutMs * time.Millisecond
	}
	d := time.Duration(c.TimeoutMs) * time.Millisecond
	if d < 100*time.Millisecond {
		return 100 * time.Millisecond
	}
	if d > 60*time.Second {
		return 60 * time.Second
	}
	return d
}

// IsPredictPrompt reports whether next-prompt prediction is enabled (default off).
func (c Config) IsPredictPrompt() bool {
	return c.PredictPrompt != nil && *c.PredictPrompt
}

// IsPredictPromptHistory reports whether prediction reads historical style
// sources (default true; only applies when predict_prompt is enabled).
func (c Config) IsPredictPromptHistory() bool {
	return c.PredictPromptHistory == nil || *c.PredictPromptHistory
}

// IsShowThinking reports whether reasoning blocks should be displayed. The
// setting defaults to true when omitted.
func (c Config) IsShowThinking() bool {
	return c.ShowThinking == nil || *c.ShowThinking
}

// IsShowToolCalls reports whether tool-call cards should be displayed. The
// setting defaults to true when omitted.
func (c Config) IsShowToolCalls() bool {
	return c.ShowToolCalls == nil || *c.ShowToolCalls
}

// DefaultModelID returns the startup default model id implied by the config:
// the explicit top-level `model` value when set, otherwise the first [[models]]
// entry with a non-empty ID. Returns "" when neither is set.
func (c Config) DefaultModelID() string {
	if m := strings.TrimSpace(c.Model); m != "" {
		return m
	}
	for _, entry := range c.Models {
		if id := strings.TrimSpace(entry.ID); id != "" {
			return id
		}
	}
	return ""
}

// ResolveMemorySettings resolves the [memory]/[checkpoint]/[compaction] tables
// into ResolvedMemorySettings with defaults applied. It never fails: an
// unparseable compaction.max_context is dropped to unset.
func (c Config) ResolveMemorySettings() ResolvedMemorySettings {
	mc, _ := c.Compaction.ResolveMaxContext()
	return ResolvedMemorySettings{
		Memory:               c.Memory.Resolve(),
		CheckpointThresholds: c.Checkpoint.ResolveThresholds(),
		CheckpointReserved:   c.Checkpoint.Reserved,
		CheckpointPushCaps:   c.Checkpoint.PushCaps,
		MaxContext:           mc,
	}
}

// DiagnosticSeverity classifies a config validation finding.
type DiagnosticSeverity string

const (
	// SeverityWarning marks a non-fatal configuration issue.
	SeverityWarning DiagnosticSeverity = "warning"
	// SeverityError marks a fatal configuration issue that rejects writes.
	SeverityError DiagnosticSeverity = "error"
)

// Diagnostic reports a non-fatal or fatal config issue without silently
// dropping user intent.
type Diagnostic struct {
	Severity DiagnosticSeverity `json:"severity"`
	Field    string             `json:"field,omitempty"`
	Message  string             `json:"message"`
}

// LoadResult holds the decoded config, TOML/validation diagnostics, and
// resolved file path.
type LoadResult struct {
	Config      Config       `json:"config"`
	Diagnostics []Diagnostic `json:"diagnostics,omitempty"`
	Path        string       `json:"path,omitempty"`
}

var validModelBadges = map[string]bool{
	"preset": true,
	"local":  true,
	"draft":  true,
	"custom": true,
}

// Validate checks cfg for fatal errors and non-fatal warnings. It produces
// deterministic output independent of map iteration order.
func Validate(cfg Config) []Diagnostic {
	var diags []Diagnostic
	addErr := func(field, msg string) {
		diags = append(diags, Diagnostic{Severity: SeverityError, Field: field, Message: msg})
	}
	addWarn := func(field, msg string) {
		diags = append(diags, Diagnostic{Severity: SeverityWarning, Field: field, Message: msg})
	}

	if prefix, _, ok := strings.Cut(cfg.Model, ":"); ok && cfg.Connection != "" && cfg.Connection != prefix {
		if _, named := cfg.Connections[prefix]; named {
			addErr("connection", "conflicting connection selectors")
		}
	}
	if _, err := cfg.ConnectionModels(""); err != nil {
		addErr("connections", err.Error())
	}
	// Top-level enums & values.
	if _, err := ParseThinkingLevel(cfg.ThinkingLevel); err != nil {
		addErr("thinking_level", err.Error())
	}
	if p := strings.TrimSpace(cfg.Protocol); p != "" {
		if _, err := provider.NormalizeProtocol(p); err != nil {
			addErr("protocol", err.Error())
		}
	}
	if f := strings.TrimSpace(cfg.OutputFormat); f != "" && f != "text" && f != "stream-json" {
		addErr("output_format", fmt.Sprintf("output_format: invalid value %q (want text|stream-json)", f))
	}
	if tp := strings.ToLower(strings.TrimSpace(cfg.ToolProfile)); tp != "" {
		switch tp {
		case "full", "coding", "minimal", "four-tools", "bash-only", "bash":
		default:
			addErr("tool_profile", fmt.Sprintf("invalid tool_profile %q (want full|coding|minimal|bash-only)", cfg.ToolProfile))
		}
	}
	if _, err := cfg.ContextWindow.ResolveContextWindow(); err != nil {
		addErr("context_window", err.Error())
	}
	if f := cfg.Memory.SearchScoreFloor; f != nil && (math.IsNaN(*f) || math.IsInf(*f, 0)) {
		addErr("memory.search_score_floor", "memory.search_score_floor must be finite")
	}
	if cfg.Checkpoint.Reserved.Set {
		if _, err := ResolveTokenBudget("checkpoint.reserved", cfg.Checkpoint.Reserved); err != nil {
			addErr("checkpoint.reserved", err.Error())
		}
	}
	if cfg.Compaction.MaxContext.Set {
		if _, err := ResolveTokenBudget("compaction.max_context", cfg.Compaction.MaxContext); err != nil {
			addErr("compaction.max_context", err.Error())
		}
	}
	if cfg.Swarm.MaxWorkers < 0 {
		addErr("swarm.max_workers", "swarm.max_workers cannot be negative")
	}
	if cfg.Swarm.MaxTokens < 0 {
		addErr("swarm.max_tokens", "swarm.max_tokens cannot be negative")
	}
	if cfg.Swarm.MaxCostUSD < 0 || math.IsNaN(cfg.Swarm.MaxCostUSD) || math.IsInf(cfg.Swarm.MaxCostUSD, 0) {
		addErr("swarm.max_cost_usd", "swarm.max_cost_usd must be a finite non-negative number")
	}
	if wm := strings.ToLower(strings.TrimSpace(cfg.Workspace.Mode)); wm != "" && wm != "direct" && wm != "worktree" {
		addErr("workspace.mode", fmt.Sprintf("invalid workspace.mode %q (want direct|worktree)", cfg.Workspace.Mode))
	}
	if rl := cfg.Review.EffectiveLevel(); rl != "minimal" && rl != "standard" && rl != "thorough" {
		addErr("review.level", fmt.Sprintf("invalid review.level %q (want minimal|standard|thorough)", cfg.Review.Level))
	}
	if _, err := ParseThinkingLevel(cfg.Plan.ThinkingLevel); err != nil {
		addErr("plan.thinking_level", err.Error())
	}
	if _, err := ParseThinkingLevel(cfg.Plan.ExecThinkingLevel); err != nil {
		addErr("plan.exec_thinking_level", err.Error())
	}
	for _, ev := range slices.Sorted(maps.Keys(cfg.Hooks)) {
		for _, m := range cfg.Hooks[ev] {
			for _, h := range m.Hooks {
				if err := h.Validate(); err != nil {
					addErr("hooks."+ev, err.Error())
				}
			}
		}
	}

	// Plaintext api_key warning.
	if strings.TrimSpace(cfg.APIKey) != "" {
		addWarn("api_key", "plaintext api_key in config.toml; prefer credential reference in .credentials.yaml or environment variable")
	}

	// allowed_tools / disallowed_tools case-insensitive intersection.
	if len(cfg.AllowedTools) > 0 && len(cfg.DisallowedTools) > 0 {
		allowed := make(map[string]string, len(cfg.AllowedTools))
		for _, t := range cfg.AllowedTools {
			k := strings.ToLower(strings.TrimSpace(t))
			if k != "" {
				allowed[k] = strings.TrimSpace(t)
			}
		}
		var overlaps []string
		seenOverlap := make(map[string]bool)
		for _, t := range cfg.DisallowedTools {
			k := strings.ToLower(strings.TrimSpace(t))
			if k != "" && allowed[k] != "" && !seenOverlap[k] {
				seenOverlap[k] = true
				overlaps = append(overlaps, k)
			}
		}
		sort.Strings(overlaps)
		for _, name := range overlaps {
			addWarn("allowed_tools", fmt.Sprintf("tool %q appears in both allowed_tools and disallowed_tools (disallowed_tools takes precedence)", name))
		}
	}

	// Per-model validation.
	seenModels := make(map[string]int, len(cfg.Models))
	for i, m := range cfg.Models {
		prefix := fmt.Sprintf("models[%d]", i)
		id := strings.TrimSpace(m.ID)
		prov := strings.ToLower(strings.TrimSpace(m.Provider))
		if id == "" {
			addWarn(prefix+".id", "model id is empty")
		} else {
			key := m.Connection + "\x00" + prov + "\x00" + id
			if first, dup := seenModels[key]; dup {
				addWarn(prefix+".id", fmt.Sprintf("duplicate model entry (provider=%q, id=%q), already declared at models[%d]", strings.TrimSpace(m.Provider), id, first))
			} else {
				seenModels[key] = i
			}
		}
		if err := m.ValidateOutput(); err != nil {
			addErr(prefix, err.Error())
		}
		if m.InputPricePerMillion < 0 || math.IsNaN(m.InputPricePerMillion) || math.IsInf(m.InputPricePerMillion, 0) {
			addErr(prefix+".input_price_per_million", "input_price_per_million must be a finite non-negative number")
		}
		if m.OutputPricePerMillion < 0 || math.IsNaN(m.OutputPricePerMillion) || math.IsInf(m.OutputPricePerMillion, 0) {
			addErr(prefix+".output_price_per_million", "output_price_per_million must be a finite non-negative number")
		}
		if b := strings.TrimSpace(m.Badge); b != "" && !validModelBadges[strings.ToLower(b)] {
			addWarn(prefix+".badge", fmt.Sprintf("unknown badge %q (want preset|local|draft|custom)", b))
		}
		if p := strings.TrimSpace(m.Protocol); p != "" {
			if _, err := provider.NormalizeProtocol(p); err != nil {
				addErr(prefix+".protocol", err.Error())
			}
		}
		if _, err := ParseThinkingLevel(m.ThinkingLevel); err != nil {
			addErr(prefix+".thinking_level", err.Error())
		}
		if _, err := m.ContextWindow.ResolveContextWindow(); err != nil {
			addErr(prefix+".context_window", err.Error())
		}
		if len(m.SamplingParamsByThinkingLevel) > 0 {
			levels := make([]string, 0, len(m.SamplingParamsByThinkingLevel))
			for lvl := range m.SamplingParamsByThinkingLevel {
				levels = append(levels, lvl)
			}
			sort.Strings(levels)
			for _, lvl := range levels {
				sp := m.SamplingParamsByThinkingLevel[lvl]
				spField := fmt.Sprintf("%s.sampling_params_by_thinking_level.%s", prefix, lvl)
				if _, err := ParseThinkingLevel(strings.ToLower(lvl)); err != nil {
					addErr(spField, fmt.Sprintf("invalid thinking level key %q (want off|minimal|low|medium|high|xhigh|max)", lvl))
				}
				if sp.Temperature != nil {
					t := *sp.Temperature
					if math.IsNaN(t) || math.IsInf(t, 0) || t < 0 || t > 2 {
						addErr(spField+".temperature", fmt.Sprintf("temperature %v out of range [0, 2]", t))
					}
				}
				if sp.TopP != nil {
					p := *sp.TopP
					if math.IsNaN(p) || math.IsInf(p, 0) || p <= 0 || p > 1 {
						addErr(spField+".top_p", fmt.Sprintf("top_p %v out of range (0, 1]", p))
					}
				}
			}
		}
		if m.Compaction != nil {
			if m.Compaction.MaxContext.Set {
				if _, err := ResolveTokenBudget(prefix+".compaction.max_context", m.Compaction.MaxContext); err != nil {
					addErr(prefix+".compaction.max_context", err.Error())
				}
			}
			if m.Compaction.Reserved.Set {
				if _, err := ResolveTokenBudget(prefix+".compaction.reserved", m.Compaction.Reserved); err != nil {
					addErr(prefix+".compaction.reserved", err.Error())
				}
			}
		}
		if m.ImageLimits != nil {
			if m.ImageLimits.MaxWidthPx < 0 {
				addErr(prefix+".image_limits.max_width_px", fmt.Sprintf("max_width_px must be non-negative (%d)", m.ImageLimits.MaxWidthPx))
			}
			if m.ImageLimits.MaxHeightPx < 0 {
				addErr(prefix+".image_limits.max_height_px", fmt.Sprintf("max_height_px must be non-negative (%d)", m.ImageLimits.MaxHeightPx))
			}
			if m.ImageLimits.MaxBytes < 0 {
				addErr(prefix+".image_limits.max_bytes", fmt.Sprintf("max_bytes must be non-negative (%d)", m.ImageLimits.MaxBytes))
			}
		}
	}
	return diags
}

func hasErrorDiagnostic(diags []Diagnostic) (Diagnostic, bool) {
	for _, d := range diags {
		if d.Severity == SeverityError {
			return d, true
		}
	}
	return Diagnostic{}, false
}

// cloneConfig performs a deep copy of Config so callers cannot mutate Store or
// Catalog internal state.
func cloneConfig(cfg Config) Config {
	out := cfg
	if cfg.AllowedTools != nil {
		out.AllowedTools = append([]string(nil), cfg.AllowedTools...)
	}
	if cfg.DisallowedTools != nil {
		out.DisallowedTools = append([]string(nil), cfg.DisallowedTools...)
	}
	if cfg.Prompts != nil {
		out.Prompts = append([]string(nil), cfg.Prompts...)
	}
	if cfg.DisabledPlugins != nil {
		out.DisabledPlugins = append([]string(nil), cfg.DisabledPlugins...)
	}
	out.Connections = maps.Clone(cfg.Connections)
	if cfg.Models != nil {
		out.Models = make([]ModelEntry, len(cfg.Models))
		for i, m := range cfg.Models {
			out.Models[i] = cloneModelEntry(m)
		}
	}
	if cfg.Memory.Enabled != nil {
		v := *cfg.Memory.Enabled
		out.Memory.Enabled = &v
	}
	if cfg.Memory.ReconcileOnSearch != nil {
		v := *cfg.Memory.ReconcileOnSearch
		out.Memory.ReconcileOnSearch = &v
	}
	if cfg.Memory.SearchScoreFloor != nil {
		v := *cfg.Memory.SearchScoreFloor
		out.Memory.SearchScoreFloor = &v
	}
	if cfg.Checkpoint.Thresholds != nil {
		out.Checkpoint.Thresholds = append([]string(nil), cfg.Checkpoint.Thresholds...)
	}
	if cfg.Checkpoint.PushCaps != nil {
		out.Checkpoint.PushCaps = make(map[string]int, len(cfg.Checkpoint.PushCaps))
		for k, v := range cfg.Checkpoint.PushCaps {
			out.Checkpoint.PushCaps[k] = v
		}
	}
	if cfg.Dream.Enabled != nil {
		v := *cfg.Dream.Enabled
		out.Dream.Enabled = &v
	}
	if cfg.Semantic.Enabled != nil {
		v := *cfg.Semantic.Enabled
		out.Semantic.Enabled = &v
	}
	if cfg.Review.Enabled != nil {
		v := *cfg.Review.Enabled
		out.Review.Enabled = &v
	}
	if cfg.Recap.Enabled != nil {
		v := *cfg.Recap.Enabled
		out.Recap.Enabled = &v
	}
	if cfg.Recap.IdleSeconds != nil {
		v := *cfg.Recap.IdleSeconds
		out.Recap.IdleSeconds = &v
	}
	if cfg.Swarm.Models != nil {
		out.Swarm.Models = maps.Clone(cfg.Swarm.Models)
	}
	if cfg.Hooks != nil {
		out.Hooks = make(hooks.HookSet, len(cfg.Hooks))
		for ev, matchers := range cfg.Hooks {
			cp := make([]hooks.HookMatcherConfig, len(matchers))
			for i, m := range matchers {
				cp[i].Matcher = m.Matcher
				cp[i].Hooks = make([]hooks.HookConfig, len(m.Hooks))
				for j, h := range m.Hooks {
					cp[i].Hooks[j] = h
					if h.Timeout != nil {
						t := *h.Timeout
						cp[i].Hooks[j].Timeout = &t
					}
				}
			}
			out.Hooks[ev] = cp
		}
	}
	return out
}

func cloneModelEntry(m ModelEntry) ModelEntry {
	out := m
	if m.Tags != nil {
		out.Tags = append([]string(nil), m.Tags...)
	}
	if m.SamplingParamsByThinkingLevel != nil {
		out.SamplingParamsByThinkingLevel = make(map[string]SamplingParams, len(m.SamplingParamsByThinkingLevel))
		for k, sp := range m.SamplingParamsByThinkingLevel {
			cp := SamplingParams{}
			if sp.Temperature != nil {
				v := *sp.Temperature
				cp.Temperature = &v
			}
			if sp.TopP != nil {
				v := *sp.TopP
				cp.TopP = &v
			}
			out.SamplingParamsByThinkingLevel[k] = cp
		}
	}
	if m.Compaction != nil {
		cp := *m.Compaction
		out.Compaction = &cp
	}
	if m.ImageLimits != nil {
		cp := *m.ImageLimits
		out.ImageLimits = &cp
	}
	return out
}

// tomlBasicString quotes s as a TOML basic string ("...").
func tomlBasicString(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		switch r {
		case '\\':
			b.WriteString(`\\`)
		case '"':
			b.WriteString(`\"`)
		case '\b':
			b.WriteString(`\b`)
		case '\t':
			b.WriteString(`\t`)
		case '\n':
			b.WriteString(`\n`)
		case '\f':
			b.WriteString(`\f`)
		case '\r':
			b.WriteString(`\r`)
		default:
			if r < 0x20 || r == 0x7f {
				fmt.Fprintf(&b, `\u%04X`, r)
			} else {
				b.WriteRune(r)
			}
		}
	}
	b.WriteByte('"')
	return b.String()
}
