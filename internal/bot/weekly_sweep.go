package bot

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path"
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

const (
	verbKeepNext = "keepnext"

	// zombieAge is how long an unlabeled, undated task must be untouched to count as a zombie.
	zombieAge = 14 * 24 * time.Hour
)

// zombieInfo is what a zombie item message shows; it is stored in the proposal column of the row.
type zombieInfo struct {
	Project string `json:"project"`
	Days    int    `json:"days"`
}

func parseZombie(p store.Proposal) (zombieInfo, bool) {
	return parseProposalJSON[zombieInfo](p, store.ProposalZombie)
}

func zombieText(b *Bot, p store.Proposal) string {
	text := b.titleLine(p)
	if z, ok := parseZombie(p); ok {
		text += fmt.Sprintf("\n→ Zombie · %s · no labels, no date, untouched %d days", z.Project, z.Days)
	}
	return truncate(text, maxItemText)
}

func zombieButtons(p store.Proposal, o buttonOpts) []discordgo.MessageComponent {
	var cs []discordgo.MessageComponent
	if o.Retry {
		cs = append(cs, retryBtn(p, o))
	}
	cs = append(cs,
		keepBtn(closeID(p.ID, store.OutcomeKept), "Keep"),
		btn("Reschedule…", customID(verbResched, p.ID), discordgo.SecondaryButton),
		somedayBtn(p.ID),
		deleteBtn(p.ID, "🗑 Delete"),
	)
	return append([]discordgo.MessageComponent{row(cs...)}, taskLaunchRow(p, o)...)
}

func parseNextMultiple(p store.Proposal) (coverageInfo, bool) {
	return parseProposalJSON[coverageInfo](p, store.ProposalNextMultiple)
}

func nextMultipleText(p store.Proposal) string {
	return fmt.Sprintf("**%s**\nPick the one that stays next.", truncate(oneLine(p.RawContent), maxCapture))
}

func nextMultipleButtons(p store.Proposal) []discordgo.MessageComponent {
	c, ok := parseNextMultiple(p)
	if !ok || len(c.Options) == 0 {
		return nil
	}
	opts := make([]discordgo.SelectMenuOption, 0, len(c.Options))
	for _, o := range c.Options {
		opts = append(opts, discordgo.SelectMenuOption{Label: o.Label, Value: o.ID})
	}
	return []discordgo.MessageComponent{row(discordgo.SelectMenu{
		CustomID: customID(verbKeepNext, p.ID), Placeholder: "Pick the next action to keep", Options: opts,
	})}
}

// onKeepNext handles the select menu of a next-multiple message.
func (b *Bot) onKeepNext(ctx context.Context, i *discordgo.Interaction, proposalID int64) {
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
	c, ok := parseNextMultiple(p)
	if !ok || !slices.ContainsFunc(c.Options, func(o pickOption) bool { return o.ID == vals[0] }) {
		b.followup(i, "That task is not one of the options.")
		return
	}
	b.onApplyReq(ctx, i, apply.Request{ProposalID: proposalID, Kind: apply.KindKeepNext, NextTaskID: vals[0]})
}

func init() {
	registerKind(store.ProposalZombie, kindView{
		text:    func(b *Bot, p store.Proposal) string { return zombieText(b, p) },
		buttons: func(_ *Bot, p store.Proposal, o buttonOpts) []discordgo.MessageComponent { return zombieButtons(p, o) },
		restale: func(b *Bot, ctx context.Context, rev store.Review, old store.Proposal, res apply.Result) error {
			return b.restaleInfo(ctx, rev, old, res, func(t todoist.Task, n map[string]string) any {
				return zombieInfo{Project: n[t.ProjectID], Days: zombieDays(b.cfg.Now(), lastTouched(t))}
			})
		},
		left:       leftAsItIs,
		taskLaunch: true,
		chat: ownTaskChat("An open task with no labels, no date and no activity for a long time. Alex keeps, " +
			"reschedules, moves to Someday/Maybe or deletes it."),
	})
	registerKind(store.ProposalNextMultiple, kindView{
		text: func(_ *Bot, p store.Proposal) string { return nextMultipleText(p) },
		buttons: func(_ *Bot, p store.Proposal, _ buttonOpts) []discordgo.MessageComponent {
			return nextMultipleButtons(p)
		},
		left: leftAsItIs,
		chat: func(_ *Bot, p store.Proposal) (chatScope, error) {
			c, ok := parseNextMultiple(p)
			if !ok {
				return chatScope{}, errors.New("the stored item cannot be read")
			}
			ids := optionIDs(c.Options)
			for _, h := range c.Holders {
				if !slices.Contains(ids, h) {
					ids = append(ids, h)
				}
			}
			return chatScope{
				about:   "A project with more than one next action. Alex keeps next on one task.",
				taskIDs: ids, ops: chatTaskOps,
			}, nil
		},
	})
	registerComponent(verbKeepNext, componentHandler{run: func(b *Bot, ctx context.Context, i *discordgo.Interaction, id int64, _ string) {
		b.onKeepNext(ctx, i, id)
	}})
}

