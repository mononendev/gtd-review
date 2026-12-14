package proposer

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"
)

// ErrLocalUnavailable marks a failure of the local endpoint itself: no connection, a timeout, or 429/5xx after retries.
var ErrLocalUnavailable = errors.New("local proposer unavailable")

const (
	localMaxTokens         = 4096
	localMaxTokensThinking = 16000
	localAttempts          = 3
	localDefaultBackoff    = 2 * time.Second
	localErrBodyBytes      = 300
	// localMaxBodyBytes caps a response body; a larger one counts as an unavailable endpoint.
	localMaxBodyBytes = 4 << 20
)

// LocalConfig configures the OpenAI-compatible (llama.cpp llama-server) proposer.
type LocalConfig struct {
	BaseURL        string        // OpenAI-compatible root, ending in /v1, no trailing slash
	Model          string        //
	APIKey         string        // optional; sent as Authorization: Bearer
	Timeout        time.Duration // per HTTP attempt
	EnableThinking bool
	HTTPClient     *http.Client  // nil: a new client with no client-level timeout
	RetryBackoff   time.Duration // 0: 2s; doubles per retry
}

// Local is the Proposer for an OpenAI-compatible chat completions endpoint. It sends temperature 0 and a json_schema
// response format, no tools, and needs the review's PromptContext in the context (WithPromptContext).
type Local struct {
	cfg    LocalConfig
	client *http.Client
	log    *slog.Logger

	totals usageTotals
}

var (
	_ Proposer      = (*Local)(nil)
	_ Chatter       = (*Local)(nil)
	_ Warmer        = (*Local)(nil)
	_ UsageReporter = (*Local)(nil)
)

// NewLocal returns a proposer for cfg.
func NewLocal(cfg LocalConfig) *Local {
	client := cfg.HTTPClient
	if client == nil {
		client = &http.Client{}
	}
	return &Local{cfg: cfg, client: client, log: slog.Default()}
}

// Totals returns the token usage summed over every call so far.
func (l *Local) Totals() Usage { return l.totals.get() }

// Propose implements Proposer.
func (l *Local) Propose(ctx context.Context, in ProposalInput) (Proposal, error) {
	return l.call(ctx, in, nil, "")
}

// Revise implements Proposer. history should start with the assistant's current proposal (see AssistantTurn).
func (l *Local) Revise(ctx context.Context, in ProposalInput, history []Turn, userMessage string) (Proposal, error) {
	return l.call(ctx, in, history, userMessage)
}

type chatMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type chatJSONSchema struct {
	Name   string         `json:"name"`
	Strict bool           `json:"strict"`
	Schema map[string]any `json:"schema"`
}

type chatResponseFormat struct {
	Type       string         `json:"type"`
	JSONSchema chatJSONSchema `json:"json_schema"`
}

type chatTemplateKwargs struct {
	EnableThinking bool `json:"enable_thinking"`
}

type chatRequest struct {
	Model              string              `json:"model"`
	Messages           []chatMessage       `json:"messages"`
	Temperature        float64             `json:"temperature"`
	MaxTokens          int                 `json:"max_tokens"`
	ResponseFormat     *chatResponseFormat `json:"response_format,omitempty"`
	ChatTemplateKwargs chatTemplateKwargs  `json:"chat_template_kwargs"`
	CachePrompt        bool                `json:"cache_prompt"`
	Stream             bool                `json:"stream"`
}

type chatResponse struct {
	Choices []struct {
		FinishReason string `json:"finish_reason"`
		Message      struct {
			Content string `json:"content"`
		} `json:"message"`
	} `json:"choices"`
	Usage struct {
		PromptTokens        int64 `json:"prompt_tokens"`
		CompletionTokens    int64 `json:"completion_tokens"`
		PromptTokensDetails struct {
			CachedTokens int64 `json:"cached_tokens"`
		} `json:"prompt_tokens_details"`
	} `json:"usage"`
	Timings *struct {
		CacheN      *int64   `json:"cache_n"`
		PromptN     *int64   `json:"prompt_n"`
		PromptMS    *float64 `json:"prompt_ms"`
		PredictedMS *float64 `json:"predicted_ms"`
	} `json:"timings"`
}

// jsonSchemaFormat returns the strict json_schema response format for schema.
func jsonSchemaFormat(name string, schema map[string]any) *chatResponseFormat {
	return &chatResponseFormat{
		Type:       "json_schema",
		JSONSchema: chatJSONSchema{Name: name, Strict: true, Schema: schema},
	}
}

