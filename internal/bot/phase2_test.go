package bot

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"

	"github.com/mononendev/gtd-review/internal/apply"
	"github.com/mononendev/gtd-review/internal/proposer"
	"github.com/mononendev/gtd-review/internal/store"
	"github.com/mononendev/gtd-review/internal/todoist"
)

func day(m, d int) time.Time { return time.Date(2026, time.Month(m), d, 9, 0, 0, 0, time.UTC) }

func dueTask(id, content, project, due string, added time.Time, labels ...string) todoist.Task {
	return todoist.Task{ID: id, Content: content, ProjectID: project, AddedAt: added, Labels: labels,
		Due: &todoist.Due{Date: due, String: due}}
}

func ids(ts []todoist.Task) []string {
	var out []string
	for _, t := range ts {
		out = append(out, t.ID)
	}
	return out
}

func TestOverdueOrderIsOldestDueThenAddedAndSkipsSomeday(t *testing.T) {
	projects := []todoist.Project{{ID: "sw", Name: "Software"}, {ID: "sd", Name: "Someday/Maybe"}}
	got := overdueOrder([]todoist.Task{
		dueTask("b", "b", "sw", "2026-11-20", day(11, 1)),
		dueTask("someday", "x", "sd", "2026-01-01", day(1, 1)),
		dueTask("a", "a", "sw", "2026-11-10", day(11, 5)),
		dueTask("c", "c", "sw", "2026-11-20", day(10, 15)),
		{ID: "done", ProjectID: "sw", Checked: true, Due: &todoist.Due{Date: "2026-01-01"}},
	}, projects)
	if want := []string{"a", "c", "b"}; !slices.Equal(ids(got), want) {
		t.Fatalf("order = %v, want %v", ids(got), want)
	}
}

func gapNames(gs []coverageGap) []string {
	var out []string
	for _, g := range gs {
		out = append(out, g.Project)
	}
	return out
}

func TestCoverageGapsExclusionsAndNextDetection(t *testing.T) {
	var projects []todoist.Project
	var tasks []todoist.Task
	add := func(id, name string, ts ...todoist.Task) {
		projects = append(projects, todoist.Project{ID: id, Name: name})
		for _, task := range ts {
			task.ProjectID = id
			tasks = append(tasks, task)
		}
	}
	open := todoist.Task{ID: "x", Content: "open", AddedAt: day(11, 1)}
	for i, name := range []string{"Someday/Maybe", "Clients", "One-off tasks", "Focus - Personal", "Focus - Professional"} {
		add(fmt.Sprint("ex", i), name, todoist.Task{ID: fmt.Sprint("ex-t", i), Content: "t", AddedAt: day(11, 1)})
	}
	projects = append(projects, todoist.Project{ID: "inbox", Name: "Inbox", InboxProject: true})
	tasks = append(tasks, todoist.Task{ID: "inbox-t", ProjectID: "inbox", Content: "t"})
	add("lower", "clients customer", todoist.Task{ID: "mc", Content: "t", AddedAt: day(11, 1)}) // only the exact name is excluded
	add("gap", "Software", open)
	add("has-next", "Garage", open, todoist.Task{ID: "n", Content: "n", Labels: []string{"next"}})
	add("empty", "Empty")
	add("waiting", "Waiting", todoist.Task{ID: "w", Content: "w", Labels: []string{"waiting_for"}})
	projects = append(projects, todoist.Project{ID: "arch", Name: "Archived", IsArchived: true})
	tasks = append(tasks, todoist.Task{ID: "at", ProjectID: "arch", Content: "t"})
	add("checked", "Finished", todoist.Task{ID: "ct", Content: "t", Checked: true})

	got := gapNames(coverageGaps(testProjectRules, projects, tasks))
	if want := []string{"clients customer", "Software"}; !slices.Equal(got, want) {
		t.Fatalf("gaps = %v, want %v", got, want)
	}
}

