package bot

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/bwmarrin/discordgo"

	"github.com/mononendev/gtd-review/internal/proposer"
	"github.com/mononendev/gtd-review/internal/review"
	"github.com/mononendev/gtd-review/internal/store"
	"github.com/mononendev/gtd-review/internal/todoist"
)

const maxThreadName = 100

// StartReview opens a review of the Inbox: it creates the thread, posts the header, then one message per item in
// Inbox order. It returns when every item is posted. When a review is already open it returns that review with
// store.ErrReviewOpen and posts nothing.
func (b *Bot) StartReview(ctx context.Context, kind string) (store.Review, error) {
	return b.startReview(ctx, kind, nil)
}

// openReviewAlive returns the open review, unless its thread (thread mode) or header message (DM mode) was deleted in
// Discord (error 10003 Unknown Channel, 10008 Unknown Message). Such a review can never be closed from Discord, so it is
// closed as superseded here and counts as no open review. Any other Discord error is returned and closes nothing.
func (b *Bot) openReviewAlive(ctx context.Context) (store.Review, bool, error) {
	r, ok, err := b.st.OpenReview(ctx)
	if err != nil || !ok {
		return store.Review{}, false, err
	}
	var gerr error
	switch {
	case r.DiscordThreadID == "" || (b.cfg.DM && r.HeaderMessageID == ""):
		return r, true, nil // still starting: nothing posted yet
	case b.cfg.DM:
		_, gerr = b.dc.ChannelMessage(r.DiscordThreadID, r.HeaderMessageID)
	default:
		_, gerr = b.dc.Channel(r.DiscordThreadID)
	}
	if gerr == nil {
		return r, true, nil
	}
	if !deletedInDiscord(gerr) {
		return store.Review{}, false, fmt.Errorf("check review %d in Discord: %w", r.ID, gerr)
	}
	if _, cerr := b.st.CloseReview(ctx, r.ID, store.EndSuperseded); cerr != nil && !errors.Is(cerr, store.ErrNotFound) {
		return store.Review{}, false, fmt.Errorf("close review %d: %w", r.ID, cerr)
	}
	b.log.Warn("bot: review thread or header was deleted in Discord; closed it as superseded", "review_id", r.ID, "err", gerr)
	return store.Review{}, false, nil
}

// OpenReview is the open review that still exists in Discord (see openReviewAlive). The scheduler jobs use it.
func (b *Bot) OpenReview(ctx context.Context) (store.Review, bool, error) {
	return b.openReviewAlive(ctx)
}

// loadPrompt loads the review context with the allowed plan directories. refresh asks the agents VM for them again;
// otherwise the cached list is used (and read from the VM only while it is empty).
func (b *Bot) loadPrompt(ctx context.Context, refresh bool) (*review.Context, error) {
	rc, err := b.rv.LoadContext(ctx)
	if err != nil {
		return nil, err
	}
	if refresh {
		rc.Prompt.PlanDirs = b.refreshPlanDirs(ctx)
	} else {
		rc.Prompt.PlanDirs = b.planDirs(ctx)
	}
	return rc, nil
}

// proposeRaw asks the proposer about it and returns the proposal as stored JSON. A proposer failure is no error: raw is
// nil and problem says so, so the row can still be shown. Only marshalling the proposal can fail.
func (b *Bot) proposeRaw(ctx context.Context, rc *review.Context, it review.Item, state *proposer.RuleState) (json.RawMessage, proposer.Proposal, string, error) {
	prop, problem, err := b.rv.ProposeItem(ctx, rc, it, state)
	if err != nil {
		b.log.Warn("bot: propose", "task_id", it.Task.ID, "err", err)
		return nil, proposer.Proposal{}, "proposer error: " + err.Error(), nil
	}
	raw, err := json.Marshal(prop)
	return raw, prop, problem, err
}

