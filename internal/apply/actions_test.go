package apply_test

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/mononendev/gtd-review/internal/apply"
	"github.com/mononendev/gtd-review/internal/config"
	"github.com/mononendev/gtd-review/internal/proposer"
	"github.com/mononendev/gtd-review/internal/store"
	"github.com/mononendev/gtd-review/internal/todoist"
)

func overdueTask() todoist.Task {
	return todoist.Task{ID: "t1", Content: "pay rent", ProjectID: "pSoft", Priority: 1, Due: &todoist.Due{Date: "2026-12-10"}}
}

// addPlan stores a chat plan of actions for p; the fingerprints are those of the tasks as they are now.
func (e *env) addPlan(p store.Proposal, actions ...proposer.ChatAction) store.ChatPlan {
	e.t.Helper()
	b, err := json.Marshal(actions)
	if err != nil {
		e.t.Fatal(err)
	}
	fps := map[string]string{}
	for id, task := range e.td.tasks {
		fps[id] = todoist.Fingerprint(task)
	}
	cp, err := e.st.InsertChatPlan(context.Background(), store.ChatPlan{
		ProposalID: p.ID, UserMessage: "do it", Reply: "ok", Body: "ok", Actions: b, TaskFingerprints: fps, Status: store.ChatPlanPending,
	})
	if err != nil {
		e.t.Fatal(err)
	}
	return cp
}

func act(typ string, mut func(*proposer.ChatAction)) proposer.ChatAction {
	a := proposer.ChatAction{Type: typ, Labels: []string{}}
	if mut != nil {
		mut(&a)
	}
	return a
}

func onTask(id string, a proposer.ChatAction) proposer.ChatAction { a.TaskID = &id; return a }

func (e *env) runPlan(mode config.WriteMode, p store.Proposal, cp store.ChatPlan) apply.Result {
	e.t.Helper()
	return e.apply(mode, apply.Request{ProposalID: p.ID, Kind: apply.KindActions, ChatPlanID: cp.ID})
}

func TestChatActionsRunInOrderAndCloseItem(t *testing.T) {
	e := newEnv(t)
	task := overdueTask()
	p := e.addRow(store.ProposalOverdue, &task, "", "pay rent", nil)
	cp := e.addPlan(p,
		onTask("t1", act(proposer.ChatOpSetDue, func(a *proposer.ChatAction) { a.Date = new("2026-12-21") })),
		onTask("t1", act(proposer.ChatOpComment, func(a *proposer.ChatAction) { a.Text = new("pushed a week") })))
	res := e.runPlan(config.WriteLive, p, cp)
	eq(t, "status", res.Status, apply.StatusApplied)
	eq(t, "outcome", res.Outcome, store.OutcomeActioned)
	eq(t, "steps", stepNames(res), "update_due:ok,comment:ok")
	eq(t, "writes", e.td.writes, []string{"update_due t1 2026-12-21", "comment"})
	got, _ := e.st.GetProposal(context.Background(), p.ID)
	eq(t, "row", got.Status+"/"+got.Outcome, "applied/actioned")
}

func TestChatActionsRetrySkipsDoneAction(t *testing.T) {
	e := newEnv(t)
	task := overdueTask()
	p := e.addRow(store.ProposalOverdue, &task, "", "pay rent", nil)
	cp := e.addPlan(p,
		onTask("t1", act(proposer.ChatOpSetDue, func(a *proposer.ChatAction) { a.Date = new("2026-12-21") })),
		onTask("t1", act(proposer.ChatOpComment, func(a *proposer.ChatAction) { a.Text = new("pushed") })))
	e.td.failOn["comment"] = errors.New("HTTP 503")
	res := e.runPlan(config.WriteLive, p, cp)
	eq(t, "status", res.Status, apply.StatusFailed)
	eq(t, "steps", stepNames(res), "update_due:ok,comment:failed")
	eq(t, "row", e.status(p.ID), "failed")

	res = e.runPlan(config.WriteLive, p, cp)
	eq(t, "retry status", res.Status, apply.StatusApplied)
	eq(t, "retry steps", stepNames(res), "comment:ok")
	eq(t, "writes", e.td.writes, []string{"update_due t1 2026-12-21", "comment", "comment"})
	eq(t, "row", e.status(p.ID), "applied")
}

func TestChatActionsRefusedWhenTaskChanged(t *testing.T) {
	e := newEnv(t)
	task := overdueTask()
	p := e.addRow(store.ProposalOverdue, &task, "", "pay rent", nil)
	cp := e.addPlan(p, onTask("t1", act(proposer.ChatOpComplete, nil)))
	changed := e.td.tasks["t1"]
	changed.Content = "pay rent and bills"
	e.td.tasks["t1"] = changed
	res := e.runPlan(config.WriteLive, p, cp)
	eq(t, "status", res.Status, apply.StatusRefused)
	eq(t, "problem", res.Problem, `"pay rent and bills" changed in Todoist after this plan; reply again for a new one`)
	eq(t, "writes", len(e.td.writes), 0)
	eq(t, "row", e.status(p.ID), "failed")
}

