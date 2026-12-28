package run

import (
	"path/filepath"

	"github.com/sparrow-agent/sparrow-agent/internal/cli/config"
	"github.com/sparrow-agent/sparrow-agent/internal/hooks"
	"github.com/sparrow-agent/sparrow-agent/internal/runtime"
)

// HookLayer is one resolved contributor to the effective hook set, labeled by
// source for the /hooks report and merge order.
type HookLayer struct {
	Source string
	Hooks  hooks.HookSet
}

// ResolveHookLayers returns hook sources in ascending precedence / firing
// order: global config.json < global config.toml [hooks] < trusted project
// config.json. Untrusted directories never contribute project hooks.
func ResolveHookLayers(cwd string, trusted bool) ([]HookLayer, error) {
	var layers []HookLayer
	appendLayer := func(source string, set hooks.HookSet) {
		if len(set) > 0 {
			layers = append(layers, HookLayer{Source: source, Hooks: set})
		}
	}

	if dir := ConfigDir(); dir != "" {
		global, err := runtime.LoadConfigLayer(filepath.Join(dir, "config.json"))
		if err != nil {
			return nil, err
		}
		if global != nil {
			appendLayer("global config.json", global.Hooks)
		}
	}
	if path := config.FileConfigPath(); path != "" {
		fileCfg, err := config.LoadFileConfig(path)
		if err != nil {
			return nil, err
		}
		appendLayer("global config.toml", fileCfg.Hooks)
	}
	if trusted && cwd != "" {
		project, err := runtime.LoadConfigLayer(filepath.Join(cwd, ".sparrow", "config.json"))
		if err != nil {
			return nil, err
		}
		if project != nil {
			appendLayer("project config.json", project.Hooks)
		}
	}
	return layers, nil
}

// MergeHookLayers append-merges matcher lists per event in layer order so an
// earlier source always fires before later layers and nothing displaces hooks.
func MergeHookLayers(layers []HookLayer) hooks.HookSet {
	var set hooks.HookSet
	for _, layer := range layers {
		for eventType, matchers := range layer.Hooks {
			if len(matchers) == 0 {
				continue
			}
			if set == nil {
				set = make(hooks.HookSet)
			}
			set[eventType] = append(set[eventType], matchers...)
		}
	}
	return set
}
