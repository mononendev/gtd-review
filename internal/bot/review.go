package bot

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/bwmarrin/discordgo"

	"github.com/mononendev/gtd-review/internal/review"
	"github.com/mononendev/gtd-review/internal/store"
)

const maxThreadName = 100

// StartReview opens a review of the Inbox: it creates the thread, posts the header, then one message per item in
// Inbox order. It returns when every item is posted. When a review is already open it returns that review with
// store.ErrReviewOpen and posts nothing.
func (b *Bot) StartReview(ctx context.Context, kind string) (store.Review, error) {
	return b.startReview(ctx, kind, nil)
}

// startReview is StartReview with a hook that runs once the thread exists (the slash command links it then).
func (b *Bot) startReview(ctx context.Context, kind string, onThread func(store.Review)) (rev store.Review, err error) {
	rev, err = b.st.StartReview(ctx, kind)
	if err != nil {
		if open, ok, oerr := b.st.OpenReview(ctx); err == store.ErrReviewOpen && oerr == nil && ok {
			return open, err
		}
		return store.Review{}, err
	}
	threadMade := false
	defer func() {
		if err == nil {
			return
		}
		if !threadMade {
			// Nothing to show: close the empty review so the next /review can start.
			if _, cerr := b.st.CloseReview(context.WithoutCancel(ctx), rev.ID, store.EndSuperseded); cerr != nil {
				b.log.Warn("bot: close failed review", "review_id", rev.ID, "err", cerr)
			}
			return
		}
		// The thread stays open so Alex sees how far it got; it must stay closable even when ctx is cancelled.
		bg := context.WithoutCancel(ctx)
		var comps []discordgo.MessageComponent
		if rev.HeaderMessageID == "" {
			comps = []discordgo.MessageComponent{row(btn("Done", customID(verbDone, rev.ID), discordgo.SecondaryButton))}
		} else {
			b.refreshHeaderLocked(bg, rev)
		}
		if _, perr := b.post(rev.DiscordThreadID, "⚠️ The review stopped early: "+truncate(err.Error(), 500), comps, nil); perr != nil {
			b.log.Warn("bot: post review failure", "err", perr)
		}
	}()

	rc, err := b.rv.LoadContext(ctx)
	if err != nil {
		return rev, err
	}
	items, err := b.rv.Inbox(ctx)
	if err != nil {
		return rev, err
	}
	overdue := "?"
	if tasks, terr := b.todo.ListTasksByFilter(ctx, "overdue"); terr != nil {
		b.log.Warn("bot: overdue count", "err", terr)
	} else {
		overdue = fmt.Sprint(len(tasks))
	}

	title := "Review"
	if kind == store.KindDaily {
		title = "Daily review"
	}
	name := truncate(fmt.Sprintf("📥 %s — %s · Inbox %d · Overdue %s",
		title, b.cfg.Now().In(b.cfg.Location).Format("Mon 2 Jan"), len(items), overdue), maxThreadName)
	thread, err := b.dc.ThreadStartComplex(b.cfg.ChannelID, &discordgo.ThreadStart{
		Name: name, AutoArchiveDuration: 10080, Type: discordgo.ChannelTypeGuildPublicThread,
	})
	if err != nil {
		return rev, fmt.Errorf("create thread: %w", err)
	}
	threadMade = true
	if err = b.st.SetReviewThread(ctx, rev.ID, thread.ID); err != nil {
		return rev, err
	}
	rev.DiscordThreadID = thread.ID
	headerID, err := b.post(thread.ID, fmt.Sprintf("Proposing %d items…", len(items)), nil, nil)
	if err != nil {
		return rev, fmt.Errorf("post header: %w", err)
	}
	if err = b.st.SetReviewHeaderMessage(ctx, rev.ID, headerID); err != nil {
		return rev, err
	}
	rev.HeaderMessageID = headerID
	if onThread != nil {
		onThread(rev)
	}

	state := rc.NewRuleState()
	for _, it := range items {
		if err = ctx.Err(); err != nil {
			return rev, err
		}
		prop, problem, perr := b.rv.ProposeItem(ctx, rc, it, state)
		var raw json.RawMessage
		if perr != nil {
			b.log.Warn("bot: propose", "task_id", it.Task.ID, "err", perr)
			problem = "proposer error: " + perr.Error()
		} else if raw, err = json.Marshal(prop); err != nil {
			return rev, err
		}
		var closed bool
		if closed, err = b.postItem(ctx, rev.ID, thread.ID, it, raw, problem); err != nil {
			return rev, err
		}
		if closed {
			return rev, nil // Done was tapped while proposing
		}
	}
	b.refreshHeaderLocked(ctx, rev)
	return rev, nil
}

