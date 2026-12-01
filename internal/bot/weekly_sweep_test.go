package bot

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mononendev/gtd-review/internal/apply"
	"github.com/mononendev/gtd-review/internal/store"
	"github.com/mononendev/gtd-review/internal/todoist"
)

// setupSweepData: Now is 2026-11-30 12:30 UTC, so a task added on 11-15 is 15 days old and one added on 11-17 is 13.
func (e *env) setupSweepData() {
	e.todo.projects = []todoist.Project{
		{ID: "inbox", Name: "Inbox", InboxProject: true}, {ID: "sd", Name: "Someday/Maybe"},
		{ID: "sw", Name: "Software"}, {ID: "gar", Name: "Garage"}, {ID: "mono", Name: "Clients"},
		{ID: "mos", Name: "Side Project"}, {ID: "foc", Name: "Focus - Personal"}, {ID: "arch", Name: "Archived", IsArchived: true},
		{ID: "empty", Name: "Empty"},
	}
	e.todo.overdueTasks = []todoist.Task{dueTask("o-a", "renew license", "gar", "2026-11-10", day(11, 5))}
	e.todo.open = []todoist.Task{
		// Software: 2 next
		{ID: "s1", Content: "write spec", ProjectID: "sw", AddedAt: day(11, 3), Labels: []string{"next"}},
		{ID: "s2", Content: "review PR", ProjectID: "sw", AddedAt: day(11, 2), Labels: []string{"@next", "en"}},
		{ID: "s3", Content: "wait for vendor", ProjectID: "sw", AddedAt: day(11, 1), Labels: []string{"waiting_for"}},
		// Garage: 0 next; a 15-day zombie, a 13-day one, a labeled old one, a dated old one, an old unlabeled subtask
		{ID: "g1", Content: "sort screws", ProjectID: "gar", AddedAt: day(11, 1), Labels: []string{"home"}},
		{ID: "g2", Content: "tidy shelf", ProjectID: "gar", AddedAt: day(11, 15), Labels: []string{"en"}},
		{ID: "g3", Content: "oil hinges", ProjectID: "gar", AddedAt: day(11, 17)},
		{ID: "g4", Content: "old but dated", ProjectID: "gar", AddedAt: day(10, 1), Due: &todoist.Due{Date: "2026-12-20"}},
		{ID: "g5", Content: "buy hinge oil", ProjectID: "gar", ParentID: "g3", AddedAt: day(10, 1)},
		// Clients: next on the parent; an old unlabeled customer-build subtask is exempt
		{ID: "m1", Content: "customer build", ProjectID: "mono", AddedAt: day(10, 1), Labels: []string{"next"}},
		{ID: "m2", Content: "sub step", ProjectID: "mono", ParentID: "m1", AddedAt: day(10, 1)},
		{ID: "m3", Content: "second sub", ProjectID: "mono", ParentID: "m1", AddedAt: day(10, 1), Labels: []string{"next"}},
		// Side Project
		{ID: "x1", Content: "ship it", ProjectID: "mos", AddedAt: day(11, 20), Labels: []string{"next"}},
		// ignored projects
		{ID: "f1", Content: "focus", ProjectID: "foc", AddedAt: day(1, 1)},
		{ID: "a1", Content: "archived", ProjectID: "arch", AddedAt: day(1, 1)},
		{ID: "sd1", Content: "maybe", ProjectID: "sd", AddedAt: day(11, 20)},
	}
	e.rv.noteIndex = []string{"10-Resources/Work/Clients/Clients Overview.md", "10-Resources/Work/Side Project/notes.md"}
}

