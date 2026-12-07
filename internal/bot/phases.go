package bot

import (
	"context"
	"fmt"

	"github.com/bwmarrin/discordgo"

	"github.com/mononendev/gtd-review/internal/store"
)

// phase is one step of a review. startReview posts phase 1: the Inbox batch, or the phase's own messages when it has a
// prepare. The later phases start through startPhase.
type phase struct {
	name string
	// prepare reads what the phase needs, outside the review lock. A non-nil error means "could not start": the
	// phase number is not changed, and [Next phase] can retry. post posts the phase's messages.
	prepare func(b *Bot, ctx context.Context, rev store.Review) (post func(ctx context.Context) error, err error)
	// waitForDone keeps the last phase open until Done: advance never wraps it up.
	waitForDone bool
	// beforeLeave, when non-nil, runs in onNextPhase (outside the lock) before the next phase starts.
	beforeLeave func(b *Bot, ctx context.Context, rev store.Review)
	// onMessage, when non-nil, takes the free-text messages the user sends in the review thread while this phase is
	// current, instead of the capture flow.
	onMessage func(b *Bot, ctx context.Context, rev store.Review, m *discordgo.Message)

	registered bool
}

var reviewPhases = map[string][]phase{}

// registerPhase sets phase number n (from 1) of a review kind; a duplicate number is a programming error.
func registerPhase(reviewKind string, number int, p phase) {
	if number < 1 {
		panic(fmt.Sprintf("bot: phase number %d of %s review", number, reviewKind))
	}
	ps := reviewPhases[reviewKind]
	for len(ps) < number {
		ps = append(ps, phase{})
	}
	if ps[number-1].registered {
		panic(fmt.Sprintf("bot: duplicate phase %d of %s review", number, reviewKind))
	}
	p.registered = true
	ps[number-1] = p
	reviewPhases[reviewKind] = ps
}

// phasesOf returns the phases of a review kind; a number without a registration is a programming error.
func phasesOf(reviewKind string) []phase {
	ps := reviewPhases[reviewKind]
	for n, p := range ps {
		if !p.registered {
			panic(fmt.Sprintf("bot: phase %d of %s review is not registered", n+1, reviewKind))
		}
	}
	return ps
}

// PhaseCount returns the number of phases of a review kind.
func (b *Bot) PhaseCount(kind string) int {
	return len(phasesOf(kind))
}

func (b *Bot) setPosting(reviewID int64, on bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if on {
		b.posting[reviewID] = true
	} else {
		delete(b.posting, reviewID)
	}
}

func (b *Bot) isPosting(reviewID int64) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.posting[reviewID]
}

// advance moves a review on after an item closed: once the current phase has no open item, the next phase starts
// (open items of earlier phases do not hold it back), or the last phase wraps up when no item of the review is open.
// The caller must not hold the review lock.
func (b *Bot) advance(ctx context.Context, reviewID int64) {
	rev, phaseOpen, ok := b.advanceState(ctx, reviewID)
	if !ok || phaseOpen > 0 {
		return
	}
	phases := phasesOf(rev.Kind)
	if rev.Phase < len(phases) {
		if _, err := b.startPhase(ctx, reviewID, rev.Phase+1); err != nil {
			b.log.Error("bot: start phase", "review_id", reviewID, "phase", rev.Phase+1, "err", err)
		}
		return
	}
	if len(phases) == 0 || phases[len(phases)-1].waitForDone {
		return
	}
	open, err := b.st.OpenItemCount(ctx, reviewID)
	if err != nil {
		b.log.Warn("bot: advance", "review_id", reviewID, "err", err)
		return
	}
	if open == 0 {
		b.wrapUp(ctx, rev, 0)
	}
}

// advanceState reads what advance decides on, under the review lock: the review and the open items of its current
// phase. ok is false when the review is closed, a phase is still posting, or a read failed.
func (b *Bot) advanceState(ctx context.Context, reviewID int64) (rev store.Review, phaseOpen int, ok bool) {
	defer b.lockReview(reviewID)()
	if b.isPosting(reviewID) {
		return rev, 0, false // startPhase advances again when it is done
	}
	rev, err := b.st.GetReview(ctx, reviewID)
	if err != nil {
		b.log.Warn("bot: advance", "review_id", reviewID, "err", err)
		return rev, 0, false
	}
	if rev.EndedAt != nil {
		return rev, 0, false
	}
	phaseOpen, err = b.st.OpenPhaseItemCount(ctx, reviewID, rev.Phase)
	if err != nil {
		b.log.Warn("bot: advance", "review_id", reviewID, "err", err)
		return rev, 0, false
	}
	return rev, phaseOpen, true
}

