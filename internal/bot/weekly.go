package bot

import (
	"context"
	"fmt"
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

// count is a number for the thread name; ok is false when it could not be read.
type count struct {
	n  int
	ok bool
}

func (c count) String() string {
	if !c.ok {
		return "?"
	}
	return fmt.Sprint(c.n)
}

// weeklyCounts reads the Someday and waiting-for counts for the thread name with the predicates of phases 3 and 4;
// a count that cannot be read shows "?". A missing Someday/Maybe project is unreadable: phase 3 fails on it too.
func (b *Bot) weeklyCounts(ctx context.Context) (someday, waiting count) {
	projects, perr := b.todo.ListProjects(ctx)
	if perr != nil {
		b.log.Warn("bot: weekly counts", "err", perr)
		return count{}, count{}
	}
	tasks, terr := b.todo.ListTasks(ctx, todoist.TaskQuery{})
	if terr != nil {
		b.log.Warn("bot: weekly counts", "err", terr)
		return count{}, count{}
	}
	if p, ok := somedayProject(projects); ok {
		n := 0
		for _, t := range tasks {
			if isOpenTask(t) && t.ProjectID == p.ID {
				n++
			}
		}
		someday = count{n, true}
	}
	return someday, count{len(waitingTasks(tasks, projects)), true}
}

func somedayProject(projects []todoist.Project) (todoist.Project, bool) {
	for _, p := range projects {
		if strings.EqualFold(p.Name, proposer.SomedayProject) && !p.IsArchived && !p.IsDeleted {
			return p, true
		}
	}
	return todoist.Project{}, false
}
