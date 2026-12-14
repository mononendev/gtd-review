package proposer

import (
	"context"
	"errors"
	"log/slog"
)

// AnsweredByClaude is the Proposal.AnsweredBy value for a proposal the Claude secondary gave.
const AnsweredByClaude = "claude"

// Fallback asks Primary; when Primary fails with ErrLocalUnavailable it asks Secondary and sets AnsweredBy.
type Fallback struct {
	primary   *Local
	secondary *Claude
	log       *slog.Logger
}

var (
	_ Proposer      = (*Fallback)(nil)
	_ Chatter       = (*Fallback)(nil)
	_ NoteScanner   = (*Fallback)(nil)
	_ Warmer        = (*Fallback)(nil)
	_ UsageReporter = (*Fallback)(nil)
)

// NewFallback returns a proposer that asks primary and falls back to secondary when the local endpoint is down.
func NewFallback(primary *Local, secondary *Claude) *Fallback {
	return &Fallback{primary: primary, secondary: secondary, log: slog.Default()}
}

// Totals returns the token usage of both proposers, summed field by field.
func (f *Fallback) Totals() Usage { return f.primary.Totals().Add(f.secondary.Totals()) }

// Warm implements Warmer: it warms the primary only. Claude caches on its own.
func (f *Fallback) Warm(ctx context.Context, pc PromptContext) error { return f.primary.Warm(ctx, pc) }

// Propose implements Proposer.
func (f *Fallback) Propose(ctx context.Context, in ProposalInput) (Proposal, error) {
	p, err := f.primary.Propose(ctx, in)
	if !errors.Is(err, ErrLocalUnavailable) {
		return p, err
	}
	f.warn(in.TaskID, err)
	return f.mark(f.secondary.Propose(ctx, in))
}

// Revise implements Proposer.
func (f *Fallback) Revise(ctx context.Context, in ProposalInput, history []Turn, userMessage string) (Proposal, error) {
	p, err := f.primary.Revise(ctx, in, history, userMessage)
	if !errors.Is(err, ErrLocalUnavailable) {
		return p, err
	}
	f.warn(in.TaskID, err)
	return f.mark(f.secondary.Revise(ctx, in, history, userMessage))
}

// Chat implements Chatter.
func (f *Fallback) Chat(ctx context.Context, in ChatInput, history []ChatTurn, userMessage string) (ChatAnswer, error) {
	a, err := f.primary.Chat(ctx, in, history, userMessage)
	if !errors.Is(err, ErrLocalUnavailable) {
		return a, err
	}
	f.warn(in.LogID, err)
	a, err = f.secondary.Chat(ctx, in, history, userMessage)
	if err == nil {
		a.AnsweredBy = AnsweredByClaude
	}
	return a, err
}

// ScanNotes implements NoteScanner. Scan output has no proposal, so nothing is marked.
func (f *Fallback) ScanNotes(ctx context.Context, in ScanInput) ([]ScannedAction, error) {
	a, err := f.primary.ScanNotes(ctx, in)
	if !errors.Is(err, ErrLocalUnavailable) {
		return a, err
	}
	f.warn(scanLogID, err)
	return f.secondary.ScanNotes(ctx, in)
}

func (f *Fallback) warn(taskID string, err error) {
	f.log.Warn("local proposer unavailable; asking claude", "task_id", taskID, "err", err)
}

func (f *Fallback) mark(p Proposal, err error) (Proposal, error) {
	if err == nil {
		p.AnsweredBy = AnsweredByClaude
	}
	return p, err
}