func TestWeeklySweepPostsOverdueSummariesAndItems(t *testing.T) {
	e := newEnv(t)
	e.setupSweepData()
	r := e.startWeekly()
	if e.phase(r.ID) != 2 {
		t.Fatalf("phase = %d", e.phase(r.ID))
	}
	got := e.posted()
	all := strings.Join(got, "\n")
	contains(t, all,
		"Phase 2 · Overdue** — 1 task, oldest due first.",
		"**renew license**",
		"**Phase 2 · Projects** — 4 active projects.",
		"**Garage** — 5 tasks · next 0 · unlabeled 4 · waiting 0",
		"**Clients** — 3 tasks · next 1 · unlabeled 1 · waiting 0",
		"**Side Project** — 1 task · next 1 · unlabeled 0 · waiting 0 · ⚠️ no overview note in 10-Resources/Work/Side Project/",
		"**Software** — 3 tasks · next 2 · unlabeled 0 · waiting 1",
	)
	if strings.Contains(all, "Clients** — 3 tasks · next 1 · unlabeled 1 · waiting 0 · ⚠️") {
		t.Fatal("Clients has an overview note")
	}
	for _, name := range []string{"Focus - Personal", "Archived", "Empty", "Someday/Maybe"} {
		if strings.Contains(all, "**"+name+"** —") {
			t.Fatalf("project %s was summarized", name)
		}
	}
	// summaries are in name order
	order := []string{"**Garage**", "**Clients**", "**Side Project**", "**Software**"}
	last := -1
	for _, o := range order {
		i := strings.Index(all, o+" —")
		if i < last {
			t.Fatalf("%s out of order in:\n%s", o, all)
		}
		last = i
	}

	cov := e.kindRows(r.ID, store.ProposalNextCoverage)
	if len(cov) != 1 || cov[0].TodoistProjectID != "gar" {
		t.Fatalf("coverage rows = %+v", cov)
	}
	multi := e.kindRows(r.ID, store.ProposalNextMultiple)
	if len(multi) != 1 || multi[0].TodoistProjectID != "sw" {
		t.Fatalf("next_multiple rows = %+v", multi)
	}
	if c, ok := parseNextMultiple(multi[0]); !ok || !slices.Equal(c.Holders, []string{"s2", "s1"}) {
		t.Fatalf("stored holders = %+v", c)
	}
	m := e.dc.msg(multi[0].DiscordMessageID)
	contains(t, m.Content, "**Project Software has 2 next actions**", "Pick the one that stays next.")
	if selectID(m.Comps) != customID("keepnext", multi[0].ID) {
		t.Fatalf("select id = %q", selectID(m.Comps))
	}
	var opts []string
	for _, o := range selectOptions(m.Comps) {
		opts = append(opts, o.Value)
	}
	if want := []string{"s2", "s1"}; !slices.Equal(opts, want) {
		t.Fatalf("options = %v, want %v", opts, want)
	}

	zombies := e.kindRows(r.ID, store.ProposalZombie)
	if len(zombies) != 1 || zombies[0].TodoistTaskID != "g2" {
		t.Fatalf("zombies = %+v", zombies)
	}
	z := e.dc.msg(zombies[0].DiscordMessageID)
	contains(t, z.Content, "**tidy shelf**", "→ Zombie · Garage · no labels, no date, untouched 15 days")
	if got := labels(z.Comps); !slices.Equal(got, []string{"Keep", "Reschedule…", "💤 Someday", "🗑 Delete"}) {
		t.Fatalf("zombie buttons = %v", got)
	}
	want := []string{closeID(zombies[0].ID, "kept"), customID(verbResched, zombies[0].ID), customID(verbSomeday, zombies[0].ID), customID(verbTrash, zombies[0].ID)}
	if got := customIDs(z.Comps); !slices.Equal(got, want) {
		t.Fatalf("zombie ids = %v", got)
	}
}

// The Clients customer-build subtask m3 carries next but is not counted, so no next-multiple row stores it.
func TestSweepNeverStoresClientsSubtasksAsHolders(t *testing.T) {
	e := newEnv(t)
	e.setupSweepData()
	r := e.startWeekly()
	for _, p := range e.kindRows(r.ID, store.ProposalNextMultiple) {
		if c, _ := parseNextMultiple(p); slices.Contains(c.Holders, "m3") {
			t.Fatalf("row %d stores m3: %+v", p.ID, c)
		}
	}
	if rows := e.kindRows(r.ID, store.ProposalNextMultiple); len(rows) != 1 || rows[0].TodoistProjectID != "sw" {
		t.Fatalf("next_multiple rows = %+v", rows)
	}
}

func TestKeepNextSendsKeepNextAndRejectsForeignTask(t *testing.T) {
	e := newEnv(t)
	e.setupSweepData()
	r := e.startWeekly()
	p := e.kindRows(r.ID, store.ProposalNextMultiple)[0]

	e.pick(testUser, customID("keepnext", p.ID), "g1")
	e.bot.Wait()
	contains(t, e.dc.lastFollowup(), "not one of the options")
	if len(e.p2reqs()) != 0 {
		t.Fatalf("foreign task was applied: %+v", e.p2reqs())
	}

	e.pick(testUser, customID("keepnext", p.ID), "s1")
	e.bot.Wait()
	reqs := e.p2reqs()
	if len(reqs) != 1 || reqs[0].Kind != apply.KindKeepNext || reqs[0].NextTaskID != "s1" || reqs[0].ProposalID != p.ID {
		t.Fatalf("requests = %+v", reqs)
	}
}

