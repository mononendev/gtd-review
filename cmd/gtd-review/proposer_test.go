package main

import (
	"testing"

	"github.com/mononendev/gtd-review/internal/config"
	"github.com/mononendev/gtd-review/internal/proposer"
)

func TestNewRoutesPicksByConfig(t *testing.T) {
	if _, ok := newRoutes(config.Config{Proposer: config.ProposerLocal, LocalBaseURL: "http://x/v1", LocalModel: "m"}).Default.(*proposer.Local); !ok {
		t.Error("local config must give *proposer.Local")
	}
	for _, k := range []config.ProposerKind{config.ProposerClaude, ""} {
		if _, ok := newRoutes(config.Config{Proposer: k, AnthropicAPIKey: "k"}).Default.(*proposer.Claude); !ok {
			t.Errorf("proposer %q must give *proposer.Claude", k)
		}
	}
}

func TestNewRoutesFallback(t *testing.T) {
	base := config.Config{Proposer: config.ProposerLocal, LocalBaseURL: "http://x/v1", LocalModel: "m", AnthropicAPIKey: "k"}
	base.ProposerFallback = config.FallbackClaude
	if _, ok := newRoutes(base).Default.(*proposer.Fallback); !ok {
		t.Error("local + claude fallback must give *proposer.Fallback")
	}
	base.ProposerFallback = config.FallbackNone
	if _, ok := newRoutes(base).Default.(*proposer.Local); !ok {
		t.Error("local + none must give *proposer.Local")
	}
}

func TestNewRoutesPerKind(t *testing.T) {
	cfg := config.Config{
		Proposer: config.ProposerClaude, Model: "sonnet", AnthropicAPIKey: "k",
		LocalBaseURL: "http://x/v1", LocalModel: "m", ProposerFallback: config.FallbackClaude,
		ModelRoutes: map[string]config.ModelRoute{
			"overdue":     {Provider: config.ProposerLocal},
			"zombie":      {Provider: config.ProposerLocal, Model: "m"}, // resolves to the same proposer as overdue
			"waiting_for": {Provider: config.ProposerLocal, Model: "other"},
			"capture":     {Provider: config.ProposerClaude, Model: "haiku"},
			"inbox":       {Provider: config.ProposerClaude}, // same as the default
		},
	}
	r := newRoutes(cfg)
	if _, ok := r.For("overdue").(*proposer.Fallback); !ok {
		t.Fatalf("overdue = %T, want *proposer.Fallback", r.For("overdue"))
	}
	if r.For("overdue") != r.For("zombie") {
		t.Error("same provider and resolved model must share one proposer")
	}
	if r.For("overdue") == r.For("waiting_for") {
		t.Error("different models must not share a proposer")
	}
	if r.For("inbox") != r.Default || r.For("brain_dump") != r.Default {
		t.Error("inbox route and unrouted kinds must use the default proposer")
	}
	if _, ok := r.For("capture").(*proposer.Claude); !ok || r.For("capture") == r.Default {
		t.Error("capture must have its own Claude")
	}
	if got := len(r.Distinct()); got != 4 { // default, overdue/zombie, waiting_for, capture
		t.Errorf("distinct = %d, want 4", got)
	}
}