func TestCoverageOptionsAreOldestFirstSkipWaitingForAndCapAt25(t *testing.T) {
	projects := []todoist.Project{{ID: "p", Name: "Big"}}
	var tasks []todoist.Task
	for i := range 30 {
		// newest first in the input, so the order must come from added_at
		tasks = append(tasks, todoist.Task{ID: fmt.Sprintf("t%02d", 30-i), ProjectID: "p", Content: fmt.Sprintf("task %02d", 30-i),
			AddedAt: day(10, 1).Add(time.Duration(30-i) * time.Hour)})
	}
	tasks[29].Labels = []string{"waiting_for"} // t01, the oldest
	gaps := coverageGaps(testProjectRules, projects, tasks)
	if len(gaps) != 1 {
		t.Fatalf("gaps = %+v", gaps)
	}
	o := gaps[0].Options
	if len(o) != 25 || o[0].ID != "t02" || o[24].ID != "t26" {
		t.Fatalf("options = %d, first %s, last %s", len(o), o[0].ID, o[len(o)-1].ID)
	}
	for _, x := range o {
		if x.ID == "t01" {
			t.Fatal("waiting_for task offered")
		}
	}
}

// ---- helpers for the phase 2 flow ----

func (e *env) pick(user, customID string, values ...string) {
	e.bot.HandleInteraction(&discordgo.InteractionCreate{Interaction: &discordgo.Interaction{
		ID: "i-" + customID, Token: "tok", Type: discordgo.InteractionMessageComponent,
		Member: &discordgo.Member{User: &discordgo.User{ID: user}},
		Data:   discordgo.MessageComponentInteractionData{CustomID: customID, Values: values},
	}})
}

func (e *env) modal(user, customID, field, value string) {
	e.bot.HandleInteraction(&discordgo.InteractionCreate{Interaction: &discordgo.Interaction{
		ID: "i-" + customID, Token: "tok", Type: discordgo.InteractionModalSubmit,
		Member: &discordgo.Member{User: &discordgo.User{ID: user}},
		Data: discordgo.ModalSubmitInteractionData{CustomID: customID, Components: []discordgo.MessageComponent{
			&discordgo.ActionsRow{Components: []discordgo.MessageComponent{&discordgo.TextInput{CustomID: field, Value: value}}},
		}},
	}})
}

func (e *env) sentFrom(n int) []shownMsg {
	var out []shownMsg
	for _, id := range e.dc.sentOrder[n:] {
		out = append(out, e.dc.msg(id))
	}
	return out
}

func selectOptions(comps []discordgo.MessageComponent) []discordgo.SelectMenuOption {
	for _, c := range comps {
		for _, x := range c.(discordgo.ActionsRow).Components {
			if s, ok := x.(discordgo.SelectMenu); ok {
				return s.Options
			}
		}
	}
	return nil
}

func selectID(comps []discordgo.MessageComponent) string {
	for _, c := range comps {
		for _, x := range c.(discordgo.ActionsRow).Components {
			if s, ok := x.(discordgo.SelectMenu); ok {
				return s.CustomID
			}
		}
	}
	return ""
}

func (e *env) phase(reviewID int64) int {
	e.t.Helper()
	r, err := e.st.GetReview(context.Background(), reviewID)
	if err != nil {
		e.t.Fatal(err)
	}
	return r.Phase
}

func (e *env) setupPhase2Data() {
	e.todo.projects = []todoist.Project{
		{ID: "inbox", Name: "Inbox", InboxProject: true}, {ID: "sw", Name: "Software"}, {ID: "sd", Name: "Someday/Maybe"},
		{ID: "cli", Name: "Clients"}, {ID: "gar", Name: "Garage"},
	}
	e.todo.overdueTasks = []todoist.Task{
		dueTask("o-b", "pay invoice", "sw", "2026-11-20", day(11, 1)),
		dueTask("o-sd", "someday thing", "sd", "2026-01-01", day(1, 1)),
		dueTask("o-a", "renew license", "gar", "2026-11-10", day(11, 5)),
	}
	e.todo.open = []todoist.Task{
		{ID: "s1", Content: "write spec", ProjectID: "sw", AddedAt: day(11, 3)},
		{ID: "s2", Content: "review PR", ProjectID: "sw", AddedAt: day(11, 2)},
		{ID: "s3", Content: "wait for vendor", ProjectID: "sw", AddedAt: day(11, 1), Labels: []string{"waiting_for"}},
		{ID: "m1", Content: "customer build", ProjectID: "cli", AddedAt: day(11, 1)},
		{ID: "g1", Content: "sort screws", ProjectID: "gar", AddedAt: day(11, 1), Labels: []string{"next"}},
	}
}

// startThenFinishInbox runs a review with one Inbox item and applies it, which starts phase 2 by itself.
func (e *env) startThenFinishInbox() store.Review {
	e.t.Helper()
	e.addItem("t1", "buy milk", taskProp("Buy milk"), "")
	r := e.start()
	e.click(testUser, customID(verbApply, e.proposals(r.ID)[0].ID))
	e.bot.Wait()
	return r
}