func TestKeepNextStaleShowsSelectAgain(t *testing.T) {
	e := newEnv(t)
	e.setupSweepData()
	r := e.startWeekly()
	p := e.kindRows(r.ID, store.ProposalNextMultiple)[0]
	e.ap.results[p.ID] = apply.Result{Status: apply.StatusStale, Task: &todoist.Task{ID: "s1", Content: "write spec"}}
	e.pick(testUser, customID("keepnext", p.ID), "s1")
	e.bot.Wait()
	m := e.dc.msg(p.DiscordMessageID)
	contains(t, m.Content, "🔄 the chosen task changed in Todoist, pick again")
	if selectID(m.Comps) == "" {
		t.Fatal("select menu is gone")
	}
	got, _ := e.st.GetProposal(t.Context(), p.ID)
	if got.Status != store.StatusFailed {
		t.Fatalf("status = %q", got.Status)
	}
}

func TestZombieKeepClosesWithKeptOutcome(t *testing.T) {
	e := newEnv(t)
	e.setupSweepData()
	r := e.startWeekly()
	z := e.kindRows(r.ID, store.ProposalZombie)[0]
	e.click(testUser, closeID(z.ID, "kept"))
	e.bot.Wait()
	got, _ := e.st.GetProposal(t.Context(), z.ID)
	if got.Status != store.StatusApplied || got.Outcome != store.OutcomeKept {
		t.Fatalf("zombie = %+v", got)
	}
	contains(t, e.dc.msg(z.DiscordMessageID).Content, "✔ kept")
	if len(e.ap.requests()) != 0 {
		t.Fatal("Keep wrote to Todoist")
	}
}

func TestSweepSkipsZeroNextCoverageForClientsAndOneOffTasks(t *testing.T) {
	e := newEnv(t)
	e.todo.projects = []todoist.Project{{ID: "inbox", Name: "Inbox", InboxProject: true}, {ID: "sd", Name: "Someday/Maybe"},
		{ID: "mono", Name: "Clients"}, {ID: "one", Name: "One-off tasks"}}
	e.todo.open = []todoist.Task{
		{ID: "m1", Content: "build", ProjectID: "mono", AddedAt: day(11, 25), Labels: []string{"home"}},
		{ID: "o1", Content: "misc", ProjectID: "one", AddedAt: day(11, 25), Labels: []string{"home"}},
	}
	r := e.startWeekly()
	if n := len(e.kindRows(r.ID, store.ProposalNextCoverage)); n != 0 {
		t.Fatalf("coverage rows = %d", n)
	}
	contains(t, strings.Join(e.posted(), "\n"), "**Clients** — 1 task · next 0", "**One-off tasks** — 1 task · next 0")
}

// The select menu offers 25 tasks at most; keep_next still un-nexts every counted holder.
func TestSweepStoresAllHoldersBeyondTheSelectCap(t *testing.T) {
	e := newEnv(t)
	e.todo.projects = []todoist.Project{{ID: "inbox", Name: "Inbox", InboxProject: true}, {ID: "sd", Name: "Someday/Maybe"}, {ID: "sw", Name: "Software"}}
	var want []string
	for i := 0; i < 30; i++ {
		id := fmt.Sprintf("n%02d", i)
		want = append(want, id)
		e.todo.open = append(e.todo.open, todoist.Task{ID: id, Content: id, ProjectID: "sw", AddedAt: day(11, 1).Add(time.Duration(i) * time.Minute), Labels: []string{"next"}})
	}
	r := e.startWeekly()
	rows := e.kindRows(r.ID, store.ProposalNextMultiple)
	if len(rows) != 1 {
		t.Fatalf("rows = %+v", rows)
	}
	c, ok := parseNextMultiple(rows[0])
	if !ok || len(c.Options) != maxSelectOptions || !slices.Equal(c.Holders, want) {
		t.Fatalf("options %d, holders %v", len(c.Options), c.Holders)
	}
}
