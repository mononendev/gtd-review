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
	"github.com/mononendev/gtd-review/internal/review"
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

// onApply handles ✅, ✔, 💤, 🗑 and Keep today for one item.
func (b *Bot) onApply(ctx context.Context, i *discordgo.Interaction, proposalID int64, kind apply.Kind) {
	b.onApplyReq(ctx, i, apply.Request{ProposalID: proposalID, Kind: kind})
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
	if p.Kind == store.ProposalAssistResult {
		b.applyAssist(ctx, i, req)
		return 0, false // an assist result belongs to no review
	}
	defer b.lockReview(p.ReviewID)()
	res, err := b.applyLocked(ctx, req)
	if err != nil {
		b.log.Error("bot: apply", "proposal_id", req.ProposalID, "kind", req.Kind, "err", err)
		b.followup(i, "Internal error while applying: "+err.Error())
		return 0, false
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
// refreshes the header. The error is for a failed apply, a failed re-proposal and an unknown status; when only the
// lookups that render the result fail, the apply stands: the failure is logged and the result returned.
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
		b.log.Error("bot: render apply result: get proposal", "proposal_id", req.ProposalID, "err", err)
		return res, nil
	}
	rev, err := b.st.GetReview(ctx, p.ReviewID)
	if err != nil {
		b.log.Error("bot: render apply result: get review", "review_id", p.ReviewID, "err", err)
		return res, nil
	}
	thread := rev.DiscordThreadID
	if res.Status == apply.StatusApplied || res.Status == apply.StatusGone {
		b.clearDiscuss(ctx, rev, p.ID)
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

// showResult edits an item's message to show an apply result. lines is the result text under the item.
func (b *Bot) showResult(channelID string, p store.Proposal, req apply.Request, res apply.Result, lines string) {
	b.edit(channelID, p.DiscordMessageID, compose(b.itemText(p), lines), b.resultButtons(p, req, res))
}

// resultButtons is the button row an apply result leaves on an item: Applied and Gone take the buttons away, Failed
// leads with Retry (repeating req), Refused drops the apply button.
func (b *Bot) resultButtons(p store.Proposal, req apply.Request, res apply.Result) []discordgo.MessageComponent {
	// The plan message owns Retry, and the item keeps its normal buttons.
	if req.Kind == apply.KindActions && (res.Status == apply.StatusFailed || res.Status == apply.StatusRefused) {
		return b.buttons(p, buttonOpts{})
	}
	switch res.Status {
	case apply.StatusFailed:
		return b.buttons(p, buttonOpts{Retry: true, RetryKind: req.Kind, RetryDate: req.DueDate})
	case apply.StatusRefused:
		return b.buttons(p, buttonOpts{NoApply: true})
	}
	return nil
}

// postFailedRow posts a message for a row whose apply did not succeed and that never had one (brain dump lines,
// vault link fixes): the row stays open, so it needs buttons. Failed leads with Retry, Refused drops the apply
// button. A gone row is already closed and shows nothing.
func (b *Bot) postFailedRow(ctx context.Context, rev store.Review, p store.Proposal, req apply.Request, res apply.Result) {
	if res.Status == apply.StatusGone {
		return
	}
	text := compose(b.itemText(p), resultLines(res, req.Kind))
	msgID, err := b.post(rev.DiscordThreadID, text, b.resultButtons(p, req, res), nil)
	if err != nil {
		b.log.Warn("bot: post failed row", "proposal_id", p.ID, "err", err)
		return
	}
	if err := b.st.SetProposalMessage(ctx, p.ID, msgID); err != nil {
		b.log.Warn("bot: set failed row message", "proposal_id", p.ID, "err", err)
	}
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
	lineage, err := b.readLineage(ctx, *res.Task)
	if err != nil {
		return err
	}
	np, err := b.st.MarkStale(ctx, old.ID, fp, res.Task.Content, treeJSON(lineage), raw, problem)
	if err != nil {
		return fmt.Errorf("mark stale: %w", err)
	}
	bg := context.WithoutCancel(ctx) // the new row must get its turns even at shutdown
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
// stale row is still replaced and the user can discuss or trash it.
func (b *Bot) reproposal(ctx context.Context, kind string, t todoist.Task) (json.RawMessage, string) {
	item := viewOf(kind).item
	if item == nil {
		return nil, "could not re-propose: a " + kind + " item has no proposer input"
	}
	it, err := item(b, ctx, t)
	if err != nil {
		return nil, "could not re-propose: " + err.Error()
	}
	rc, err := b.loadPrompt(ctx, false)
	if err != nil {
		return nil, "could not re-propose: " + err.Error()
	}
	raw, _, problem, err := b.proposeRaw(ctx, rc, it, rc.NewRuleState())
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

// clearDiscuss drops a pending Discuss on proposalID: the item is finished, so it must not swallow the next message.
func (b *Bot) clearDiscuss(ctx context.Context, rev store.Review, proposalID int64) {
	if rev.DiscussProposalID == nil || *rev.DiscussProposalID != proposalID {
		return
	}
	if err := b.st.SetDiscussProposal(ctx, rev.ID, nil); err != nil {
		b.log.Warn("bot: clear discuss", "err", err)
	}
}

// closeAndStrip closes the review with reason and edits every item that was still open: it loses its buttons and
// shows line(p) under its text. The caller holds the review lock. closed reports whether the review was closed by
// this call: with closed false, err is the close error (store.ErrNotFound when the review is already closed); with
// closed true, err is the failure to read the closed review back, and no item was edited.
func (b *Bot) closeAndStrip(ctx context.Context, reviewID int64, reason string, line func(store.Proposal) string) (rev store.Review, left int, closed bool, err error) {
	open, err := b.st.CloseReview(ctx, reviewID, reason)
	if err != nil {
		return store.Review{}, 0, false, err
	}
	if rev, err = b.st.GetReview(ctx, reviewID); err != nil {
		return store.Review{}, 0, true, err
	}
	for _, p := range open {
		b.edit(rev.DiscordThreadID, p.DiscordMessageID, compose(b.itemText(p), line(p)), nil)
	}
	b.refreshHeader(ctx, rev)
	return rev, len(open), true, nil
}

// onDone closes the review. Open items lose their buttons and say what happened to them. A review past phase 1 and a
// brain dump session get the wrap-up.
func (b *Bot) onDone(ctx context.Context, i *discordgo.Interaction, reviewID int64) {
	defer b.lockReview(reviewID)()
	rev, left, closed, err := b.closeAndStrip(ctx, reviewID, store.EndDone, func(p store.Proposal) string { return viewOf(p.Kind).left })
	switch {
	case closed && err != nil:
		b.log.Error("bot: get review", "err", err)
		return
	case errors.Is(err, store.ErrNotFound):
		b.followup(i, "That review is already closed.")
		return
	case err != nil:
		b.log.Error("bot: close review", "err", err)
		b.followup(i, "Could not close the review: "+err.Error())
		return
	}
	if rev.Phase > 1 || rev.Kind == store.KindBrainDump {
		b.wrapUp(ctx, rev, left)
	}
}

// revise sends a correction for one item to the proposer and edits the item's message in place. The caller holds the
// item's lock (lockProposal), not the review's: the proposer call takes seconds and must not block taps on other
// items, so only the commit takes the review lock. Both turns are stored only after the proposer answered, so a
// failed call leaves no half conversation.
func (b *Bot) revise(ctx context.Context, proposalID int64, text string) (reply string, err error) {
	p, err := b.st.GetProposal(ctx, proposalID)
	if err != nil {
		return "", err
	}
	item := viewOf(p.Kind).item
	if item == nil {
		return "", errors.New("this item takes no corrections")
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
	rv, err := b.reviseProposal(ctx, p, it, text, true)
	if err != nil {
		return "", err
	}

	defer b.lockReview(p.ReviewID)()
	p, err = b.commitRevision(ctx, proposalID, text, rv)
	if err != nil {
		return "", err
	}
	rev, err := b.st.GetReview(ctx, p.ReviewID)
	if err != nil {
		return "", err
	}
	b.edit(rev.DiscordThreadID, p.DiscordMessageID, b.itemText(p), b.buttons(p, buttonOpts{}))
	b.refreshHeader(ctx, rev)
	return replyText(rv.prop, rv.problem), nil
}

// revision is the proposer's answer to a correction, not stored yet.
type revision struct {
	prop    proposer.Proposal
	problem string
	raw     json.RawMessage
	seed    *proposer.Turn // the proposal on screen, to be stored as the assistant's first turn
}

// reviseProposal sends a correction for a row to the proposer. It stores nothing and takes no lock. rules is true for
// review items, which are checked against the rules of the review; a capture has none.
func (b *Bot) reviseProposal(ctx context.Context, p store.Proposal, it review.Item, text string, rules bool) (revision, error) {
	rc, err := b.loadPrompt(ctx, false)
	if err != nil {
		return revision{}, err
	}
	history, seed, err := b.conversation(ctx, p)
	if err != nil {
		return revision{}, err
	}
	var state *proposer.RuleState
	if rules {
		state = rc.NewRuleState()
	}
	prop, problem, err := b.rv.ReviseItem(ctx, rc, it, history, text, state)
	if err != nil {
		return revision{}, err
	}
	raw, err := json.Marshal(prop)
	if err != nil {
		return revision{}, err
	}
	return revision{prop: prop, problem: problem, raw: raw, seed: seed}, nil
}

// commitRevision stores a revision and its turns, and returns the row as it is now. UpdateProposal refuses a row that
// was closed while the proposer worked.
func (b *Bot) commitRevision(ctx context.Context, proposalID int64, text string, rv revision) (store.Proposal, error) {
	if err := b.st.UpdateProposal(ctx, proposalID, rv.raw, rv.problem); err != nil {
		return store.Proposal{}, err
	}
	if err := b.recordTurns(ctx, proposalID, rv.seed, text, rv.raw); err != nil {
		return store.Proposal{}, err
	}
	return b.st.GetProposal(ctx, proposalID)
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
		verbApply: apply.KindApply, verbSomeday: apply.KindSomeday, verbTrash: apply.KindTrash, verbComplete: apply.KindComplete,
	} {
		registerComponent(verb, componentHandler{run: func(b *Bot, ctx context.Context, i *discordgo.Interaction, id int64, _ string) {
			b.onApply(ctx, i, id, kind)
		}})
	}
	registerComponent(verbRetry, componentHandler{run: func(b *Bot, ctx context.Context, i *discordgo.Interaction, id int64, extra string) {
		kind, date, _ := strings.Cut(extra, ":")
		if kind == "" {
			kind = string(apply.KindApply)
		}
		req := apply.Request{ProposalID: id, Kind: apply.Kind(kind), DueDate: date}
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