// phase2Items returns the phase 2 rows of a review by task ID (overdue) or project ID (next coverage).
func (e *env) phase2Item(reviewID int64, key string) store.Proposal {
	e.t.Helper()
	for _, p := range e.proposals(reviewID) {
		if (p.Kind == store.ProposalOverdue && p.TodoistTaskID == key) || (p.Kind == store.ProposalNextCoverage && p.TodoistProjectID == key) {
			return p
		}
	}
	e.t.Fatalf("no phase 2 item for %s", key)
	return store.Proposal{}
}

func TestOverdueSubtaskShowsItsTree(t *testing.T) {
	e := newEnv(t)
	e.todo.projects = []todoist.Project{{ID: "inbox", Name: "Inbox", InboxProject: true}, {ID: "tax", Name: "Taxes"}}
	w2 := dueTask("w2", "gather W-2", "tax", "2026-11-10", day(11, 2))
	w2.ParentID = "ft"
	e.todo.overdueTasks = []todoist.Task{w2}
	e.todo.open = []todoist.Task{
		{ID: "ft", Content: "file taxes", ProjectID: "tax", AddedAt: day(11, 1)},
		w2,
		{ID: "env", Content: "find envelope", ProjectID: "tax", ParentID: "w2", AddedAt: day(11, 3)},
	}
	r := e.startThenFinishInbox()
	row := e.phase2Item(r.ID, "w2")
	contains(t, e.dc.msg(row.DiscordMessageID).Content,
		"file taxes\n"+treeLast+"**gather W-2**", "\n"+treeGap+treeLast+"find envelope", "→ Overdue · Taxes · due 2026-11-10")
}

func TestPhase2AutoStartsWhenInboxHasNoOpenItems(t *testing.T) {
	e := newEnv(t)
	e.setupPhase2Data()
	r := e.startThenFinishInbox()

	if e.phase(r.ID) != 2 {
		t.Fatalf("phase = %d", e.phase(r.ID))
	}
	msgs := e.sentFrom(2) // after the header and the Inbox item
	if len(msgs) != 5 {
		t.Fatalf("phase 2 messages = %d: %+v", len(msgs), msgs)
	}
	contains(t, msgs[0].Content, "Phase 2 · Overdue", "2 tasks")
	a, b := e.phase2Item(r.ID, "o-a"), e.phase2Item(r.ID, "o-b")
	if a.ID > b.ID {
		t.Fatal("overdue items are not in oldest-due-first order")
	}
	if a.Kind != "overdue" || a.DiscordMessageID != e.dc.sentOrder[3] || b.DiscordMessageID != e.dc.sentOrder[4] {
		t.Fatalf("rows = %+v %+v", a, b)
	}
	if got := labels(msgs[1].Comps); !slices.Equal(got, []string{"Keep today", "✔ Complete", "Reschedule…", "💤 Someday", "🗑 Delete", "Open in Todoist"}) {
		t.Fatalf("overdue buttons = %v", got)
	}
	want := []string{customID("keep", a.ID), customID("complete", a.ID), customID("resched", a.ID), customID("someday", a.ID), customID("trash", a.ID)}
	if got := customIDs(msgs[1].Comps[:1]); !slices.Equal(got, want) {
		t.Fatalf("overdue ids = %v", got)
	}
	contains(t, msgs[1].Content, "**renew license**", "→ Overdue · Garage · due 2026-11-10")
	contains(t, msgs[2].Content, "**pay invoice**", "→ Overdue · Software · due 2026-11-20")

	contains(t, msgs[3].Content, "Phase 2 · Next actions", "1 project without one")
	c := e.phase2Item(r.ID, "sw")
	if c.Kind != "next_coverage" || c.TodoistTaskID != "" || c.DiscordMessageID != e.dc.sentOrder[6] {
		t.Fatalf("coverage row = %+v", c)
	}
	contains(t, msgs[4].Content, "**Project Software has no next action**")
	if selectID(msgs[4].Comps) != customID("nextpick", c.ID) {
		t.Fatalf("select id = %q", selectID(msgs[4].Comps))
	}
	var opts []string
	for _, o := range selectOptions(msgs[4].Comps) {
		opts = append(opts, o.Value+"="+o.Label)
	}
	if want := []string{"s2=review PR", "s1=write spec"}; !slices.Equal(opts, want) {
		t.Fatalf("select options = %v, want %v", opts, want)
	}
	if got := labels(e.dc.msg(r.HeaderMessageID).Comps); !slices.Equal(got, []string{"Done"}) {
		t.Fatalf("header buttons = %v", got)
	}
}

