package bot

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/bwmarrin/discordgo"

	"github.com/mononendev/gtd-review/internal/apply"
	"github.com/mononendev/gtd-review/internal/proposer"
	"github.com/mononendev/gtd-review/internal/store"
	"github.com/mononendev/gtd-review/internal/todoist"
)

// coverageExcluded are the projects the next-action coverage never reports. Clients customer builds are ordered
// subtasks, so the first open subtask is the implicit next action.
var coverageExcluded = []string{
	proposer.InboxProject, proposer.SomedayProject, "Clients", "One-off tasks", "Focus - Personal", "Focus - Professional",
}

// maxPickOptions is Discord's limit for the options of a select menu.
const maxPickOptions = 25

const supersededText = "Superseded by the next review"

// overdueInfo is what an overdue item message shows; it is stored in the proposal column of the row.
type overdueInfo struct {
	Project   string `json:"project"`
	Due       string `json:"due"`
	DueString string `json:"due_string,omitempty"`
	Recurring bool   `json:"recurring,omitempty"`
}

type pickOption struct {
	ID    string `json:"id"`
	Label string `json:"label"`
}

// coverageInfo is a next-coverage message: the project and the tasks the select menu offers.
type coverageInfo struct {
	Project string       `json:"project"`
	Options []pickOption `json:"options"`
}

func parseOverdue(p store.Proposal) (overdueInfo, bool) {
	var o overdueInfo
	if p.Kind != store.ProposalOverdue || len(p.Proposal) == 0 || json.Unmarshal(p.Proposal, &o) != nil {
		return overdueInfo{}, false
	}
	return o, true
}

func parseCoverage(p store.Proposal) (coverageInfo, bool) {
	var c coverageInfo
	if p.Kind != store.ProposalNextCoverage || len(p.Proposal) == 0 || json.Unmarshal(p.Proposal, &c) != nil {
		return coverageInfo{}, false
	}
	return c, true
}

func projectNames(projects []todoist.Project) map[string]string {
	m := make(map[string]string, len(projects))
	for _, p := range projects {
		m[p.ID] = p.Name
		if p.InboxProject {
			m[p.ID] = proposer.InboxProject
		}
	}
	return m
}

func isOpenTask(t todoist.Task) bool { return !t.Checked && !t.IsDeleted }

// overdueOrder keeps the open overdue tasks that are not in Someday/Maybe and sorts them oldest due first, then
// oldest added first.
func overdueOrder(tasks []todoist.Task, projects []todoist.Project) []todoist.Task {
	someday := map[string]bool{}
	for _, p := range projects {
		if strings.EqualFold(p.Name, proposer.SomedayProject) {
			someday[p.ID] = true
		}
	}
	var out []todoist.Task
	for _, t := range tasks {
		if isOpenTask(t) && !someday[t.ProjectID] {
			out = append(out, t)
		}
	}
	due := func(t todoist.Task) string {
		if t.Due == nil || t.Due.Date == "" {
			return "9999" // no date sorts last
		}
		return t.Due.Date
	}
	sort.SliceStable(out, func(i, j int) bool {
		if di, dj := due(out[i]), due(out[j]); di != dj {
			return di < dj
		}
		if !out[i].AddedAt.Equal(out[j].AddedAt) {
			return out[i].AddedAt.Before(out[j].AddedAt)
		}
		return out[i].ID < out[j].ID
	})
	return out
}

func overdueInfoFor(t todoist.Task, names map[string]string) overdueInfo {
	o := overdueInfo{Project: names[t.ProjectID]}
	if t.Due != nil {
		o.Due, o.DueString, o.Recurring = t.Due.Date, t.Due.String, t.Due.IsRecurring
	}
	return o
}

// coverageGap is an active project that has open tasks and no next action.
type coverageGap struct {
	Project string
	ID      string
	Options []pickOption
}

func isNext(t todoist.Task) bool {
	return slices.Contains(todoist.NormalizeLabels(t.Labels), proposer.LabelNext)
}

