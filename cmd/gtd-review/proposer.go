package main

import (
	"github.com/mononendev/gtd-review/internal/config"
	"github.com/mononendev/gtd-review/internal/proposer"
)

// newRoutes builds the proposers that cfg names: the default from cfg.Proposer and one per route in
// cfg.ModelRoutes. Routes with the same provider and resolved model share one proposer.
func newRoutes(cfg config.Config) proposer.Routes {
	built := map[config.ModelRoute]proposer.Proposer{}
	build := func(r config.ModelRoute) proposer.Proposer {
		if r.Provider == "" {
			r.Provider = config.ProposerClaude
		}
		if r.Model == "" {
			if r.Provider == config.ProposerLocal {
				r.Model = cfg.LocalModel
			} else {
				r.Model = cfg.Model
			}
		}
		if p, ok := built[r]; ok {
			return p
		}
		var p proposer.Proposer
		if r.Provider == config.ProposerLocal {
			local := proposer.NewLocal(proposer.LocalConfig{
				BaseURL: cfg.LocalBaseURL, Model: r.Model, APIKey: cfg.LocalAPIKey,
				Timeout: cfg.LocalTimeout, EnableThinking: cfg.LocalThinking,
			})
			p = local
			if cfg.ProposerFallback == config.FallbackClaude {
				// A new Claude, so Distinct never counts a shared instance's usage twice.
				p = proposer.NewFallback(local, proposer.NewClaude(cfg.AnthropicAPIKey, cfg.Model))
			}
		} else {
			p = proposer.NewClaude(cfg.AnthropicAPIKey, r.Model)
		}
		built[r] = p
		return p
	}
	routes := proposer.Routes{Default: build(config.ModelRoute{Provider: cfg.Proposer})}
	for kind, r := range cfg.ModelRoutes {
		if routes.ByKind == nil {
			routes.ByKind = map[string]proposer.Proposer{}
		}
		routes.ByKind[kind] = build(r)
	}
	return routes
}
