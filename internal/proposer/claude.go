package proposer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/anthropics/anthropic-sdk-go/v2"
	"github.com/anthropics/anthropic-sdk-go/v2/option"
)

const (
	requestTimeout = 60 * time.Second
	maxRetries     = 4
	maxTokens      = 8192
)

// Usage counts the tokens of one call or a sum of calls.
type Usage struct {
	Calls               int64
	InputTokens         int64 // uncached input
	CacheReadTokens     int64 // input served from the prompt cache
	CacheCreationTokens int64 // input written to the prompt cache
	OutputTokens        int64
}

// Claude is the Anthropic implementation of Proposer. It sends no sampling parameters (this API version rejects
// them) and uses output_config.format (JSON-schema structured output) and needs the review's PromptContext in the context (WithPromptContext).
type Claude struct {
	client anthropic.Client
	model  string
	log    *slog.Logger

	mu     sync.Mutex
	totals Usage
}

var _ Proposer = (*Claude)(nil)

// NewClaude returns a client with a 60 s request timeout and 4 retries (the SDK retries 429, 529 and 5xx).
// Extra options come last and win, which lets tests point it at an httptest server.
func NewClaude(apiKey, model string, opts ...option.RequestOption) *Claude {
	base := []option.RequestOption{
		option.WithAPIKey(apiKey),
		option.WithRequestTimeout(requestTimeout),
		option.WithMaxRetries(maxRetries),
	}
	return &Claude{client: anthropic.NewClient(append(base, opts...)...), model: model, log: slog.Default()}
}

// Totals returns the token usage summed over every call so far.
func (c *Claude) Totals() Usage {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.totals
}

// Propose implements Proposer.
func (c *Claude) Propose(ctx context.Context, in ProposalInput) (Proposal, error) {
	return c.call(ctx, in, nil, "")
}

// Revise implements Proposer. history should start with the assistant's current proposal (see AssistantTurn) and
// then hold the later corrections and revisions in order.
func (c *Claude) Revise(ctx context.Context, in ProposalInput, history []Turn, userMessage string) (Proposal, error) {
	return c.call(ctx, in, history, userMessage)
}

func (c *Claude) call(ctx context.Context, in ProposalInput, history []Turn, correction string) (Proposal, error) {
	pc, ok := PromptContextFrom(ctx)
	if !ok {
		return Proposal{}, errors.New("proposer: no prompt context in ctx (use WithPromptContext)")
	}
	messages := []anthropic.MessageParam{anthropic.NewUserMessage(anthropic.NewTextBlock(BuildUserMessage(in)))}
	for _, t := range history {
		switch t.Role {
		case "user":
			messages = append(messages, anthropic.NewUserMessage(anthropic.NewTextBlock(reviseMessage(t.Content))))
		case "assistant":
			messages = append(messages, anthropic.NewAssistantMessage(anthropic.NewTextBlock(t.Content)))
		default:
			return Proposal{}, fmt.Errorf("proposer: unknown turn role %q", t.Role)
		}
	}
	if correction != "" {
		messages = append(messages, anthropic.NewUserMessage(anthropic.NewTextBlock(reviseMessage(correction))))
	}

	start := time.Now()
	msg, err := c.client.Messages.New(ctx, anthropic.MessageNewParams{
		Model:     anthropic.Model(c.model),
		MaxTokens: maxTokens,
		System: []anthropic.TextBlockParam{{
			Text:         BuildSystemPrompt(*pc),
			CacheControl: anthropic.NewCacheControlEphemeralParam(),
		}},
		Messages: messages,
		OutputConfig: anthropic.OutputConfigParam{
			// Low effort keeps adaptive thinking from eating max_tokens before the JSON answer.
			Effort: anthropic.OutputConfigEffortLow,
			Format: anthropic.JSONOutputFormatParam{Schema: BuildSchema(*pc, in.Source)},
		},
	})
	if err != nil {
		return Proposal{}, fmt.Errorf("claude request for task %s: %w", in.TaskID, err)
	}

	u := Usage{
		Calls:               1,
		InputTokens:         msg.Usage.InputTokens,
		CacheReadTokens:     msg.Usage.CacheReadInputTokens,
		CacheCreationTokens: msg.Usage.CacheCreationInputTokens,
		OutputTokens:        msg.Usage.OutputTokens,
	}
	c.mu.Lock()
	c.totals.Calls += u.Calls
	c.totals.InputTokens += u.InputTokens
	c.totals.CacheReadTokens += u.CacheReadTokens
	c.totals.CacheCreationTokens += u.CacheCreationTokens
	c.totals.OutputTokens += u.OutputTokens
	c.mu.Unlock()
	c.log.Info("claude call",
		"task_id", in.TaskID, "model", c.model, "stop_reason", string(msg.StopReason),
		"input_tokens", u.InputTokens, "cached_input_tokens", u.CacheReadTokens,
		"cache_creation_tokens", u.CacheCreationTokens, "output_tokens", u.OutputTokens,
		"duration_ms", time.Since(start).Milliseconds())

	switch msg.StopReason {
	case anthropic.StopReasonEndTurn, anthropic.StopReasonStopSequence:
	default:
		return Proposal{}, fmt.Errorf("claude stopped with %q for task %s", msg.StopReason, in.TaskID)
	}
	var text string
	for _, b := range msg.Content {
		if b.Type == "text" {
			text = b.Text
			break
		}
	}
	if text == "" {
		return Proposal{}, fmt.Errorf("claude returned no text for task %s", in.TaskID)
	}
	if !json.Valid([]byte(text)) {
		return Proposal{}, fmt.Errorf("claude returned invalid JSON for task %s", in.TaskID)
	}
	p, err := ParseProposal([]byte(text))
	if err != nil {
		return Proposal{}, fmt.Errorf("claude response for task %s: %w", in.TaskID, err)
	}
	return p, nil
}