// coverageGaps finds the projects to report, sorted by name. The select options are the project's open tasks, oldest
// first, without the waiting_for ones, at most maxPickOptions. A project whose open tasks are all waiting_for has
// nothing to pick and is not reported.
func coverageGaps(projects []todoist.Project, tasks []todoist.Task) []coverageGap {
	byProject := map[string][]todoist.Task{}
	for _, t := range tasks {
		if isOpenTask(t) {
			byProject[t.ProjectID] = append(byProject[t.ProjectID], t)
		}
	}
	var out []coverageGap
	for _, p := range projects {
		if p.IsArchived || p.IsDeleted || p.InboxProject || excluded(p.Name) {
			continue
		}
		open := byProject[p.ID]
		if len(open) == 0 || slices.ContainsFunc(open, isNext) {
			continue
		}
		sort.SliceStable(open, func(i, j int) bool {
			if !open[i].AddedAt.Equal(open[j].AddedAt) {
				return open[i].AddedAt.Before(open[j].AddedAt)
			}
			return open[i].ID < open[j].ID
		})
		g := coverageGap{Project: p.Name, ID: p.ID}
		for _, t := range open {
			if len(g.Options) == maxPickOptions {
				break
			}
			if slices.Contains(todoist.NormalizeLabels(t.Labels), proposer.LabelWaitingFor) {
				continue
			}
			g.Options = append(g.Options, pickOption{ID: t.ID, Label: truncate(oneLine(t.Content), 100)})
		}
		if len(g.Options) > 0 {
			out = append(out, g)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return strings.ToLower(out[i].Project) < strings.ToLower(out[j].Project) })
	return out
}

func excluded(name string) bool {
	return slices.ContainsFunc(coverageExcluded, func(e string) bool { return strings.EqualFold(e, name) })
}

// ---- phase 2 flow ----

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

// advance moves a review on after an item closed: with no open item, phase 1 starts phase 2 and phase 2 wraps up.
// The caller must not hold the review lock.
func (b *Bot) advance(ctx context.Context, reviewID int64) {
	rev, n, ok := b.advanceState(ctx, reviewID)
	if !ok || n > 0 {
		return
	}
	if rev.Phase == 1 {
		if _, err := b.startPhase2(ctx, reviewID); err != nil {
			b.log.Error("bot: start phase 2", "review_id", reviewID, "err", err)
		}
		return
	}
	b.wrapUp(ctx, rev, 0)
}

