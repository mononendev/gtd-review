package bot

import (
	"cmp"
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
	// Tree is the glyph prefix of the option's line in a tree list; empty for a root line.
	Tree string `json:"tree,omitempty"`
	// Path names the option's open ancestors, root first, joined by " › "; empty for a top-level task.
	Path string `json:"path,omitempty"`
}

// coverageInfo is a next-coverage message: the project and the tasks the select menu offers.
type coverageInfo struct {
	Project string       `json:"project"`
	Options []pickOption `json:"options"`
	// Holders are the ids of the tasks the sweep counted as next in the project; keep_next un-nexts exactly these.
	// Only a next-multiple row has them.
	Holders []string `json:"holders,omitempty"`
}

func parseOverdue(p store.Proposal) (overdueInfo, bool) {
	return parseProposalJSON[overdueInfo](p, store.ProposalOverdue)
}

func parseCoverage(p store.Proposal) (coverageInfo, bool) {
	return parseProposalJSON[coverageInfo](p, store.ProposalNextCoverage)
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

// somedayIDs is the set of IDs of every project named Someday/Maybe, archived or not. Tasks in an archived one still
// stay out of the overdue and waiting lists.
func somedayIDs(projects []todoist.Project) map[string]bool {
	ids := map[string]bool{}
	for _, p := range projects {
		if strings.EqualFold(p.Name, proposer.SomedayProject) {
			ids[p.ID] = true
		}
	}
	return ids
}

// readProjectsAndTasks reads every project and every task of the account.
func (b *Bot) readProjectsAndTasks(ctx context.Context) ([]todoist.Project, []todoist.Task, error) {
	projects, err := b.todo.ListProjects(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("read projects: %w", err)
	}
	tasks, err := b.todo.ListTasks(ctx, todoist.TaskQuery{})
	if err != nil {
		return nil, nil, fmt.Errorf("read tasks: %w", err)
	}
	return projects, tasks, nil
}

// readOverdue reads the tasks Todoist's "overdue" filter returns.
func (b *Bot) readOverdue(ctx context.Context) ([]todoist.Task, error) {
	tasks, err := b.todo.ListTasksByFilter(ctx, "overdue")
	if err != nil {
		return nil, fmt.Errorf("read overdue tasks: %w", err)
	}
	return tasks, nil
}

// overdueOrder keeps the open overdue tasks that are not in Someday/Maybe and sorts them oldest due first, then
// oldest added first.
func overdueOrder(tasks []todoist.Task, projects []todoist.Project) []todoist.Task {
	someday := somedayIDs(projects)
	var out []todoist.Task
	for _, t := range tasks {
		if isOpenTask(t) && !someday[t.ProjectID] {
			out = append(out, t)
		}
	}
	dueDate := func(t todoist.Task) string {
		if t.Due == nil {
			return ""
		}
		return t.Due.Date
	}
	undated := func(date string) int {
		if date == "" {
			return 1
		}
		return 0
	}
	slices.SortStableFunc(out, func(a, b todoist.Task) int {
		da, db := dueDate(a), dueDate(b)
		return cmp.Or(
			cmp.Compare(undated(da), undated(db)), // no date sorts last
			cmp.Compare(da, db),
			a.AddedAt.Compare(b.AddedAt),
			cmp.Compare(a.ID, b.ID),
		)
	})
	return out
}

func overdueInfoFor(t todoist.Task, names map[string]string) overdueInfo {
	o := overdueInfo{Project: names[t.ProjectID]}
	if t.Due != nil {
		o.Due, o.DueString, o.Recurring = t.Due.Date, t.Due.String, t.Recurring()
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
	return slices.Contains(t.Labels, proposer.LabelNext)
}

// coverageGaps finds the projects to report, sorted by name. The select options are the project's open tasks without
// the waiting_for ones, in tree order (each top-level task oldest first, followed by its subtasks), at most
// maxSelectOptions. A project whose open tasks are all waiting_for has nothing to pick and is not reported.
func coverageGaps(rules ProjectRules, projects []todoist.Project, tasks []todoist.Task) []coverageGap {
	forest := todoist.NewForest(tasks)
	byProject := map[string][]todoist.Task{}
	for _, t := range tasks {
		if isOpenTask(t) {
			byProject[t.ProjectID] = append(byProject[t.ProjectID], t)
		}
	}
	var out []coverageGap
	for _, p := range projects {
		if p.IsArchived || p.IsDeleted || p.InboxProject || rules.coverageExcluded(p.Name) {
			continue
		}
		open := byProject[p.ID]
		if len(open) == 0 || slices.ContainsFunc(open, isNext) {
			continue
		}
		eligible := slices.DeleteFunc(slices.Clone(open), func(t todoist.Task) bool {
			return slices.Contains(t.Labels, proposer.LabelWaitingFor)
		})
		if len(eligible) == 0 {
			continue
		}
		ordered := treeOrder(eligible)
		ordered = ordered[:min(len(ordered), maxSelectOptions)]
		out = append(out, coverageGap{Project: p.Name, ID: p.ID, Options: treeOptions(ordered, forest, pickLabel)})
	}
	sort.SliceStable(out, func(i, j int) bool { return strings.ToLower(out[i].Project) < strings.ToLower(out[j].Project) })
	return out
}

// pickLabel is the label of a task in a next-action select menu.
func pickLabel(t todoist.Task) string { return truncate(oneLine(t.Content), 100) }

// ---- phase 2 flow ----

func init() {
	for _, kind := range []string{store.KindDaily, store.KindManual} {
		registerPhase(kind, 1, phase{name: "Inbox"})
		registerPhase(kind, 2, phase{name: "Overdue and next actions", prepare: phase2Prepare})
	}
}

// phase2Prepare reads what phase 2 shows; its post function posts the overdue tasks and the next-coverage gaps.
func phase2Prepare(b *Bot, ctx context.Context, rev store.Review) (func(ctx context.Context) error, error) {
	projects, tasks, err := b.readProjectsAndTasks(ctx)
	if err != nil {
		return nil, err
	}
	overdue, err := b.readOverdue(ctx)
	if err != nil {
		return nil, err
	}
	return func(ctx context.Context) error {
		reviewID := rev.ID
		closed, err := b.postOverdue(ctx, rev, overdueOrder(overdue, projects), projectNames(projects), todoist.NewForest(tasks))
		if err != nil || closed {
			return err
		}

		gaps := coverageGaps(b.cfg.Projects, projects, tasks)
		head := "**Phase 2 · Next actions** — every active project has one."
		if len(gaps) > 0 {
			head = fmt.Sprintf("**Phase 2 · Next actions** — %s without one.", plural(len(gaps), "project"))
		}
		if !b.sayIfOpen(ctx, reviewID, rev.DiscordThreadID, head) {
			return nil
		}
		for _, g := range gaps {
			if closed, err := b.postCoverageGap(ctx, rev, g); err != nil || closed {
				return err
			}
		}
		return nil
	}, nil
}

// postOverdue posts the overdue heading and one item per task, each inside its tree in forest. closed is true when the
// review ended meanwhile.
func (b *Bot) postOverdue(ctx context.Context, rev store.Review, ordered []todoist.Task, names map[string]string, forest todoist.Forest) (closed bool, err error) {
	head := "**Phase 2 · Overdue** — nothing is overdue."
	if len(ordered) > 0 {
		head = fmt.Sprintf("**Phase 2 · Overdue** — %s, oldest due first.", plural(len(ordered), "task"))
	}
	if !b.sayIfOpen(ctx, rev.ID, rev.DiscordThreadID, head) {
		return true, nil
	}
	for _, t := range ordered {
		if closed, err := b.postTaskRow(ctx, rev, store.ProposalOverdue, t, forest.Lineage(t), overdueInfoFor(t, names)); err != nil || closed {
			return closed, err
		}
	}
	return false, nil
}

// postCoverageGap posts the next-coverage item of a project without a next action. closed is true when the review
// ended meanwhile.
func (b *Bot) postCoverageGap(ctx context.Context, rev store.Review, g coverageGap) (closed bool, err error) {
	raw, err := json.Marshal(coverageInfo{Project: g.Project, Options: g.Options})
	if err != nil {
		return false, err
	}
	return b.insertAndPost(ctx, rev.DiscordThreadID, store.Proposal{
		ReviewID: rev.ID, Kind: store.ProposalNextCoverage, TodoistProjectID: g.ID,
		RawContent: fmt.Sprintf("Project %s has no next action", g.Project), Proposal: raw,
	})
}

// say posts a plain message and logs a failure.
func (b *Bot) say(threadID, text string) {
	if _, err := b.post(threadID, text, nil, nil); err != nil {
		b.log.Warn("bot: post message", "err", err)
	}
}

// Remind posts a reminder in a review thread. In live mode it mentions the user.
func (b *Bot) Remind(threadID, text string) error {
	_, err := b.postMention(threadID, text, nil)
	return err
}

// Supersede closes an open review because the next one starts. Its open items lose their buttons and the header says
// so. A review that is already closed is left alone.
func (b *Bot) Supersede(ctx context.Context, reviewID int64) error {
	defer b.lockReview(reviewID)()
	_, _, closed, err := b.closeAndStrip(ctx, reviewID, store.EndSuperseded, func(store.Proposal) string { return "_superseded by the next review_" })
	if !closed && errors.Is(err, store.ErrNotFound) {
		return nil
	}
	return err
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
	{"activated", "activated"}, {"resolved", "resolved"}, {"followed_up", "followed up"}, {"captured", "to Inbox"},
	{"skipped", "skipped"}, {"linked", "linked"}, {"unlinked", "unlinked"}, {"actioned", "changed by chat"},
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

// ---- phase 2 buttons ----

func overdueButtons(p store.Proposal, o buttonOpts) []discordgo.MessageComponent {
	var cs []discordgo.MessageComponent
	if o.Retry {
		cs = append(cs, retryBtn(p, o))
	}
	cs = append(cs,
		keepBtn(customID(verbKeep, p.ID), "Keep today"),
		btn("Reschedule…", customID(verbResched, p.ID), discordgo.SecondaryButton),
		somedayBtn(p.ID),
		deleteBtn(p.ID, "🗑 Delete"),
	)
	return append([]discordgo.MessageComponent{row(cs...)}, taskLaunchRow(p, o)...)
}

func coverageButtons(p store.Proposal) []discordgo.MessageComponent {
	c, ok := parseCoverage(p)
	if !ok || len(c.Options) == 0 {
		return nil
	}
	return []discordgo.MessageComponent{row(discordgo.SelectMenu{
		CustomID: customID(verbNextPick, p.ID), Placeholder: "Pick the next action", Options: menuOptions(c.Options),
	})}
}

func (b *Bot) overdueText(p store.Proposal) string {
	var sb strings.Builder
	sb.WriteString(b.titleLine(p))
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
	var sb strings.Builder
	fmt.Fprintf(&sb, "**%s**\nPick the task to do next.", truncate(oneLine(p.RawContent), maxCapture))
	if c, ok := parseCoverage(p); ok {
		writeOptionLines(&sb, c.Options)
	}
	return truncate(sb.String(), maxItemText)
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

// onReschedSubmit validates the date in the modal before it acknowledges; a bad date gets an ephemeral error and
// changes nothing.
func (b *Bot) onReschedSubmit(i *discordgo.Interaction, id int64, data discordgo.ModalSubmitInteractionData) {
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

// restaleInfo handles a changed task behind a "show the task again" item: the row is marked stale with the fresh
// task and its message shows the new display data that info builds.
func (b *Bot) restaleInfo(ctx context.Context, rev store.Review, old store.Proposal, res apply.Result, info func(t todoist.Task, projectNames map[string]string) any) error {
	var names map[string]string
	if projects, err := b.todo.ListProjects(ctx); err != nil {
		b.log.Warn("bot: read projects", "err", err)
	} else {
		names = projectNames(projects)
	}
	raw, err := json.Marshal(info(*res.Task, names))
	if err != nil {
		return err
	}
	lineage, err := b.readLineage(ctx, *res.Task)
	if err != nil {
		return err
	}
	np, err := b.st.MarkStale(ctx, old.ID, todoist.Fingerprint(*res.Task), res.Task.Content, treeJSON(lineage), raw, "")
	if err != nil {
		return fmt.Errorf("mark stale: %w", err)
	}
	b.edit(rev.DiscordThreadID, np.DiscordMessageID, compose("🔄 changed in Todoist, re-proposed", b.itemText(np)),
		b.buttons(np, buttonOpts{}))
	return nil
}

func init() {
	registerKind(store.ProposalOverdue, kindView{
		text:    func(b *Bot, p store.Proposal) string { return b.overdueText(p) },
		buttons: func(_ *Bot, p store.Proposal, o buttonOpts) []discordgo.MessageComponent { return overdueButtons(p, o) },
		restale: func(b *Bot, ctx context.Context, rev store.Review, old store.Proposal, res apply.Result) error {
			return b.restaleInfo(ctx, rev, old, res, func(t todoist.Task, n map[string]string) any { return overdueInfoFor(t, n) })
		},
		left:       leftAsItIs,
		taskLaunch: true,
		chat: ownTaskChat("An overdue task. Alex decides: do it today, give it a new date, move it to Someday/Maybe, " +
			"or delete it."),
	})
	registerKind(store.ProposalNextCoverage, kindView{
		text:    func(_ *Bot, p store.Proposal) string { return coverageText(p) },
		buttons: func(_ *Bot, p store.Proposal, _ buttonOpts) []discordgo.MessageComponent { return coverageButtons(p) },
		left:    leftAsItIs,
		chat: func(_ *Bot, p store.Proposal) (chatScope, error) {
			c, ok := parseCoverage(p)
			if !ok {
				return chatScope{}, errors.New("the stored item cannot be read")
			}
			return chatScope{
				about:   "A project with no next action. Alex picks the task that gets the next label.",
				taskIDs: optionIDs(c.Options), ops: chatTaskOps,
			}, nil
		},
	})
	registerComponent(verbKeep, componentHandler{run: func(b *Bot, ctx context.Context, i *discordgo.Interaction, id int64, _ string) {
		b.onApply(ctx, i, id, apply.KindKeepToday)
	}})
	registerComponent(verbNextPick, componentHandler{run: func(b *Bot, ctx context.Context, i *discordgo.Interaction, id int64, _ string) {
		b.onNextPick(ctx, i, id)
	}})
	registerComponent(verbResched, componentHandler{modal: func(b *Bot, i *discordgo.Interaction, id int64) {
		b.openReschedModal(i, id) // the modal is the first response; there is no separate acknowledgement
	}})
	registerModal(verbReschedModal, func(b *Bot, i *discordgo.Interaction, id int64, data discordgo.ModalSubmitInteractionData) {
		b.onReschedSubmit(i, id, data)
	})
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
