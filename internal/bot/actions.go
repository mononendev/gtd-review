package bot

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/bwmarrin/discordgo"

	"github.com/mononendev/gtd-review/internal/apply"
	"github.com/mononendev/gtd-review/internal/proposer"
	"github.com/mononendev/gtd-review/internal/store"
	"github.com/mononendev/gtd-review/internal/todoist"
)

// lookupFailed answers a failed lookup behind a button: ErrNotFound is a button for a row that is gone, anything
// else is a fault, which is logged and shown.
func (b *Bot) lookupFailed(i *discordgo.Interaction, what string, err error) {
	if errors.Is(err, store.ErrNotFound) {
		b.followup(i, "I do not know that "+what+" any more.")
		return
	}
	b.log.Error("bot: look up "+what, "err", err)
	b.followup(i, "Internal error: "+err.Error())
}

// open reports whether an item still takes taps and corrections.
func open(status string) bool { return status == store.StatusProposed || status == store.StatusFailed }

// onApply handles ✅, 💤, 🗑 and Keep today for one item.
func (b *Bot) onApply(ctx context.Context, i *discordgo.Interaction, proposalID int64, kind apply.Kind, retry bool) {
	b.onApplyReq(ctx, i, apply.Request{ProposalID: proposalID, Kind: kind, Retry: retry})
}

// onApplyReq applies one item, then lets the review move on when that was its last open item.
func (b *Bot) onApplyReq(ctx context.Context, i *discordgo.Interaction, req apply.Request) {
	if reviewID, ok := b.applyTap(ctx, i, req); ok {
		b.advance(ctx, reviewID)
	}
}

// applyTap runs the apply under the review lock and refreshes the header. ok is false when nothing changed.
func (b *Bot) applyTap(ctx context.Context, i *discordgo.Interaction, req apply.Request) (reviewID int64, ok bool) {
	p, err := b.st.GetProposal(ctx, req.ProposalID)
	if err != nil {
		b.lookupFailed(i, "item", err)
		return 0, false
	}
	if p.Kind == store.ProposalCapture {
		b.applyCapture(ctx, i, req)
		return 0, false // a capture belongs to no review
	}
	defer b.lockReview(p.ReviewID)()
	res, err := b.applyLocked(ctx, req)
	if err != nil {
		b.log.Error("bot: apply", "proposal_id", req.ProposalID, "kind", req.Kind, "err", err)
		b.followup(i, "Internal error while applying: "+err.Error())
	}
	if res.Status == apply.StatusDuplicate {
		return 0, false
	}
	rev, err := b.st.GetReview(ctx, p.ReviewID)
	if err != nil {
		b.log.Error("bot: get review", "review_id", p.ReviewID, "err", err)
		return 0, false
	}
	b.refreshHeader(ctx, rev)
	return p.ReviewID, true
}

// applyLocked runs one apply and shows the result on the item's message. The caller holds the review lock and
// refreshes the header. The error is an infrastructure fault.
func (b *Bot) applyLocked(ctx context.Context, req apply.Request) (apply.Result, error) {
	res, err := b.ap.Apply(ctx, req)
	if err != nil {
		return res, err
	}
	if res.Status == apply.StatusDuplicate {
		return res, nil
	}
	p, err := b.st.GetProposal(ctx, req.ProposalID)
	if err != nil {
		return res, err
	}
	rev, err := b.st.GetReview(ctx, p.ReviewID)
	if err != nil {
		return res, err
	}
	thread := rev.DiscordThreadID
	if (res.Status == apply.StatusApplied || res.Status == apply.StatusGone) &&
		rev.DiscussProposalID != nil && *rev.DiscussProposalID == p.ID {
		// The item is finished: a pending Discuss must not swallow the next message.
		if err := b.st.SetDiscussProposal(ctx, rev.ID, nil); err != nil {
			b.log.Warn("bot: clear discuss", "err", err)
		}
	}
	switch res.Status {
	case apply.StatusApplied, apply.StatusFailed, apply.StatusRefused, apply.StatusGone:
		b.showResult(thread, p, req, res, resultLines(res, req.Kind))
	case apply.StatusStale:
		return res, b.restale(ctx, rev, p, res)
	default:
		return res, fmt.Errorf("apply returned unknown status %q", res.Status)
	}
	return res, nil
}