// request builds a chat request; a nil format asks for free text.
func (l *Local) request(system, user string, format *chatResponseFormat) chatRequest {
	maxTok := localMaxTokens
	if l.cfg.EnableThinking {
		maxTok = localMaxTokensThinking
	}
	return chatRequest{
		Model: l.cfg.Model,
		Messages: []chatMessage{
			{Role: "system", Content: system},
			{Role: "user", Content: user},
		},
		Temperature:        0,
		MaxTokens:          maxTok,
		ResponseFormat:     format,
		ChatTemplateKwargs: chatTemplateKwargs{EnableThinking: l.cfg.EnableThinking},
		CachePrompt:        true,
	}
}

func (l *Local) call(ctx context.Context, in ProposalInput, history []Turn, correction string) (Proposal, error) {
	pc, texts, err := promptContextAndTexts(ctx, in, history, correction)
	if err != nil {
		return Proposal{}, err
	}
	req := l.request(BuildLocalSystemPrompt(*pc), strings.Join(texts, "\n\n"), jsonSchemaFormat("proposal", BuildSchema(*pc, in.Source)))
	text, err := l.answer(ctx, req, in.TaskID, "task "+in.TaskID)
	if err != nil {
		return Proposal{}, err
	}
	return parseAnswer(text, "local", in.TaskID)
}

// Chat implements Chatter.
func (l *Local) Chat(ctx context.Context, in ChatInput, history []ChatTurn, userMessage string) (ChatAnswer, error) {
	pc, ok := PromptContextFrom(ctx)
	if !ok {
		return ChatAnswer{}, errors.New("proposer: no prompt context in ctx (use WithPromptContext)")
	}
	req := l.request(BuildChatSystemPrompt(*pc, true), BuildChatUserMessage(in, history, userMessage), jsonSchemaFormat("chat", BuildChatSchema(*pc, in)))
	text, err := l.answer(ctx, req, in.LogID, in.LogID)
	if err != nil {
		return ChatAnswer{}, err
	}
	a, err := ParseChatAnswer([]byte(text))
	if err != nil {
		return ChatAnswer{}, fmt.Errorf("local chat answer for %s: %w", in.LogID, err)
	}
	return a, nil
}

// Warm implements Warmer: one request with the local system prompt, a one-token answer and no response format. The
// server keeps the prompt in its cache for the items that follow.
func (l *Local) Warm(ctx context.Context, pc PromptContext) error {
	req := l.request(BuildLocalSystemPrompt(pc), "Reply with OK.", nil)
	req.MaxTokens = 1
	_, err := l.post(ctx, req, "warm-up")
	return err
}

// ScanNotes implements NoteScanner. With no notes it returns nil without a call.
func (l *Local) ScanNotes(ctx context.Context, in ScanInput) ([]ScannedAction, error) {
	if len(in.Notes) == 0 {
		return nil, nil
	}
	req := l.request(scanSystemPrompt, scanUserMessage(in), jsonSchemaFormat("notes_scan", scanSchema(scanPaths(in.Notes))))
	text, err := l.answer(ctx, req, scanLogID, scanLogID)
	if err != nil {
		return nil, err
	}
	return decodeScan(text, "local")
}

// answer sends req and returns the JSON text of the answer. logID names the call in logs; what names it in errors.
func (l *Local) answer(ctx context.Context, req chatRequest, logID, what string) (string, error) {
	resp, err := l.post(ctx, req, logID)
	if err != nil {
		return "", err
	}
	if len(resp.Choices) == 0 {
		return "", fmt.Errorf("local model returned no text for %s", what)
	}
	ch := resp.Choices[0]
	switch ch.FinishReason {
	case "stop":
	case "length":
		return "", fmt.Errorf("local model hit max_tokens for %s", what)
	default:
		return "", fmt.Errorf("local model stopped with %q for %s", ch.FinishReason, what)
	}
	if ch.Message.Content == "" {
		return "", fmt.Errorf("local model returned no text for %s", what)
	}
	if !json.Valid([]byte(ch.Message.Content)) {
		return "", fmt.Errorf("local model returned invalid JSON for %s", what)
	}
	return ch.Message.Content, nil
}

