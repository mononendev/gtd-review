package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"

	"github.com/spf13/cobra"

	"github.com/mononendev/gtd-review/internal/config"
	"github.com/mononendev/gtd-review/internal/proposer"
	"github.com/mononendev/gtd-review/internal/review"
	"github.com/mononendev/gtd-review/internal/todoist"
	"github.com/mononendev/gtd-review/internal/vault"
)

func reviewCmd() *cobra.Command {
	var dryRun, stdout bool
	cmd := &cobra.Command{
		Use:   "review --dry-run --stdout",
		Short: "Run one review and print the proposals; no Discord, no writes",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if !dryRun || !stdout {
				return errors.New("review: only --dry-run --stdout is supported")
			}
			cfg, err := config.Load(config.ReviewNeeds)
			if err != nil {
				return err
			}
			v, err := vault.Open(cfg.VaultPath)
			if err != nil {
				return err
			}
			loc, err := cfg.Location()
			if err != nil {
				return err
			}
			p := newProposer(cfg)
			r := review.New(todoist.New(cfg.TodoistToken), v, p, review.Options{Location: loc, SubtaskProjects: cfg.SubtaskProjects})
			return runReview(cmd.Context(), r, cmd.OutOrStdout())
		},
	}
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "propose only; never write to Todoist or the vault")
	cmd.Flags().BoolVar(&stdout, "stdout", false, "print the proposals to the terminal")
	return cmd
}

// runReview proposes for every Inbox item in order, sequentially, and prints per item the capture, the proposal and
// the rule result, then the token totals. It reads Todoist and the vault and writes nothing.
func runReview(ctx context.Context, r *review.Runner, out io.Writer) error {
	rc, err := r.LoadContext(ctx)
	if err != nil {
		return err
	}
	var warmed chan error
	if r.Warms() {
		warmed = make(chan error, 1)
		go func() { warmed <- r.Warm(ctx, rc) }()
	}
	items, err := r.Inbox(ctx)
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "Inbox: %d items\n", len(items))
	state := rc.NewRuleState()
	for i, it := range items {
		if err := ctx.Err(); err != nil {
			return err
		}
		fmt.Fprintf(out, "\n[%d/%d] %s\n", i+1, len(items), oneLine(it.Capture))
		p, problem, err := r.ProposeItem(ctx, rc, it, state)
		if err != nil {
			fmt.Fprintf(out, "  proposal: none\n  result: ❓ proposer error: %v\n", err)
			continue
		}
		fmt.Fprintf(out, "  proposal: %s\n  reason: %s\n", proposalLine(p), p.Reason)
		if p.AnsweredBy != "" {
			fmt.Fprintf(out, "  answered by: %s (local model unavailable)\n", p.AnsweredBy)
		}
		switch {
		case problem != "":
			fmt.Fprintf(out, "  result: ❓ %s\n", problem)
		case p.Action == proposer.ActionUnsure:
			fmt.Fprintf(out, "  result: ❓ question: %s\n", deref(p.Question))
		case p.Action == proposer.ActionProject:
			fmt.Fprintf(out, "  result: ok (no one-tap apply)\n")
		default:
			fmt.Fprintf(out, "  result: ok\n")
		}
	}
	if warmed != nil {
		if err := <-warmed; err != nil {
			slog.Warn("proposer warm-up", "err", err)
		}
	}
	u := r.Usage()
	slog.Info("review tokens", "calls", u.Calls, "input_tokens", u.InputTokens, "cached_input_tokens", u.CacheReadTokens,
		"cache_creation_tokens", u.CacheCreationTokens, "output_tokens", u.OutputTokens)
	fmt.Fprintf(out, "\n%s\n", tokensLine(u))
	return nil
}

// tokensLine renders the token totals of a run.
func tokensLine(u proposer.Usage) string {
	return fmt.Sprintf("tokens: %d calls, input %d, cached input %d (cache writes %d), output %d",
		u.Calls, u.InputTokens, u.CacheReadTokens, u.CacheCreationTokens, u.OutputTokens)
}

func oneLine(s string) string { return strings.Join(strings.Fields(s), " ") }

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// proposalLine renders a proposal on one line.
func proposalLine(p proposer.Proposal) string {
	parts := []string{p.Action}
	if p.Action == proposer.ActionNote && p.Note != nil {
		parts = append(parts, p.Note.Mode+" "+p.Note.Path)
	}
	if p.Title != nil {
		parts = append(parts, fmt.Sprintf("title %q", *p.Title))
	}
	if p.Project != nil {
		proj := *p.Project
		if p.Section != nil {
			proj += " / " + *p.Section
		}
		parts = append(parts, proj)
	}
	for _, l := range p.Labels {
		parts = append(parts, "@"+l)
	}
	if p.Next {
		parts = append(parts, "next")
	}
	if p.Priority != nil {
		parts = append(parts, *p.Priority)
	}
	if p.Due != nil {
		parts = append(parts, "due "+*p.Due)
	}
	if p.RelatedNote != nil {
		parts = append(parts, "related "+*p.RelatedNote)
	}
	if p.PlanDir != nil {
		parts = append(parts, "plan "+*p.PlanDir)
	}
	if len(p.FirstActions) > 0 {
		parts = append(parts, "first: "+strings.Join(p.FirstActions, "; "))
	}
	if p.Question != nil {
		parts = append(parts, fmt.Sprintf("question %q", *p.Question))
	}
	return strings.Join(parts, " · ")
}