func TestEmptyInboxGoesStraightToPhase2AndWrapsUp(t *testing.T) {
	e := newEnv(t)
	r := e.start()
	if e.phase(r.ID) != 2 {
		t.Fatalf("phase = %d", e.phase(r.ID))
	}
	msgs := e.sentFrom(1)
	if len(msgs) != 3 {
		t.Fatalf("messages = %+v", msgs)
	}
	contains(t, msgs[0].Content, "nothing is overdue")
	contains(t, msgs[1].Content, "every active project has one")
	contains(t, msgs[2].Content, "Wrap-up", "0 left")
}

func TestNextPhaseButtonStartsPhase2WithOpenInboxItems(t *testing.T) {
	e := newEnv(t)
	e.setupPhase2Data()
	e.addItem("t1", "buy milk", taskProp("Buy milk"), "")
	r := e.start()
	if e.phase(r.ID) != 1 {
		t.Fatalf("phase = %d", e.phase(r.ID))
	}
	e.click(testUser, customID(verbNextPhase, r.ID))
	e.bot.Wait()
	if e.phase(r.ID) != 2 {
		t.Fatalf("phase = %d", e.phase(r.ID))
	}
	if got := len(e.sentFrom(2)); got != 5 {
		t.Fatalf("phase 2 messages = %d", got)
	}
	// the Inbox item is still open and keeps its buttons; no wrap-up yet; Next phase is gone
	p := e.proposals(r.ID)[0]
	if len(labels(e.dc.msg(p.DiscordMessageID).Comps)) == 0 {
		t.Fatal("open Inbox item lost its buttons")
	}
	if got := labels(e.dc.msg(r.HeaderMessageID).Comps); slices.Contains(got, "Next phase") {
		t.Fatalf("header buttons = %v", got)
	}
	for _, m := range e.sentFrom(1) {
		if strings.Contains(m.Content, "Wrap-up") {
			t.Fatal("wrap-up posted with open items")
		}
	}
	e.click(testUser, customID(verbNextPhase, r.ID))
	e.bot.Wait()
	contains(t, e.dc.lastFollowup(), "already started")
	if got := len(e.sentFrom(2)); got != 5 {
		t.Fatalf("second tap posted again: %d messages", got)
	}
}

func TestRescheduleModalValidatesISODate(t *testing.T) {
	e := newEnv(t)
	e.setupPhase2Data()
	r := e.startThenFinishInbox()
	p := e.phase2Item(r.ID, "o-a")

	e.click(testUser, customID(verbResched, p.ID))
	e.bot.Wait()
	ack := e.dc.acks[len(e.dc.acks)-1]
	if ack.Type != discordgo.InteractionResponseModal || ack.Data.CustomID != customID("reschedmodal", p.ID) {
		t.Fatalf("ack = %+v %+v", ack, ack.Data)
	}
	if in, ok := ack.Data.Components[0].(discordgo.ActionsRow).Components[0].(discordgo.TextInput); !ok || in.CustomID != "due_string" {
		t.Fatalf("modal input = %+v", ack.Data.Components)
	}
	if len(e.p2reqs()) != 0 {
		t.Fatal("opening the modal applied something")
	}

	for _, bad := range []string{"tomorrow", "2026-13-01", "2026-12-1", "12/07/2026", "", "2026-02-30"} {
		e.modal(testUser, customID(verbReschedModal, p.ID), "due_string", bad)
		e.bot.Wait()
		ack := e.dc.acks[len(e.dc.acks)-1]
		if ack.Type != discordgo.InteractionResponseChannelMessageWithSource || ack.Data.Flags != discordgo.MessageFlagsEphemeral ||
			!strings.Contains(ack.Data.Content, "YYYY-MM-DD") {
			t.Fatalf("%q: ack = %+v %+v", bad, ack, ack.Data)
		}
	}
	if len(e.p2reqs()) != 0 {
		t.Fatalf("bad dates were applied: %+v", e.p2reqs())
	}

	e.ap.results[p.ID] = apply.Result{Status: apply.StatusApplied, Outcome: "rescheduled", Steps: []apply.StepResult{{Step: "update_due", Status: "ok"}}}
	e.modal(testUser, customID(verbReschedModal, p.ID), "due_string", " 2026-12-07 ")
	e.bot.Wait()
	reqs := e.p2reqs()
	if len(reqs) != 1 || reqs[0].Kind != apply.KindReschedule || reqs[0].DueDate != "2026-12-07" || reqs[0].ProposalID != p.ID {
		t.Fatalf("requests = %+v", reqs)
	}
	if e.dc.acks[len(e.dc.acks)-1].Type != discordgo.InteractionResponseDeferredMessageUpdate {
		t.Fatalf("valid date ack = %+v", e.dc.acks[len(e.dc.acks)-1])
	}
	m := e.dc.msg(p.DiscordMessageID)
	contains(t, m.Content, "update_due ✅", "✅ applied · 📅 Reschedule")
	if len(m.Comps) != 0 {
		t.Fatalf("buttons left: %v", labels(m.Comps))
	}
}

