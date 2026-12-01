package bot

import (
	"context"

	"github.com/bwmarrin/discordgo"

	"github.com/mononendev/gtd-review/internal/store"
)

// closeLines maps the outcome of a no-write close to the line under the item.
var closeLines = map[string]string{
	store.OutcomeKept:    "✔ kept",
	store.OutcomeSkipped: "⏭ skipped",
	"":                   "✔ done",
}

// closeNone stands for the empty outcome in a custom ID.
const closeNone = "none"

// closeID is the custom ID of a button that closes an item with no Todoist write: "close:<proposalID>:<outcome>".
func closeID(proposalID int64, outcome string) string {
	if outcome == "" {
		outcome = closeNone
	}
	return customID(verbClose, proposalID, outcome)
}

// closeItem closes an open item with no Todoist write and shows line under it. A tap on an item that is not open any
// more does nothing. When it was the review's last open item, the review moves on.
func (b *Bot) closeItem(ctx context.Context, i *discordgo.Interaction, proposalID int64, outcome, line string) {
	reviewID, ok := b.closeLocked(ctx, i, proposalID, outcome, line)
	if ok {
		b.advance(ctx, reviewID)
	}
}

func (b *Bot) closeLocked(ctx context.Context, i *discordgo.Interaction, proposalID int64, outcome, line string) (reviewID int64, ok bool) {
	p, err := b.st.GetProposal(ctx, proposalID)
	if err != nil {
		b.lookupFailed(i, "item", err)
		return 0, false
	}
	defer b.lockReview(p.ReviewID)()
	p, closed, err := b.st.CloseItem(ctx, proposalID, outcome)
	if err != nil {
		b.log.Error("bot: close item", "proposal_id", proposalID, "err", err)
		b.followup(i, "Internal error while closing: "+err.Error())
		return 0, false
	}
	if !closed {
		return 0, false // a duplicate tap
	}
	rev, err := b.st.GetReview(ctx, p.ReviewID)
	if err != nil {
		b.log.Error("bot: get review", "review_id", p.ReviewID, "err", err)
		return 0, false
	}
	if rev.DiscussProposalID != nil && *rev.DiscussProposalID == p.ID {
		// The item is finished: a pending Discuss must not swallow the next message.
		if err := b.st.SetDiscussProposal(ctx, rev.ID, nil); err != nil {
			b.log.Warn("bot: clear discuss", "err", err)
		}
	}
	b.edit(rev.DiscordThreadID, p.DiscordMessageID, compose(b.itemText(p), line), nil)
	b.refreshHeader(ctx, rev)
	return p.ReviewID, true
}

func init() {
	registerComponent(verbClose, componentHandler{run: func(b *Bot, ctx context.Context, i *discordgo.Interaction, id int64, extra string) {
		outcome := extra
		if outcome == closeNone {
			outcome = ""
		}
		line, ok := closeLines[outcome]
		if !ok {
			b.followup(i, "Unknown close action.")
			return
		}
		b.closeItem(ctx, i, id, outcome, line)
	}})
}