// showResult edits an item's message to show an apply result: Applied and Gone take the buttons away, Failed leads
// with Retry (repeating req), Refused drops the apply button. lines is the result text under the item.
func (b *Bot) showResult(channelID string, p store.Proposal, req apply.Request, res apply.Result, lines string) {
	var comps []discordgo.MessageComponent
	switch res.Status {
	case apply.StatusFailed:
		comps = b.buttons(p, buttonOpts{Retry: true, RetryKind: req.Kind, RetryDate: req.DueDate})
	case apply.StatusRefused:
		comps = b.buttons(p, buttonOpts{NoApply: true})
	}
	b.edit(channelID, p.DiscordMessageID, compose(b.itemText(p), lines), comps)
}

// restale shows an item again after its task changed in Todoist.
func (b *Bot) restale(ctx context.Context, rev store.Review, old store.Proposal, res apply.Result) error {
	if res.Task == nil {
		return errors.New("apply reported a stale item without the fresh task")
	}
	restale := viewOf(old.Kind).restale
	if restale == nil {
		return fmt.Errorf("a %s item cannot go stale", old.Kind)
	}
	return restale(b, ctx, rev, old, res)
}

// restaleInbox proposes again for a task that changed in Todoist and replaces the item's message.
func (b *Bot) restaleInbox(ctx context.Context, rev store.Review, old store.Proposal, res apply.Result) error {
	fp := todoist.Fingerprint(*res.Task)
	raw, problem := b.reproposal(ctx, old.Kind, *res.Task)
	// The write must complete even when the bot is shutting down, or the row stays applying.
	bg := context.WithoutCancel(ctx)
	np, err := b.st.MarkStale(bg, old.ID, fp, res.Task.Content, raw, problem)
	if err != nil {
		// Leave the item retryable instead of stuck in applying.
		if ferr := b.st.FinishApply(bg, old.ID, store.StatusFailed, ""); ferr != nil {
			b.log.Error("bot: release stale item", "proposal_id", old.ID, "err", ferr)
		}
		return fmt.Errorf("mark stale: %w", err)
	}
	if turns, terr := b.st.Turns(bg, np.ID); terr != nil {
		b.log.Warn("bot: read turns", "proposal_id", np.ID, "err", terr)
	} else if len(turns) > 0 && len(raw) > 0 {
		// The conversation must end with the proposal now on screen.
		if err := b.st.AddTurn(bg, np.ID, "assistant", string(raw)); err != nil {
			b.log.Warn("bot: add turn", "proposal_id", np.ID, "err", err)
		}
	}
	b.edit(rev.DiscordThreadID, np.DiscordMessageID, compose("🔄 changed in Todoist, re-proposed", b.itemText(np)),
		b.buttons(np, buttonOpts{}))
	return nil
}

// reproposal asks the proposer about a changed task. A failure becomes a problem on a proposal-less row, so the
// stale row is still replaced and Alex can discuss or trash it.
func (b *Bot) reproposal(ctx context.Context, kind string, t todoist.Task) (json.RawMessage, string) {
	item := viewOf(kind).item
	if item == nil {
		return nil, "could not re-propose: a " + kind + " item has no proposer input"
	}
	it, err := item(b, ctx, t)
	if err != nil {
		return nil, "could not re-propose: " + err.Error()
	}
	rc, err := b.rv.LoadContext(ctx)
	if err != nil {
		return nil, "could not re-propose: " + err.Error()
	}
	rc.Prompt.PlanDirs = b.planDirs(ctx)
	prop, problem, err := b.rv.ProposeItem(ctx, rc, it, rc.NewRuleState())
	if err != nil {
		return nil, "proposer error: " + err.Error()
	}
	raw, err := json.Marshal(prop)
	if err != nil {
		return nil, "could not re-propose: " + err.Error()
	}
	return raw, problem
}

// onDiscuss arms the review so that the next non-reply message revises this item.
func (b *Bot) onDiscuss(ctx context.Context, i *discordgo.Interaction, proposalID int64) {
	p, err := b.st.GetProposal(ctx, proposalID)
	if err != nil {
		b.lookupFailed(i, "item", err)
		return
	}
	if p.Kind == store.ProposalCapture {
		if !open(p.Status) {
			b.followup(i, "That capture is already "+p.Status+".")
			return
		}
		b.followup(i, captureDiscussPrompt)
		return
	}
	defer b.lockReview(p.ReviewID)()
	p, err = b.st.GetProposal(ctx, proposalID)
	if err != nil {
		b.lookupFailed(i, "item", err)
		return
	}
	if viewOf(p.Kind).item == nil {
		b.followup(i, onlyInboxText)
		return
	}
	if !open(p.Status) {
		b.followup(i, "That item is already "+p.Status+".")
		return
	}
	if err := b.st.SetDiscussProposal(ctx, p.ReviewID, &p.ID); err != nil {
		b.log.Error("bot: set discuss proposal", "err", err)
		b.followup(i, "Could not start the discussion: "+err.Error())
		return
	}
	b.followup(i, discussPrompt)
}