// advanceState reads what advance decides on, under the review lock. ok is false when the review is closed, phase 2
// is still posting, or a read failed.
func (b *Bot) advanceState(ctx context.Context, reviewID int64) (rev store.Review, open int, ok bool) {
	defer b.lockReview(reviewID)()
	if b.isPosting(reviewID) {
		return rev, 0, false // startPhase2 advances again when it is done
	}
	rev, err := b.st.GetReview(ctx, reviewID)
	if err != nil {
		b.log.Warn("bot: advance", "review_id", reviewID, "err", err)
		return rev, 0, false
	}
	if rev.EndedAt != nil {
		return rev, 0, false
	}
	open, err = b.st.OpenItemCount(ctx, reviewID)
	if err != nil {
		b.log.Warn("bot: advance", "review_id", reviewID, "err", err)
		return rev, 0, false
	}
	return rev, open, true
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

// startPhase2 posts the overdue tasks and the next-coverage gaps of an open review in phase 1. It returns false when
// the review is closed or already in phase 2.
func (b *Bot) startPhase2(ctx context.Context, reviewID int64) (started bool, err error) {
	projects, err := b.todo.ListProjects(ctx)
	if err != nil {
		return false, b.phase2Failed(ctx, reviewID, fmt.Errorf("read projects: %w", err))
	}
	overdue, err := b.todo.ListTasksByFilter(ctx, "overdue")
	if err != nil {
		return false, b.phase2Failed(ctx, reviewID, fmt.Errorf("read overdue tasks: %w", err))
	}
	tasks, err := b.todo.ListTasks(ctx, todoist.TaskQuery{})
	if err != nil {
		return false, b.phase2Failed(ctx, reviewID, fmt.Errorf("read tasks: %w", err))
	}

	unlock := b.lockReview(reviewID)
	rev, err := b.st.GetReview(ctx, reviewID)
	if err != nil || rev.EndedAt != nil || rev.Phase != 1 {
		unlock()
		return false, err
	}
	if err := b.st.SetReviewPhase(ctx, reviewID, 2); err != nil {
		unlock()
		return false, err
	}
	b.setPosting(reviewID, true)
	unlock()

	defer func() {
		b.setPosting(reviewID, false)
		if err != nil {
			b.say(rev.DiscordThreadID, "⚠️ Phase 2 stopped: "+truncate(err.Error(), 500))
			return
		}
		b.refreshHeaderLocked(ctx, rev)
		b.advance(ctx, reviewID)
	}()

	names := projectNames(projects)
	ordered := overdueOrder(overdue, projects)
	head := "**Phase 2 · Overdue** — nothing is overdue."
	if len(ordered) > 0 {
		head = fmt.Sprintf("**Phase 2 · Overdue** — %s, oldest due first.", plural(len(ordered), "task"))
	}
	if !b.sayIfOpen(ctx, reviewID, rev.DiscordThreadID, head) {
		return false, nil
	}
	for _, t := range ordered {
		raw, merr := json.Marshal(overdueInfoFor(t, names))
		if merr != nil {
			return false, merr
		}
		added := t.AddedAt
		row := store.Proposal{
			ReviewID: reviewID, Kind: store.ProposalOverdue, TodoistTaskID: t.ID, TodoistProjectID: t.ProjectID,
			RawContent: t.Content, Fingerprint: todoist.Fingerprint(t), Proposal: raw,
		}
		if !added.IsZero() {
			row.TaskAddedAt = &added
		}
		closed, perr := b.insertAndPost(ctx, rev.DiscordThreadID, row)
		if perr != nil || closed {
			return false, perr
		}
	}

	gaps := coverageGaps(projects, tasks)
	head = "**Phase 2 · Next actions** — every active project has one."
	if len(gaps) > 0 {
		head = fmt.Sprintf("**Phase 2 · Next actions** — %s without one.", plural(len(gaps), "project"))
	}
	if !b.sayIfOpen(ctx, reviewID, rev.DiscordThreadID, head) {
		return false, nil
	}
	for _, g := range gaps {
		raw, merr := json.Marshal(coverageInfo{Project: g.Project, Options: g.Options})
		if merr != nil {
			return false, merr
		}
		row := store.Proposal{
			ReviewID: reviewID, Kind: store.ProposalNextCoverage, TodoistProjectID: g.ID,
			RawContent: fmt.Sprintf("Project %s has no next action", g.Project), Proposal: raw,
		}
		closed, perr := b.insertAndPost(ctx, rev.DiscordThreadID, row)
		if perr != nil || closed {
			return false, perr
		}
	}
	return true, nil
}

// phase2Failed reports a phase 2 that could not start; the review stays in phase 1 so [Next phase] can retry it.
func (b *Bot) phase2Failed(ctx context.Context, reviewID int64, err error) error {
	if rev, gerr := b.st.GetReview(ctx, reviewID); gerr == nil && rev.EndedAt == nil {
		b.say(rev.DiscordThreadID, "⚠️ Phase 2 could not start: "+truncate(err.Error(), 500))
	}
	return err
}

// say posts a plain message and logs a failure.
func (b *Bot) say(threadID, text string) {
	if err := b.Say(threadID, text); err != nil {
		b.log.Warn("bot: post message", "err", err)
	}
}

// Say posts a plain message in a review thread.
func (b *Bot) Say(threadID, text string) error {
	_, err := b.post(threadID, text, nil, nil)
	return err
}

// Supersede closes an open review because the next one starts. Its open items lose their buttons and the header says
// so. A review that is already closed is left alone.
func (b *Bot) Supersede(ctx context.Context, reviewID int64) error {
	defer b.lockReview(reviewID)()
	left, err := b.st.CloseReview(ctx, reviewID, store.EndSuperseded)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	rev, err := b.st.GetReview(ctx, reviewID)
	if err != nil {
		return err
	}
	for _, p := range left {
		b.edit(rev.DiscordThreadID, p.DiscordMessageID, compose(b.itemText(p), "_superseded by the next review_"), nil)
	}
	b.refreshHeader(ctx, rev)
	return nil
}

// wrapUp posts the counts by outcome once per review. left is the number of items that were open when the review
// closed.
func (b *Bot) wrapUp(ctx context.Context, rev store.Review, left int) {
	if ok, err := b.st.MarkWrapped(ctx, rev.ID); err != nil {
		b.log.Error("bot: mark wrapped", "review_id", rev.ID, "err", err)
		return
	} else if !ok {
		return
	}
	counts, err := b.st.OutcomeCounts(ctx, rev.ID)
	if err != nil {
		b.log.Error("bot: outcome counts", "review_id", rev.ID, "err", err)
		return
	}
	b.say(rev.DiscordThreadID, wrapUpText(counts, left, rev.EndedAt != nil))
}

var outcomeLabels = []struct{ key, label string }{
	{"noted", "noted"}, {"filed", "filed"}, {"someday", "someday"}, {"deleted", "deleted"},
	{"done_now", "done now"}, {"kept", "kept"}, {"rescheduled", "rescheduled"}, {"next_set", "next set"},
}

func wrapUpText(counts map[string]int, left int, closed bool) string {
	var parts []string
	for _, o := range outcomeLabels {
		if n := counts[o.key]; n > 0 {
			parts = append(parts, fmt.Sprintf("%d %s", n, o.label))
		}
	}
	parts = append(parts, fmt.Sprintf("%d left", left))
	text := "**Wrap-up** · " + strings.Join(parts, " · ")
	if !closed {
		text += "\nTap Done on the header to close the review."
	}
	return text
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
	started, err := b.startPhase2(ctx, reviewID)
	switch {
	case err != nil:
		b.followup(i, "Phase 2 failed: "+err.Error())
	case !started:
		b.followup(i, "Phase 2 has already started.")
	}
}

// ---- phase 2 buttons ----

func overdueButtons(p store.Proposal, o buttonOpts) []discordgo.MessageComponent {
	var cs []discordgo.MessageComponent
	if o.Retry {
		cs = append(cs, btn("🔁 Retry", retryID(p.ID, o.RetryKind, o.RetryDate), discordgo.PrimaryButton))
	}
	cs = append(cs,
		btn("Keep today", customID(verbKeep, p.ID), discordgo.SuccessButton),
		btn("Reschedule…", customID(verbResched, p.ID), discordgo.SecondaryButton),
		btn("💤 Someday", customID(verbSomeday, p.ID), discordgo.SecondaryButton),
		btn("🗑 Delete", customID(verbTrash, p.ID), discordgo.DangerButton),
	)
	return []discordgo.MessageComponent{row(cs...)}
}

func coverageButtons(p store.Proposal) []discordgo.MessageComponent {
	c, ok := parseCoverage(p)
	if !ok || len(c.Options) == 0 {
		return nil
	}
	opts := make([]discordgo.SelectMenuOption, 0, len(c.Options))
	for _, o := range c.Options {
		opts = append(opts, discordgo.SelectMenuOption{Label: o.Label, Value: o.ID})
	}
	return []discordgo.MessageComponent{row(discordgo.SelectMenu{
		CustomID: customID(verbNextPick, p.ID), Placeholder: "Pick the next action", Options: opts,
	})}
}

func (b *Bot) overdueText(p store.Proposal) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "**%s**", truncate(oneLine(p.RawContent), maxCapture))
	if p.TaskAddedAt != nil {
		fmt.Fprintf(&sb, "  ·  added %s", p.TaskAddedAt.In(b.cfg.Location).Format("2006-01-02"))
	}
	if o, ok := parseOverdue(p); ok {
		parts := []string{"Overdue"}
		if o.Project != "" {
			parts = append(parts, o.Project)
		}
		if o.Due != "" {
			parts = append(parts, "due "+o.Due)
		}
		if o.Recurring {
			parts = append(parts, "recurring: "+truncate(oneLine(o.DueString), 100))
		}
		fmt.Fprintf(&sb, "\n→ %s", strings.Join(parts, " · "))
	}
	return truncate(sb.String(), maxItemText)
}