func TestRecurringRescheduleRefusalIsShown(t *testing.T) {
	e := newEnv(t)
	e.setupPhase2Data()
	r := e.startThenFinishInbox()
	p := e.phase2Item(r.ID, "o-a")
	e.ap.results[p.ID] = apply.Result{Status: apply.StatusRefused, Problem: apply.ProblemRecurring}
	e.modal(testUser, customID(verbReschedModal, p.ID), "due_string", "2026-12-07")
	e.bot.Wait()
	m := e.dc.msg(p.DiscordMessageID)
	contains(t, m.Content, "❓ recurring task: change the date in Todoist")
	if got := labels(m.Comps[:1]); !slices.Equal(got, []string{"Keep today", "✔ Complete", "Reschedule…", "💤 Someday", "🗑 Delete"}) {
		t.Fatalf("buttons = %v", got)
	}
}

func TestFailedRescheduleRetriesWithItsDate(t *testing.T) {
	e := newEnv(t)
	e.setupPhase2Data()
	r := e.startThenFinishInbox()
	p := e.phase2Item(r.ID, "o-a")
	e.ap.results[p.ID] = apply.Result{Status: apply.StatusFailed, Steps: []apply.StepResult{{Step: "update_due", Status: "failed", Error: "HTTP 503"}}}
	e.modal(testUser, customID(verbReschedModal, p.ID), "due_string", "2026-12-07")
	e.bot.Wait()
	m := e.dc.msg(p.DiscordMessageID)
	if got := labels(m.Comps); got[0] != "🔁 Retry" || len(got) != 7 {
		t.Fatalf("buttons = %v", got)
	}
	for i, c := range m.Comps {
		if n := len(c.(discordgo.ActionsRow).Components); n > 5 {
			t.Errorf("row %d holds %d buttons, Discord allows 5", i, n)
		}
	}
	retry := customIDs(m.Comps)[0]
	if retry != customID(verbRetry, p.ID, "reschedule:2026-12-07") {
		t.Fatalf("retry id = %s", retry)
	}
	delete(e.ap.results, p.ID)
	e.click(testUser, retry)
	e.bot.Wait()
	reqs := e.p2reqs()
	if got := reqs[len(reqs)-1]; got.Kind != apply.KindReschedule || got.DueDate != "2026-12-07" {
		t.Fatalf("retry request = %+v", got)
	}
}

func TestKeepTodayCompleteAndSomedayUseTheSharedKinds(t *testing.T) {
	complete := newEnv(t)
	complete.setupPhase2Data()
	done := complete.phase2Item(complete.startThenFinishInbox().ID, "o-a")
	complete.click(testUser, customID(verbComplete, done.ID))
	complete.bot.Wait()
	if reqs := complete.p2reqs(); len(reqs) != 1 || reqs[0].Kind != apply.KindComplete || reqs[0].ProposalID != done.ID {
		t.Fatalf("complete requests = %+v", reqs)
	}
	e := newEnv(t)
	e.setupPhase2Data()
	r := e.startThenFinishInbox()
	a, b := e.phase2Item(r.ID, "o-a"), e.phase2Item(r.ID, "o-b")
	e.click(testUser, customID(verbKeep, a.ID))
	e.click(testUser, customID(verbSomeday, b.ID))
	e.bot.Wait()
	got := map[int64]apply.Kind{}
	for _, q := range e.p2reqs() {
		got[q.ProposalID] = q.Kind
	}
	if got[a.ID] != apply.KindKeepToday || got[b.ID] != apply.KindSomeday {
		t.Fatalf("requests = %+v", e.p2reqs())
	}
}

