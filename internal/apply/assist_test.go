package apply_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/mononendev/gtd-review/internal/apply"
	"github.com/mononendev/gtd-review/internal/assist"
	"github.com/mononendev/gtd-review/internal/config"
	"github.com/mononendev/gtd-review/internal/store"
	"github.com/mononendev/gtd-review/internal/todoist"
)

const assistFull = `{"summary":"Three options.",
 "note":{"path":"10-Resources/Health/Cardiologists.md","mode":"create","title":"Cardiologists","body":"- Dr. Lee, 555-0100","link_from":null},
 "comment":"Found three.",
 "subtasks":["Call Dr. Lee","Call Dr. Kim"],
 "profile_facts":["Insurance: Aetna"]}`

// addAssist inserts an assist_result row, which has no review.
func (e *env) addAssist(task todoist.Task, result string) store.Proposal {
	e.t.Helper()
	e.td.tasks[task.ID] = task
	p, err := e.st.InsertProposal(context.Background(), store.Proposal{
		Kind: store.ProposalAssistResult, TodoistTaskID: task.ID, TodoistProjectID: task.ProjectID,
		RawContent: task.Content, TaskContent: task.Content, Fingerprint: todoist.Fingerprint(task), Proposal: []byte(result),
	})
	if err != nil {
		e.t.Fatal(err)
	}
	return p
}

func TestAssistApplyLive(t *testing.T) {
	e := newEnv(t)
	e.v.notes[assist.ProfileNotePath] = "# Profile\n"
	task := inbox("t1")
	task.Content = "find cardiologist"
	p := e.addAssist(task, assistFull)
	res := e.apply(config.WriteLive, apply.Request{ProposalID: p.ID, Kind: apply.KindApply})
	eq(t, "status", res.Status, apply.StatusApplied)
	eq(t, "outcome", res.Outcome, store.OutcomeAssisted)
	eq(t, "steps", stepNames(res), "write_note:ok,write_note:ok,update:ok,create:ok,create:ok,comment:ok")
	if len(e.v.calls) != 2 {
		t.Fatalf("vault calls = %+v", e.v.calls)
	}
	n, prof := e.v.calls[0], e.v.calls[1]
	eq(t, "note", n.Mode+" "+n.Path, "create 10-Resources/Health/Cardiologists.md")
	for _, want := range []string{"# Cardiologists", "Dr. Lee, 555-0100", "omp assist — find cardiologist"} {
		if !strings.Contains(n.Body, want) {
			t.Errorf("note lacks %q:\n%s", want, n.Body)
		}
	}
	eq(t, "profile", prof.Mode+" "+prof.Path+" "+prof.Body, "append "+assist.ProfileNotePath+" - Insurance: Aetna")
	eq(t, "writes", len(e.td.writes), 4)
	if !strings.HasPrefix(e.td.writes[0], "update t1") || !strings.Contains(e.td.writes[0], "obsidian://open?vault=My%20Vault&file=10-Resources%2FHealth%2FCardiologists") {
		t.Errorf("update = %s", e.td.writes[0])
	}
	eq(t, "rest", e.td.writes[1:], []string{"create", "create", "comment"})
	for _, c := range e.td.created {
		eq(t, "parent", c.ParentID, "t1")
		if len(c.Labels) != 0 {
			t.Errorf("subtask labels = %v", c.Labels)
		}
	}
	if _, ok := e.td.tasks["t1"]; !ok {
		t.Error("task vanished")
	}
}

func TestAssistProfileCreatedWhenMissing(t *testing.T) {
	e := newEnv(t)
	p := e.addAssist(inbox("t1"), `{"summary":"x","profile_facts":["a","b"]}`)
	res := e.apply(config.WriteLive, apply.Request{ProposalID: p.ID, Kind: apply.KindApply})
	eq(t, "status", res.Status, apply.StatusApplied)
	eq(t, "steps", stepNames(res), "write_note:ok")
	c := e.v.calls[0]
	eq(t, "mode", c.Mode, "create")
	if !strings.HasPrefix(c.Body, "# Profile\n\n") || !strings.HasSuffix(c.Body, "- a\n- b") {
		t.Errorf("body = %q", c.Body)
	}
	eq(t, "td writes", e.td.writes, []string(nil))
}