func coverageText(p store.Proposal) string {
	return fmt.Sprintf("**%s**\nPick the task to do next.", truncate(oneLine(p.RawContent), maxCapture))
}

// ---- modal and select ----

const reschedField = "due_string"

// parseISODate accepts a YYYY-MM-DD date and nothing else.
func parseISODate(s string) (string, bool) {
	s = strings.TrimSpace(s)
	if _, err := time.Parse("2006-01-02", s); err != nil {
		return "", false
	}
	return s, true
}

// modalValue returns the text of the input with the given custom ID in a modal submit.
func modalValue(d discordgo.ModalSubmitInteractionData, field string) string {
	var find func(cs []discordgo.MessageComponent) (string, bool)
	find = func(cs []discordgo.MessageComponent) (string, bool) {
		for _, c := range cs {
			switch v := c.(type) {
			case *discordgo.ActionsRow:
				if s, ok := find(v.Components); ok {
					return s, true
				}
			case discordgo.ActionsRow:
				if s, ok := find(v.Components); ok {
					return s, true
				}
			case *discordgo.TextInput:
				if v.CustomID == field {
					return v.Value, true
				}
			case discordgo.TextInput:
				if v.CustomID == field {
					return v.Value, true
				}
			}
		}
		return "", false
	}
	s, _ := find(d.Components)
	return s
}

