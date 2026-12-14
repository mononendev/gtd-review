package proposer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/anthropics/anthropic-sdk-go/v2"
	"github.com/anthropics/anthropic-sdk-go/v2/option"
)

const (
	requestTimeout = 60 * time.Second
	maxRetries     = 4
	maxTokens      = 16000
	// maxPauses bounds the continuations after a pause_turn stop.
	maxPauses = 3
	// maxFetches and maxFetchTokens cap the server-side web fetches of one call and the page text each adds.
	maxFetches     = 2
	maxFetchTokens = 8000
)

// webFetchTool is Anthropic's server-side fetch tool. It is one constant definition for every call, so the cached
// prefix (tools, then system) stays the same across items. Citations are off (the default). Structured outputs and
// server tools work together without a beta header.
var webFetchTool = anthropic.WebFetchTool20260318Param{
	MaxUses:          anthropic.Int(maxFetches),
	MaxContentTokens: anthropic.Int(maxFetchTokens),
	// A page that was fetched cannot lead the model to more URLs: only URLs in the item text or the user's messages.
	URLSources: anthropic.WebFetchURLSourcesParam{
		ServerToolResults: anthropic.WebFetchURLSourcesServerToolResultsUnionParam{
			OfNone: &anthropic.WebFetchURLSourceNoneParam{},
		},
	},
}

// Usage counts the tokens of one call or a sum of calls.
type Usage struct {
	Calls               int64
	InputTokens         int64 // uncached input
	CacheReadTokens     int64 // input served from the prompt cache
	CacheCreationTokens int64 // input written to the prompt cache
	OutputTokens        int64
	WebFetches          int64 // server-side web fetches the model made
}

// Add returns the field-wise sum of u and v.
func (u Usage) Add(v Usage) Usage {
	return Usage{
		Calls:               u.Calls + v.Calls,
		InputTokens:         u.InputTokens + v.InputTokens,
		CacheReadTokens:     u.CacheReadTokens + v.CacheReadTokens,
		CacheCreationTokens: u.CacheCreationTokens + v.CacheCreationTokens,
		OutputTokens:        u.OutputTokens + v.OutputTokens,
		WebFetches:          u.WebFetches + v.WebFetches,
	}
}

// usageTotals is a Usage sum safe for concurrent use.
type usageTotals struct {
	mu sync.Mutex
	u  Usage
}

func (t *usageTotals) add(u Usage) {
	t.mu.Lock()
	t.u = t.u.Add(u)
	t.mu.Unlock()
}

func (t *usageTotals) get() Usage {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.u
}

// Claude is the Anthropic implementation of Proposer. It sends no sampling parameters (this API version rejects
// them), uses output_config.format (JSON-schema structured output) and the server-side web fetch tool, and needs the review's PromptContext in the context (WithPromptContext).
type Claude struct {
	client anthropic.Client
	model  string
	log    *slog.Logger

	totals usageTotals
}

var (
	_ Proposer      = (*Claude)(nil)
	_ Chatter       = (*Claude)(nil)
	_ UsageReporter = (*Claude)(nil)
)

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
func (c *Claude) Totals() Usage { return c.totals.get() }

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
	pc, texts, err := promptContextAndTexts(ctx, in, history, correction)
	if err != nil {
		return Proposal{}, err
	}
	blocks := make([]anthropic.ContentBlockParamUnion, len(texts))
	for i, t := range texts {
		blocks[i] = anthropic.NewTextBlock(t)
	}
	params := anthropic.MessageNewParams{
		Messages:  []anthropic.MessageParam{anthropic.NewUserMessage(blocks...)},
		Model:     anthropic.Model(c.model),
		MaxTokens: maxTokens,
		System: []anthropic.TextBlockParam{{
			Text:         BuildSystemPrompt(*pc),
			CacheControl: anthropic.NewCacheControlEphemeralParam(),
		}},
		Tools: []anthropic.ToolUnionParam{{OfWebFetchTool20260318: &webFetchTool}},
		OutputConfig: anthropic.OutputConfigParam{
			// Low effort made Revise return an empty proposal (all null, reason "" or "x") about two times in three
			// (2026-12-01 live check, with and without the fetch tool); medium did not (0 of 3). max_tokens leaves
			// room for the thinking that medium adds.
			Effort: anthropic.OutputConfigEffortMedium,
			Format: anthropic.JSONOutputFormatParam{Schema: BuildSchema(*pc, in.Source)},
		},
	}

	text, err := c.send(ctx, params, in.TaskID)
	if err != nil {
		return Proposal{}, err
	}
	return parseAnswer(text, "claude", in.TaskID)
}

// Chat implements Chatter. It uses the same effort and web fetch tool as Propose, with the chat system prompt and
// schema.
func (c *Claude) Chat(ctx context.Context, in ChatInput, history []ChatTurn, userMessage string) (ChatAnswer, error) {
	pc, ok := PromptContextFrom(ctx)
	if !ok {
		return ChatAnswer{}, errors.New("proposer: no prompt context in ctx (use WithPromptContext)")
	}
	params := anthropic.MessageNewParams{
		Messages:  []anthropic.MessageParam{anthropic.NewUserMessage(anthropic.NewTextBlock(BuildChatUserMessage(in, history, userMessage)))},
		Model:     anthropic.Model(c.model),
		MaxTokens: maxTokens,
		System: []anthropic.TextBlockParam{{
			Text:         BuildChatSystemPrompt(*pc, false),
			CacheControl: anthropic.NewCacheControlEphemeralParam(),
		}},
		Tools: []anthropic.ToolUnionParam{{OfWebFetchTool20260318: &webFetchTool}},
		OutputConfig: anthropic.OutputConfigParam{
			Effort: anthropic.OutputConfigEffortMedium,
			Format: anthropic.JSONOutputFormatParam{Schema: BuildChatSchema(*pc, in)},
		},
	}
	text, err := c.send(ctx, params, in.LogID)
	if err != nil {
		return ChatAnswer{}, err
	}
	a, err := ParseChatAnswer([]byte(text))
	if err != nil {
		return ChatAnswer{}, fmt.Errorf("claude chat answer for %s: %w", in.LogID, err)
	}
	return a, nil
}