// lastTouched is when the task was last added or edited; the zero time when neither is known.
func lastTouched(t todoist.Task) time.Time {
	if t.UpdatedAt.After(t.AddedAt) {
		return t.UpdatedAt
	}
	return t.AddedAt
}

func zombieDays(now, lastActive time.Time) int {
	return int(now.Sub(lastActive) / (24 * time.Hour))
}

// lastActivity maps every task ID to the newest activity in its subtree: its own add or edit, the add or edit of an
// open descendant, or the completion of a completed descendant. A parent whose subtasks move is not a zombie.
func lastActivity(open, completed []todoist.Task) map[string]time.Time {
	parent := make(map[string]string, len(open)+len(completed))
	for _, t := range open {
		parent[t.ID] = t.ParentID
	}
	for _, t := range completed {
		parent[t.ID] = t.ParentID
	}
	out := make(map[string]time.Time, len(parent))
	// bump walks up from id. It stops at an ancestor that is already as new: every bump goes up to the root, so the
	// ancestors above that one are as new too.
	bump := func(id string, at time.Time) {
		for ; id != "" && at.After(out[id]); id = parent[id] {
			out[id] = at
		}
	}
	for _, t := range open {
		bump(t.ID, lastTouched(t))
	}
	for _, t := range completed {
		bump(t.ID, t.CompletedAt)
	}
	return out
}

// hasLabelBesidesEn reports a label other than en: en alone does not make a task labeled.
func hasLabelBesidesEn(t todoist.Task) bool {
	return slices.ContainsFunc(t.Labels, func(l string) bool { return l != proposer.LabelEn })
}

// isZombie: open, top-level (a subtask belongs to its parent's plan), no labels besides en, no due date, and no
// activity in its subtree (lastActive, from lastActivity) for zombieAge.
func isZombie(now time.Time, t todoist.Task, lastActive time.Time) bool {
	if !isOpenTask(t) || t.ParentID != "" || t.Due != nil || lastActive.IsZero() {
		return false
	}
	if hasLabelBesidesEn(t) {
		return false
	}
	return now.Sub(lastActive) >= zombieAge
}

// sweepProject is one active project of the weekly sweep with its open tasks.
type sweepProject struct {
	project todoist.Project
	tasks   []todoist.Task
}

// activeSweepProjects lists the projects the sweep reports, sorted by name: not archived, deleted, Inbox, Someday or a
// Focus project, with at least one open task.
func activeSweepProjects(rules ProjectRules, projects []todoist.Project, tasks []todoist.Task) []sweepProject {
	byProject := map[string][]todoist.Task{}
	for _, t := range tasks {
		if isOpenTask(t) {
			byProject[t.ProjectID] = append(byProject[t.ProjectID], t)
		}
	}
	var out []sweepProject
	for _, p := range projects {
		if p.IsArchived || p.IsDeleted || p.InboxProject || strings.EqualFold(p.Name, proposer.SomedayProject) ||
			rules.sweepExcluded(p.Name) || len(byProject[p.ID]) == 0 {
			continue
		}
		out = append(out, sweepProject{project: p, tasks: byProject[p.ID]})
	}
	sort.SliceStable(out, func(i, j int) bool {
		return strings.ToLower(out[i].project.Name) < strings.ToLower(out[j].project.Name)
	})
	return out
}

// overviewDir is the vault directory of a project's overview notes, with a trailing slash.
func (r ProjectRules) overviewDir(name string) string { return path.Join(r.OverviewDir, name) + "/" }

// hasOverviewNote reports whether the note index has an overview note under <OverviewDir>/<name>/.
func hasOverviewNote(rules ProjectRules, index []string, name string) bool {
	dir := rules.overviewDir(name)
	return slices.ContainsFunc(index, func(p string) bool {
		return strings.HasPrefix(p, dir) && strings.Contains(strings.ToLower(path.Base(p)), "overview")
	})
}