func TestAssistDryRun(t *testing.T) {
	e := newEnv(t)
	p := e.addAssist(inbox("t1"), assistFull)
	res := e.apply(config.WriteDryRun, apply.Request{ProposalID: p.ID, Kind: apply.KindApply})
	eq(t, "status", res.Status, apply.StatusApplied)
	eq(t, "steps", stepNames(res), "write_note:dry_run,write_note:dry_run,update:dry_run,create:dry_run,create:dry_run,comment:dry_run")
	if len(e.v.calls) != 0 || len(e.td.writes) != 0 {
		t.Errorf("writes happened: vault %v todoist %v", e.v.calls, e.td.writes)
	}
}

func TestAssistTrashNeverTouchesTodoist(t *testing.T) {
	e := newEnv(t)
	p := e.addAssist(inbox("t1"), assistFull)
	res := e.apply(config.WriteLive, apply.Request{ProposalID: p.ID, Kind: apply.KindTrash})
	eq(t, "status", res.Status, apply.StatusApplied)
	eq(t, "outcome", res.Outcome, store.OutcomeDiscarded)
	eq(t, "writes", e.td.writes, []string(nil))
	if len(e.v.calls) != 0 {
		t.Errorf("vault calls = %v", e.v.calls)
	}
	if _, ok := e.td.tasks["t1"]; !ok {
		t.Error("task deleted")
	}
	eq(t, "db", e.status(p.ID), "applied")
}

func TestAssistOtherKindRefused(t *testing.T) {
	e := newEnv(t)
	p := e.addAssist(inbox("t1"), assistFull)
	res := e.apply(config.WriteLive, apply.Request{ProposalID: p.ID, Kind: apply.KindSomeday})
	eq(t, "status", res.Status, apply.StatusRefused)
	eq(t, "writes", e.td.writes, []string(nil))
}

func TestAssistCommentFailureRetriesOnlyComment(t *testing.T) {
	e := newEnv(t)
	p := e.addAssist(inbox("t1"), assistFull)
	e.td.failOn["comment"] = errors.New("boom")
	res := e.apply(config.WriteLive, apply.Request{ProposalID: p.ID, Kind: apply.KindApply})
	eq(t, "status", res.Status, apply.StatusFailed)
	eq(t, "steps", stepNames(res), "write_note:ok,write_note:ok,update:ok,create:ok,create:ok,comment:failed")
	vaultCalls, writes := len(e.v.calls), len(e.td.writes)
	res = e.apply(config.WriteLive, apply.Request{ProposalID: p.ID, Kind: apply.KindApply})
	eq(t, "retry status", res.Status, apply.StatusApplied)
	eq(t, "vault calls", len(e.v.calls), vaultCalls)
	eq(t, "new writes", e.td.writes[writes:], []string{"comment"})
	if !slices.Contains(e.td.writes, "comment") {
		t.Error("no comment")
	}
}

func TestAssistNoteCreateExistsRefused(t *testing.T) {
	e := newEnv(t)
	e.v.notes["10-Resources/Health/Cardiologists.md"] = "old"
	p := e.addAssist(inbox("t1"), assistFull)
	res := e.apply(config.WriteLive, apply.Request{ProposalID: p.ID, Kind: apply.KindApply})
	eq(t, "status", res.Status, apply.StatusRefused)
	if !strings.Contains(res.Problem, "note 10-Resources/Health/Cardiologists.md already exists") {
		t.Errorf("problem = %q", res.Problem)
	}
	eq(t, "writes", e.td.writes, []string(nil))
}

func TestAssistStale(t *testing.T) {
	e := newEnv(t)
	p := e.addAssist(inbox("t1"), assistFull)
	changed := e.td.tasks["t1"]
	changed.Content = "something else"
	e.td.tasks["t1"] = changed
	res := e.apply(config.WriteLive, apply.Request{ProposalID: p.ID, Kind: apply.KindApply})
	eq(t, "status", res.Status, apply.StatusStale)
	eq(t, "writes", e.td.writes, []string(nil))
}

func TestAssistInvalidResultRefused(t *testing.T) {
	e := newEnv(t)
	p := e.addAssist(inbox("t1"), `{"summary":""}`)
	res := e.apply(config.WriteLive, apply.Request{ProposalID: p.ID, Kind: apply.KindApply})
	eq(t, "status", res.Status, apply.StatusRefused)
	if !strings.Contains(res.Problem, "summary is empty") {
		t.Errorf("problem = %q", res.Problem)
	}
}
