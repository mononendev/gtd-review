package main

import (
	"github.com/mononendev/gtd-review/internal/config"
	"github.com/mononendev/gtd-review/internal/proposer"
)

// newProposer builds the proposer that cfg.Proposer names.
func newProposer(cfg config.Config) proposer.Proposer {
	if cfg.Proposer == config.ProposerLocal {
		local := proposer.NewLocal(proposer.LocalConfig{
			BaseURL: cfg.LocalBaseURL, Model: cfg.LocalModel, APIKey: cfg.LocalAPIKey,
			Timeout: cfg.LocalTimeout, EnableThinking: cfg.LocalThinking,
		})
		if cfg.ProposerFallback == config.FallbackClaude {
			return proposer.NewFallback(local, proposer.NewClaude(cfg.AnthropicAPIKey, cfg.Model))
		}
		return local
	}
	return proposer.NewClaude(cfg.AnthropicAPIKey, cfg.Model)
}