func TestNextPickAppliesSetNextAndRejectsForeignTask(t *testing.T) {
	e := newEnv(t)
	e.setupPhase2Data()
	r := e.startThenFinishInbox()
	c := e.phase2Item(r.ID, "sw")

	e.pick(testUser, customID(verbNextPick, c.ID), "m1") // not among the options
	e.bot.Wait()
	contains(t, e.dc.lastFollowup(), "not one of the options")
	if len(e.p2reqs()) != 0 {
		t.Fatalf("requests = %+v", e.p2reqs())
	}

	e.ap.results[c.ID] = apply.Result{Status: apply.StatusApplied, Outcome: "next_set", Steps: []apply.StepResult{{Step: "update", Status: "ok"}}}
	e.pick(testUser, customID(verbNextPick, c.ID), "s1")
	e.bot.Wait()
	reqs := e.p2reqs()
	if len(reqs) != 1 || reqs[0].Kind != apply.KindSetNext || reqs[0].NextTaskID != "s1" || reqs[0].ProposalID != c.ID {
		t.Fatalf("requests = %+v", reqs)
	}
	m := e.dc.msg(c.DiscordMessageID)
	contains(t, m.Content, "✅ applied · 🎯 Next set")
	if len(m.Comps) != 0 {
		t.Fatalf("select left: %v", m.Comps)
	}
}

func TestRefusedNextPickShowsTheMenuAgain(t *testing.T) {
	e := newEnv(t)
	e.setupPhase2Data()
	r := e.startThenFinishInbox()
	c := e.phase2Item(r.ID, "sw")
	e.ap.results[c.ID] = apply.Result{Status: apply.StatusRefused, Problem: "project Software already has next: X"}
	e.pick(testUser, customID(verbNextPick, c.ID), "s2")
	e.bot.Wait()
	m := e.dc.msg(c.DiscordMessageID)
	contains(t, m.Content, "❓ project Software already has next: X")
	if len(selectOptions(m.Comps)) != 2 {
		t.Fatalf("menu = %v", m.Comps)
	}
}

func TestWrapUpAfterLastPhase2ItemCountsOutcomes(t *testing.T) {
	e := newEnv(t)
	e.setupPhase2Data()
	r := e.startThenFinishInbox()
	a, b, c := e.phase2Item(r.ID, "o-a"), e.phase2Item(r.ID, "o-b"), e.phase2Item(r.ID, "sw")
	ok := func(outcome string) apply.Result {
		return apply.Result{Status: apply.StatusApplied, Outcome: outcome, Steps: []apply.StepResult{{Step: "update", Status: "ok"}}}
	}
	e.ap.results[a.ID], e.ap.results[b.ID], e.ap.results[c.ID] = ok("kept"), ok("rescheduled"), ok("next_set")

	e.click(testUser, customID(verbKeep, a.ID))
	e.bot.Wait()
	e.modal(testUser, customID(verbReschedModal, b.ID), "due_string", "2026-12-07")
	e.bot.Wait()
	for _, m := range e.sentFrom(1) {
		if strings.Contains(m.Content, "Wrap-up") {
			t.Fatal("wrap-up posted while an item is open")
		}
	}
	e.pick(testUser, customID(verbNextPick, c.ID), "s2")
	e.bot.Wait()

	n := 0
	var wrap shownMsg
	for _, m := range e.sentFrom(1) {
		if strings.Contains(m.Content, "Wrap-up") {
			n++
			wrap = m
		}
	}
	if n != 1 {
		t.Fatalf("wrap-ups = %d", n)
	}
	contains(t, wrap.Content, "**Wrap-up** · 1 filed · 1 kept · 1 rescheduled · 1 next set · 0 left")
	if e.dc.sentOrder[len(e.dc.sentOrder)-1] == "" || e.dc.msg(e.dc.sentOrder[len(e.dc.sentOrder)-1]).Content != wrap.Content {
		t.Fatal("wrap-up is not the last message")
	}
}

