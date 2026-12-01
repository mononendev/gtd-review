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
	"github.com/mononendev/gtd-review/internal/review"
	"github.com/mononendev/gtd-review/internal/store"
	"github.com/mononendev/gtd-review/internal/todoist"
)

const (
	verbActivate = "activate"

	// somedayStaleAge is how long a task sits in Someday/Maybe before the review asks if it is still relevant.
	somedayStaleAge = 90 * 24 * time.Hour
)

// somedayList is one chunk of the Someday/Maybe list: the tasks its select menu offers.
type somedayList struct {
	Options []pickOption `json:"options"`
}

// staleInfo is what a stale Someday item message shows.
type staleInfo struct {
	Since string `json:"since"`
	Days  int    `json:"days"`
}

func parseSomedayList(p store.Proposal) (somedayList, bool) {
	var l somedayList
	if p.Kind != store.ProposalSomedayList || len(p.Proposal) == 0 || json.Unmarshal(p.Proposal, &l) != nil {
		return somedayList{}, false
	}
	return l, true
}

func parseStale(p store.Proposal) (staleInfo, bool) {
	var s staleInfo
	if p.Kind != store.ProposalSomedayStale || len(p.Proposal) == 0 || json.Unmarshal(p.Proposal, &s) != nil {
		return staleInfo{}, false
	}
	return s, true
}

func somedayListText(p store.Proposal) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "**%s**", p.RawContent)
	if l, ok := parseSomedayList(p); ok {
		for _, o := range l.Options {
			sb.WriteString("\n• " + o.Label)
		}
	}
	return truncate(sb.String(), maxItemText)
}

func somedayListButtons(p store.Proposal) []discordgo.MessageComponent {
	l, ok := parseSomedayList(p)
	if !ok || len(l.Options) == 0 {
		return nil
	}
	opts := make([]discordgo.SelectMenuOption, 0, len(l.Options))
	for _, o := range l.Options {
		opts = append(opts, discordgo.SelectMenuOption{Label: o.Label, Value: o.ID})
	}
	one := 1
	return []discordgo.MessageComponent{
		row(discordgo.SelectMenu{
			CustomID: customID(verbActivate, p.ID), Placeholder: "Activate…", MinValues: &one, MaxValues: len(opts), Options: opts,
		}),
		row(btn("Done with list", closeID(p.ID, ""), discordgo.SecondaryButton)),
	}
}

func staleText(b *Bot, p store.Proposal) string {
	text := b.titleLine(p)
	if s, ok := parseStale(p); ok {
		text += fmt.Sprintf("\n→ In Someday/Maybe since %s (%d days)", s.Since, s.Days)
	}
	return truncate(text, maxItemText)
}

func staleButtons(p store.Proposal) []discordgo.MessageComponent {
	return []discordgo.MessageComponent{row(
		keepBtn(closeID(p.ID, store.OutcomeKept), "Keep"),
		deleteBtn(p.ID, "🗑 Delete"),
	)}
}

// activateButtons is the button set of a Someday activation proposal: no Someday button, Retry first on failure.
func activateButtons(p store.Proposal, o buttonOpts) []discordgo.MessageComponent {
	var cs []discordgo.MessageComponent
	switch {
	case o.Retry:
		cs = append(cs, retryBtn(p, o))
	case !o.NoApply && oneTap(p, parseProposal(p)):
		cs = append(cs, btn("✅ Apply", customID(verbApply, p.ID), discordgo.SuccessButton))
	}
	cs = append(cs, discussBtn(p.ID), deleteBtn(p.ID, "🗑 Trash"))
	return []discordgo.MessageComponent{row(cs...)}
}

func init() {
	registerKind(store.ProposalSomedayList, kindView{
		text: func(_ *Bot, p store.Proposal) string { return somedayListText(p) },
		buttons: func(_ *Bot, p store.Proposal, _ buttonOpts) []discordgo.MessageComponent {
			return somedayListButtons(p)
		},
		left: leftAsItIs,
	})
	registerKind(store.ProposalSomedayActivate, kindView{
		text: func(b *Bot, p store.Proposal) string { return b.inboxText(p) },
		buttons: func(_ *Bot, p store.Proposal, o buttonOpts) []discordgo.MessageComponent {
			return activateButtons(p, o)
		},
		restale: (*Bot).restaleInbox,
		item: func(b *Bot, ctx context.Context, t todoist.Task) (review.Item, error) {
			return b.rv.ActivationItem(ctx, t)
		},
		proposal: true,
		left:     "_left in Someday_",
	})
	registerKind(store.ProposalSomedayStale, kindView{
		text:    func(b *Bot, p store.Proposal) string { return staleText(b, p) },
		buttons: func(_ *Bot, p store.Proposal, _ buttonOpts) []discordgo.MessageComponent { return staleButtons(p) },
		restale: func(b *Bot, ctx context.Context, rev store.Review, old store.Proposal, res apply.Result) error {
			return b.restaleInfo(ctx, rev, old, res, func(t todoist.Task, _ map[string]string) any {
				return staleInfoFor(b.cfg.Now(), t)
			})
		},
		left: leftAsItIs,
	})
	registerComponent(verbActivate, componentHandler{run: func(b *Bot, ctx context.Context, i *discordgo.Interaction, id int64, _ string) {
		b.onActivate(ctx, i, id)
	}})
}