// post sends body to /chat/completions with retries, records usage and logs the call.
func (l *Local) post(ctx context.Context, body chatRequest, logID string) (chatResponse, error) {
	payload, err := json.Marshal(body)
	if err != nil {
		return chatResponse{}, fmt.Errorf("local request for %s: %w", logID, err)
	}
	backoff := l.cfg.RetryBackoff
	if backoff <= 0 {
		backoff = localDefaultBackoff
	}
	var last error
	for attempt := 1; attempt <= localAttempts; attempt++ {
		start := time.Now()
		status, raw, timedOut, err := l.attempt(ctx, payload)
		switch {
		case err != nil:
			if ctx.Err() != nil {
				return chatResponse{}, fmt.Errorf("local request for %s: %w", logID, ctx.Err())
			}
			if timedOut {
				return chatResponse{}, fmt.Errorf("%w: request for task %s timed out after %s", ErrLocalUnavailable, logID, l.cfg.Timeout)
			}
			last = fmt.Errorf("%w: request for task %s failed: %v", ErrLocalUnavailable, logID, err)
		case status == http.StatusTooManyRequests || status >= 500:
			last = fmt.Errorf("%w: task %s got HTTP %d: %s", ErrLocalUnavailable, logID, status, snippet(raw))
		case status < 200 || status > 299:
			return chatResponse{}, fmt.Errorf("local endpoint returned HTTP %d for task %s: %s", status, logID, snippet(raw))
		default:
			var resp chatResponse
			if err := json.Unmarshal(raw, &resp); err != nil {
				return chatResponse{}, fmt.Errorf("local response for task %s: %w", logID, err)
			}
			l.record(logID, resp, time.Since(start), attempt)
			return resp, nil
		}
		if attempt == localAttempts {
			break
		}
		l.log.Warn("local call failed; retrying", "task_id", logID, "attempt", attempt, "err", last)
		t := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			t.Stop()
			return chatResponse{}, fmt.Errorf("local request for %s: %w", logID, ctx.Err())
		case <-t.C:
		}
		backoff *= 2
	}
	return chatResponse{}, last
}

// attempt runs one HTTP request under the per-attempt timeout and returns the status and the whole body. timedOut
// is true when the attempt's own deadline ended it (not a dial timeout inside the transport, which is retried).
func (l *Local) attempt(ctx context.Context, payload []byte) (status int, raw []byte, timedOut bool, err error) {
	attemptCtx := ctx
	if l.cfg.Timeout > 0 {
		var cancel context.CancelFunc
		attemptCtx, cancel = context.WithTimeout(ctx, l.cfg.Timeout)
		defer cancel()
	}
	defer func() {
		timedOut = err != nil && ctx.Err() == nil && attemptCtx.Err() == context.DeadlineExceeded
	}()
	req, err := http.NewRequestWithContext(attemptCtx, http.MethodPost, l.cfg.BaseURL+"/chat/completions", bytes.NewReader(payload))
	if err != nil {
		return 0, nil, false, err
	}
	req.Header.Set("Content-Type", "application/json")
	if l.cfg.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+l.cfg.APIKey)
	}
	res, err := l.client.Do(req)
	if err != nil {
		return 0, nil, false, err
	}
	defer res.Body.Close()
	raw, err = io.ReadAll(io.LimitReader(res.Body, localMaxBodyBytes+1))
	if err != nil {
		return 0, nil, false, err
	}
	if len(raw) > localMaxBodyBytes {
		return 0, nil, false, fmt.Errorf("response larger than %d bytes", localMaxBodyBytes)
	}
	return res.StatusCode, raw, false, nil
}

func snippet(b []byte) string {
	if len(b) > localErrBodyBytes {
		b = b[:localErrBodyBytes]
	}
	return string(b)
}

// record adds one call to the totals and logs it.
func (l *Local) record(logID string, resp chatResponse, took time.Duration, attempt int) {
	cached := resp.Usage.PromptTokensDetails.CachedTokens
	u := Usage{
		Calls:           1,
		InputTokens:     resp.Usage.PromptTokens - cached,
		CacheReadTokens: cached,
		OutputTokens:    resp.Usage.CompletionTokens,
	}
	finish := ""
	if len(resp.Choices) > 0 {
		finish = resp.Choices[0].FinishReason
	}
	args := []any{
		"task_id", logID, "model", l.cfg.Model, "finish_reason", finish,
		"prompt_tokens", resp.Usage.PromptTokens, "cached_tokens", cached,
		"completion_tokens", resp.Usage.CompletionTokens,
	}
	if t := resp.Timings; t != nil {
		if t.PromptN != nil {
			u.InputTokens = *t.PromptN
		}
		if t.CacheN != nil {
			u.CacheReadTokens = *t.CacheN
			args = append(args, "cache_n", *t.CacheN)
		}
		if t.PromptN != nil {
			args = append(args, "prompt_n", *t.PromptN)
		}
		if t.PromptMS != nil {
			args = append(args, "prompt_ms", *t.PromptMS)
		}
		if t.PredictedMS != nil {
			args = append(args, "predicted_ms", *t.PredictedMS)
		}
	}
	args = append(args, "duration_ms", took.Milliseconds(), "attempt", attempt)
	l.totals.add(u)
	l.log.Info("local call", args...)
}
