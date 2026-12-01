package bot

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/mononendev/gtd-review/internal/proposer"
	"github.com/mononendev/gtd-review/internal/store"
	"github.com/mononendev/gtd-review/internal/todoist"
)

func init() {
	registerPhase(store.KindWeekly, 1, phase{name: "Inbox", beforeLeave: inboxGate})
	registerPhase(store.KindWeekly, 2, phase{name: "Project sweep", prepare: weeklySweepPrepare})
	registerPhase(store.KindWeekly, 3, phase{name: "Someday/Maybe", prepare: somedayPrepare})
}

// inboxGate warns when the weekly review leaves the Inbox phase with items still open.
func inboxGate(b *Bot, ctx context.Context, rev store.Review) {
	n, err := b.st.OpenItemCount(ctx, rev.ID)
	if err != nil {
		b.log.Warn("bot: count open items", "review_id", rev.ID, "err", err)
		return
	}
	if n > 0 {
		b.say(rev.DiscordThreadID, fmt.Sprintf("⚠️ Inbox not at zero: %s left open.", plural(n, "item")))
	}
}

// weeklyHasLabel reports whether the task has the label, with or without a leading "@".
func weeklyHasLabel(t todoist.Task, label string) bool {
	return slices.ContainsFunc(todoist.NormalizeLabels(t.Labels), func(l string) bool {
		return strings.TrimPrefix(l, "@") == label
	})
}

// weeklyCounts reads the Someday and waiting-for counts for the thread name; a failed read shows "?".
func (b *Bot) weeklyCounts(ctx context.Context) (someday, waiting string) {
	projects, perr := b.todo.ListProjects(ctx)
	tasks, terr := b.todo.ListTasks(ctx, todoist.TaskQuery{})
	if terr != nil {
		b.log.Warn("bot: weekly counts", "err", terr)
		return "?", "?"
	}
	someday = "?"
	if perr != nil {
		b.log.Warn("bot: weekly counts", "err", perr)
	} else if p, ok := somedayProject(projects); ok {
		n := 0
		for _, t := range tasks {
			if isOpenTask(t) && t.ProjectID == p.ID {
				n++
			}
		}
		someday = fmt.Sprint(n)
	} else {
		someday = "0"
	}
	n := 0
	for _, t := range tasks {
		if isOpenTask(t) && weeklyHasLabel(t, proposer.LabelWaitingFor) {
			n++
		}
	}
	return someday, fmt.Sprint(n)
}

func somedayProject(projects []todoist.Project) (todoist.Project, bool) {
	for _, p := range projects {
		if strings.EqualFold(p.Name, proposer.SomedayProject) && !p.IsArchived && !p.IsDeleted {
			return p, true
		}
	}
	return todoist.Project{}, false
}
