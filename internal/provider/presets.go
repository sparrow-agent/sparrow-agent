// This file defines the built-in preset catalog: a curated set of ready-to-use
// (provider, model) pairs a user can pick from without knowing each gateway's
// wire details (mirrors pi agent's preset provider/model picker). It covers the
// OpenAI-compatible gateways sparrow ships — OpenRouter and NVIDIA NIM — plus a few
// local Ollama defaults.
//
// A preset binds a model id to the provider that serves it and that provider's
// default endpoint, so selecting a preset is enough to build a working Provider.
// The naive prefix-based mapping (ollama/…) still works for arbitrary ids; the
// preset catalog is the "menu" of vetted choices surfaced to the user.
//
// Security: presets carry no secrets. Each provider resolves its API key by name
// from the environment at request time (see auth.go); keys are never embedded
// here or logged.
package provider

import "strings"

// PresetModel is one entry in the preset catalog: a model the user can select by
// id, the provider that serves it, and a short human label for the picker.
type PresetModel struct {
	// Provider is the owning provider name (e.g. "openrouter", "nvidia").
	Provider string
	// ID is the model id passed to the provider (e.g. "openai/gpt-4o").
	ID string
	// DisplayName is a friendly label shown in the picker; falls back to ID.
	DisplayName string
	// ContextWindow is the model's conservative context-token budget (0 when
	// unknown, falling back to user config or cli.DefaultContextWindow).
	ContextWindow int
}

// Label returns the display label for a preset, falling back to the id.
func (p PresetModel) Label() string {
	if p.DisplayName != "" {
		return p.DisplayName
	}
	return p.ID
}

// PresetProviders lists the providers the preset catalog draws from, with the
// environment variable each expects its API key in (referenced by name only,
// never a value). Order is the display order in the picker.
var PresetProviders = []struct {
	Name   string
	EnvVar string
}{
	{Name: "openrouter", EnvVar: "OPENROUTER_API_KEY"},
	{Name: "anthropic", EnvVar: "ANTHROPIC_API_KEY"},
	{Name: "openai", EnvVar: "OPENAI_API_KEY"},
	{Name: "google", EnvVar: "GEMINI_API_KEY"},
	{Name: "nvidia", EnvVar: "NVIDIA_API_KEY"},
	{Name: "deepseek", EnvVar: "DEEPSEEK_API_KEY"},
	{Name: "groq", EnvVar: "GROQ_API_KEY"},
	{Name: "xai", EnvVar: "XAI_API_KEY"},
	{Name: "cerebras", EnvVar: "CEREBRAS_API_KEY"},
	{Name: "mistral", EnvVar: "MISTRAL_API_KEY"},
	{Name: "moonshotai", EnvVar: "MOONSHOT_API_KEY"},
	{Name: "moonshotai-cn", EnvVar: "MOONSHOT_API_KEY"},
	{Name: "kimi-coding", EnvVar: "KIMI_API_KEY"},
	{Name: "zai", EnvVar: "ZAI_API_KEY"},
	{Name: "zai-coding-cn", EnvVar: "ZAI_CODING_CN_API_KEY"},
	{Name: "fireworks", EnvVar: "FIREWORKS_API_KEY"},
	{Name: "together", EnvVar: "TOGETHER_API_KEY"},
	{Name: "novita", EnvVar: "NOVITA_API_KEY"},
	{Name: "huggingface", EnvVar: "HF_TOKEN"},
	{Name: "minimax", EnvVar: "MINIMAX_API_KEY"},
	{Name: "minimax-cn", EnvVar: "MINIMAX_CN_API_KEY"},
	{Name: "xiaomi", EnvVar: "XIAOMI_API_KEY"},
	{Name: "qianfan", EnvVar: "QIANFAN_API_KEY"},
	{Name: "volcengine", EnvVar: "ARK_API_KEY"},
	{Name: "dashscope", EnvVar: "DASHSCOPE_API_KEY"},
	{Name: "hunyuan", EnvVar: "HUNYUAN_API_KEY"},
	{Name: "ollama", EnvVar: ""}, // local, no key
}