// WarmProposer loads the review prompt into the proposer's cache without starting a review. The scheduler calls it
// shortly before a review slot.
func (b *Bot) WarmProposer(ctx context.Context) error {
	if !b.rv.Warms() {
		return nil
	}
	rc, err := b.loadPrompt(ctx, true)
	if err != nil {
		return err
	}
	return b.rv.Warm(ctx, rc)
}

// startReview is StartReview with a hook that runs once the thread exists (the slash command links it then).
func (b *Bot) startReview(ctx context.Context, kind string, onThread func(store.Review)) (rev store.Review, err error) {
	rev, err = b.st.StartReview(ctx, kind)
	if err != nil {
		if open, ok, oerr := b.st.OpenReview(ctx); errors.Is(err, store.ErrReviewOpen) && oerr == nil && ok {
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
			if _, cerr := b.st.CloseReview(ctx, rev.ID, store.EndSuperseded); cerr != nil {
				b.log.Warn("bot: close failed review", "review_id", rev.ID, "err", cerr)
			}
			return
		}
		// The thread stays open so the user sees how far it got; it must stay closable even when ctx is cancelled.
		bg := context.WithoutCancel(ctx)
		var comps []discordgo.MessageComponent
		if rev.HeaderMessageID == "" {
			comps = []discordgo.MessageComponent{row(btn("Done", customID(verbDone, rev.ID), discordgo.SecondaryButton))}
		} else {
			b.refreshHeaderLocked(bg, rev)
		}
		if _, perr := b.post(rev.DiscordThreadID, "⚠️ The review stopped early: "+truncate(err.Error(), maxFailText), comps, nil); perr != nil {
			b.log.Warn("bot: post review failure", "err", perr)
		}
	}()

	// Phase 1 is the Inbox batch, unless the kind's phase 1 posts its own messages (a brain dump session).
	first := phasesOf(kind)[0]
	var rc *review.Context
	var items []review.Item
	starting := "Starting…"
	if first.prepare == nil {
		if rc, err = b.loadPrompt(ctx, true); err != nil {
			return rev, err
		}
		if b.rv.Warms() {
			// rc is not changed after this point. The server queues the items behind the warm-up and then hits its cache.
			b.spawn(func(ctx context.Context) {
				if err := b.rv.Warm(ctx, rc); err != nil {
					b.log.Warn("bot: proposer warm-up", "err", err)
				}
			})
		}
		if items, err = b.rv.Inbox(ctx); err != nil {
			return rev, err
		}
		starting = fmt.Sprintf("Proposing %d items…", len(items))
	}
	name := b.threadName(ctx, kind, len(items))
	// The review lives in a thread, or in the DM (whose channel ID is stored where the thread ID would be).
	channelID, headerText := b.dmID, name+"\n"+starting
	if !b.cfg.DM {
		thread, terr := b.dc.ThreadStartComplex(b.cfg.ChannelID, &discordgo.ThreadStart{
			Name: name, AutoArchiveDuration: 10080, Type: discordgo.ChannelTypeGuildPublicThread,
		})
		if terr != nil {
			return rev, fmt.Errorf("create thread: %w", terr)
		}
		channelID, headerText = thread.ID, starting
		threadMade = true // the thread exists and shows how far the review got
	}
	if err = b.st.SetReviewThread(ctx, rev.ID, channelID); err != nil {
		return rev, err
	}
	rev.DiscordThreadID = channelID
	headerID, err := b.postMention(channelID, headerText, nil)
	if err != nil {
		if b.cfg.DM && cannotDM(err) {
			err = fmt.Errorf("bot cannot DM user %s: share a server with the bot (guild install) and allow DMs from server members: %w", b.cfg.UserID, err)
		}
		// A failed header in the DM shows nothing: threadMade stays false, so the empty review is closed as
		// superseded (like a review whose thread could not be created) and the next /review can start.
		return rev, fmt.Errorf("post header: %w", err)
	}
	threadMade = true
	if err = b.st.SetReviewHeaderMessage(ctx, rev.ID, headerID); err != nil {
		return rev, err
	}
	rev.HeaderMessageID = headerID
	if onThread != nil {
		onThread(rev)
	}

	if first.prepare != nil {
		var post func(context.Context) error
		if post, err = first.prepare(b, ctx, rev); err != nil {
			return rev, err
		}
		if err = post(ctx); err != nil {
			return rev, err
		}
		b.refreshHeaderLocked(ctx, rev)
		return rev, nil
	}
	state := rc.NewRuleState()
	inbox := make([]todoist.Task, len(items))
	for n, it := range items {
		inbox[n] = it.Task
	}
	forest := todoist.NewForest(inbox)
	for _, it := range items {
		if err = ctx.Err(); err != nil {
			return rev, err
		}
		raw, _, problem, perr := b.proposeRaw(ctx, rc, it, state)
		if perr != nil {
			return rev, perr
		}
		var closed bool
		if closed, err = b.postItem(ctx, rev.ID, channelID, it, forest.Lineage(it.Task), raw, problem); err != nil {
			return rev, err
		}
		if closed {
			return rev, nil // Done was tapped while proposing
		}
	}
	b.refreshHeaderLocked(ctx, rev)
	b.advance(ctx, rev.ID) // an empty Inbox batch goes straight to phase 2
	return rev, nil
}

