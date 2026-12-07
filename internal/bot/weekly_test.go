package bot

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/mononendev/gtd-review/internal/store"
	"github.com/mononendev/gtd-review/internal/todoist"
)

// startWeekly runs /weekly-review and returns the open review.
func (e *env) startWeekly() store.Review {
	e.t.Helper()
	e.command(testUser, cmdWeeklyReview)
	e.bot.Wait()
	r, ok, err := e.st.OpenReview(context.Background())
	if err != nil || !ok {
		e.t.Fatalf("no open review: %v", err)
	}
	return r
}

// kindRows returns the rows of one kind of a review, oldest first.
func (e *env) kindRows(reviewID int64, kind string) []store.Proposal {
	e.t.Helper()
	var out []store.Proposal
	for _, p := range e.proposals(reviewID) {
		if p.Kind == kind {
			out = append(out, p)
		}
	}
	return out
}

// posted returns the current content of every message sent in the thread, in send order.
func (e *env) posted() []string {
	var out []string
	for _, id := range e.dc.sentOrder {
		out = append(out, e.dc.msg(id).Content)
	}
	return out
}

func TestWeeklyCommandIsRegistered(t *testing.T) {
	e := newEnv(t)
	var found bool
	for _, c := range e.bot.baseCommands() {
		if c.Name == cmdWeeklyReview {
			found = c.Description == "Start a weekly GTD review"
		}
	}
	if !found {
		t.Fatal("weekly-review command is not registered")
	}
}

func TestWeeklyReviewThreadNameShowsSomedayAndWaitingCounts(t *testing.T) {
	e := newEnv(t)
	e.todo.projects = []todoist.Project{{ID: "inbox", Name: "Inbox", InboxProject: true}, {ID: "sd", Name: "Someday/Maybe"}, {ID: "sw", Name: "Software"}}
	e.todo.open = []todoist.Task{
		{ID: "a", Content: "a", ProjectID: "sd", AddedAt: day(11, 1)},
		{ID: "b", Content: "b", ProjectID: "sd", AddedAt: day(11, 1)},
		{ID: "c", Content: "c", ProjectID: "sd", AddedAt: day(11, 1), Checked: true},
		{ID: "d", Content: "d", ProjectID: "sw", AddedAt: day(11, 1), Labels: []string{"waiting_for"}},
		{ID: "e", Content: "e", ProjectID: "sw", AddedAt: day(11, 1), Labels: []string{"waiting_for"}},
	}
	e.addItem("t1", "buy milk", taskProp("Buy milk"), "")
	r := e.startWeekly()
	if r.Kind != store.KindWeekly {
		t.Fatalf("kind = %q", r.Kind)
	}
	if len(e.dc.threads) != 1 || e.dc.threads[0].Name != "🗓 Weekly review — Mon 30 Nov · Inbox 1 · Someday 2 · Waiting 2" {
		t.Fatalf("threads = %+v", e.dc.threads)
	}
	contains(t, e.dc.lastFollowup(), "Review started:")
}

func TestWeeklyThreadNameShowsQuestionMarkWhenReadFails(t *testing.T) {
	e := newEnv(t)
	e.todo.projects = nil
	e.bot.todo = failingTasks{e.todo}
	e.startWeekly()
	if got := e.dc.threads[0].Name; !strings.HasSuffix(got, "Inbox 0 · Someday ? · Waiting ?") {
		t.Fatalf("thread name = %q", got)
	}
}

func TestWeeklyEmptyInboxAdvancesToProjectSweep(t *testing.T) {
	e := newEnv(t)
	e.todo.projects = []todoist.Project{{ID: "inbox", Name: "Inbox", InboxProject: true}, {ID: "sd", Name: "Someday/Maybe"}}
	r := e.startWeekly()
	if e.phase(r.ID) != 7 {
		t.Fatalf("phase = %d", e.phase(r.ID))
	}
	got := strings.Join(e.posted(), "\n")
	contains(t, got, "Phase 2 · Overdue", "Phase 2 · Projects** — 0 active projects.", "Phase 3 · Someday/Maybe** — empty.")
}