// openReschedModal answers a [Reschedule…] tap with the date form. Discord wants the modal as the first response.
func (b *Bot) openReschedModal(i *discordgo.Interaction, proposalID int64) {
	err := b.dc.InteractionRespond(i, &discordgo.InteractionResponse{
		Type: discordgo.InteractionResponseModal,
		Data: &discordgo.InteractionResponseData{
			CustomID: customID(verbReschedModal, proposalID),
			Title:    "Reschedule",
			Components: []discordgo.MessageComponent{row(discordgo.TextInput{
				CustomID: reschedField, Label: "New due date (YYYY-MM-DD)", Style: discordgo.TextInputShort,
				Placeholder: "2026-12-01", Required: true, MinLength: 10, MaxLength: 10,
			})},
		},
	})
	if err != nil {
		b.log.Error("bot: open reschedule modal", "err", err)
	}
}

// onModalSubmit validates the date in the modal before it acknowledges; a bad date gets an ephemeral error and
// changes nothing.
func (b *Bot) onModalSubmit(i *discordgo.Interaction) {
	data := i.ModalSubmitData()
	verb, id, _, err := parseID(data.CustomID)
	if err != nil || verb != verbReschedModal {
		b.log.Warn("bot: unknown modal", "custom_id", data.CustomID)
		return
	}
	raw := modalValue(data, reschedField)
	date, ok := parseISODate(raw)
	if !ok {
		err := b.dc.InteractionRespond(i, &discordgo.InteractionResponse{
			Type: discordgo.InteractionResponseChannelMessageWithSource,
			Data: &discordgo.InteractionResponseData{
				Flags:   discordgo.MessageFlagsEphemeral,
				Content: fmt.Sprintf("%q is not a date. Use YYYY-MM-DD, for example 2026-12-01.", truncate(raw, 40)),
			},
		})
		if err != nil {
			b.log.Error("bot: answer bad date", "err", err)
		}
		return
	}
	if !b.ack(i, discordgo.InteractionResponseDeferredMessageUpdate, 0) {
		return
	}
	b.spawn(func(ctx context.Context) {
		b.onApplyReq(ctx, i, apply.Request{ProposalID: id, Kind: apply.KindReschedule, DueDate: date})
	})
}

