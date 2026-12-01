package main

import (
	"testing"

	"github.com/mononendev/gtd-review/internal/config"
	"github.com/mononendev/gtd-review/internal/proposer"
)

func TestNewProposerPicksByConfig(t *testing.T) {
	if _, ok := newProposer(config.Config{Proposer: config.ProposerLocal, LocalBaseURL: "http://x/v1", LocalModel: "m"}).(*proposer.Local); !ok {
		t.Error("local config must give *proposer.Local")
	}
	for _, k := range []config.ProposerKind{config.ProposerClaude, ""} {
		if _, ok := newProposer(config.Config{Proposer: k, AnthropicAPIKey: "k"}).(*proposer.Claude); !ok {
			t.Errorf("proposer %q must give *proposer.Claude", k)
		}
	}
}

func TestNewProposerFallback(t *testing.T) {
	base := config.Config{Proposer: config.ProposerLocal, LocalBaseURL: "http://x/v1", LocalModel: "m", AnthropicAPIKey: "k"}
	base.ProposerFallback = config.FallbackClaude
	if _, ok := newProposer(base).(*proposer.Fallback); !ok {
		t.Error("local + claude fallback must give *proposer.Fallback")
	}
	base.ProposerFallback = config.FallbackNone
	if _, ok := newProposer(base).(*proposer.Local); !ok {
		t.Error("local + none must give *proposer.Local")
	}
}