func TestWrapUpOnDoneInPhase2CountsLeftItems(t *testing.T) {
	e := newEnv(t)
	e.setupPhase2Data()
	r := e.startThenFinishInbox()
	a, c := e.phase2Item(r.ID, "o-a"), e.phase2Item(r.ID, "sw")
	e.click(testUser, customID(verbDone, r.ID))
	e.bot.Wait()

	last := e.dc.msg(e.dc.sentOrder[len(e.dc.sentOrder)-1])
	contains(t, last.Content, "**Wrap-up** · 1 filed · 3 left")
	if strings.Contains(last.Content, "Tap Done") {
		t.Fatalf("closed review asked for Done: %s", last.Content)
	}
	contains(t, e.dc.msg(a.DiscordMessageID).Content, "left as it is")
	if len(e.dc.msg(a.DiscordMessageID).Comps) != 0 || len(e.dc.msg(c.DiscordMessageID).Comps) != 0 {
		t.Fatal("phase 2 buttons left after Done")
	}
}

func TestDoneInPhase1HasNoWrapUp(t *testing.T) {
	e := newEnv(t)
	e.addItem("t1", "buy milk", taskProp("Buy milk"), "")
	r := e.start()
	e.click(testUser, customID(verbDone, r.ID))
	e.bot.Wait()
	for _, m := range e.sentFrom(1) {
		if strings.Contains(m.Content, "Wrap-up") {
			t.Fatal("wrap-up in phase 1")
		}
	}
}

func TestWrapUpText(t *testing.T) {
	got := wrapUpText(map[string]int{"noted": 2, "filed": 3, "someday": 1, "deleted": 4, "done_now": 5, "kept": 6, "rescheduled": 7, "next_set": 8}, 9, true)
	want := "**Wrap-up** · 2 noted · 3 filed · 1 someday · 4 deleted · 5 done now · 6 kept · 7 rescheduled · 8 next set · 9 left"
	if got != want {
		t.Fatalf("got  %q\nwant %q", got, want)
	}
}

func TestSupersedeStripsButtonsAndMarksHeader(t *testing.T) {
	e := newEnv(t)
	e.setupPhase2Data()
	e.addItem("t1", "buy milk", taskProp("Buy milk"), "")
	e.addItem("t2", "call dentist", taskProp("Call dentist"), "")
	r := e.start()
	e.click(testUser, customID(verbApply, e.proposals(r.ID)[0].ID))
	e.bot.Wait()
	e.click(testUser, customID(verbNextPhase, r.ID))
	e.bot.Wait()
	open := e.proposals(r.ID)[1]
	cov := e.phase2Item(r.ID, "sw")

	if err := e.bot.Supersede(context.Background(), r.ID); err != nil {
		t.Fatal(err)
	}
	got, _ := e.st.GetReview(context.Background(), r.ID)
	if got.EndedAt == nil || got.EndReason != store.EndSuperseded {
		t.Fatalf("review = %+v", got)
	}
	for _, id := range []string{open.DiscordMessageID, cov.DiscordMessageID, e.phase2Item(r.ID, "o-a").DiscordMessageID} {
		m := e.dc.msg(id)
		contains(t, m.Content, "superseded by the next review")
		if len(m.Comps) != 0 {
			t.Errorf("message %s kept buttons", id)
		}
	}
	h := e.dc.msg(r.HeaderMessageID)
	contains(t, h.Content, "Superseded by the next review")
	if len(h.Comps) != 0 {
		t.Fatalf("header buttons = %v", labels(h.Comps))
	}
	if p, _ := e.st.GetProposal(context.Background(), open.ID); p.Status != store.StatusSuperseded {
		t.Fatalf("status = %s", p.Status)
	}
	if err := e.bot.Supersede(context.Background(), r.ID); err != nil {
		t.Fatalf("second supersede: %v", err)
	}
}

func TestStaleOverdueItemIsShownAgainWithFreshDue(t *testing.T) {
	e := newEnv(t)
	e.setupPhase2Data()
	r := e.startThenFinishInbox()
	p := e.phase2Item(r.ID, "o-a")
	fresh := dueTask("o-a", "renew license early", "gar", "2026-11-25", day(11, 5))
	e.ap.results[p.ID] = apply.Result{Status: apply.StatusStale, Task: &fresh}
	e.click(testUser, customID(verbKeep, p.ID))
	e.bot.Wait()

	m := e.dc.msg(p.DiscordMessageID)
	contains(t, m.Content, "changed in Todoist, re-proposed", "due 2026-11-25", "**renew license early**", "captured as “renew license”")
	if got := labels(m.Comps[:1]); len(got) != 5 {
		t.Fatalf("buttons = %v", got)
	}
	var stale, fresh2 int
	for _, q := range e.proposals(r.ID) {
		if q.TodoistTaskID == "o-a" && q.Status == store.StatusStale {
			stale++
		}
		if q.TodoistTaskID == "o-a" && q.Status == store.StatusProposed && q.Kind == store.ProposalOverdue && q.DiscordMessageID == p.DiscordMessageID {
			fresh2++
		}
	}
	if stale != 1 || fresh2 != 1 {
		t.Fatalf("stale %d, re-proposed %d", stale, fresh2)
	}
}