func staleInfoFor(now time.Time, t todoist.Task) staleInfo {
	return staleInfo{Since: t.AddedAt.Format("2006-01-02"), Days: int(now.Sub(t.AddedAt) / (24 * time.Hour))}
}

// somedayPrepare reads the Someday/Maybe tasks; its post function posts the list and the stale items.
func somedayPrepare(b *Bot, ctx context.Context, rev store.Review) (func(ctx context.Context) error, error) {
	projects, err := b.todo.ListProjects(ctx)
	if err != nil {
		return nil, fmt.Errorf("read projects: %w", err)
	}
	sp, ok := somedayProject(projects)
	if !ok {
		return nil, errors.New("project Someday/Maybe not found")
	}
	all, err := b.todo.ListTasks(ctx, todoist.TaskQuery{})
	if err != nil {
		return nil, fmt.Errorf("read tasks: %w", err)
	}
	var tasks []todoist.Task
	for _, t := range all {
		if isOpenTask(t) && t.ProjectID == sp.ID {
			tasks = append(tasks, t)
		}
	}
	sort.SliceStable(tasks, func(i, j int) bool {
		if !tasks[i].AddedAt.Equal(tasks[j].AddedAt) {
			return tasks[i].AddedAt.Before(tasks[j].AddedAt)
		}
		return tasks[i].ID < tasks[j].ID
	})
	return func(ctx context.Context) error {
		return b.postSomeday(ctx, rev, tasks)
	}, nil
}

func (b *Bot) postSomeday(ctx context.Context, rev store.Review, tasks []todoist.Task) error {
	if len(tasks) == 0 {
		b.sayIfOpen(ctx, rev.ID, rev.DiscordThreadID, "**Phase 3 · Someday/Maybe** — empty.")
		return nil
	}
	head := fmt.Sprintf("**Phase 3 · Someday/Maybe** — %s. Pick any to activate; tap Done with list when finished.", plural(len(tasks), "item"))
	if !b.sayIfOpen(ctx, rev.ID, rev.DiscordThreadID, head) {
		return nil
	}
	for from := 0; from < len(tasks); from += maxSelectOptions {
		chunk := tasks[from:min(from+maxSelectOptions, len(tasks))]
		var list somedayList
		for _, t := range chunk {
			list.Options = append(list.Options, pickOption{ID: t.ID,
				Label: fmt.Sprintf("%s · since %s", truncate(oneLine(t.Content), 80), t.AddedAt.Format("2006-01-02"))})
		}
		raw, err := json.Marshal(list)
		if err != nil {
			return err
		}
		closed, err := b.insertAndPost(ctx, rev.DiscordThreadID, store.Proposal{
			ReviewID: rev.ID, Kind: store.ProposalSomedayList, Proposal: raw,
			RawContent: fmt.Sprintf("Someday/Maybe %d–%d of %d", from+1, from+len(chunk), len(tasks)),
		})
		if err != nil || closed {
			return err
		}
	}

	now := b.cfg.Now()
	var stale []todoist.Task
	for _, t := range tasks {
		if !t.AddedAt.IsZero() && now.Sub(t.AddedAt) >= somedayStaleAge {
			stale = append(stale, t)
		}
	}
	if len(stale) == 0 {
		return nil
	}
	head = fmt.Sprintf("**Phase 3 · Someday 90+ days** — %s: still relevant?", plural(len(stale), "item"))
	if !b.sayIfOpen(ctx, rev.ID, rev.DiscordThreadID, head) {
		return nil
	}
	for _, t := range stale {
		raw, err := json.Marshal(staleInfoFor(now, t))
		if err != nil {
			return err
		}
		added := t.AddedAt
		closed, err := b.insertAndPost(ctx, rev.DiscordThreadID, store.Proposal{
			ReviewID: rev.ID, Kind: store.ProposalSomedayStale, TodoistTaskID: t.ID, TodoistProjectID: t.ProjectID,
			RawContent: t.Content, TaskContent: t.Content, Fingerprint: todoist.Fingerprint(t), Proposal: raw, TaskAddedAt: &added,
		})
		if err != nil || closed {
			return err
		}
	}
	return nil
}