// onApplyAll applies every eligible item of the review, one after the other. A failure does not stop the rest.
func (b *Bot) onApplyAll(ctx context.Context, i *discordgo.Interaction, reviewID int64) {
	if b.applyAll(ctx, i, reviewID) {
		b.advance(ctx, reviewID)
	}
}

// applyAll applies the eligible items under the review lock. It reports whether it ran.
func (b *Bot) applyAll(ctx context.Context, i *discordgo.Interaction, reviewID int64) bool {
	defer b.lockReview(reviewID)()
	rev, err := b.st.GetReview(ctx, reviewID)
	if err != nil {
		b.lookupFailed(i, "review", err)
		return false
	}
	if rev.EndedAt != nil {
		b.followup(i, "That review is closed.")
		return false
	}
	props, err := b.st.ProposalsByReview(ctx, reviewID)
	if err != nil {
		b.log.Error("bot: list proposals", "err", err)
		b.followup(i, "Could not list the items: "+err.Error())
		return false
	}
	counts := map[apply.Status]int{}
	faults := 0
	for _, p := range props {
		if !eligibleForApplyAll(p, parseProposal(p)) {
			continue
		}
		res, err := b.applyLocked(ctx, apply.Request{ProposalID: p.ID, Kind: apply.KindApply})
		if err != nil {
			b.log.Error("bot: apply all", "proposal_id", p.ID, "err", err)
			faults++
			continue
		}
		counts[res.Status]++
	}
	b.refreshHeader(ctx, rev)
	msg := fmt.Sprintf("Apply all: %d applied", counts[apply.StatusApplied])
	for _, s := range []apply.Status{apply.StatusFailed, apply.StatusStale, apply.StatusGone, apply.StatusRefused} {
		if counts[s] > 0 {
			msg += fmt.Sprintf(", %d %s", counts[s], s)
		}
	}
	if faults > 0 {
		msg += fmt.Sprintf(", %d internal errors (see the log)", faults)
	}
	b.followup(i, msg)
	return true
}

// onDone closes the review. Open items lose their buttons and say what happened to them. A review in phase 2 gets
// its wrap-up.
func (b *Bot) onDone(ctx context.Context, i *discordgo.Interaction, reviewID int64) {
	defer b.lockReview(reviewID)()
	left, err := b.st.CloseReview(ctx, reviewID, store.EndDone)
	if errors.Is(err, store.ErrNotFound) {
		b.followup(i, "That review is already closed.")
		return
	}
	if err != nil {
		b.log.Error("bot: close review", "err", err)
		b.followup(i, "Could not close the review: "+err.Error())
		return
	}
	rev, err := b.st.GetReview(ctx, reviewID)
	if err != nil {
		b.log.Error("bot: get review", "err", err)
		return
	}
	for _, p := range left {
		b.edit(rev.DiscordThreadID, p.DiscordMessageID, compose(b.itemText(p), viewOf(p.Kind).left), nil)
	}
	b.refreshHeader(ctx, rev)
	if rev.Phase > 1 {
		b.wrapUp(ctx, rev, len(left))
	}
}