// onNextPick handles the select menu of a next-coverage message.
func (b *Bot) onNextPick(ctx context.Context, i *discordgo.Interaction, proposalID int64) {
	vals := i.MessageComponentData().Values
	if len(vals) != 1 {
		b.followup(i, "Pick one task.")
		return
	}
	p, err := b.st.GetProposal(ctx, proposalID)
	if err != nil {
		b.lookupFailed(i, "item", err)
		return
	}
	c, ok := parseCoverage(p)
	if !ok || !slices.ContainsFunc(c.Options, func(o pickOption) bool { return o.ID == vals[0] }) {
		b.followup(i, "That task is not one of the options.")
		return
	}
	b.onApplyReq(ctx, i, apply.Request{ProposalID: proposalID, Kind: apply.KindSetNext, NextTaskID: vals[0]})
}

// restalePhase2 handles a changed task behind a phase 2 item. An overdue item is shown again with the fresh task; a
// next-coverage item goes back to its select menu.
func (b *Bot) restalePhase2(ctx context.Context, rev store.Review, old store.Proposal, res apply.Result) error {
	bg := context.WithoutCancel(ctx) // the write must complete even at shutdown, or the row stays applying
	if old.Kind == store.ProposalNextCoverage {
		if err := b.st.FinishApply(bg, old.ID, store.StatusFailed, ""); err != nil {
			return err
		}
		b.edit(rev.DiscordThreadID, old.DiscordMessageID,
			compose(coverageText(old), "🔄 the chosen task changed in Todoist, pick again"), itemButtons(old, buttonOpts{}))
		return nil
	}
	var names map[string]string
	if projects, err := b.todo.ListProjects(ctx); err != nil {
		b.log.Warn("bot: read projects", "err", err)
	} else {
		names = projectNames(projects)
	}
	raw, err := json.Marshal(overdueInfoFor(*res.Task, names))
	if err != nil {
		return err
	}
	np, err := b.st.MarkStale(bg, old.ID, todoist.Fingerprint(*res.Task), raw, "")
	if err != nil {
		if ferr := b.st.FinishApply(bg, old.ID, store.StatusFailed, ""); ferr != nil {
			b.log.Error("bot: release stale item", "proposal_id", old.ID, "err", ferr)
		}
		return fmt.Errorf("mark stale: %w", err)
	}
	b.edit(rev.DiscordThreadID, np.DiscordMessageID, compose("🔄 changed in Todoist, re-proposed", b.itemText(np)),
		itemButtons(np, buttonOpts{}))
	return nil
}

// leftNote is the line under an open item when its review ends by Done.
func leftNote(p store.Proposal) string {
	if p.Kind == store.ProposalInbox {
		return "_left in Inbox_"
	}
	return "_left as it is_"
}

// noOpenReviewText answers /review-status when no review is open.
func (b *Bot) noOpenReviewText(ctx context.Context) string {
	last, ok, err := b.st.LastReview(ctx)
	switch {
	case err != nil:
		b.log.Warn("bot: last review", "err", err)
		return "No open review."
	case !ok:
		return "No open review. No review yet."
	}
	return "No open review. Last review: " + last.StartedAt.In(b.cfg.Location).Format("2006-01-02")
}

func plural(n int, noun string) string {
	if n == 1 {
		return "1 " + noun
	}
	return fmt.Sprintf("%d %ss", n, noun)
}
