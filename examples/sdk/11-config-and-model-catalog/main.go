// Command 11-config-and-model-catalog demonstrates Stage 3 config and model
// catalog APIs paired with agent.WithConfig / agent.WithModelConfig:
//
//   - Atomic TOML config storage via config.NewStore (in a temp file here)
//
//   - Per-model metadata (badge, rank, tags), sampling params, compaction budget,
//     and image input limits
//
//   - config.Catalog ordering/filtering and redacted CredentialManager status
//
//   - Creating an agent.Session with agent.WithConfig(cfg, catalog)
//
//     export OPENAI_API_KEY=sk-...
//     go run ./examples/sdk/11-config-and-model-catalog
package main

import (
	"context"
	"fmt"
	"log"
	"os"
	"path/filepath"

	"github.com/sparrow-agent/sparrow-agent/agent"
	"github.com/sparrow-agent/sparrow-agent/config"
)

func floatPtr(v float64) *float64 { return &v }

func main() {
	tmpDir, err := os.MkdirTemp("", "sparrow-config-example-*")
	if err != nil {
		log.Fatalf("create temp dir: %v", err)
	}
	defer os.RemoveAll(tmpDir)

	// 1. Save and reload a config.toml using the atomic Store.
	cfgPath := filepath.Join(tmpDir, "config.toml")
	store := config.NewStore(cfgPath)

	cfg := config.Config{
		Model:           "gpt-5-mini",
		ThinkingLevel:   "off",
		DisabledPlugins: []string{"example-disabled-plugin"},
		Models: []config.ModelEntry{
			{
				ID:            "gpt-5-mini",
				Label:         "GPT-5 Mini",
				Badge:         "custom",
				Rank:          1,
				Tags:          []string{"fast", "vision"},
				Provider:      "openai",
				ContextWindow: config.StringVal("200K"),
				ThinkingLevel: "off",
				SamplingParamsByThinkingLevel: map[string]config.SamplingParams{
					"off": {Temperature: floatPtr(0.2), TopP: floatPtr(0.9)},
				},
				Compaction: &config.CompactionBudget{
					MaxContext: config.StringVal("160K"),
					Reserved:   config.StringVal("10%"),
				},
				ImageLimits: &config.ImageInputLimits{
					MaxWidthPx:  1568,
					MaxHeightPx: 1568,
					MaxBytes:    2 * 1024 * 1024,
				},
			},
			{
				ID:       "claude-sonnet-5-5",
				Label:    "Claude Sonnet 5.5",
				Badge:    "preset",
				Rank:     2,
				Tags:     []string{"coding"},
				Provider: "anthropic",
			},
		},
	}

	if _, err := store.Save(cfg); err != nil {
		log.Fatalf("save config: %v", err)
	}
	if err := store.SetDefaultModel("gpt-5-mini"); err != nil {
		log.Fatalf("set default model: %v", err)
	}
	loaded, err := store.Load()
	if err != nil {
		log.Fatalf("load config: %v", err)
	}

	// 2. Build a Catalog from user-configured [[models]] and inspect entries.
	catalog := config.NewCatalog(loaded.Config.Models)
	if def, ok := catalog.Default(); ok {
		fmt.Printf("Default model: %s (%s, badge=%s, rank=%d)\n", def.DisplayLabel(), def.ID, def.Badge, def.Rank)
	}
	if found, ok := catalog.Lookup("openai", "gpt-5-mini"); ok {
		fmt.Printf("Looked up: %s tags=%v image_max_w=%d\n", found.ID, found.Tags, found.ImageLimits.MaxWidthPx)
	}

	// 3. Redacted credential management (status structs never emit plaintext secrets).
	creds := config.NewMemoryCredentialManager()
	if err := creds.Set("openai-demo", "sk-demo-placeholder"); err != nil {
		log.Fatalf("set credential: %v", err)
	}
	st := creds.Status("openai-demo")
	fmt.Printf("Credential %q: configured=%v source=%s masked=%s\n", st.Name, st.Configured, st.Source, st.MaskedKey)

	// 4. Create an agent.Session wired with config.Config + config.Catalog.
	//    (See also agent.WithModelConfig(entry) to attach a single model entry.)
	sess, err := agent.New(
		agent.WithConfig(loaded.Config, catalog),
		agent.WithAPIKey(os.Getenv("OPENAI_API_KEY")),
		agent.WithoutTools(),
	)
	if err != nil {
		log.Fatalf("create session: %v", err)
	}
	defer sess.Close()

	fmt.Printf("Session ready: model=%s provider=%s thinking=%s\n",
		sess.Model(), sess.Provider(), sess.ThinkingLevel())

	if os.Getenv("OPENAI_API_KEY") == "" {
		fmt.Println("Set OPENAI_API_KEY to send a live prompt.")
		return
	}
	reply, err := sess.Prompt(context.Background(), "Say hello in five words.")
	if err != nil {
		log.Fatalf("prompt: %v", err)
	}
	fmt.Println(reply)
}