// sweepSummary is the one-line summary of a project. next counts only the tasks that take part in the next check.
func sweepSummary(rules ProjectRules, sp sweepProject, nextCount int, index []string) string {
	unlabeled, waiting := 0, 0
	for _, t := range sp.tasks {
		if !hasLabelBesidesEn(t) {
			unlabeled++
		}
		if slices.Contains(t.Labels, proposer.LabelWaitingFor) {
			waiting++
		}
	}
	line := fmt.Sprintf("**%s** — %s · next %d · unlabeled %d · waiting %d",
		sp.project.Name, plural(len(sp.tasks), "task"), nextCount, unlabeled, waiting)
	if name := sp.project.Name; rules.overviewProject(name) && !hasOverviewNote(rules, index, name) {
		line += " · ⚠️ no overview note in " + rules.overviewDir(name)
	}
	return line
}

func weeklySweepPrepare(b *Bot, ctx context.Context, rev store.Review) (func(ctx context.Context) error, error) {
	projects, tasks, err := b.readProjectsAndTasks(ctx)
	if err != nil {
		return nil, err
	}
	overdue, err := b.readOverdue(ctx)
	if err != nil {
		return nil, err
	}
	index, err := b.rv.NoteIndex()
	if err != nil {
		return nil, fmt.Errorf("read vault note index: %w", err)
	}
	now := b.cfg.Now()
	// Only completions inside zombieAge can make a task active.
	completed, err := b.todo.ListCompletedTasks(ctx, now.Add(-zombieAge), now)
	if err != nil {
		return nil, fmt.Errorf("read completed tasks: %w", err)
	}
	activity := lastActivity(tasks, completed)
	return func(ctx context.Context) error {
		closed, err := b.postOverdue(ctx, rev, overdueOrder(overdue, projects), projectNames(projects))
		if err != nil || closed {
			return err
		}
		active := activeSweepProjects(b.cfg.Projects, projects, tasks)
		head := fmt.Sprintf("**Phase 2 · Projects** — %s.", plural(len(active), "active project"))
		if !b.sayIfOpen(ctx, rev.ID, rev.DiscordThreadID, head) {
			return nil
		}
		for _, sp := range active {
			closed, err := b.postSweepProject(ctx, rev, sp, index, now, activity)
			if err != nil || closed {
				return err
			}
		}
		return nil
	}, nil
}

// postSweepProject posts the summary of one project and its coverage, next-multiple and zombie items. activity is
// lastActivity of every task.
func (b *Bot) postSweepProject(ctx context.Context, rev store.Review, sp sweepProject, index []string, now time.Time, activity map[string]time.Time) (closed bool, err error) {
	subtask := b.cfg.Projects.subtaskProject(sp.project.Name)
	var holders []todoist.Task
	for _, t := range sp.tasks {
		if todoist.IsNextHolder(t, subtask) {
			holders = append(holders, t)
		}
	}
	if !b.sayIfOpen(ctx, rev.ID, rev.DiscordThreadID, sweepSummary(b.cfg.Projects, sp, len(holders), index)) {
		return true, nil
	}
	switch {
	case len(holders) == 0:
		for _, g := range coverageGaps(b.cfg.Projects, []todoist.Project{sp.project}, sp.tasks) {
			if closed, err := b.postCoverageGap(ctx, rev, g); err != nil || closed {
				return closed, err
			}
		}
	case len(holders) >= 2:
		slices.SortStableFunc(holders, byAddedThenID)
		info := coverageInfo{Project: sp.project.Name}
		for _, t := range holders {
			info.Holders = append(info.Holders, t.ID)
			if len(info.Options) < maxSelectOptions {
				info.Options = append(info.Options, pickOption{ID: t.ID, Label: truncate(oneLine(t.Content), 100)})
			}
		}
		raw, merr := json.Marshal(info)
		if merr != nil {
			return false, merr
		}
		if closed, err := b.insertAndPost(ctx, rev.DiscordThreadID, store.Proposal{
			ReviewID: rev.ID, Kind: store.ProposalNextMultiple, TodoistProjectID: sp.project.ID,
			RawContent: fmt.Sprintf("Project %s has %d next actions", sp.project.Name, len(holders)), Proposal: raw,
		}); err != nil || closed {
			return closed, err
		}
	}

	var zombies []todoist.Task
	for _, t := range sp.tasks {
		if isZombie(now, t, activity[t.ID]) {
			zombies = append(zombies, t)
		}
	}
	sort.SliceStable(zombies, func(i, j int) bool {
		if li, lj := activity[zombies[i].ID], activity[zombies[j].ID]; !li.Equal(lj) {
			return li.Before(lj)
		}
		return zombies[i].ID < zombies[j].ID
	})
	for _, t := range zombies {
		if closed, err := b.postTaskRow(ctx, rev, store.ProposalZombie, t, zombieInfo{Project: sp.project.Name, Days: zombieDays(now, activity[t.ID])}); err != nil || closed {
			return closed, err
		}
	}
	return false, nil
}