// PresetCatalog is the built-in curated list of selectable models, grouped by
// provider in the order PresetProviders declares. These ids are the ones a user
// can `/model <id>` into or pick from `/models`; the list is representative, not
// exhaustive — any valid id for a known provider still works.
var PresetCatalog = []PresetModel{
	// --- OpenRouter (routes to many upstreams via one OpenAI-compatible API) ---
	{Provider: "openrouter", ID: "openai/gpt-6.3-astra", DisplayName: "GPT-6.3 Astra (OpenRouter)", ContextWindow: 200_000},
	{Provider: "openrouter", ID: "openai/gpt-6.2-sol-pro", DisplayName: "GPT-6.2 Sol Pro (OpenRouter)", ContextWindow: 200_000},
	{Provider: "openrouter", ID: "anthropic/claude-fable-5.2", DisplayName: "Claude Fable 5.2 (OpenRouter)", ContextWindow: 200_000},
	{Provider: "openrouter", ID: "anthropic/claude-sonnet-5.5", DisplayName: "Claude Sonnet 5.5 (OpenRouter)", ContextWindow: 200_000},
	{Provider: "openrouter", ID: "google/gemini-4-neon", DisplayName: "Gemini 4 Neon (OpenRouter)", ContextWindow: 1_000_000},
	{Provider: "openrouter", ID: "google/gemini-4-hydrogen", DisplayName: "Gemini 4 Hydrogen (OpenRouter)", ContextWindow: 1_000_000},
	{Provider: "openrouter", ID: "deepseek/deepseek-v4.1-flash", DisplayName: "DeepSeek V4.1 Flash (OpenRouter)", ContextWindow: 128_000},
	{Provider: "openrouter", ID: "x-ai/grok-4.7", DisplayName: "Grok 4.7 (OpenRouter)", ContextWindow: 256_000},
	{Provider: "openrouter", ID: "qwen/qwen4-max", DisplayName: "Qwen4 Max (OpenRouter)", ContextWindow: 256_000},
	{Provider: "openrouter", ID: "moonshotai/kimi-k3.1-pro", DisplayName: "Kimi K3.1 Pro (OpenRouter)", ContextWindow: 256_000},
	{Provider: "openrouter", ID: "z-ai/glm-5.4", DisplayName: "GLM 5.4 (OpenRouter)", ContextWindow: 200_000},
	{Provider: "openrouter", ID: "minimax/minimax-m4", DisplayName: "MiniMax M4 (OpenRouter)", ContextWindow: 200_000},
	{Provider: "openrouter", ID: "mistralai/mistral-large-4-0", DisplayName: "Mistral Large 4 (OpenRouter)", ContextWindow: 128_000},
	{Provider: "openrouter", ID: "meta-llama/llama-4-maverick", DisplayName: "Llama 4 Maverick (OpenRouter)"},

	// --- OpenRouter free tier (":free" ids are rate-limited but cost nothing) ---
	{Provider: "openrouter", ID: "z-ai/glm-5.3:free", DisplayName: "GLM 5.3 · free (OpenRouter)", ContextWindow: 128_000},
	{Provider: "openrouter", ID: "nvidia/nemotron-3.5-super-vl:free", DisplayName: "Nemotron 3.5 Super VL · free (OpenRouter)"},
	{Provider: "openrouter", ID: "nvidia/nemotron-3.5-lightning:free", DisplayName: "Nemotron 3.5 Lightning · free (OpenRouter)"},
	{Provider: "openrouter", ID: "nvidia/nemotron-3-ultra-550b-a55b:free", DisplayName: "Nemotron 3 Ultra · free (OpenRouter)"},
	{Provider: "openrouter", ID: "meta/muse-ember-1.1:free", DisplayName: "Muse Ember 1.1 · free (OpenRouter)"},
	{Provider: "openrouter", ID: "recursive/flint-v1.1:free", DisplayName: "Flint 1.1 · free (OpenRouter)"},

	// --- Anthropic (first-party Messages API; newest flagship first so
	// "anthropic" resolves to the latest Fable via CanonicalizeModel). ---
	{Provider: "anthropic", ID: "claude-fable-5-2", DisplayName: "Claude Fable 5.2", ContextWindow: 200_000},
	{Provider: "anthropic", ID: "claude-sonnet-5-5", DisplayName: "Claude Sonnet 5.5", ContextWindow: 200_000},
	{Provider: "anthropic", ID: "claude-opus-5-5", DisplayName: "Claude Opus 5.5", ContextWindow: 200_000},
	{Provider: "anthropic", ID: "claude-haiku-5-5", DisplayName: "Claude Haiku 5.5", ContextWindow: 200_000},
	{Provider: "anthropic", ID: "claude-fable-5-1", DisplayName: "Claude Fable 5.1", ContextWindow: 200_000},

	// --- OpenAI (first-party Responses/Chat Completions; newest flagship first
	// so "openai" resolves to gpt-6.3-astra via CanonicalizeModel). ---
	{Provider: "openai", ID: "gpt-6.3-astra", DisplayName: "GPT-6.3 Astra", ContextWindow: 200_000},
	{Provider: "openai", ID: "gpt-6.2-astra", DisplayName: "GPT-6.2 Astra", ContextWindow: 200_000},
	{Provider: "openai", ID: "gpt-6.2-sol", DisplayName: "GPT-6.2 Sol", ContextWindow: 200_000},
	{Provider: "openai", ID: "gpt-6.1-terra", DisplayName: "GPT-6.1 Terra", ContextWindow: 200_000},
	{Provider: "openai", ID: "gpt-6-luna", DisplayName: "GPT-6 Luna", ContextWindow: 200_000},
	{Provider: "openai", ID: "gpt-6-astra", DisplayName: "GPT-6 Astra", ContextWindow: 200_000},

	// --- Google Gemini (first-party Gemini API via generativelanguage;
	// newest first so bare "google" defaults to gemini-4-neon). ---
	{Provider: "google", ID: "gemini-4-neon", DisplayName: "Gemini 4 Neon", ContextWindow: 1_000_000},
	{Provider: "google", ID: "gemini-4-hydrogen", DisplayName: "Gemini 4 Hydrogen", ContextWindow: 1_000_000},
	{Provider: "google", ID: "gemini-4-carbon", DisplayName: "Gemini 4 Carbon", ContextWindow: 1_000_000},
	{Provider: "google", ID: "gemini-4-argon", DisplayName: "Gemini 4 Argon", ContextWindow: 1_000_000},
	{Provider: "google", ID: "gemini-3.8-flash", DisplayName: "Gemini 3.8 Flash", ContextWindow: 1_000_000},
	{Provider: "google", ID: "gemini-flash-latest", DisplayName: "Gemini Flash (latest)", ContextWindow: 1_000_000},
	{Provider: "google", ID: "gemini-pro-latest", DisplayName: "Gemini Pro (latest)", ContextWindow: 1_000_000},

	// --- NVIDIA NIM (hosted, OpenAI-compatible) ---
	{Provider: "nvidia", ID: "deepseek-ai/deepseek-v4.1-flash", DisplayName: "DeepSeek V4.1 Flash (NVIDIA)", ContextWindow: 128_000},
	{Provider: "nvidia", ID: "qwen/qwen4-35b-a3b", DisplayName: "Qwen4 35B A3B (NVIDIA)"},
	{Provider: "nvidia", ID: "thinkingmachines/inkling-2-small", DisplayName: "Inkling 2 Small (NVIDIA)"},
	{Provider: "nvidia", ID: "thinkingmachines/inkling-2-mini", DisplayName: "Inkling 2 Mini (NVIDIA)"},
	{Provider: "nvidia", ID: "nvidia/nemotron-3.5-decision-8b", DisplayName: "Nemotron 3.5 Decision 8B (NVIDIA)"},
	{Provider: "nvidia", ID: "meta/llama-3.3-70b-instruct", DisplayName: "Llama 3.3 70B (NVIDIA)", ContextWindow: 128_000},

	// --- DeepSeek (direct, OpenAI-compatible; deepseek-flash resolves to DeepSeek-V4.1-Flash-1214) ---
	{Provider: "deepseek", ID: "deepseek-flash", DisplayName: "DeepSeek Flash (V4.1)", ContextWindow: 128_000},
	{Provider: "deepseek", ID: "deepseek-v4-pro", DisplayName: "DeepSeek V4 Pro", ContextWindow: 128_000},

	// --- Groq (fast inference) ---
	{Provider: "groq", ID: "qwen/qwen3.8-27b", DisplayName: "Qwen 3.8 27B (Groq)", ContextWindow: 128_000},
	{Provider: "groq", ID: "openai/gpt-oss-120b", DisplayName: "GPT OSS 120B (Groq)"},
	{Provider: "groq", ID: "openai/gpt-oss-20b", DisplayName: "GPT OSS 20B (Groq)"},
	{Provider: "groq", ID: "llama-3.3-70b-versatile", DisplayName: "Llama 3.3 70B (Groq)", ContextWindow: 128_000},

	// --- xAI Grok ---
	{Provider: "xai", ID: "grok-4.7", DisplayName: "Grok 4.7", ContextWindow: 256_000},
	{Provider: "xai", ID: "grok-4.6", DisplayName: "Grok 4.6", ContextWindow: 256_000},
	{Provider: "xai", ID: "grok-4.5", DisplayName: "Grok 4.5", ContextWindow: 256_000},

	// --- Cerebras (fast inference) ---
	{Provider: "cerebras", ID: "qwen-3.8-27b", DisplayName: "Qwen 3.8 27B (Cerebras)", ContextWindow: 128_000},
	{Provider: "cerebras", ID: "gpt-oss-120b", DisplayName: "GPT OSS 120B (Cerebras)"},
	{Provider: "cerebras", ID: "inkling-2-small", DisplayName: "Inkling 2 Small (Cerebras)"},

	// --- Mistral ---
	{Provider: "mistral", ID: "mistral-large-latest", DisplayName: "Mistral Large (latest)", ContextWindow: 128_000},
	{Provider: "mistral", ID: "devstral-latest", DisplayName: "Devstral (latest)", ContextWindow: 128_000},
	{Provider: "mistral", ID: "mistral-medium-latest", DisplayName: "Mistral Medium (latest)", ContextWindow: 128_000},
	{Provider: "mistral", ID: "codestral-latest", DisplayName: "Codestral (latest)", ContextWindow: 128_000},
	{Provider: "mistral", ID: "devstral-medium-latest", DisplayName: "Devstral Medium (latest)", ContextWindow: 128_000},

	// --- Moonshot AI Kimi ---
	{Provider: "moonshotai", ID: "kimi-k3.1-pro", DisplayName: "Kimi K3.1 Pro", ContextWindow: 256_000},
	{Provider: "moonshotai", ID: "kimi-k3", DisplayName: "Kimi K3", ContextWindow: 256_000},
	{Provider: "moonshotai", ID: "kimi-k2.7-code", DisplayName: "Kimi K2.7 Code", ContextWindow: 256_000},

	// --- Moonshot AI China ---
	{Provider: "moonshotai-cn", ID: "kimi-k3.1-pro", DisplayName: "Kimi K3.1 Pro (CN)", ContextWindow: 256_000},
	{Provider: "moonshotai-cn", ID: "kimi-k3", DisplayName: "Kimi K3 (CN)", ContextWindow: 256_000},

	// --- Kimi Coding ---
	{Provider: "kimi-coding", ID: "kimi-for-coding", DisplayName: "Kimi for Coding", ContextWindow: 256_000},
	{Provider: "kimi-coding", ID: "k3.1-pro", DisplayName: "K3.1 Pro", ContextWindow: 256_000},

	// --- Z.AI GLM ---
	{Provider: "zai", ID: "glm-5.4", DisplayName: "GLM-5.4", ContextWindow: 200_000},
	{Provider: "zai", ID: "glm-5.3-prime", DisplayName: "GLM-5.3 Prime", ContextWindow: 200_000},
	{Provider: "zai", ID: "glm-5.3", DisplayName: "GLM-5.3", ContextWindow: 200_000},
	{Provider: "zai", ID: "glm-5.3-flash", DisplayName: "GLM-5.3 Flash", ContextWindow: 200_000},

	// --- Z.AI Coding CN (BigModel) ---
	{Provider: "zai-coding-cn", ID: "glm-5.4", DisplayName: "GLM-5.4 (Coding CN)", ContextWindow: 200_000},
	{Provider: "zai-coding-cn", ID: "glm-5.3", DisplayName: "GLM-5.3 (Coding CN)", ContextWindow: 200_000},

	// --- Fireworks ---
	{Provider: "fireworks", ID: "accounts/fireworks/models/deepseek-v4.1-flash-1017-ultrafast", DisplayName: "DeepSeek V4.1 Flash Ultrafast (Fireworks)", ContextWindow: 128_000},
	{Provider: "fireworks", ID: "accounts/fireworks/models/deepseek-v4-pro", DisplayName: "DeepSeek V4 Pro (Fireworks)", ContextWindow: 128_000},
	{Provider: "fireworks", ID: "accounts/fireworks/models/qwen3p8-27b", DisplayName: "Qwen 3.8 27B (Fireworks)", ContextWindow: 128_000},
	{Provider: "fireworks", ID: "accounts/fireworks/models/gpt-oss-120b", DisplayName: "GPT OSS 120B (Fireworks)"},

	// --- Together AI ---
	{Provider: "together", ID: "deepseek-ai/DeepSeek-V4.1-Flash-1017-spot", DisplayName: "DeepSeek V4.1 Flash (Together)", ContextWindow: 128_000},
	{Provider: "together", ID: "moonshot/kimi-k3.1-pro", DisplayName: "Kimi K3.1 Pro (Together)", ContextWindow: 256_000},
	{Provider: "together", ID: "zai-org/GLM-5.3", DisplayName: "GLM-5.3 (Together)", ContextWindow: 200_000},
	{Provider: "together", ID: "Qwen/Qwen3.8-27B", DisplayName: "Qwen 3.8 27B (Together)", ContextWindow: 128_000},

	// --- Novita AI ---
	{Provider: "novita", ID: "deepseek/deepseek-v4.1-flash-1017", DisplayName: "DeepSeek V4.1 Flash (Novita)", ContextWindow: 128_000},
	{Provider: "novita", ID: "minimax/minimax-m3.1-flash", DisplayName: "MiniMax M3.1 Flash (Novita)", ContextWindow: 200_000},
	{Provider: "novita", ID: "zai-org/glm-5.2", DisplayName: "GLM 5.2 (Novita)", ContextWindow: 128_000},

	// --- Hugging Face Inference Providers ---
	{Provider: "huggingface", ID: "deepseek-ai/DeepSeek-V4.1-Flash", DisplayName: "DeepSeek V4.1 Flash (Hugging Face)", ContextWindow: 128_000},
	{Provider: "huggingface", ID: "Qwen/Qwen4-35B-A3B", DisplayName: "Qwen4 35B A3B (Hugging Face)"},
	{Provider: "huggingface", ID: "moonshotai/Kimi-K3.1-Pro", DisplayName: "Kimi K3.1 Pro (Hugging Face)", ContextWindow: 256_000},

	// --- MiniMax (Anthropic-protocol) ---
	{Provider: "minimax", ID: "MiniMax-M4", DisplayName: "MiniMax-M4", ContextWindow: 200_000},
	{Provider: "minimax", ID: "MiniMax-M4-Highspeed", DisplayName: "MiniMax-M4-Highspeed", ContextWindow: 200_000},
	{Provider: "minimax", ID: "MiniMax-M3.1-Flash", DisplayName: "MiniMax-M3.1-Flash", ContextWindow: 200_000},
	{Provider: "minimax", ID: "MiniMax-M3", DisplayName: "MiniMax-M3", ContextWindow: 200_000},
	{Provider: "minimax", ID: "DeepSeek-Flash", DisplayName: "DeepSeek-Flash (MiniMax)", ContextWindow: 128_000},

	// --- MiniMax China (Anthropic-protocol) ---
	{Provider: "minimax-cn", ID: "MiniMax-M4", DisplayName: "MiniMax-M4 (CN)", ContextWindow: 200_000},
	{Provider: "minimax-cn", ID: "MiniMax-M4-Highspeed", DisplayName: "MiniMax-M4-Highspeed (CN)", ContextWindow: 200_000},
	{Provider: "minimax-cn", ID: "MiniMax-M3.1-Flash", DisplayName: "MiniMax-M3.1-Flash (CN)", ContextWindow: 200_000},
	{Provider: "minimax-cn", ID: "MiniMax-M3", DisplayName: "MiniMax-M3 (CN)", ContextWindow: 200_000},
	{Provider: "minimax-cn", ID: "DeepSeek-Flash", DisplayName: "DeepSeek-Flash (MiniMax CN)", ContextWindow: 128_000},

	// --- Xiaomi MiMo ---
	{Provider: "xiaomi", ID: "mimo-v2.6-pro", DisplayName: "MiMo-V2.6-Pro"},
	{Provider: "xiaomi", ID: "mimo-v2.6-flash", DisplayName: "MiMo-V2.6-Flash"},
	{Provider: "xiaomi", ID: "mimo-v2.5-pro", DisplayName: "MiMo-V2.5-Pro"},

	// --- Baidu AI Cloud Qianfan (OpenAI-compatible; ERNIE family) ---
	{Provider: "qianfan", ID: "ernie-5.5-flash-preview", DisplayName: "ERNIE 5.5 Flash (Baidu Qianfan)", ContextWindow: 128_000},
	{Provider: "qianfan", ID: "ernie-light-dt-1.0", DisplayName: "ERNIE Light DT 1.0 (Baidu Qianfan)", ContextWindow: 128_000},
	{Provider: "qianfan", ID: "ernie-5.1", DisplayName: "ERNIE 5.1 (Baidu Qianfan)", ContextWindow: 128_000},

	// --- ByteDance Volcengine Ark (OpenAI-compatible; Doubao family) ---
	// Some Ark models require an "inference endpoint ID (endpoint id)" instead of a model
	// name — use --base-url / -m to target those; this preset uses model names.
	{Provider: "volcengine", ID: "doubao-seed-2-1-pro-260628", DisplayName: "Doubao Seed 2.1 Pro (Volcengine Ark)", ContextWindow: 256_000},
	{Provider: "volcengine", ID: "doubao-seed-2-1-turbo", DisplayName: "Doubao Seed 2.1 Turbo (Volcengine Ark)", ContextWindow: 256_000},
	{Provider: "volcengine", ID: "doubao-seed-2-1-lite", DisplayName: "Doubao Seed 2.1 Lite (Volcengine Ark)", ContextWindow: 256_000},

	// --- Alibaba Cloud DashScope (OpenAI-compatible; Qwen family) ---
	{Provider: "dashscope", ID: "qwen4-max", DisplayName: "Qwen4 Max (Alibaba DashScope)", ContextWindow: 256_000},
	{Provider: "dashscope", ID: "qwen3.8-max", DisplayName: "Qwen3.8 Max (Alibaba DashScope)", ContextWindow: 128_000},
	{Provider: "dashscope", ID: "qwen3.8-flash", DisplayName: "Qwen3.8 Flash (Alibaba DashScope)", ContextWindow: 128_000},

	// --- Tencent Hunyuan (OpenAI-compatible) ---
	{Provider: "hunyuan", ID: "hy4", DisplayName: "Hunyuan 4 (Tencent Hunyuan)", ContextWindow: 128_000},
	{Provider: "hunyuan", ID: "hy3", DisplayName: "Hunyuan 3 (Tencent Hunyuan)", ContextWindow: 128_000},

	// --- Ollama (local, no API key) ---
	{Provider: "ollama", ID: "ollama/qwen4:35b-a3b", DisplayName: "Qwen4 35B A3B (local Ollama)"},
	{Provider: "ollama", ID: "ollama/llama3.3", DisplayName: "Llama 3.3 (local Ollama)"},
	{Provider: "ollama", ID: "ollama/qwen2.5-coder", DisplayName: "Qwen 2.5 Coder (local Ollama)"},
}