func TestChatActionsRefusedWhenTargetGone(t *testing.T) {
	e := newEnv(t)
	task := overdueTask()
	p := e.addRow(store.ProposalOverdue, &task, "", "pay rent", nil)
	cp := e.addPlan(p, onTask("t1", act(proposer.ChatOpDelete, nil)))
	delete(e.td.tasks, "t1")
	res := e.runPlan(config.WriteLive, p, cp)
	eq(t, "status", res.Status, apply.StatusRefused)
	eq(t, "problem", res.Problem, "task t1 is gone in Todoist")
	eq(t, "writes", len(e.td.writes), 0)
}

func TestChatActionsDryRun(t *testing.T) {
	e := newEnv(t)
	task := overdueTask()
	p := e.addRow(store.ProposalOverdue, &task, "", "pay rent", nil)
	cp := e.addPlan(p,
		onTask("t1", act(proposer.ChatOpSetDue, func(a *proposer.ChatAction) { a.Date = new("2026-12-21") })),
		onTask("t1", act(proposer.ChatOpAddLabels, func(a *proposer.ChatAction) { a.Labels = []string{"next"} })))
	e.td.labels = []todoist.Label{{Name: "next"}}
	res := e.runPlan(config.WriteDryRun, p, cp)
	eq(t, "status", res.Status, apply.StatusApplied)
	eq(t, "steps", stepNames(res), "update_due:dry_run,update:dry_run")
	eq(t, "writes", len(e.td.writes), 0)
	steps, _ := e.st.ApplySteps(context.Background(), p.ID)
	eq(t, "detail", steps[0].Detail, "chat "+itoa(cp.ID)+" action 1")
}

func itoa(n int64) string { b, _ := json.Marshal(n); return string(b) }

func TestChatActionsCreateTaskOnRowWithoutTask(t *testing.T) {
	e := newEnv(t)
	p := e.addRow(store.ProposalNotesCandidate, nil, "", "Call the dentist", nil)
	cp := e.addPlan(p, act(proposer.ChatOpCreateTask, func(a *proposer.ChatAction) { a.Text = new("Call the dentist") }))
	res := e.runPlan(config.WriteLive, p, cp)
	eq(t, "status", res.Status, apply.StatusApplied)
	eq(t, "outcome", res.Outcome, store.OutcomeActioned)
	eq(t, "created", e.td.created, []todoist.CreateParams{{Content: "Call the dentist", ProjectID: "pInbox"}})
}

func TestChatActionsMoveToSectionAndSubtask(t *testing.T) {
	e := newEnv(t)
	task := overdueTask()
	p := e.addRow(store.ProposalOverdue, &task, "", "pay rent", nil)
	cp := e.addPlan(p,
		onTask("t1", act(proposer.ChatOpMove, func(a *proposer.ChatAction) { a.Project = new("3D Printing"); a.Section = new("ideas") })),
		onTask("t1", act(proposer.ChatOpCreateSubtask, func(a *proposer.ChatAction) { a.Text = new("find invoice") })))
	res := e.runPlan(config.WriteLive, p, cp)
	eq(t, "status", res.Status, apply.StatusApplied)
	eq(t, "moved", e.td.tasks["t1"].SectionID, "sPrint")
	eq(t, "created", e.td.created, []todoist.CreateParams{{Content: "find invoice", ParentID: "t1"}})
}

func TestChatActionsUnknownSectionRefused(t *testing.T) {
	e := newEnv(t)
	task := overdueTask()
	p := e.addRow(store.ProposalOverdue, &task, "", "pay rent", nil)
	cp := e.addPlan(p, onTask("t1", act(proposer.ChatOpMove, func(a *proposer.ChatAction) { a.Project = new("3D Printing"); a.Section = new("Nope") })))
	res := e.runPlan(config.WriteLive, p, cp)
	eq(t, "status", res.Status, apply.StatusRefused)
	eq(t, "problem", res.Problem, `section "Nope" not found in "3D Printing"`)
	eq(t, "writes", len(e.td.writes), 0)
}

func TestChatActionsPlanOfAnotherItemRefused(t *testing.T) {
	e := newEnv(t)
	task := overdueTask()
	p := e.addRow(store.ProposalOverdue, &task, "", "pay rent", nil)
	other := e.addRow(store.ProposalNotesCandidate, nil, "", "x", nil)
	cp := e.addPlan(other, act(proposer.ChatOpCreateTask, func(a *proposer.ChatAction) { a.Text = new("x") }))
	res := e.runPlan(config.WriteLive, p, cp)
	eq(t, "status", res.Status, apply.StatusRefused)
	eq(t, "problem", res.Problem, "chat plan not found")
}

func TestChatActionsNoTodoistActionsRefused(t *testing.T) {
	e := newEnv(t)
	task := overdueTask()
	p := e.addRow(store.ProposalOverdue, &task, "", "pay rent", nil)
	cp := e.addPlan(p, act(proposer.ChatOpCloseItem, nil))
	res := e.runPlan(config.WriteLive, p, cp)
	eq(t, "problem", res.Problem, "this plan has no Todoist actions")
}
