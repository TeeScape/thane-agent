package main

import (
	"fmt"

	"github.com/TeeScape/thane-agent/internal/config"
	"github.com/TeeScape/thane-agent/internal/llm"
	"github.com/TeeScape/thane-agent/internal/provider/anthropic"
	"github.com/TeeScape/thane-agent/internal/provider/claudecli"
	"github.com/TeeScape/thane-agent/internal/provider/gemini"
	"github.com/TeeScape/thane-agent/internal/provider/ollama"
	"github.com/TeeScape/thane-agent/internal/provider/openai"
)

// constructors maps a provider entry's "type" to its adapter. This is the
// only place that knows every adapter package.
var constructors = map[string]func(llm.ProviderConfig) (llm.Provider, error){
	config.TypeOpenAI:    openai.New,
	config.TypeAnthropic: anthropic.New,
	config.TypeGemini:    gemini.New,
	config.TypeOllama:    ollama.New,
	config.TypeClaudeCLI: claudecli.New,
}

// newProvider builds the adapter for an already resolved configuration.
func newProvider(pc llm.ProviderConfig) (llm.Provider, error) {
	mk, ok := constructors[pc.Type]
	if !ok {
		return nil, fmt.Errorf("provider %q: unknown type %q", pc.Name, pc.Type)
	}
	p, err := mk(pc)
	if err != nil {
		// Adapters never put the key in errors; redact anyway, cheaply.
		return nil, fmt.Errorf("provider %q: %s", pc.Name, llm.Redact(err.Error(), pc.APIKey))
	}
	return p, nil
}

// buildProvider resolves the named provider (including its API key) and
// builds it; model, when not empty, overrides the configured model. It
// returns the provider and its context window.
func buildProvider(cfg *config.Config, name, model string) (llm.Provider, int, error) {
	return buildProviderOpts(cfg, name, model, false)
}

// buildProviderOpts is buildProvider; localOnly (private jobs) also keeps
// requests off any environment proxy and refuses Ollama cloud models.
func buildProviderOpts(cfg *config.Config, name, model string, localOnly bool) (llm.Provider, int, error) {
	pc, err := cfg.Resolve(name)
	if err != nil {
		return nil, 0, err
	}
	if model != "" {
		pc.Model = model
	}
	// An ollama entry without context_window (a user entry replaces the
	// default one as a whole) still runs with a fixed num_ctx: the adapter
	// sends ollama.DefaultContextWindow. The agent must know that window,
	// or it never compacts and ollama silently drops the oldest messages.
	if pc.Type == config.TypeOllama && pc.ContextWindow <= 0 {
		pc.ContextWindow = ollama.DefaultContextWindow
	}
	if localOnly {
		pc.HTTPClient = llm.NewLocalHTTPClient()
		extra := map[string]string{}
		for k, v := range pc.Extra {
			extra[k] = v
		}
		extra["local_only"] = "true"
		pc.Extra = extra
	}
	p, err := newProvider(pc)
	if err != nil {
		return nil, 0, err
	}
	return p, pc.ContextWindow, nil
}