// LookupPreset returns the preset entry for a model id, if the id is in the
// catalog. Used to resolve a selected id to its owning provider.
func LookupPreset(id string) (PresetModel, bool) {
	return LookupPresetForEnv(id, nil)
}

// LookupPresetForEnv returns the preset entry for a model id, breaking ties
// when multiple providers share the same id (e.g. minimax vs minimax-cn, zai vs
// zai-coding-cn) by preferring the first provider whose API key is configured
// in env (mirrors pi's usable tie-breaker). Falls back to the first catalog
// match when env is nil or no matching provider has credentials.
func LookupPresetForEnv(id string, env func(string) string) (PresetModel, bool) {
	var first PresetModel
	var found bool
	for _, p := range PresetCatalog {
		if p.ID != id {
			continue
		}
		if !found {
			first = p
			found = true
		}
		if env == nil || p.Provider == "ollama" {
			return first, true
		}
		if hasProviderAPIKey(p.Provider, env) {
			return p, true
		}
	}
	return first, found
}

func hasProviderAPIKey(providerName string, env func(string) string) bool {
	spec, ok := LookupProviderSpec(providerName)
	if !ok {
		return false
	}
	for _, name := range spec.EnvVars {
		if strings.TrimSpace(env(name)) != "" {
			return true
		}
	}
	return false
}

// PresetsByProvider returns the presets served by a given provider name, in
// catalog order.
func PresetsByProvider(providerName string) []PresetModel {
	var out []PresetModel
	for _, p := range PresetCatalog {
		if p.Provider == providerName {
			out = append(out, p)
		}
	}
	return out
}

// LookupPresetContextWindow returns the built-in context window for
// (providerName, modelID), preferring an exact (provider, id) match before
// falling back to the first catalog entry matching modelID. Returns 0 when the
// model is absent or has no known window.
func LookupPresetContextWindow(providerName, modelID string) int {
	prov := strings.TrimSpace(providerName)
	id := strings.TrimSpace(modelID)
	if id == "" {
		return 0
	}
	if prov != "" {
		for _, p := range PresetCatalog {
			if p.Provider == prov && p.ID == id && p.ContextWindow > 0 {
				return p.ContextWindow
			}
		}
	}
	for _, p := range PresetCatalog {
		if p.ID == id && p.ContextWindow > 0 {
			return p.ContextWindow
		}
	}
	return 0
}