// revise sends a correction for one item to the proposer and edits the item's message in place. The caller holds the
// review lock. Both turns are stored only after the proposer answered, so a failed call leaves no half conversation.
func (b *Bot) revise(ctx context.Context, proposalID int64, text string) (reply string, err error) {
	p, err := b.st.GetProposal(ctx, proposalID)
	if err != nil {
		return "", err
	}
	item := viewOf(p.Kind).item
	if item == nil {
		return "", errors.New(onlyInboxText)
	}
	if !open(p.Status) {
		return "", fmt.Errorf("the item is already %s", p.Status)
	}
	task, err := b.todo.GetTask(ctx, p.TodoistTaskID)
	if err != nil {
		return "", fmt.Errorf("fetch the task: %w", err)
	}
	it, err := item(b, ctx, task)
	if err != nil {
		return "", err
	}
	rc, err := b.rv.LoadContext(ctx)
	if err != nil {
		return "", err
	}
	rc.Prompt.PlanDirs = b.planDirs(ctx)
	history, seed, err := b.conversation(ctx, p)
	if err != nil {
		return "", err
	}
	prop, problem, err := b.rv.ReviseItem(ctx, rc, it, history, text, rc.NewRuleState())
	if err != nil {
		return "", err
	}
	raw, err := json.Marshal(prop)
	if err != nil {
		return "", err
	}
	if err := b.st.UpdateProposal(ctx, proposalID, raw, problem); err != nil {
		return "", err
	}
	if err := b.recordTurns(ctx, proposalID, seed, text, raw); err != nil {
		return "", err
	}
	p, err = b.st.GetProposal(ctx, proposalID)
	if err != nil {
		return "", err
	}
	rev, err := b.st.GetReview(ctx, p.ReviewID)
	if err != nil {
		return "", err
	}
	b.edit(rev.DiscordThreadID, p.DiscordMessageID, b.itemText(p), b.buttons(p, buttonOpts{}))
	b.refreshHeader(ctx, rev)
	return replyText(prop, problem), nil
}

// conversation returns the stored turns of a proposal as proposer history. Before the first correction the history
// is the proposal on screen as the assistant's turn; seed is that turn, to be stored with the first correction.
func (b *Bot) conversation(ctx context.Context, p store.Proposal) (history []proposer.Turn, seed *proposer.Turn, err error) {
	turns, err := b.st.Turns(ctx, p.ID)
	if err != nil {
		return nil, nil, err
	}
	if len(turns) == 0 {
		if cur := parseProposal(p); cur != nil {
			t, err := proposer.AssistantTurn(*cur)
			if err != nil {
				return nil, nil, err
			}
			seed = &t
			history = append(history, t)
		}
	}
	for _, t := range turns {
		history = append(history, proposer.Turn{Role: t.Role, Content: t.Content})
	}
	return history, seed, nil
}

// recordTurns stores the seed (when there is one), the correction and the new proposal.
func (b *Bot) recordTurns(ctx context.Context, proposalID int64, seed *proposer.Turn, text string, raw json.RawMessage) error {
	if seed != nil {
		if err := b.st.AddTurn(ctx, proposalID, seed.Role, seed.Content); err != nil {
			return err
		}
	}
	if err := b.st.AddTurn(ctx, proposalID, "user", text); err != nil {
		return err
	}
	return b.st.AddTurn(ctx, proposalID, "assistant", string(raw))
}

func init() {
	for verb, kind := range map[string]apply.Kind{
		verbApply: apply.KindApply, verbSomeday: apply.KindSomeday, verbTrash: apply.KindTrash,
	} {
		registerComponent(verb, componentHandler{run: func(b *Bot, ctx context.Context, i *discordgo.Interaction, id int64, _ string) {
			b.onApply(ctx, i, id, kind, false)
		}})
	}
	registerComponent(verbRetry, componentHandler{run: func(b *Bot, ctx context.Context, i *discordgo.Interaction, id int64, extra string) {
		kind, date, _ := strings.Cut(extra, ":")
		if kind == "" {
			kind = string(apply.KindApply)
		}
		req := apply.Request{ProposalID: id, Kind: apply.Kind(kind), DueDate: date, Retry: true}
		p, err := b.st.GetProposal(ctx, id)
		if err != nil {
			b.lookupFailed(i, "item", err)
			return
		}
		if fill := viewOf(p.Kind).retryRequest; fill != nil {
			fill(p, &req)
		}
		b.onApplyReq(ctx, i, req)
	}})
	registerComponent(verbDiscuss, componentHandler{run: func(b *Bot, ctx context.Context, i *discordgo.Interaction, id int64, _ string) {
		b.onDiscuss(ctx, i, id)
	}})
	registerComponent(verbApplyAll, componentHandler{run: func(b *Bot, ctx context.Context, i *discordgo.Interaction, id int64, _ string) {
		b.onApplyAll(ctx, i, id)
	}})
	registerComponent(verbDone, componentHandler{run: func(b *Bot, ctx context.Context, i *discordgo.Interaction, id int64, _ string) {
		b.onDone(ctx, i, id)
	}})
}