// threadName is the thread name of a review: the title and the counts that matter for its kind.
func (b *Bot) threadName(ctx context.Context, kind string, inbox int) string {
	title := b.reviewTitle(kind, b.cfg.Now())
	if kind == store.KindBrainDump {
		return title
	}
	if kind == store.KindWeekly {
		someday, waiting := b.weeklyCounts(ctx)
		return truncate(fmt.Sprintf("%s · Inbox %d · Someday %s · Waiting %s", title, inbox, someday, waiting), maxThreadName)
	}
	overdue := count{}
	tasks, err := b.todo.ListTasksByFilter(ctx, "overdue")
	projects, perr := b.todo.ListProjects(ctx)
	if err = cmp.Or(err, perr); err != nil {
		b.log.Warn("bot: overdue count", "err", err)
	} else {
		overdue = count{len(overdueOrder(tasks, projects)), true}
	}
	return truncate(fmt.Sprintf("%s · Inbox %d · Overdue %s", title, inbox, overdue), maxThreadName)
}

// reviewTitle is the start of a thread name and the first line of a DM header: "📥 Daily review — Mon 30 Nov".
func (b *Bot) reviewTitle(kind string, at time.Time) string {
	icon, title := "📥", "Review"
	switch kind {
	case store.KindDaily:
		title = "Daily review"
	case store.KindWeekly:
		icon, title = "🗓", "Weekly review"
	case store.KindBrainDump:
		icon, title = "🧠", "Brain dump"
	}
	return fmt.Sprintf("%s %s — %s", icon, title, at.In(b.cfg.Location).Format("Mon 2 Jan"))
}

// refreshHeaderLocked is refreshHeader for callers that do not hold the review lock.
func (b *Bot) refreshHeaderLocked(ctx context.Context, rev store.Review) {
	defer b.lockReview(rev.ID)()
	b.refreshHeader(ctx, rev)
}

// postItem stores one Inbox proposal with the tree around its task and posts its message. closed is true when the
// review ended meanwhile.
func (b *Bot) postItem(ctx context.Context, reviewID int64, threadID string, it review.Item, lineage todoist.Lineage, raw json.RawMessage, problem string) (closed bool, err error) {
	added := it.Task.AddedAt
	row := store.Proposal{
		ReviewID: reviewID, Kind: store.ProposalInbox, TodoistTaskID: it.Task.ID, TodoistProjectID: it.Task.ProjectID,
		RawContent: it.Capture, TaskContent: it.Task.Content, TaskTree: treeJSON(lineage), Fingerprint: it.Fingerprint,
		Proposal: raw, Problem: problem,
	}
	if !added.IsZero() {
		row.TaskAddedAt = &added
	}
	return b.insertAndPost(ctx, threadID, row)
}