func TestReviewStatusAfterAReviewShowsLastDate(t *testing.T) {
	e := newEnv(t)
	e.addItem("t1", "buy milk", taskProp("Buy milk"), "")
	r := e.start()
	e.click(testUser, customID(verbDone, r.ID))
	e.bot.Wait()
	e.command(testUser, cmdReviewStatus)
	e.bot.Wait()
	want := "No open review. Last review: " + time.Now().In(e.bot.cfg.Location).Format("2006-01-02")
	if e.dc.lastFollowup() != want {
		t.Fatalf("followup = %q, want %q", e.dc.lastFollowup(), want)
	}
}

// p2reqs are the apply requests made since phase 2 started: everything but the Inbox item's own apply.
func (e *env) p2reqs() []apply.Request {
	var out []apply.Request
	for _, q := range e.ap.requests() {
		if q.Kind != apply.KindApply {
			out = append(out, q)
		}
	}
	return out
}

func TestRepliesAndDiscussOnPhase2ItemsTakeChat(t *testing.T) {
	e := newEnv(t)
	e.setupPhase2Data()
	r := e.startThenFinishInbox()
	e.todo.tasks["o-a"] = e.todo.overdueTasks[2]
	e.todo.tasks["s1"] = e.todo.open[0]
	e.todo.tasks["s2"] = e.todo.open[1]
	for _, p := range []store.Proposal{e.phase2Item(r.ID, "o-a"), e.phase2Item(r.ID, "sw")} {
		e.rv.chatAnswers = append(e.rv.chatAnswers, proposer.ChatAnswer{Reply: "answer for " + p.Kind, Actions: []proposer.ChatAction{}})
		before := len(e.dc.sentOrder)
		e.say(testUser, r.DiscordThreadID, "make it friday "+p.Kind, p.DiscordMessageID)
		e.bot.Wait()
		if len(e.dc.sentOrder) != before+1 {
			t.Fatalf("kind %s: no answer posted", p.Kind)
		}
		contains(t, e.dc.msg(e.dc.sentOrder[before]).Content, "answer for "+p.Kind)
		e.click(testUser, customID(verbDiscuss, p.ID))
		e.bot.Wait()
		contains(t, e.dc.lastFollowup(), discussPrompt)
		if rev, _ := e.st.GetReview(context.Background(), r.ID); rev.DiscussProposalID == nil || *rev.DiscussProposalID != p.ID {
			t.Fatalf("discuss not armed on a %s item", p.Kind)
		}
	}
	if len(e.rv.reviseCalls) != 0 {
		t.Fatalf("revise called: %+v", e.rv.reviseCalls)
	}
}

func TestWrapUpSurvivesRestart(t *testing.T) {
	e := newEnv(t)
	r := e.start() // empty Inbox and nothing in phase 2: wraps up at once
	count := func() int {
		n := 0
		for _, m := range e.sentFrom(1) {
			if strings.Contains(m.Content, "Wrap-up") {
				n++
			}
		}
		return n
	}
	if count() != 1 {
		t.Fatalf("wrap-ups = %d", count())
	}
	b2 := New(e.bot.cfg, e.dc, e.st, e.rv, e.todo, e.ap) // a restarted process has no memory
	rev, _ := e.st.GetReview(context.Background(), r.ID)
	b2.wrapUp(context.Background(), rev, 0)
	if count() != 1 {
		t.Fatalf("wrap-up repeated after restart: %d", count())
	}
}

func TestSectionHeadingNotPostedAfterReviewEnded(t *testing.T) {
	e := newEnv(t)
	e.setupPhase2Data()
	e.addItem("t1", "buy milk", taskProp("Buy milk"), "")
	r := e.start()
	if err := e.bot.Supersede(context.Background(), r.ID); err != nil {
		t.Fatal(err)
	}
	before := len(e.dc.sentOrder)
	if e.bot.sayIfOpen(context.Background(), r.ID, r.DiscordThreadID, "late heading") || len(e.dc.sentOrder) != before {
		t.Fatal("heading posted into an ended review")
	}
}