// refreshHeaderLocked is refreshHeader for callers that do not hold the review lock.
func (b *Bot) refreshHeaderLocked(ctx context.Context, rev store.Review) {
	defer b.lockReview(rev.ID)()
	b.refreshHeader(ctx, rev)
}

// postItem stores one proposal and posts its message. closed is true when the review ended meanwhile (nothing posted).
func (b *Bot) postItem(ctx context.Context, reviewID int64, threadID string, it review.Item, raw json.RawMessage, problem string) (closed bool, err error) {
	defer b.lockReview(reviewID)()
	rev, err := b.st.GetReview(ctx, reviewID)
	if err != nil {
		return false, err
	}
	if rev.EndedAt != nil {
		return true, nil
	}
	added := it.Task.AddedAt
	row := store.Proposal{
		ReviewID: reviewID, Kind: "inbox", TodoistTaskID: it.Task.ID, TodoistProjectID: it.Task.ProjectID,
		RawContent: it.Capture, Fingerprint: it.Fingerprint, Proposal: raw, Problem: problem,
	}
	if !added.IsZero() {
		row.TaskAddedAt = &added
	}
	p, err := b.st.InsertProposal(ctx, row)
	if err != nil {
		return false, err
	}
	msgID, err := b.post(threadID, b.itemText(p), itemButtons(p, buttonOpts{}), nil)
	if err != nil {
		return false, fmt.Errorf("post item %d: %w", p.ID, err)
	}
	return false, b.st.SetProposalMessage(ctx, p.ID, msgID)
}

// refreshHeader rewrites the header with live counts and the review-level buttons.
func (b *Bot) refreshHeader(ctx context.Context, rev store.Review) {
	rev, err := b.st.GetReview(ctx, rev.ID)
	if err != nil {
		b.log.Warn("bot: refresh header", "err", err)
		return
	}
	props, err := b.st.ProposalsByReview(ctx, rev.ID)
	if err != nil {
		b.log.Warn("bot: refresh header", "err", err)
		return
	}
	var total, applied, gone, left, eligible int
	for _, p := range props {
		switch p.Status {
		case store.StatusStale:
			continue
		case store.StatusApplied:
			applied++
		case store.StatusGone:
			gone++
		case store.StatusSuperseded:
			left++
		}
		total++
		if eligibleForApplyAll(p, parseProposal(p)) {
			eligible++
		}
	}
	text := fmt.Sprintf("**Inbox review** · %d items", total)
	if applied > 0 {
		text += fmt.Sprintf(" · %d applied", applied)
	}
	if gone > 0 {
		text += fmt.Sprintf(" · %d gone", gone)
	}
	if rev.EndedAt != nil {
		text += fmt.Sprintf(" · %d left in Inbox\nReview done.", left)
		b.edit(rev.DiscordThreadID, rev.HeaderMessageID, text, nil)
		return
	}
	var btns []discordgo.MessageComponent
	if eligible > 0 {
		btns = append(btns, btn(fmt.Sprintf("✅ Apply all confident (%d)", eligible), customID(verbApplyAll, rev.ID), discordgo.SuccessButton))
	}
	// Step 8 adds [Next phase] here.
	btns = append(btns, btn("Done", customID(verbDone, rev.ID), discordgo.SecondaryButton))
	b.edit(rev.DiscordThreadID, rev.HeaderMessageID, text, []discordgo.MessageComponent{row(btns...)})
}