// conversationTexts returns the text blocks of the single user message: the item, then the history, then the correction.
//
// The whole conversation is one user message. With the earlier proposal as a real assistant turn (JSON), live
// Revise calls collapsed into an empty proposal (all null, reason "" or "x") in 7 of 16 runs; with the
// proposal as text inside the user message it was 0 of 16 (2026-12-01).
func conversationTexts(in ProposalInput, history []Turn, correction string) ([]string, error) {
	texts := []string{BuildUserMessage(in)}
	for _, t := range history {
		switch t.Role {
		case RoleUser:
			texts = append(texts, reviseMessage(t.Content))
		case RoleAssistant:
			texts = append(texts, previousProposalMessage(t.Content))
		case RoleRejected:
			texts = append(texts, rejectedMessage(t.Content))
		default:
			return nil, fmt.Errorf("proposer: unknown turn role %q", t.Role)
		}
	}
	if correction != "" {
		texts = append(texts, reviseMessage(correction))
	}
	return texts, nil
}

// send runs params and returns the answer text: the last
// text block, which is valid JSON. A turn that fetched pages can end with pause_turn (the server-side tool loop hit
// its cap): the partial answer is sent back and the model continues. logID names the call in errors and logs.
func (c *Claude) send(ctx context.Context, params anthropic.MessageNewParams, logID string) (string, error) {
	messages := params.Messages
	var msg *anthropic.Message
	for pause := 0; ; pause++ {
		params.Messages = messages
		start := time.Now()
		var err error
		msg, err = c.client.Messages.New(ctx, params)
		if err != nil {
			return "", fmt.Errorf("claude request for task %s: %w", logID, err)
		}
		c.record(logID, msg, time.Since(start))
		if msg.StopReason != anthropic.StopReasonPauseTurn {
			break
		}
		if pause == maxPauses {
			return "", fmt.Errorf("claude paused %d times for task %s", pause+1, logID)
		}
		messages = append(messages, msg.ToParam())
	}

	switch msg.StopReason {
	case anthropic.StopReasonEndTurn, anthropic.StopReasonStopSequence:
	default:
		return "", fmt.Errorf("claude stopped with %q for task %s", msg.StopReason, logID)
	}
	// The answer is the last text block: text before a fetch ("let me look at the link") is not JSON.
	var text string
	for _, b := range msg.Content {
		if b.Type == "text" && b.Text != "" {
			text = b.Text
		}
	}
	if text == "" {
		return "", fmt.Errorf("claude returned no text for task %s", logID)
	}
	if !json.Valid([]byte(text)) {
		return "", fmt.Errorf("claude returned invalid JSON for task %s", logID)
	}
	return text, nil
}

// record adds one API call to the totals and logs it, including the web fetches it made. A failed fetch is only
// logged: the model sees the error as the tool result and answers anyway.
func (c *Claude) record(logID string, msg *anthropic.Message, took time.Duration) {
	u := Usage{
		Calls:               1,
		InputTokens:         msg.Usage.InputTokens,
		CacheReadTokens:     msg.Usage.CacheReadInputTokens,
		CacheCreationTokens: msg.Usage.CacheCreationInputTokens,
		OutputTokens:        msg.Usage.OutputTokens,
		WebFetches:          msg.Usage.ServerToolUse.WebFetchRequests,
	}
	c.totals.add(u)
	c.log.Info("claude call",
		"task_id", logID, "model", c.model, "stop_reason", string(msg.StopReason),
		"input_tokens", u.InputTokens, "cached_input_tokens", u.CacheReadTokens,
		"cache_creation_tokens", u.CacheCreationTokens, "output_tokens", u.OutputTokens,
		"web_fetches", u.WebFetches, "duration_ms", took.Milliseconds())
	for _, b := range msg.Content {
		if b.Type != "web_fetch_tool_result" {
			continue
		}
		r := b.AsWebFetchToolResult().Content
		if r.Type == "web_fetch_tool_result_error" {
			c.log.Warn("web fetch failed", "task_id", logID, "error_code", string(r.ErrorCode))
		} else {
			c.log.Info("web fetch", "task_id", logID, "url", r.URL)
		}
	}
}

// previousProposalMessage shows a proposal (the JSON of an assistant turn) as text: the non-empty fields, one per line
// in schema order. Text that is not a proposal is shown as it is.
func previousProposalMessage(raw string) string {
	var m map[string]json.RawMessage
	if json.Unmarshal([]byte(raw), &m) != nil {
		return "Your previous proposal:\n<previous_proposal>\n" + raw + "\n</previous_proposal>"
	}
	var b strings.Builder
	b.WriteString("Your previous proposal for this item (fields that are null, empty or false are left out):\n<previous_proposal>\n")
	for _, k := range proposalKeys {
		v := strings.ReplaceAll(strings.TrimSpace(string(m[k])), "</previous_proposal>", `<\/previous_proposal>`)
		if v == "" || v == "null" || v == "[]" || v == "false" {
			continue
		}
		fmt.Fprintf(&b, "%s: %s\n", k, v)
	}
	b.WriteString("</previous_proposal>")
	return b.String()
}

func rejectedMessage(err string) string {
	return "Your proposal was rejected: " + err + ". Return a corrected proposal."
}