// sayIfOpen posts a section heading unless the review ended meanwhile; it reports whether it posted.
func (b *Bot) sayIfOpen(ctx context.Context, reviewID int64, threadID, text string) bool {
	defer b.lockReview(reviewID)()
	rev, err := b.st.GetReview(ctx, reviewID)
	if err != nil || rev.EndedAt != nil {
		return false
	}
	b.say(threadID, text)
	return true
}

// startPhase posts phase n of an open review that is in phase n-1. It returns false when the review is closed or
// already past phase n-1.
func (b *Bot) startPhase(ctx context.Context, reviewID int64, n int) (started bool, err error) {
	rev, err := b.st.GetReview(ctx, reviewID)
	if err != nil || rev.EndedAt != nil || rev.Phase != n-1 {
		return false, err
	}
	phases := phasesOf(rev.Kind)
	if n < 2 || n > len(phases) || phases[n-1].prepare == nil {
		return false, fmt.Errorf("%s review has no phase %d to start", rev.Kind, n)
	}
	post, err := phases[n-1].prepare(b, ctx, rev)
	if err != nil {
		if cur, gerr := b.st.GetReview(ctx, reviewID); gerr == nil && cur.EndedAt == nil {
			b.say(cur.DiscordThreadID, fmt.Sprintf("⚠️ Phase %d could not start: ", n)+truncate(err.Error(), maxFailText))
		}
		return false, err
	}

	unlock := b.lockReview(reviewID)
	rev, err = b.st.GetReview(ctx, reviewID)
	if err != nil || rev.EndedAt != nil || rev.Phase != n-1 {
		unlock()
		return false, err
	}
	if err := b.st.SetReviewPhase(ctx, reviewID, n); err != nil {
		unlock()
		return false, err
	}
	b.setPosting(reviewID, true)
	unlock()

	defer func() {
		b.setPosting(reviewID, false)
		if err != nil {
			b.refreshHeaderLocked(ctx, rev)
			b.say(rev.DiscordThreadID, fmt.Sprintf("⚠️ Phase %d stopped: %s. Tap Next phase to continue; the rest of phase %d was not posted.",
				n, truncate(err.Error(), maxFailText), n))
			return
		}
		b.refreshHeaderLocked(ctx, rev)
		b.advance(ctx, reviewID)
	}()
	if err = post(ctx); err != nil {
		return false, err
	}
	return true, nil
}

// onNextPhase handles the header's [Next phase].
func (b *Bot) onNextPhase(ctx context.Context, i *discordgo.Interaction, reviewID int64) {
	rev, err := b.st.GetReview(ctx, reviewID)
	if err != nil {
		b.lookupFailed(i, "review", err)
		return
	}
	if rev.EndedAt != nil {
		b.followup(i, "That review is closed.")
		return
	}
	if b.isPosting(reviewID) {
		b.followup(i, fmt.Sprintf("Phase %d is still posting.", rev.Phase))
		return
	}
	phases := phasesOf(rev.Kind)
	if rev.Phase >= len(phases) {
		b.followup(i, "All phases have already started.")
		return
	}
	if leave := phases[rev.Phase-1].beforeLeave; leave != nil {
		leave(b, ctx, rev)
	}
	n := rev.Phase + 1
	started, err := b.startPhase(ctx, reviewID, n)
	switch {
	case err != nil:
		b.followup(i, fmt.Sprintf("Phase %d failed: ", n)+err.Error())
	case !started:
		b.followup(i, fmt.Sprintf("Phase %d has already started.", n))
	}
}

func init() {
	registerComponent(verbNextPhase, componentHandler{run: func(b *Bot, ctx context.Context, i *discordgo.Interaction, id int64, _ string) {
		b.onNextPhase(ctx, i, id)
	}})
}