// insertAndPost stores a proposal row and posts its message in the thread. closed is true when the review ended
// meanwhile (nothing stored or posted).
func (b *Bot) insertAndPost(ctx context.Context, threadID string, row store.Proposal) (closed bool, err error) {
	defer b.lockReview(row.ReviewID)()
	rev, err := b.st.GetReview(ctx, row.ReviewID)
	if err != nil {
		return false, err
	}
	if rev.EndedAt != nil {
		return true, nil
	}
	p, err := b.st.InsertProposal(ctx, row)
	if err != nil {
		return false, err
	}
	msgID, err := b.post(threadID, b.itemText(p), b.buttons(p, buttonOpts{}), nil)
	if err != nil {
		// A row without a message would count as an open item that nobody can see or tap.
		if derr := b.st.DropProposal(ctx, p.ID); derr != nil {
			b.log.Error("bot: drop unposted item", "proposal_id", p.ID, "err", derr)
		}
		return false, fmt.Errorf("post item %d: %w", p.ID, err)
	}
	if err := b.st.SetProposalMessage(ctx, p.ID, msgID); err != nil {
		b.log.Error("bot: store item message", "proposal_id", p.ID, "err", err)
	}
	return false, nil
}

// refreshHeader rewrites the header with live counts and the review-level buttons.
func (b *Bot) refreshHeader(ctx context.Context, rev store.Review) {
	rev, err := b.st.GetReview(ctx, rev.ID)
	if err != nil {
		b.log.Warn("bot: refresh header", "err", err)
		return
	}
	if rev.Kind == store.KindBrainDump {
		b.refreshDumpHeader(rev)
		return
	}
	props, err := b.st.ProposalsByReview(ctx, rev.ID)
	if err != nil {
		b.log.Warn("bot: refresh header", "err", err)
		return
	}
	var total, applied, gone, left, eligible int
	for _, p := range props {
		if p.Kind != store.ProposalInbox {
			continue // the header counts the Inbox batch; phase 2 items have their own messages
		}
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
	if b.cfg.DM {
		// The DM has no thread name: the header's first line carries the title (without the start-time counts).
		text = b.reviewTitle(rev.Kind, rev.StartedAt) + "\n" + text
	}
	phases := phasesOf(rev.Kind)
	phaseLine := ""
	if len(phases) > 2 && rev.Phase >= 1 && rev.Phase <= len(phases) {
		phaseLine = fmt.Sprintf("\nPhase %d of %d · %s", rev.Phase, len(phases), phases[rev.Phase-1].name)
	}
	if applied > 0 {
		text += fmt.Sprintf(" · %d applied", applied)
	}
	if gone > 0 {
		text += fmt.Sprintf(" · %d gone", gone)
	}
	if rev.EndedAt != nil {
		text += fmt.Sprintf(" · %d left in Inbox", left) + phaseLine
		if rev.EndReason == store.EndSuperseded {
			text += "\n" + supersededText
		} else {
			text += "\nReview done."
		}
		text, allowed := b.withMention(text) // the edit keeps the line; an edit sends no notification
		b.editAllowing(rev.DiscordThreadID, rev.HeaderMessageID, text, nil, allowed)
		return
	}
	text += phaseLine
	var btns []discordgo.MessageComponent
	if eligible > 0 {
		btns = append(btns, btn(fmt.Sprintf("✅ Apply all confident (%d)", eligible), customID(verbApplyAll, rev.ID), discordgo.SuccessButton))
	}
	if rev.Phase < len(phases) {
		btns = append(btns, btn("Next phase", customID(verbNextPhase, rev.ID), discordgo.PrimaryButton))
	}
	btns = append(btns, btn("Done", customID(verbDone, rev.ID), discordgo.SecondaryButton))
	text, allowed := b.withMention(text) // the edit keeps the line; an edit sends no notification
	b.editAllowing(rev.DiscordThreadID, rev.HeaderMessageID, text, []discordgo.MessageComponent{row(btns...)}, allowed)
}