// onActivate handles the select menu of a Someday list: each picked task that has no activation item yet gets a
// proposal for its first physical action and a project.
func (b *Bot) onActivate(ctx context.Context, i *discordgo.Interaction, proposalID int64) {
	vals := i.MessageComponentData().Values
	if len(vals) == 0 {
		b.followup(i, "Pick at least one task.")
		return
	}
	p, err := b.st.GetProposal(ctx, proposalID)
	if err != nil {
		b.lookupFailed(i, "item", err)
		return
	}
	list, ok := parseSomedayList(p)
	if !ok {
		b.followup(i, "That list is not available any more.")
		return
	}
	for _, v := range vals {
		if !slices.ContainsFunc(list.Options, func(o pickOption) bool { return o.ID == v }) {
			b.followup(i, "That task is not one of the options.")
			return
		}
	}
	rev, err := b.st.GetReview(ctx, p.ReviewID)
	if err != nil {
		b.lookupFailed(i, "review", err)
		return
	}
	if rev.EndedAt != nil {
		b.followup(i, "That review is closed.")
		return
	}
	todo, release, err := b.reserveActivations(ctx, rev.ID, vals)
	if err != nil {
		b.followup(i, "Could not read the review: "+err.Error())
		return
	}
	defer release()
	if len(todo) == 0 {
		return
	}
	b.followup(i, fmt.Sprintf("Proposing %s…", plural(len(todo), "activation")))
	rc, err := b.rv.LoadContext(ctx)
	if err != nil {
		b.followup(i, "Could not load the context: "+err.Error())
		return
	}
	rc.Prompt.PlanDirs = b.planDirs(ctx)
	state := rc.NewRuleState()
	for _, id := range todo {
		task, err := b.todo.GetTask(ctx, id)
		if err != nil {
			b.followup(i, fmt.Sprintf("Could not read task %s: %v", id, err))
			continue
		}
		it, err := b.rv.ActivationItem(ctx, task)
		if err != nil {
			b.followup(i, fmt.Sprintf("Could not prepare task %s: %v", id, err))
			continue
		}
		prop, problem, perr := b.rv.ProposeItem(ctx, rc, it, state)
		var raw json.RawMessage
		if perr != nil {
			b.log.Warn("bot: propose activation", "task_id", id, "err", perr)
			problem = "proposer error: " + perr.Error()
		} else if raw, err = json.Marshal(prop); err != nil {
			b.followup(i, "Could not store the proposal: "+err.Error())
			continue
		}
		added := task.AddedAt
		row := store.Proposal{
			ReviewID: rev.ID, Kind: store.ProposalSomedayActivate, TodoistTaskID: task.ID, TodoistProjectID: task.ProjectID,
			RawContent: task.Content, TaskContent: task.Content, Fingerprint: it.Fingerprint, Proposal: raw, Problem: problem,
		}
		if !added.IsZero() {
			row.TaskAddedAt = &added
		}
		closed, err := b.insertAndPost(ctx, rev.DiscordThreadID, row)
		if err != nil {
			b.log.Error("bot: post activation", "task_id", id, "err", err)
			b.followup(i, "Could not post the proposal: "+err.Error())
			return
		}
		if closed {
			return
		}
	}
}

// reserveActivations picks the tasks that have no open or applied activation row and no activation in flight, and
// marks them in flight. release clears the marks; call it once the rows are stored.
func (b *Bot) reserveActivations(ctx context.Context, reviewID int64, taskIDs []string) (todo []string, release func(), err error) {
	b.actMu.Lock()
	defer b.actMu.Unlock()
	props, err := b.st.ProposalsByReview(ctx, reviewID)
	if err != nil {
		return nil, func() {}, err
	}
	taken := map[string]bool{}
	for _, q := range props {
		if q.Kind == store.ProposalSomedayActivate && q.Status != store.StatusStale && q.Status != store.StatusSuperseded {
			taken[q.TodoistTaskID] = true
		}
	}
	for _, id := range taskIDs {
		key := fmt.Sprintf("%d:%s", reviewID, id)
		if taken[id] || b.activating[key] {
			continue
		}
		taken[id] = true
		b.activating[key] = true
		todo = append(todo, id)
	}
	return todo, func() {
		b.actMu.Lock()
		defer b.actMu.Unlock()
		for _, id := range todo {
			delete(b.activating, fmt.Sprintf("%d:%s", reviewID, id))
		}
	}, nil
}
