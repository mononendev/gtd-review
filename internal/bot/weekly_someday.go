package bot

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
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
	return parseProposalJSON[somedayList](p, store.ProposalSomedayList)
}

func parseStale(p store.Proposal) (staleInfo, bool) {
	return parseProposalJSON[staleInfo](p, store.ProposalSomedayStale)
}

func somedayListText(p store.Proposal) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "**%s**", p.RawContent)
	if l, ok := parseSomedayList(p); ok {
		writeOptionLines(&sb, l.Options)
	}
	return truncate(sb.String(), maxItemText)
}

func somedayListButtons(p store.Proposal) []discordgo.MessageComponent {
	l, ok := parseSomedayList(p)
	if !ok || len(l.Options) == 0 {
		return nil
	}
	opts := menuOptions(l.Options)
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

func staleButtons(p store.Proposal, o buttonOpts) []discordgo.MessageComponent {
	return append([]discordgo.MessageComponent{row(
		keepBtn(closeID(p.ID, store.OutcomeKept), "Keep"),
		deleteBtn(p.ID, "🗑 Delete"),
	)}, taskLaunchRow(p, o)...)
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
		chat: func(_ *Bot, p store.Proposal) (chatScope, error) {
			l, ok := parseSomedayList(p)
			if !ok {
				return chatScope{}, errors.New("the stored item cannot be read")
			}
			return chatScope{
				about:   "A part of the Someday/Maybe list. Alex picks tasks to activate.",
				taskIDs: optionIDs(l.Options), ops: chatTaskOps,
			}, nil
		},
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
		buttons: func(_ *Bot, p store.Proposal, o buttonOpts) []discordgo.MessageComponent { return staleButtons(p, o) },
		restale: func(b *Bot, ctx context.Context, rev store.Review, old store.Proposal, res apply.Result) error {
			return b.restaleInfo(ctx, rev, old, res, func(t todoist.Task, _ map[string]string) any {
				return staleInfoFor(b.cfg.Now(), t)
			})
		},
		left:       leftAsItIs,
		taskLaunch: true,
		chat:       ownTaskChat("A Someday/Maybe task that has waited a long time. Alex keeps or deletes it."),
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
	projects, all, err := b.readProjectsAndTasks(ctx)
	if err != nil {
		return nil, err
	}
	sp, ok := somedayProject(projects)
	if !ok {
		return nil, errors.New("project Someday/Maybe not found")
	}
	var tasks []todoist.Task
	for _, t := range all {
		if isOpenTask(t) && t.ProjectID == sp.ID {
			tasks = append(tasks, t)
		}
	}
	slices.SortStableFunc(tasks, todoist.ByAddedThenID)
	return func(ctx context.Context) error {
		return b.postSomeday(ctx, rev, tasks)
	}, nil
}

// somedayLabel is the label of a task in the Someday/Maybe list.
func somedayLabel(t todoist.Task) string {
	return fmt.Sprintf("%s · since %s", truncate(oneLine(t.Content), 80), t.AddedAt.Format("2006-01-02"))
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
	forest := todoist.NewForest(tasks)
	from := 0
	for _, chunk := range treeChunks(tasks, maxSelectOptions) {
		list := somedayList{Options: treeOptions(chunk, forest, somedayLabel)}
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
		from += len(chunk)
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
		if closed, err := b.postTaskRow(ctx, rev, store.ProposalSomedayStale, t, forest.Lineage(t), staleInfoFor(now, t)); err != nil || closed {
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
	rc, err := b.loadPrompt(ctx, false)
	if err != nil {
		b.followup(i, "Could not load the context: "+err.Error())
		return
	}
	state := rc.NewRuleState()
	for _, id := range todo {
		task, err := b.todo.GetTask(ctx, id)
		if err != nil {
			b.followup(i, fmt.Sprintf("Could not read task %s: %v", id, err))
			continue
		}
		lineage, err := b.readLineage(ctx, task)
		if err != nil {
			b.followup(i, fmt.Sprintf("Could not read the subtasks of task %s: %v", id, err))
			continue
		}
		it, err := b.rv.ActivationItem(ctx, task)
		if err != nil {
			b.followup(i, fmt.Sprintf("Could not prepare task %s: %v", id, err))
			continue
		}
		raw, _, problem, err := b.proposeRaw(ctx, rc, it, state)
		if err != nil {
			b.followup(i, "Could not store the proposal: "+err.Error())
			continue
		}
		row := taskRow(rev.ID, store.ProposalSomedayActivate, task, lineage, raw)
		row.Fingerprint, row.Problem = it.Fingerprint, problem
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
