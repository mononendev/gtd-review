package bot

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/bwmarrin/discordgo"

	"github.com/mononendev/gtd-review/internal/apply"
	"github.com/mononendev/gtd-review/internal/proposer"
	"github.com/mononendev/gtd-review/internal/store"
)

// Weekly review phase 5: Claude lists the actions in the last 7 daily notes that no task covers yet. Each one goes
// to the Inbox or is skipped; the notes are never changed.

const verbToInbox = "toinbox"

func notesText(_ *Bot, p store.Proposal) string {
	text := "📓 **" + truncate(oneLine(p.RawContent), maxCapture) + "**"
	var a struct {
		NotePath string `json:"note_path"`
		Quote    string `json:"quote"`
	}
	if len(p.Proposal) > 0 && json.Unmarshal(p.Proposal, &a) == nil {
		text += "\n→ from " + a.NotePath + "\n> " + truncate(oneLine(a.Quote), maxCapture)
	}
	return truncate(text, maxItemText)
}

func notesButtons(_ *Bot, p store.Proposal, o buttonOpts) []discordgo.MessageComponent {
	var cs []discordgo.MessageComponent
	if o.Retry {
		cs = append(cs, retryBtn(p, o))
	}
	cs = append(cs,
		btn("📥 Inbox", customID(verbToInbox, p.ID), discordgo.SuccessButton),
		keepBtn(closeID(p.ID, store.OutcomeSkipped), "Skip"),
	)
	return []discordgo.MessageComponent{row(cs...)}
}

func notesPrepare(b *Bot, ctx context.Context, rev store.Review) (func(ctx context.Context) error, error) {
	actions, paths, err := b.rv.ScanDailyNotes(ctx)
	if err != nil {
		return nil, fmt.Errorf("scan daily notes: %w", err)
	}
	return func(ctx context.Context) error {
		head := "**Phase 5 · Daily notes** — no daily notes in the last 7 days."
		switch {
		case len(paths) > 0 && len(actions) == 0:
			head = fmt.Sprintf("**Phase 5 · Daily notes** — nothing untracked in %s.", plural(len(paths), "note"))
		case len(actions) > 0:
			head = fmt.Sprintf("**Phase 5 · Daily notes** — %s from %s. The notes are not changed.",
				plural(len(actions), "candidate"), plural(len(paths), "note"))
		}
		if !b.sayIfOpen(ctx, rev.ID, rev.DiscordThreadID, head) {
			return nil
		}
		for _, a := range actions {
			raw, merr := json.Marshal(a)
			if merr != nil {
				return merr
			}
			cand := store.Proposal{ReviewID: rev.ID, Kind: store.ProposalNotesCandidate, RawContent: a.Text, Proposal: raw}
			closed, perr := b.insertAndPost(ctx, rev.DiscordThreadID, cand)
			if perr != nil || closed {
				return perr
			}
		}
		return nil
	}, nil
}

func init() {
	registerPhase(store.KindWeekly, 5, phase{name: "Daily notes", prepare: notesPrepare})
	registerKind(store.ProposalNotesCandidate, kindView{
		text: notesText, buttons: notesButtons, left: "_not added_",
		chat: noTaskChat("A line from a recent daily note that may be an untracked action. Alex adds it as a task or skips it.",
			[]string{proposer.ChatOpCreateTask, proposer.ChatOpCloseItem}),
	})
	registerComponent(verbToInbox, componentHandler{run: func(b *Bot, ctx context.Context, i *discordgo.Interaction, id int64, _ string) {
		b.onApply(ctx, i, id, apply.KindToInbox)
	}})
}