func TestInboxGateWarnsWhenLeavingWithOpenItems(t *testing.T) {
	e := newEnv(t)
	e.todo.projects = []todoist.Project{{ID: "inbox", Name: "Inbox", InboxProject: true}, {ID: "sd", Name: "Someday/Maybe"}}
	e.addItem("t1", "buy milk", taskProp("Buy milk"), "")
	e.addItem("t2", "call bob", taskProp("Call Bob"), "")
	r := e.startWeekly()
	if e.phase(r.ID) != 1 {
		t.Fatalf("phase = %d", e.phase(r.ID))
	}
	if got := labels(e.dc.msg(r.HeaderMessageID).Comps); !slices.Contains(got, "Next phase") {
		t.Fatalf("header buttons = %v", got)
	}
	e.click(testUser, customID(verbNextPhase, r.ID))
	e.bot.Wait()
	contains(t, strings.Join(e.posted(), "\n"), "⚠️ Inbox not at zero: 2 items left open.")
	if e.phase(r.ID) != 7 { // the open Inbox items do not hold back the empty phases 2 to 6
		t.Fatalf("phase = %d", e.phase(r.ID))
	}
	contains(t, e.dc.msg(r.HeaderMessageID).Content, "Phase 7 of 7 · Brain dump")
}

func TestInboxGateStaysQuietAtZero(t *testing.T) {
	e := newEnv(t)
	e.todo.projects = []todoist.Project{{ID: "inbox", Name: "Inbox", InboxProject: true}, {ID: "sd", Name: "Someday/Maybe"}}
	e.startWeekly()
	if strings.Contains(strings.Join(e.posted(), "\n"), "Inbox not at zero") {
		t.Fatal("gate warned with an empty Inbox")
	}
}

func TestDailyReviewTitleAndThreadNameUnchanged(t *testing.T) {
	e := newEnv(t)
	e.start()
	if got := e.dc.threads[0].Name; got != "📥 Review — Mon 30 Nov · Inbox 0 · Overdue 0" {
		t.Fatalf("thread name = %q", got)
	}
}

// failingTasks is a Todo whose task list fails.
type failingTasks struct{ *fakeTodo }

func (failingTasks) ListTasks(context.Context, todoist.TaskQuery) ([]todoist.Task, error) {
	return nil, errors.New("todoist down")
}

// The thread name counts what phases 3 and 4 post: a waiting task in Someday/Maybe belongs to phase 3, not phase 4.
func TestThreadNameCountsMatchPhases(t *testing.T) {
	e := newEnv(t)
	e.todo.projects = []todoist.Project{{ID: "inbox", Name: "Inbox", InboxProject: true}, {ID: "sd", Name: "Someday/Maybe"}, {ID: "sw", Name: "Software"}}
	e.todo.open = []todoist.Task{
		{ID: "a", Content: "a", ProjectID: "sd", AddedAt: day(11, 1), Labels: []string{"waiting_for"}},
		{ID: "b", Content: "b", ProjectID: "sw", AddedAt: day(11, 1), Labels: []string{"waiting_for"}},
		{ID: "c", Content: "c", ProjectID: "sw", AddedAt: day(11, 1), Labels: []string{"waiting_for"}, Checked: true},
	}
	e.todo.overdueTasks = []todoist.Task{
		dueTask("o1", "late", "sw", "2026-11-10", day(11, 5)),
		dueTask("o2", "late in someday", "sd", "2026-11-10", day(11, 5)),
	}
	e.startWeekly()
	if got, want := e.dc.threads[0].Name, "🗓 Weekly review — Mon 30 Nov · Inbox 0 · Someday 1 · Waiting 1"; got != want {
		t.Errorf("weekly name = %q, want %q", got, want)
	}
	d := newEnv(t)
	d.todo.projects, d.todo.overdueTasks = e.todo.projects, e.todo.overdueTasks
	d.command(testUser, cmdReview)
	d.bot.Wait()
	if got, want := d.dc.threads[0].Name, "📥 Review — Mon 30 Nov · Inbox 0 · Overdue 1"; got != want {
		t.Errorf("manual name = %q, want %q", got, want)
	}
}

func TestThreadNameSomedayMissingShowsQuestionMark(t *testing.T) {
	e := newEnv(t)
	e.todo.projects = []todoist.Project{{ID: "inbox", Name: "Inbox", InboxProject: true}, {ID: "sw", Name: "Software"}}
	e.todo.open = []todoist.Task{{ID: "b", Content: "b", ProjectID: "sw", AddedAt: day(11, 1), Labels: []string{"waiting_for"}}}
	e.startWeekly()
	if got, want := e.dc.threads[0].Name, "🗓 Weekly review — Mon 30 Nov · Inbox 0 · Someday ? · Waiting 1"; got != want {
		t.Errorf("name = %q, want %q", got, want)
	}
}
