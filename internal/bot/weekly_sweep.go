package bot

import (
	"context"
	"encoding/json"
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

	// clientsProject has customer-build subtasks that are exempt from next and zombie checks.
	clientsProject = "Clients"
)

// overviewProjects are the projects that must have an overview note in the vault.
var overviewProjects = []string{"Clients", "Side Project"}

// zombieInfo is what a zombie item message shows; it is stored in the proposal column of the row.
type zombieInfo struct {
	Project string `json:"project"`
	Days    int    `json:"days"`
}

func parseZombie(p store.Proposal) (zombieInfo, bool) {
	var z zombieInfo
	if p.Kind != store.ProposalZombie || len(p.Proposal) == 0 || json.Unmarshal(p.Proposal, &z) != nil {
		return zombieInfo{}, false
	}
	return z, true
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
	return []discordgo.MessageComponent{row(cs...)}
}

func parseNextMultiple(p store.Proposal) (coverageInfo, bool) {
	var c coverageInfo
	if p.Kind != store.ProposalNextMultiple || len(p.Proposal) == 0 || json.Unmarshal(p.Proposal, &c) != nil {
		return coverageInfo{}, false
	}
	return c, true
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

// restaleNextMultiple sends a next-multiple item back to its select menu.
func restaleNextMultiple(b *Bot, ctx context.Context, rev store.Review, old store.Proposal, _ apply.Result) error {
	bg := context.WithoutCancel(ctx)
	if err := b.st.FinishApply(bg, old.ID, store.StatusFailed, ""); err != nil {
		return err
	}
	b.edit(rev.DiscordThreadID, old.DiscordMessageID,
		compose(nextMultipleText(old), "🔄 the chosen task changed in Todoist, pick again"), b.buttons(old, buttonOpts{}))
	return nil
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
				return zombieInfo{Project: n[t.ProjectID], Days: zombieDays(b.cfg.Now(), t)}
			})
		},
		left: leftAsItIs,
	})
	registerKind(store.ProposalNextMultiple, kindView{
		text: func(_ *Bot, p store.Proposal) string { return nextMultipleText(p) },
		buttons: func(_ *Bot, p store.Proposal, _ buttonOpts) []discordgo.MessageComponent {
			return nextMultipleButtons(p)
		},
		restale: restaleNextMultiple,
		left:    leftAsItIs,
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

func zombieDays(now time.Time, t todoist.Task) int {
	return int(now.Sub(lastTouched(t)) / (24 * time.Hour))
}

// isZombie: open, top-level (a subtask belongs to its parent's plan), no labels besides en, no due date, untouched
// for zombieAge.
func isZombie(now time.Time, t todoist.Task) bool {
	if !isOpenTask(t) || t.ParentID != "" || t.Due != nil || lastTouched(t).IsZero() {
		return false
	}
	if slices.ContainsFunc(todoist.NormalizeLabels(t.Labels), func(l string) bool { return l != proposer.LabelEn }) {
		return false
	}
	return now.Sub(lastTouched(t)) >= zombieAge
}

// sweepProject is one active project of the weekly sweep with its open tasks.
type sweepProject struct {
	project todoist.Project
	tasks   []todoist.Task
}

// activeSweepProjects lists the projects the sweep reports, sorted by name: not archived, deleted, Inbox, Someday or a
// Focus project, with at least one open task.
func activeSweepProjects(projects []todoist.Project, tasks []todoist.Task) []sweepProject {
	byProject := map[string][]todoist.Task{}
	for _, t := range tasks {
		if isOpenTask(t) {
			byProject[t.ProjectID] = append(byProject[t.ProjectID], t)
		}
	}
	var out []sweepProject
	for _, p := range projects {
		if p.IsArchived || p.IsDeleted || p.InboxProject || strings.EqualFold(p.Name, proposer.SomedayProject) ||
			strings.HasPrefix(p.Name, "Focus - ") || len(byProject[p.ID]) == 0 {
			continue
		}
		out = append(out, sweepProject{project: p, tasks: byProject[p.ID]})
	}
	sort.SliceStable(out, func(i, j int) bool {
		return strings.ToLower(out[i].project.Name) < strings.ToLower(out[j].project.Name)
	})
	return out
}

// hasOverviewNote reports whether the note index has an overview note under 10-Resources/Work/<name>/.
func hasOverviewNote(index []string, name string) bool {
	dir := "10-Resources/Work/" + name + "/"
	return slices.ContainsFunc(index, func(p string) bool {
		return strings.HasPrefix(p, dir) && strings.Contains(strings.ToLower(path.Base(p)), "overview")
	})
}

// sweepSummary is the one-line summary of a project. next counts only the tasks that take part in the next check.
func sweepSummary(sp sweepProject, nextCount int, index []string) string {
	unlabeled, waiting := 0, 0
	for _, t := range sp.tasks {
		if !slices.ContainsFunc(todoist.NormalizeLabels(t.Labels), func(l string) bool { return l != proposer.LabelEn }) {
			unlabeled++
		}
		if weeklyHasLabel(t, proposer.LabelWaitingFor) {
			waiting++
		}
	}
	line := fmt.Sprintf("**%s** — %s · next %d · unlabeled %d · waiting %d",
		sp.project.Name, plural(len(sp.tasks), "task"), nextCount, unlabeled, waiting)
	for _, name := range overviewProjects {
		if sp.project.Name == name && !hasOverviewNote(index, name) {
			line += " · ⚠️ no overview note in 10-Resources/Work/" + name + "/"
		}
	}
	return line
}

func weeklySweepPrepare(b *Bot, ctx context.Context, rev store.Review) (func(ctx context.Context) error, error) {
	projects, err := b.todo.ListProjects(ctx)
	if err != nil {
		return nil, fmt.Errorf("read projects: %w", err)
	}
	overdue, err := b.todo.ListTasksByFilter(ctx, "overdue")
	if err != nil {
		return nil, fmt.Errorf("read overdue tasks: %w", err)
	}
	tasks, err := b.todo.ListTasks(ctx, todoist.TaskQuery{})
	if err != nil {
		return nil, fmt.Errorf("read tasks: %w", err)
	}
	index := b.rv.NoteIndex()
	return func(ctx context.Context) error {
		closed, err := b.postOverdue(ctx, rev, overdueOrder(overdue, projects), projectNames(projects))
		if err != nil || closed {
			return err
		}
		active := activeSweepProjects(projects, tasks)
		head := fmt.Sprintf("**Phase 2 · Projects** — %s.", plural(len(active), "active project"))
		if !b.sayIfOpen(ctx, rev.ID, rev.DiscordThreadID, head) {
			return nil
		}
		now := b.cfg.Now()
		for _, sp := range active {
			closed, err := b.postSweepProject(ctx, rev, sp, index, now)
			if err != nil || closed {
				return err
			}
		}
		return nil
	}, nil
}

// postSweepProject posts the summary of one project and its coverage, next-multiple and zombie items.
func (b *Bot) postSweepProject(ctx context.Context, rev store.Review, sp sweepProject, index []string, now time.Time) (closed bool, err error) {
	// Clients customer builds are subtasks: only top-level tasks count for next and zombies.
	var counted []todoist.Task
	for _, t := range sp.tasks {
		if sp.project.Name == clientsProject && t.ParentID != "" {
			continue
		}
		counted = append(counted, t)
	}
	var holders []todoist.Task
	for _, t := range counted {
		if isNext(t) {
			holders = append(holders, t)
		}
	}
	if !b.sayIfOpen(ctx, rev.ID, rev.DiscordThreadID, sweepSummary(sp, len(holders), index)) {
		return true, nil
	}
	post := func(row store.Proposal) (bool, error) {
		return b.insertAndPost(ctx, rev.DiscordThreadID, row)
	}

	switch {
	case len(holders) == 0:
		for _, g := range coverageGaps([]todoist.Project{sp.project}, sp.tasks) {
			raw, merr := json.Marshal(coverageInfo{Project: g.Project, Options: g.Options})
			if merr != nil {
				return false, merr
			}
			if closed, err := post(store.Proposal{
				ReviewID: rev.ID, Kind: store.ProposalNextCoverage, TodoistProjectID: g.ID,
				RawContent: fmt.Sprintf("Project %s has no next action", g.Project), Proposal: raw,
			}); err != nil || closed {
				return closed, err
			}
		}
	case len(holders) >= 2:
		sort.SliceStable(holders, func(i, j int) bool {
			if !holders[i].AddedAt.Equal(holders[j].AddedAt) {
				return holders[i].AddedAt.Before(holders[j].AddedAt)
			}
			return holders[i].ID < holders[j].ID
		})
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
		if closed, err := post(store.Proposal{
			ReviewID: rev.ID, Kind: store.ProposalNextMultiple, TodoistProjectID: sp.project.ID,
			RawContent: fmt.Sprintf("Project %s has %d next actions", sp.project.Name, len(holders)), Proposal: raw,
		}); err != nil || closed {
			return closed, err
		}
	}

	var zombies []todoist.Task
	for _, t := range counted {
		if isZombie(now, t) {
			zombies = append(zombies, t)
		}
	}
	sort.SliceStable(zombies, func(i, j int) bool {
		if li, lj := lastTouched(zombies[i]), lastTouched(zombies[j]); !li.Equal(lj) {
			return li.Before(lj)
		}
		return zombies[i].ID < zombies[j].ID
	})
	for _, t := range zombies {
		raw, merr := json.Marshal(zombieInfo{Project: sp.project.Name, Days: zombieDays(now, t)})
		if merr != nil {
			return false, merr
		}
		row := store.Proposal{
			ReviewID: rev.ID, Kind: store.ProposalZombie, TodoistTaskID: t.ID, TodoistProjectID: t.ProjectID,
			RawContent: t.Content, TaskContent: t.Content, Fingerprint: todoist.Fingerprint(t), Proposal: raw,
		}
		if !t.AddedAt.IsZero() {
			added := t.AddedAt
			row.TaskAddedAt = &added
		}
		if closed, err := post(row); err != nil || closed {
			return closed, err
		}
	}
	return false, nil
}
