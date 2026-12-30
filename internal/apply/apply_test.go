package apply_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mononendev/gtd-review/internal/apply"
	"github.com/mononendev/gtd-review/internal/config"
	"github.com/mononendev/gtd-review/internal/db/dbtest"
	"github.com/mononendev/gtd-review/internal/proposer"
	"github.com/mononendev/gtd-review/internal/store"
	"github.com/mononendev/gtd-review/internal/todoist"
	"github.com/mononendev/gtd-review/internal/vault"
)

const template = "# T\n\n```\n# [Descriptive Title]\n\n**Created:** YYYY-MM-DD\n" +
	"**Source:** Todoist — [original task text]\n**Project:** [Todoist project name]\n\n## Notes\n\n" +
	"[Content here — paste stuff]\n```\n"

// fakeTodoist is a stateful Todoist that records every write call.
type fakeTodoist struct {
	todoist.API
	tasks      map[string]todoist.Task
	comments   map[string][]todoist.Comment
	projects   []todoist.Project
	sections   []todoist.Section
	writes     []string
	created    []todoist.CreateParams
	labels     []todoist.Label
	getErr     error
	failOn     map[string]error // write call name -> error (consumed once)
	onGet      func()           // called by GetTask
	onCreate   func()           // called by CreateTask
	onProjects func() error     // called by ListProjects; its error is returned
}

func (f *fakeTodoist) fail(name string) error {
	err := f.failOn[name]
	delete(f.failOn, name)
	return err
}

func (f *fakeTodoist) GetTask(_ context.Context, id string) (todoist.Task, error) {
	if f.onGet != nil {
		f.onGet()
	}
	if f.getErr != nil {
		return todoist.Task{}, f.getErr
	}
	t, ok := f.tasks[id]
	if !ok {
		return todoist.Task{}, todoist.ErrNotFound
	}
	return t, nil
}
func (f *fakeTodoist) ListProjects(context.Context) ([]todoist.Project, error) {
	if f.onProjects != nil {
		if err := f.onProjects(); err != nil {
			return nil, err
		}
	}
	return f.projects, nil
}
func (f *fakeTodoist) ListSections(_ context.Context, pid string) ([]todoist.Section, error) {
	var out []todoist.Section
	for _, s := range f.sections {
		if pid == "" || s.ProjectID == pid {
			out = append(out, s)
		}
	}
	return out, nil
}
func (f *fakeTodoist) ListTasks(_ context.Context, q todoist.TaskQuery) ([]todoist.Task, error) {
	var out []todoist.Task
	for _, t := range f.tasks {
		if q.ProjectID == "" || t.ProjectID == q.ProjectID {
			out = append(out, t)
		}
	}
	return out, nil
}
func (f *fakeTodoist) ListComments(_ context.Context, id string) ([]todoist.Comment, error) {
	return f.comments[id], nil
}
func (f *fakeTodoist) MoveTask(_ context.Context, id string, p todoist.MoveParams) (todoist.Task, error) {
	f.writes = append(f.writes, fmt.Sprintf("move %s project=%s section=%s", id, p.ProjectID, p.SectionID))
	if err := f.fail("move"); err != nil {
		return todoist.Task{}, err
	}
	t := f.tasks[id]
	if p.SectionID != "" {
		t.SectionID = p.SectionID
		for _, s := range f.sections {
			if s.ID == p.SectionID {
				t.ProjectID = s.ProjectID
			}
		}
	} else {
		t.ProjectID, t.SectionID = p.ProjectID, ""
	}
	f.tasks[id] = t
	return t, nil
}
func (f *fakeTodoist) UpdateTask(_ context.Context, cur todoist.Task, p todoist.UpdateParams) (todoist.Task, error) {
	if (p.DueString != nil || p.ClearDue) && cur.Due != nil && cur.Due.IsRecurring {
		return todoist.Task{}, todoist.ErrRecurringDateChange
	}
	desc := ""
	if p.Description != nil {
		desc = *p.Description
	}
	f.writes = append(f.writes, fmt.Sprintf("update %s labels=%v prio=%v content=%v desc=%q due=%v clear=%v",
		cur.ID, ptrSlice(p.Labels), p.Priority != nil, p.Content != nil, desc, p.DueString != nil, p.ClearDue))
	if err := f.fail("update"); err != nil {
		return todoist.Task{}, err
	}
	t := f.tasks[cur.ID]
	if p.Content != nil {
		t.Content = *p.Content
	}
	if p.Description != nil {
		t.Description = *p.Description
	}
	if p.Labels != nil {
		l := slices.DeleteFunc(slices.Clone(*p.Labels), func(s string) bool { return s == "en" })
		if slices.Contains(cur.Labels, "en") {
			l = append(l, "en")
		}
		t.Labels = todoist.NormalizeLabels(l)
	}
	if p.Priority != nil {
		t.Priority = *p.Priority
	}
	if p.DueString != nil {
		t.Due = &todoist.Due{String: *p.DueString, Date: "2026-12-01"}
	}
	if p.ClearDue {
		t.Due = nil
	}
	f.tasks[cur.ID] = t
	return t, nil
}
func (f *fakeTodoist) UpdateDue(_ context.Context, cur todoist.Task, date string) (todoist.Task, error) {
	f.writes = append(f.writes, fmt.Sprintf("update_due %s %s", cur.ID, date))
	if err := f.fail("update_due"); err != nil {
		return todoist.Task{}, err
	}
	t := f.tasks[cur.ID]
	d := todoist.Due{Date: date}
	if t.Due != nil {
		d = *t.Due
		d.Date = date
	}
	t.Due = &d
	f.tasks[cur.ID] = t
	return t, nil
}
func (f *fakeTodoist) CloseTask(_ context.Context, id string) error {
	f.writes = append(f.writes, "close "+id)
	if err := f.fail("close"); err != nil {
		return err
	}
	t := f.tasks[id]
	t.Checked = true
	f.tasks[id] = t
	return nil
}
func (f *fakeTodoist) DeleteTask(_ context.Context, id string) error {
	f.writes = append(f.writes, "delete "+id)
	if err := f.fail("delete"); err != nil {
		return err
	}
	delete(f.tasks, id)
	return nil
}
func (f *fakeTodoist) CreateTask(_ context.Context, p todoist.CreateParams) (todoist.Task, error) {
	if f.onCreate != nil {
		f.onCreate()
	}
	f.writes = append(f.writes, "create")
	if err := f.fail("create"); err != nil {
		return todoist.Task{}, err
	}
	f.created = append(f.created, p)
	return todoist.Task{ID: fmt.Sprintf("new-%d", len(f.created)), Content: p.Content, ProjectID: p.ProjectID}, nil
}
func (f *fakeTodoist) ListLabels(context.Context) ([]todoist.Label, error) { return f.labels, nil }
func (f *fakeTodoist) CreateComment(_ context.Context, id, _ string) (todoist.Comment, error) {
	f.writes = append(f.writes, "comment")
	if err := f.fail("comment"); err != nil {
		return todoist.Comment{}, err
	}
	if t, ok := f.tasks[id]; ok {
		t.NoteCount++ // a real comment bumps the task's note count
		f.tasks[id] = t
	}
	return todoist.Comment{}, nil
}

func ptrSlice(p *[]string) []string {
	if p == nil {
		return nil
	}
	return *p
}

type fakeVault struct {
	notes    map[string]string
	errs     []error
	calls    []vault.NoteRequest
	rewrites []string
}

func (v *fakeVault) References() (vault.References, error) {
	return vault.References{NoteTemplate: template}, nil
}
func (v *fakeVault) Exists(p string) (bool, error) { _, ok := v.notes[p]; return ok, nil }
func (v *fakeVault) WriteNote(r vault.NoteRequest) error {
	v.calls = append(v.calls, r)
	if len(v.errs) > 0 {
		err := v.errs[0]
		v.errs = v.errs[1:]
		if err != nil {
			return err
		}
	}
	v.notes[r.Path] = r.Body
	return nil
}

func (v *fakeVault) RewriteNote(p string, edit func(string) (string, error)) error {
	cur, ok := v.notes[p]
	if !ok {
		return fmt.Errorf("no note %s", p)
	}
	next, err := edit(cur)
	if err != nil {
		return err
	}
	v.notes[p] = next
	v.rewrites = append(v.rewrites, p)
	return nil
}

type env struct {
	t       *testing.T
	st      *store.Store
	td      *fakeTodoist
	v       *fakeVault
	rev     store.Review
	subtask []string // SubtaskProjects
	app     func(mode config.WriteMode) apply.Applier
}

var now = time.Date(2026, 11, 30, 23, 30, 0, 0, time.UTC) // 18:30 in New York, still Nov 30 there

func newEnv(t *testing.T) *env {
	t.Helper()
	st := store.New(dbtest.New(t))
	rev, err := st.StartReview(context.Background(), store.KindDaily)
	if err != nil {
		t.Fatal(err)
	}
	td := &fakeTodoist{
		tasks:    map[string]todoist.Task{},
		comments: map[string][]todoist.Comment{},
		failOn:   map[string]error{},
		projects: []todoist.Project{
			{ID: "pInbox", Name: "Inbox", InboxProject: true},
			{ID: "pSoft", Name: "Software"},
			{ID: "pSome", Name: "Someday/Maybe"},
			{ID: "pPrint", Name: "3D Printing"},
		},
		sections: []todoist.Section{{ID: "sPrint", Name: "Ideas", ProjectID: "pPrint"}},
	}
	v := &fakeVault{notes: map[string]string{}}
	e := &env{t: t, st: st, td: td, v: v, rev: rev}
	e.app = func(mode config.WriteMode) apply.Applier {
		ny, _ := time.LoadLocation("America/New_York")
		return apply.New(apply.Deps{Store: st, Todoist: td, Vault: v, Mode: mode, ObsidianVaultName: "My Vault",
			Now: func() time.Time { return now }, Location: ny, SubtaskProjects: e.subtask})
	}
	return e
}

func inbox(id string) todoist.Task {
	return todoist.Task{ID: id, Content: "buy milk", ProjectID: "pInbox", Labels: []string{"en"}, Priority: 1}
}

func (e *env) add(task todoist.Task, prop *proposer.Proposal) store.Proposal {
	e.t.Helper()
	e.td.tasks[task.ID] = task
	p := store.Proposal{ReviewID: e.rev.ID, Kind: "inbox", TodoistTaskID: task.ID, RawContent: "raw capture", Fingerprint: todoist.Fingerprint(task)}
	if prop != nil {
		b, err := json.Marshal(prop)
		if err != nil {
			e.t.Fatal(err)
		}
		p.Proposal = b
	}
	got, err := e.st.InsertProposal(context.Background(), p)
	if err != nil {
		e.t.Fatal(err)
	}
	return got
}

func prop(action string, mut func(*proposer.Proposal)) *proposer.Proposal {
	p := &proposer.Proposal{Action: action, Labels: []string{}, FirstActions: []string{}, Reason: "r"}
	if mut != nil {
		mut(p)
	}
	return p
}

func (e *env) apply(mode config.WriteMode, r apply.Request) apply.Result {
	e.t.Helper()
	res, err := e.app(mode).Apply(context.Background(), r)
	if err != nil {
		e.t.Fatal(err)
	}
	return res
}

func (e *env) status(id int64) string {
	p, err := e.st.GetProposal(context.Background(), id)
	if err != nil {
		e.t.Fatal(err)
	}
	return p.Status
}

func stepNames(r apply.Result) string {
	var s []string
	for _, st := range r.Steps {
		s = append(s, st.Step+":"+st.Status)
	}
	return strings.Join(s, ",")
}

func eq(t *testing.T, name string, got, want any) {
	t.Helper()
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("%s = %v, want %v", name, got, want)
	}
}

func TestTaskWithMoveNextRelatedNote(t *testing.T) {
	e := newEnv(t)
	e.td.labels = []todoist.Label{{Name: "errands"}}
	task := inbox("t1")
	task.Description = "old desc"
	p := e.add(task, prop("task", func(p *proposer.Proposal) {
		p.Title = new("Buy milk at store")
		p.Project, p.Section = new("3d printing"), new("ideas")
		p.Labels = []string{"errands"}
		p.Next = true
		p.Priority, p.Due = new("p2"), new("tomorrow")
		p.RelatedNote = new("10-Resources/Dev/My Note.md")
	}))
	res := e.apply(config.WriteLive, apply.Request{ProposalID: p.ID, Kind: apply.KindApply})
	eq(t, "status", res.Status, apply.StatusApplied)
	eq(t, "steps", stepNames(res), "move:ok,update:ok")
	eq(t, "outcome", res.Outcome, "filed")
	eq(t, "writes", e.td.writes, []string{
		"move t1 project= section=sPrint",
		`update t1 labels=[errands next] prio=true content=true desc="old desc\n\nobsidian://open?vault=My%20Vault&file=10-Resources%2FDev%2FMy%20Note" due=true clear=false`,
	})
	got := e.td.tasks["t1"]
	if !slices.Contains(got.Labels, "en") || !slices.Contains(got.Labels, "next") {
		t.Errorf("labels = %v", got.Labels)
	}
	eq(t, "db status", e.status(p.ID), "applied")
	steps, _ := e.st.ApplySteps(context.Background(), p.ID)
	if len(steps) != 2 || steps[0].TaskFingerprintAfter == "" || steps[1].TaskFingerprintAfter != todoist.Fingerprint(got) {
		t.Errorf("recorded steps = %+v", steps)
	}
}

func TestTaskNoMoveNoNext(t *testing.T) {
	e := newEnv(t)
	e.td.labels = []todoist.Label{{Name: "work"}}
	task := inbox("t1")
	task.ProjectID = "pSoft"
	p := e.add(task, prop("task", func(p *proposer.Proposal) { p.Project = new("Software"); p.Labels = []string{"work"} }))
	res := e.apply(config.WriteLive, apply.Request{ProposalID: p.ID, Kind: apply.KindApply})
	eq(t, "steps", stepNames(res), "update:ok")
	eq(t, "writes", e.td.writes, []string{`update t1 labels=[work] prio=false content=false desc="" due=false clear=false`})
}

func TestTaskMoveToProjectRoot(t *testing.T) {
	e := newEnv(t)
	p := e.add(inbox("t1"), prop("task", func(p *proposer.Proposal) { p.Project = new("Software") }))
	e.apply(config.WriteLive, apply.Request{ProposalID: p.ID, Kind: apply.KindApply})
	eq(t, "first write", e.td.writes[0], "move t1 project=pSoft section=")
}

func TestSomeday(t *testing.T) {
	for _, kind := range []apply.Kind{apply.KindSomeday, apply.KindApply} {
		e := newEnv(t)
		task := inbox("t1")
		task.Labels = []string{"home", "en"}
		task.Due = &todoist.Due{String: "friday", Date: "2026-12-04"}
		var pr *proposer.Proposal
		if kind == apply.KindApply {
			pr = prop("someday", nil)
		}
		p := e.add(task, pr)
		res := e.apply(config.WriteLive, apply.Request{ProposalID: p.ID, Kind: kind})
		eq(t, string(kind)+" status", res.Status, apply.StatusApplied)
		eq(t, "outcome", res.Outcome, "someday")
		eq(t, "writes", e.td.writes, []string{
			"move t1 project=pSome section=",
			`update t1 labels=[] prio=false content=false desc="" due=false clear=true`,
		})
		eq(t, "labels", e.td.tasks["t1"].Labels, []string{"en"})
	}
}

func TestSomedayAlreadyThereAndRecurring(t *testing.T) {
	e := newEnv(t)
	task := inbox("t1")
	task.ProjectID = "pSome"
	p := e.add(task, nil)
	res := e.apply(config.WriteLive, apply.Request{ProposalID: p.ID, Kind: apply.KindSomeday})
	eq(t, "steps (no move)", stepNames(res), "update:ok")

	rec := inbox("t2")
	rec.Due = &todoist.Due{String: "every monday", Date: "2026-12-07", IsRecurring: true}
	p2 := e.add(rec, nil)
	n := len(e.td.writes)
	res = e.apply(config.WriteLive, apply.Request{ProposalID: p2.ID, Kind: apply.KindSomeday})
	eq(t, "status", res.Status, apply.StatusRefused)
	eq(t, "problem", res.Problem, apply.ProblemRecurring)
	eq(t, "writes", len(e.td.writes), n)
	eq(t, "db", e.status(p2.ID), "failed")
}

func TestRecurringTaskDueRefused(t *testing.T) {
	e := newEnv(t)
	rec := inbox("t1")
	rec.Due = &todoist.Due{String: "every monday", Date: "2026-12-07", IsRecurring: true}
	p := e.add(rec, prop("task", func(p *proposer.Proposal) { p.Due = new("tomorrow") }))
	res := e.apply(config.WriteLive, apply.Request{ProposalID: p.ID, Kind: apply.KindApply})
	eq(t, "status", res.Status, apply.StatusRefused)
	eq(t, "problem", res.Problem, "recurring task: change the date in Todoist")
	eq(t, "writes", e.td.writes, []string(nil))
}

func TestNoteCreateWithCommentsThenDelete(t *testing.T) {
	e := newEnv(t)
	task := inbox("t1")
	task.Description = "task desc"
	e.td.comments["t1"] = []todoist.Comment{
		{Content: "first comment", PostedAt: time.Date(2026, 11, 20, 9, 0, 0, 0, time.UTC)},
		{Content: "removed", IsDeleted: true},
	}
	p := e.add(task, prop("note", func(p *proposer.Proposal) {
		p.Note = &proposer.NoteProposal{Path: "10-Resources/Dev/x.md", Mode: "create", Title: "X Title", Body: "LLM body"}
	}))
	res := e.apply(config.WriteLive, apply.Request{ProposalID: p.ID, Kind: apply.KindApply})
	eq(t, "status", res.Status, apply.StatusApplied)
	eq(t, "steps", stepNames(res), "write_note:ok,delete:ok")
	eq(t, "outcome", res.Outcome, "noted")
	body := e.v.notes["10-Resources/Dev/x.md"]
	for _, want := range []string{"# X Title", "**Created:** 2026-11-30", "**Source:** Todoist — raw capture", "**Project:** Inbox",
		"LLM body", "task desc", "- 2026-11-20T09:00:00Z: first comment", "raw capture"} {
		if !strings.Contains(body, want) {
			t.Errorf("note body lacks %q:\n%s", want, body)
		}
	}
	if strings.Contains(body, "removed") {
		t.Errorf("deleted comment leaked into note:\n%s", body)
	}
	eq(t, "writes", e.td.writes, []string{"delete t1"})
}

func TestNoteAppend(t *testing.T) {
	e := newEnv(t)
	e.v.notes["10-Resources/Dev/x.md"] = "old"
	e.td.comments["t1"] = []todoist.Comment{{Content: "c1", PostedAt: now}}
	p := e.add(inbox("t1"), prop("note", func(p *proposer.Proposal) {
		p.Note = &proposer.NoteProposal{Path: "10-Resources/Dev/x.md", Mode: "append", Title: "More", Body: "extra"}
	}))
	res := e.apply(config.WriteLive, apply.Request{ProposalID: p.ID, Kind: apply.KindApply})
	eq(t, "status", res.Status, apply.StatusApplied)
	c := e.v.calls[0]
	if c.Mode != "append" || c.Title != "More" || !strings.Contains(c.Body, "extra") || !strings.Contains(c.Body, ": c1") {
		t.Errorf("append request = %+v", c)
	}
}

func TestNoteBadPathRefused(t *testing.T) {
	e := newEnv(t)
	p := e.add(inbox("t1"), prop("note", func(p *proposer.Proposal) {
		p.Note = &proposer.NoteProposal{Path: "../etc/passwd.md", Mode: "create", Title: "x", Body: "b"}
	}))
	res := e.apply(config.WriteLive, apply.Request{ProposalID: p.ID, Kind: apply.KindApply})
	eq(t, "status", res.Status, apply.StatusRefused)
	eq(t, "writes", len(e.td.writes)+len(e.v.calls), 0)
}

func TestNoteWriteFailureKeepsTask(t *testing.T) {
	e := newEnv(t)
	e.v.errs = []error{errors.New("disk full")}
	p := e.add(inbox("t1"), prop("note", func(p *proposer.Proposal) {
		p.Note = &proposer.NoteProposal{Path: "10-Resources/Dev/x.md", Mode: "create", Title: "x", Body: "b"}
	}))
	res := e.apply(config.WriteLive, apply.Request{ProposalID: p.ID, Kind: apply.KindApply})
	eq(t, "status", res.Status, apply.StatusFailed)
	eq(t, "steps", stepNames(res), "write_note:failed")
	eq(t, "writes (no delete)", len(e.td.writes), 0)
	// Retry succeeds.
	res = e.apply(config.WriteLive, apply.Request{ProposalID: p.ID, Kind: apply.KindApply})
	eq(t, "retry status", res.Status, apply.StatusApplied)
	eq(t, "retry steps", stepNames(res), "write_note:ok,delete:ok")
}

func TestTrashAndDoNow(t *testing.T) {
	e := newEnv(t)
	p := e.add(inbox("t1"), nil)
	res := e.apply(config.WriteLive, apply.Request{ProposalID: p.ID, Kind: apply.KindTrash})
	eq(t, "trash", stepNames(res), "delete:ok")
	eq(t, "trash outcome", res.Outcome, "deleted")

	p2 := e.add(inbox("t2"), prop("do_now", nil))
	res = e.apply(config.WriteLive, apply.Request{ProposalID: p2.ID, Kind: apply.KindApply})
	eq(t, "do_now", stepNames(res), "close:ok")
	eq(t, "do_now outcome", res.Outcome, "done_now")
	eq(t, "writes", e.td.writes, []string{"delete t1", "close t2"})
}

func addBreakout(e *env, actions ...string) store.Proposal {
	e.t.Helper()
	return e.add(inbox("t1"), prop("project", func(p *proposer.Proposal) {
		p.Title = new("Legos on shelves")
		p.Project = new("Software")
		p.FirstActions = actions
	}))
}

func createdLabels(e *env) [][]string {
	var out [][]string
	for _, c := range e.td.created {
		out = append(out, c.Labels)
	}
	return out
}

func TestProjectFilesParentThenSubtasksInOrder(t *testing.T) {
	e := newEnv(t)
	p := addBreakout(e, "Buy shelves", "Install shelves", "Shelve the Legos")
	res := e.apply(config.WriteLive, apply.Request{ProposalID: p.ID, Kind: apply.KindApply})
	eq(t, "status", res.Status, apply.StatusApplied)
	eq(t, "steps", stepNames(res), "move:ok,update:ok,create:ok,create:ok,create:ok")
	eq(t, "outcome", res.Outcome, "filed")
	want := []todoist.CreateParams{
		{Content: "Buy shelves", ParentID: "t1", Labels: []string{"next"}},
		{Content: "Install shelves", ParentID: "t1"},
		{Content: "Shelve the Legos", ParentID: "t1"},
	}
	if !reflect.DeepEqual(e.td.created, want) {
		t.Errorf("created = %+v", e.td.created)
	}
	eq(t, "parent content", e.td.tasks["t1"].Content, "Legos on shelves")
	eq(t, "parent project", e.td.tasks["t1"].ProjectID, "pSoft")
}

func TestProjectFirstSubtaskSkipsNextWhenProjectHasOne(t *testing.T) {
	cases := map[string]struct {
		holderLabels []string
		firstLabels  []string
	}{
		"next holder":        {[]string{"next"}, nil},
		"waiting_for holder": {[]string{"next", "waiting_for"}, []string{"next"}},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			e.td.tasks["h1"] = todoist.Task{ID: "h1", Content: "holder", ProjectID: "pSoft", Labels: c.holderLabels}
			p := addBreakout(e, "Buy shelves", "Install shelves")
			res := e.apply(config.WriteLive, apply.Request{ProposalID: p.ID, Kind: apply.KindApply})
			eq(t, "status", res.Status, apply.StatusApplied)
			eq(t, "labels", createdLabels(e), [][]string{c.firstLabels, nil})
		})
	}
}

func TestProjectInSubtaskProjectNeverSetsNext(t *testing.T) {
	e := newEnv(t)
	e.subtask = []string{"Software"}
	p := addBreakout(e, "Buy shelves", "Install shelves")
	res := e.apply(config.WriteLive, apply.Request{ProposalID: p.ID, Kind: apply.KindApply})
	eq(t, "status", res.Status, apply.StatusApplied)
	eq(t, "labels", createdLabels(e), [][]string{nil, nil})
}

func TestProjectSubtaskFailureRetryCreatesOnlyMissing(t *testing.T) {
	e := newEnv(t)
	p := addBreakout(e, "Buy shelves", "Install shelves")
	calls := 0
	e.td.onCreate = func() {
		calls++
		if calls == 2 {
			e.td.failOn["create"] = errors.New("HTTP 503")
		}
	}
	res := e.apply(config.WriteLive, apply.Request{ProposalID: p.ID, Kind: apply.KindApply})
	eq(t, "status", res.Status, apply.StatusFailed)
	eq(t, "steps", stepNames(res), "move:ok,update:ok,create:ok,create:failed")
	eq(t, "created", len(e.td.created), 1)

	e.td.onCreate = nil
	res = e.apply(config.WriteLive, apply.Request{ProposalID: p.ID, Kind: apply.KindApply})
	eq(t, "retry status", res.Status, apply.StatusApplied)
	eq(t, "retry steps", stepNames(res), "update:ok,create:ok,create:ok")
	var contents []string
	for _, c := range e.td.created {
		contents = append(contents, c.Content)
	}
	eq(t, "created contents", contents, []string{"Buy shelves", "Install shelves"})
}

func TestProjectDryRunCreatesNothing(t *testing.T) {
	e := newEnv(t)
	p := addBreakout(e, "Buy shelves", "Install shelves")
	res := e.apply(config.WriteDryRun, apply.Request{ProposalID: p.ID, Kind: apply.KindApply})
	eq(t, "steps", stepNames(res), "move:dry_run,update:dry_run,create:dry_run,create:dry_run")
	eq(t, "created", len(e.td.created), 0)
	eq(t, "writes", len(e.td.writes), 0)
}

func TestKeepTodayAndReschedule(t *testing.T) {
	e := newEnv(t)
	task := inbox("t1")
	task.Due = &todoist.Due{String: "every monday", Date: "2026-11-23", IsRecurring: true}
	p := e.add(task, nil)
	res := e.apply(config.WriteLive, apply.Request{ProposalID: p.ID, Kind: apply.KindKeepToday})
	eq(t, "status", res.Status, apply.StatusApplied)
	eq(t, "outcome", res.Outcome, "kept")
	eq(t, "writes", e.td.writes, []string{"update_due t1 2026-11-30"}) // New York date, not the UTC date

	p2 := e.add(inbox("t2"), nil)
	res = e.apply(config.WriteLive, apply.Request{ProposalID: p2.ID, Kind: apply.KindReschedule, DueDate: "2026-12-24"})
	eq(t, "resched outcome", res.Outcome, "rescheduled")
	eq(t, "writes", e.td.writes[1], "update_due t2 2026-12-24")

	p3 := e.add(inbox("t3"), nil)
	res = e.apply(config.WriteLive, apply.Request{ProposalID: p3.ID, Kind: apply.KindReschedule, DueDate: "tomorrow"})
	eq(t, "bad date", res.Status, apply.StatusRefused)
}

func TestRescheduleRecurringTimeRefused(t *testing.T) {
	e := newEnv(t)
	task := inbox("t1")
	task.Due = &todoist.Due{String: "every monday", Date: "2026-11-23", IsRecurring: true}
	p := e.add(task, nil)
	e.td.failOn["update_due"] = todoist.ErrRecurringDateChange
	res := e.apply(config.WriteLive, apply.Request{ProposalID: p.ID, Kind: apply.KindReschedule, DueDate: "2026-12-01"})
	eq(t, "status", res.Status, apply.StatusRefused)
	eq(t, "problem", res.Problem, apply.ProblemRecurring)
}

func TestSetNext(t *testing.T) {
	e := newEnv(t)
	cover := store.Proposal{ReviewID: e.rev.ID, Kind: "next_coverage", TodoistProjectID: "pSoft", RawContent: "Project Software has no next"}
	cp, err := e.st.InsertProposal(context.Background(), cover)
	if err != nil {
		t.Fatal(err)
	}
	a := todoist.Task{ID: "a", Content: "A", ProjectID: "pSoft", Labels: []string{"work", "en"}}
	w := todoist.Task{ID: "w", Content: "W", ProjectID: "pSoft", Labels: []string{"waiting_for"}}
	e.td.tasks["a"], e.td.tasks["w"] = a, w

	res := e.apply(config.WriteLive, apply.Request{ProposalID: cp.ID, Kind: apply.KindSetNext, NextTaskID: "w"})
	eq(t, "waiting_for status", res.Status, apply.StatusRefused)
	eq(t, "writes", len(e.td.writes), 0)

	res = e.apply(config.WriteLive, apply.Request{ProposalID: cp.ID, Kind: apply.KindSetNext, NextTaskID: "a"})
	eq(t, "status", res.Status, apply.StatusApplied)
	eq(t, "outcome", res.Outcome, "next_set")
	eq(t, "labels", e.td.tasks["a"].Labels, []string{"en", "next", "work"})

	// A task of another project is refused.
	e.td.tasks["z"] = todoist.Task{ID: "z", ProjectID: "pPrint"}
	cp2, _ := e.st.InsertProposal(context.Background(), cover)
	res = e.apply(config.WriteLive, apply.Request{ProposalID: cp2.ID, Kind: apply.KindSetNext, NextTaskID: "z"})
	eq(t, "other project", res.Status, apply.StatusRefused)

	// A chosen task that is gone is refused, not marked gone.
	res = e.apply(config.WriteLive, apply.Request{ProposalID: cp2.ID, Kind: apply.KindSetNext, NextTaskID: "nope"})
	eq(t, "gone pick", res.Status, apply.StatusRefused)
	eq(t, "row", e.status(cp2.ID), "failed")
}

func TestSetNextAppliesWhenChosenTaskChangedSinceMenu(t *testing.T) {
	e := newEnv(t)
	cp, _ := e.st.InsertProposal(context.Background(), store.Proposal{ReviewID: e.rev.ID, Kind: "next_coverage", TodoistProjectID: "pSoft", RawContent: "x", Fingerprint: "menu-time"})
	e.td.tasks["a"] = todoist.Task{ID: "a", Content: "edited since the menu", ProjectID: "pSoft", Labels: []string{"work"}}
	res := e.apply(config.WriteLive, apply.Request{ProposalID: cp.ID, Kind: apply.KindSetNext, NextTaskID: "a"})
	eq(t, "status", res.Status, apply.StatusApplied)
	eq(t, "labels", e.td.tasks["a"].Labels, []string{"next", "work"})
}

func TestSetNextAppliesWhenChosenTaskChangedAfterEarlierStep(t *testing.T) {
	e := newEnv(t)
	cp, _ := e.st.InsertProposal(context.Background(), store.Proposal{ReviewID: e.rev.ID, Kind: "next_coverage", TodoistProjectID: "pSoft", RawContent: "x"})
	chosen := todoist.Task{ID: "a", Content: "A", ProjectID: "pSoft", Labels: []string{"work"}}
	e.td.tasks["a"] = chosen
	// An earlier attempt of this proposal left a fingerprint of the chosen task; then the task changed in Todoist.
	if _, err := e.st.RecordApplyStep(context.Background(), store.ApplyStep{
		ProposalID: cp.ID, Step: apply.StepMove, Status: store.StepOK, TaskFingerprintAfter: todoist.Fingerprint(chosen),
	}); err != nil {
		t.Fatal(err)
	}
	chosen.Content = "A, edited"
	e.td.tasks["a"] = chosen
	res := e.apply(config.WriteLive, apply.Request{ProposalID: cp.ID, Kind: apply.KindSetNext, NextTaskID: "a"})
	eq(t, "status", res.Status, apply.StatusApplied)
	eq(t, "labels", e.td.tasks["a"].Labels, []string{"next", "work"})
}

func TestTaskUnknownLabelRefused(t *testing.T) {
	e := newEnv(t)
	e.td.labels = []todoist.Label{{Name: "calls"}}
	p := e.add(inbox("t1"), prop("task", func(p *proposer.Proposal) { p.Labels = []string{"bogus"} }))
	res := e.apply(config.WriteLive, apply.Request{ProposalID: p.ID, Kind: apply.KindApply})
	eq(t, "status", res.Status, apply.StatusRefused)
	eq(t, "problem", res.Problem, "unknown label bogus")
	eq(t, "writes", len(e.td.writes), 0)

	p2 := e.add(inbox("t2"), prop("task", func(p *proposer.Proposal) { p.Labels = []string{"calls"} }))
	eq(t, "known label", e.apply(config.WriteLive, apply.Request{ProposalID: p2.ID, Kind: apply.KindApply}).Status, apply.StatusApplied)
}

func TestSetNextRefusedWhenProjectHasNext(t *testing.T) {
	e := newEnv(t)
	cp, _ := e.st.InsertProposal(context.Background(), store.Proposal{ReviewID: e.rev.ID, Kind: "next_coverage", TodoistProjectID: "pSoft", RawContent: "x"})
	e.td.tasks["a"] = todoist.Task{ID: "a", ProjectID: "pSoft"}
	e.td.tasks["h"] = todoist.Task{ID: "h", Content: "holder", ProjectID: "pSoft", Labels: []string{"next"}}
	res := e.apply(config.WriteLive, apply.Request{ProposalID: cp.ID, Kind: apply.KindSetNext, NextTaskID: "a"})
	eq(t, "status", res.Status, apply.StatusRefused)
	if !strings.Contains(res.Problem, "already has next: holder") {
		t.Errorf("problem = %q", res.Problem)
	}
}

func TestGuard(t *testing.T) {
	t.Run("equal applies", func(t *testing.T) {
		e := newEnv(t)
		p := e.add(inbox("t1"), nil)
		eq(t, "status", e.apply(config.WriteLive, apply.Request{ProposalID: p.ID, Kind: apply.KindTrash}).Status, apply.StatusApplied)
	})
	t.Run("changed is stale with zero writes", func(t *testing.T) {
		e := newEnv(t)
		p := e.add(inbox("t1"), nil)
		ch := e.td.tasks["t1"]
		ch.Content = "buy oat milk"
		e.td.tasks["t1"] = ch
		res := e.apply(config.WriteLive, apply.Request{ProposalID: p.ID, Kind: apply.KindTrash})
		eq(t, "status", res.Status, apply.StatusStale)
		if res.Task == nil || res.Task.Content != "buy oat milk" {
			t.Errorf("Task = %+v", res.Task)
		}
		eq(t, "writes", len(e.td.writes), 0)
		eq(t, "row after stale", e.status(p.ID), "failed")
		// The row is in a state MarkStale accepts.
		np, err := e.st.MarkStale(context.Background(), p.ID, todoist.Fingerprint(*res.Task), res.Task.Content, nil, nil, "changed")
		if err != nil || np.Status != "proposed" || e.status(p.ID) != "stale" {
			t.Errorf("MarkStale: %+v %v", np, err)
		}
	})
	t.Run("404 and checked are gone", func(t *testing.T) {
		e := newEnv(t)
		p := e.add(inbox("t1"), nil)
		delete(e.td.tasks, "t1")
		res := e.apply(config.WriteLive, apply.Request{ProposalID: p.ID, Kind: apply.KindTrash})
		eq(t, "404", res.Status, apply.StatusGone)
		eq(t, "db", e.status(p.ID), "gone")

		c := inbox("t2")
		c.Checked = true
		p2 := e.add(c, nil)
		eq(t, "checked", e.apply(config.WriteLive, apply.Request{ProposalID: p2.ID, Kind: apply.KindTrash}).Status, apply.StatusGone)
		eq(t, "writes", len(e.td.writes), 0)
	})
	t.Run("fetch error fails with no writes", func(t *testing.T) {
		e := newEnv(t)
		p := e.add(inbox("t1"), nil)
		e.td.getErr = errors.New("HTTP 503")
		res := e.apply(config.WriteLive, apply.Request{ProposalID: p.ID, Kind: apply.KindTrash})
		eq(t, "status", res.Status, apply.StatusFailed)
		eq(t, "steps", stepNames(res), "fetch:failed")
		eq(t, "error", res.Steps[0].Error, "HTTP 503")
		eq(t, "writes", len(e.td.writes), 0)
		eq(t, "db", e.status(p.ID), "failed")
		// Retry works once Todoist is back.
		e.td.getErr = nil
		eq(t, "retry", e.apply(config.WriteLive, apply.Request{ProposalID: p.ID, Kind: apply.KindTrash}).Status, apply.StatusApplied)
	})
}

func TestDuplicateClaim(t *testing.T) {
	e := newEnv(t)
	p := e.add(inbox("t1"), nil)
	eq(t, "first", e.apply(config.WriteLive, apply.Request{ProposalID: p.ID, Kind: apply.KindTrash}).Status, apply.StatusApplied)
	eq(t, "second", e.apply(config.WriteLive, apply.Request{ProposalID: p.ID, Kind: apply.KindTrash}).Status, apply.StatusDuplicate)
	eq(t, "writes", e.td.writes, []string{"delete t1"})
}

func TestRuleRecheckRefuses(t *testing.T) {
	e := newEnv(t)
	task := inbox("t1")
	p := e.add(task, prop("task", func(p *proposer.Proposal) { p.Project = new("Software"); p.Next = true }))
	// Another task took next after the proposal was made.
	e.td.tasks["h"] = todoist.Task{ID: "h", Content: "holder", ProjectID: "pSoft", Labels: []string{"next"}}
	res := e.apply(config.WriteLive, apply.Request{ProposalID: p.ID, Kind: apply.KindApply})
	eq(t, "status", res.Status, apply.StatusRefused)
	if !strings.Contains(res.Problem, "project Software already has next: holder") {
		t.Errorf("problem = %q", res.Problem)
	}
	eq(t, "writes", len(e.td.writes), 0)
	eq(t, "db", e.status(p.ID), "failed")

	// A holder that is waiting_for does not block.
	e.td.tasks["h"] = todoist.Task{ID: "h", Content: "holder", ProjectID: "pSoft", Labels: []string{"next", "waiting_for"}}
	res = e.apply(config.WriteLive, apply.Request{ProposalID: p.ID, Kind: apply.KindApply})
	eq(t, "status after holder waits", res.Status, apply.StatusApplied)
}

func TestPartialFailureThenRetry(t *testing.T) {
	e := newEnv(t)
	e.td.labels = []todoist.Label{{Name: "work"}}
	p := e.add(inbox("t1"), prop("task", func(p *proposer.Proposal) { p.Project = new("Software"); p.Labels = []string{"work"}; p.Next = true }))
	e.td.failOn["update"] = errors.New("HTTP 503")
	res := e.apply(config.WriteLive, apply.Request{ProposalID: p.ID, Kind: apply.KindApply})
	eq(t, "status", res.Status, apply.StatusFailed)
	eq(t, "steps", stepNames(res), "move:ok,update:failed")
	eq(t, "db", e.status(p.ID), "failed")
	fp, _ := e.st.LastFingerprint(context.Background(), p.ID)
	eq(t, "guard fingerprint is post-move", fp, todoist.Fingerprint(e.td.tasks["t1"]))

	// Retry: the move is not repeated, the guard passes against the post-move state.
	res = e.apply(config.WriteLive, apply.Request{ProposalID: p.ID, Kind: apply.KindApply})
	eq(t, "retry status", res.Status, apply.StatusApplied)
	eq(t, "retry steps (move no longer planned: task already there)", stepNames(res), "update:ok")
	n := 0
	for _, w := range e.td.writes {
		if strings.HasPrefix(w, "move") {
			n++
		}
	}
	eq(t, "moves", n, 1)
	eq(t, "labels", e.td.tasks["t1"].Labels, []string{"en", "next", "work"})
}

func TestRetryStaleWhenChangedAfterPartial(t *testing.T) {
	e := newEnv(t)
	p := e.add(inbox("t1"), prop("task", func(p *proposer.Proposal) { p.Project = new("Software") }))
	e.td.failOn["update"] = errors.New("HTTP 503")
	e.apply(config.WriteLive, apply.Request{ProposalID: p.ID, Kind: apply.KindApply})
	ch := e.td.tasks["t1"]
	ch.Content = "edited by hand"
	e.td.tasks["t1"] = ch
	n := len(e.td.writes)
	res := e.apply(config.WriteLive, apply.Request{ProposalID: p.ID, Kind: apply.KindApply})
	eq(t, "status", res.Status, apply.StatusStale)
	eq(t, "writes", len(e.td.writes), n)
}

func TestDryRunWritesNothing(t *testing.T) {
	cases := map[string]struct {
		task  func() todoist.Task
		prop  *proposer.Proposal
		req   apply.Request
		steps string
	}{
		"task": {func() todoist.Task { return inbox("t1") },
			prop("task", func(p *proposer.Proposal) {
				p.Project = new("Software")
				p.Next = true
				p.RelatedNote = new("10-Resources/a.md")
			}),
			apply.Request{Kind: apply.KindApply}, "move:dry_run,update:dry_run"},
		"someday": {func() todoist.Task { return inbox("t1") }, nil, apply.Request{Kind: apply.KindSomeday}, "move:dry_run,update:dry_run"},
		"note": {func() todoist.Task { return inbox("t1") },
			prop("note", func(p *proposer.Proposal) {
				p.Note = &proposer.NoteProposal{Path: "10-Resources/a.md", Mode: "create", Title: "t", Body: "b"}
			}), apply.Request{Kind: apply.KindApply}, "write_note:dry_run,delete:dry_run"},
		"trash":    {func() todoist.Task { return inbox("t1") }, nil, apply.Request{Kind: apply.KindTrash}, "delete:dry_run"},
		"do_now":   {func() todoist.Task { return inbox("t1") }, prop("do_now", nil), apply.Request{Kind: apply.KindApply}, "close:dry_run"},
		"complete": {func() todoist.Task { return inbox("t1") }, nil, apply.Request{Kind: apply.KindComplete}, "close:dry_run"},
		"keep":     {func() todoist.Task { return inbox("t1") }, nil, apply.Request{Kind: apply.KindKeepToday}, "update_due:dry_run"},
		"resched":  {func() todoist.Task { return inbox("t1") }, nil, apply.Request{Kind: apply.KindReschedule, DueDate: "2026-12-24"}, "update_due:dry_run"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			p := e.add(c.task(), c.prop)
			c.req.ProposalID = p.ID
			res := e.apply(config.WriteDryRun, c.req)
			eq(t, "status", res.Status, apply.StatusApplied)
			if !res.DryRun || res.Outcome == "" {
				t.Errorf("DryRun=%v Outcome=%q", res.DryRun, res.Outcome)
			}
			eq(t, "steps", stepNames(res), c.steps)
			eq(t, "todoist writes", len(e.td.writes), 0)
			eq(t, "vault writes", len(e.v.calls), 0)
			rows, _ := e.st.ApplySteps(context.Background(), p.ID)
			if len(rows) != len(res.Steps) {
				t.Fatalf("rows = %d, steps = %d", len(rows), len(res.Steps))
			}
			for _, r := range rows {
				eq(t, "row status", r.Status, "dry_run")
			}
			eq(t, "db", e.status(p.ID), "applied")
		})
	}
}

func TestDryRunSetNext(t *testing.T) {
	e := newEnv(t)
	cp, _ := e.st.InsertProposal(context.Background(), store.Proposal{ReviewID: e.rev.ID, Kind: "next_coverage", TodoistProjectID: "pSoft", RawContent: "x"})
	e.td.tasks["a"] = todoist.Task{ID: "a", ProjectID: "pSoft"}
	res := e.apply(config.WriteDryRun, apply.Request{ProposalID: cp.ID, Kind: apply.KindSetNext, NextTaskID: "a"})
	eq(t, "status", res.Status, apply.StatusApplied)
	eq(t, "steps", stepNames(res), "update:dry_run")
	eq(t, "writes", len(e.td.writes), 0)
}

func TestDryRunStillGuards(t *testing.T) {
	e := newEnv(t)
	p := e.add(inbox("t1"), nil)
	ch := e.td.tasks["t1"]
	ch.Content = "changed"
	e.td.tasks["t1"] = ch
	eq(t, "status", e.apply(config.WriteDryRun, apply.Request{ProposalID: p.ID, Kind: apply.KindTrash}).Status, apply.StatusStale)
}

func TestRetryWithDifferentKindDoesNotSkipSteps(t *testing.T) {
	e := newEnv(t)
	p := e.add(inbox("t1"), prop("task", func(p *proposer.Proposal) { p.Project = new("Software") }))
	e.td.failOn["update"] = errors.New("HTTP 503")
	res := e.apply(config.WriteLive, apply.Request{ProposalID: p.ID, Kind: apply.KindApply})
	eq(t, "first", stepNames(res), "move:ok,update:failed")
	e.td.failOn["move"] = errors.New("HTTP 503")
	res = e.apply(config.WriteLive, apply.Request{ProposalID: p.ID, Kind: apply.KindSomeday})
	eq(t, "someday", stepNames(res), "move:failed")
	res = e.apply(config.WriteLive, apply.Request{ProposalID: p.ID, Kind: apply.KindSomeday})
	eq(t, "retry status", res.Status, apply.StatusApplied)
	eq(t, "retry steps", stepNames(res), "move:ok,update:ok")
	eq(t, "project", e.td.tasks["t1"].ProjectID, "pSome")
}

func TestNoteAppendNotRepeatedOnRetry(t *testing.T) {
	e := newEnv(t)
	e.v.notes["10-Resources/Dev/x.md"] = "old"
	p := e.add(inbox("t1"), prop("note", func(p *proposer.Proposal) {
		p.Note = &proposer.NoteProposal{Path: "10-Resources/Dev/x.md", Mode: "append", Title: "More", Body: "extra"}
	}))
	e.td.failOn["delete"] = errors.New("HTTP 503")
	res := e.apply(config.WriteLive, apply.Request{ProposalID: p.ID, Kind: apply.KindApply})
	eq(t, "first", stepNames(res), "write_note:ok,delete:failed")
	res = e.apply(config.WriteLive, apply.Request{ProposalID: p.ID, Kind: apply.KindApply})
	eq(t, "retry", stepNames(res), "write_note:ok,delete:ok")
	eq(t, "WriteNote calls", len(e.v.calls), 1)
}

func TestCancelledContextStillPersists(t *testing.T) {
	t.Run("mid-plan", func(t *testing.T) {
		e := newEnv(t)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		e.td.onProjects = func() error { cancel(); return ctx.Err() }
		p := e.add(inbox("t1"), nil)
		res, err := e.app(config.WriteLive).Apply(ctx, apply.Request{ProposalID: p.ID, Kind: apply.KindSomeday})
		if err != nil {
			t.Fatal(err)
		}
		eq(t, "status", res.Status, apply.StatusFailed)
		eq(t, "db", e.status(p.ID), "failed")
		rows, _ := e.st.ApplySteps(context.Background(), p.ID)
		if len(rows) != 1 || rows[0].Step != "plan" || rows[0].Status != "failed" {
			t.Errorf("rows = %+v", rows)
		}
	})
	t.Run("infrastructure error leaves no applying row", func(t *testing.T) {
		e := newEnv(t)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		e.td.onGet = cancel // the next store read fails
		p := e.add(inbox("t1"), nil)
		if _, err := e.app(config.WriteLive).Apply(ctx, apply.Request{ProposalID: p.ID, Kind: apply.KindTrash}); err == nil {
			t.Fatal("want an infrastructure error")
		}
		eq(t, "db", e.status(p.ID), "failed")
	})
}

func TestSetNextNeedsCoverageItem(t *testing.T) {
	e := newEnv(t)
	e.td.tasks["a"] = todoist.Task{ID: "a", ProjectID: "pSoft"}
	p := e.add(inbox("t1"), nil) // an inbox item, no project
	res := e.apply(config.WriteLive, apply.Request{ProposalID: p.ID, Kind: apply.KindSetNext, NextTaskID: "a"})
	eq(t, "status", res.Status, apply.StatusRefused)
	eq(t, "writes", len(e.td.writes), 0)
}

func TestRelatedNoteURIEscapesAmpersand(t *testing.T) {
	e := newEnv(t)
	p := e.add(inbox("t1"), prop("task", func(p *proposer.Proposal) { p.RelatedNote = new("10-Resources/R&D notes.md") }))
	e.apply(config.WriteLive, apply.Request{ProposalID: p.ID, Kind: apply.KindApply})
	want := "obsidian://open?vault=My%20Vault&file=10-Resources%2FR%26D%20notes"
	if got := e.td.tasks["t1"].Description; got != want {
		t.Errorf("description = %q, want %q", got, want)
	}
}

func TestNoteRendersAttachments(t *testing.T) {
	e := newEnv(t)
	e.td.comments["t1"] = []todoist.Comment{{Content: "see file", PostedAt: now,
		FileAttachment: &todoist.FileAttachment{FileName: "a.pdf", FileURL: "https://files.example/a.pdf", FileType: "application/pdf"}}}
	p := e.add(inbox("t1"), prop("note", func(p *proposer.Proposal) {
		p.Note = &proposer.NoteProposal{Path: "10-Resources/x.md", Mode: "create", Title: "x", Body: "b"}
	}))
	e.apply(config.WriteLive, apply.Request{ProposalID: p.ID, Kind: apply.KindApply})
	if body := e.v.notes["10-Resources/x.md"]; !strings.Contains(body, "see file [a.pdf](https://files.example/a.pdf)") {
		t.Errorf("body = %s", body)
	}
}

func TestTaskWithNoteCreateOrderAndLinks(t *testing.T) {
	e := newEnv(t)
	task := inbox("t1")
	task.Description = "old desc"
	e.td.comments["t1"] = []todoist.Comment{{Content: "c1", PostedAt: now}}
	p := e.add(task, prop("task", func(p *proposer.Proposal) {
		p.Project, p.Priority = new("Software"), new("p3")
		p.RelatedNote = new("10-Resources/Dev/Other.md")
		p.Note = &proposer.NoteProposal{Path: "Swole/Bench & Squat.md", Mode: "create", Title: "Lifts", Body: "5x5 at 80kg"}
	}))
	res := e.apply(config.WriteLive, apply.Request{ProposalID: p.ID, Kind: apply.KindApply})
	eq(t, "status", res.Status, apply.StatusApplied)
	eq(t, "steps", stepNames(res), "write_note:ok,move:ok,update:ok")
	eq(t, "outcome", res.Outcome, "filed")
	eq(t, "writes", e.td.writes, []string{
		"move t1 project=pSoft section=",
		`update t1 labels=[] prio=true content=false desc="old desc\n\nobsidian://open?vault=My%20Vault&file=10-Resources%2FDev%2FOther\n\nobsidian://open?vault=My%20Vault&file=Swole%2FBench%20%26%20Squat" due=false clear=false`,
	})
	if len(e.v.calls) != 1 || e.v.calls[0].Path != "Swole/Bench & Squat.md" || e.v.calls[0].Mode != "create" {
		t.Fatalf("vault calls = %+v", e.v.calls)
	}
	body := e.v.notes["Swole/Bench & Squat.md"]
	for _, want := range []string{"# Lifts", "5x5 at 80kg", "old desc", ": c1", "raw capture"} {
		if !strings.Contains(body, want) {
			t.Errorf("note lacks %q:\n%s", want, body)
		}
	}
	// The task stays in Todoist.
	if _, ok := e.td.tasks["t1"]; !ok {
		t.Error("task was deleted")
	}
}

func TestTaskWithNoteAppendOnly(t *testing.T) {
	e := newEnv(t)
	e.v.notes["Daily Notes/11-30-2026.md"] = "old"
	p := e.add(inbox("t1"), prop("task", func(p *proposer.Proposal) {
		p.Project, p.Priority = new("Software"), new("p3")
		p.Note = &proposer.NoteProposal{Path: "Daily Notes/11-30-2026.md", Mode: "append", Title: "Idea", Body: "text"}
	}))
	res := e.apply(config.WriteLive, apply.Request{ProposalID: p.ID, Kind: apply.KindApply})
	eq(t, "steps", stepNames(res), "write_note:ok,move:ok,update:ok")
	if c := e.v.calls[0]; c.Mode != "append" || c.Title != "Idea" {
		t.Errorf("request = %+v", c)
	}
	if d := e.td.tasks["t1"].Description; d != "obsidian://open?vault=My%20Vault&file=Daily%20Notes%2F11-30-2026" {
		t.Errorf("description = %q", d)
	}
}

func TestTaskNoteFailureStopsBeforeTodoistWrites(t *testing.T) {
	e := newEnv(t)
	e.v.errs = []error{errors.New("disk full")}
	p := e.add(inbox("t1"), prop("task", func(p *proposer.Proposal) {
		p.Project, p.Priority = new("Software"), new("p3")
		p.Note = &proposer.NoteProposal{Path: "10-Resources/Dev/x.md", Mode: "create", Title: "x", Body: "b"}
	}))
	res := e.apply(config.WriteLive, apply.Request{ProposalID: p.ID, Kind: apply.KindApply})
	eq(t, "status", res.Status, apply.StatusFailed)
	eq(t, "steps", stepNames(res), "write_note:failed")
	eq(t, "todoist writes", len(e.td.writes), 0)
	eq(t, "db status", e.status(p.ID), "failed")
	// Retry writes the note and files the task.
	res = e.apply(config.WriteLive, apply.Request{ProposalID: p.ID, Kind: apply.KindApply})
	eq(t, "retry steps", stepNames(res), "write_note:ok,move:ok,update:ok")
}

func TestTaskNoteNotRepeatedWhenTodoistFails(t *testing.T) {
	e := newEnv(t)
	p := e.add(inbox("t1"), prop("task", func(p *proposer.Proposal) {
		p.Project, p.Priority = new("Software"), new("p3")
		p.Note = &proposer.NoteProposal{Path: "10-Resources/Dev/x.md", Mode: "create", Title: "x", Body: "b"}
	}))
	e.td.failOn["move"] = errors.New("HTTP 503")
	res := e.apply(config.WriteLive, apply.Request{ProposalID: p.ID, Kind: apply.KindApply})
	eq(t, "first", stepNames(res), "write_note:ok,move:failed")
	res = e.apply(config.WriteLive, apply.Request{ProposalID: p.ID, Kind: apply.KindApply})
	eq(t, "retry", stepNames(res), "write_note:ok,move:ok,update:ok")
	eq(t, "WriteNote calls", len(e.v.calls), 1)
}

func TestTaskNoteRefusals(t *testing.T) {
	for name, n := range map[string]*proposer.NoteProposal{
		"outside roots":   {Path: "00-System/x.md", Mode: "create", Title: "x", Body: "b"},
		"bad mode":        {Path: "Swole/x.md", Mode: "replace", Title: "x", Body: "b"},
		"same as related": {Path: "10-Resources/Dev/Other.md", Mode: "append", Title: "x", Body: "b"},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			p := e.add(inbox("t1"), prop("task", func(p *proposer.Proposal) {
				p.Project, p.Priority = new("Software"), new("p3")
				p.RelatedNote = new("10-Resources/Dev/Other.md")
				p.Note = n
			}))
			res := e.apply(config.WriteLive, apply.Request{ProposalID: p.ID, Kind: apply.KindApply})
			eq(t, "status", res.Status, apply.StatusRefused)
			eq(t, "writes", len(e.td.writes)+len(e.v.calls), 0)
		})
	}
}

func TestTaskNoteDryRun(t *testing.T) {
	e := newEnv(t)
	p := e.add(inbox("t1"), prop("task", func(p *proposer.Proposal) {
		p.Project, p.Priority = new("Software"), new("p3")
		p.Note = &proposer.NoteProposal{Path: "Swole/x.md", Mode: "create", Title: "x", Body: "b"}
	}))
	res := e.apply(config.WriteDryRun, apply.Request{ProposalID: p.ID, Kind: apply.KindApply})
	eq(t, "steps", stepNames(res), "write_note:dry_run,move:dry_run,update:dry_run")
	eq(t, "writes", len(e.td.writes)+len(e.v.calls), 0)
}

// noTodoist panics on every call: a capture must never reach Todoist.
type noTodoist struct{ todoist.API }

func (e *env) addCapture(prop *proposer.Proposal) store.Proposal {
	e.t.Helper()
	p := store.Proposal{Kind: store.ProposalCapture, RawContent: "bench 5x5 at 80kg", DiscordMessageID: "m1"}
	if prop != nil {
		b, err := json.Marshal(prop)
		if err != nil {
			e.t.Fatal(err)
		}
		p.Proposal = b
	}
	got, err := e.st.InsertProposal(context.Background(), p)
	if err != nil {
		e.t.Fatal(err)
	}
	return got
}

func (e *env) applyCapture(mode config.WriteMode, r apply.Request) apply.Result {
	e.t.Helper()
	ny, _ := time.LoadLocation("America/New_York")
	res, err := apply.New(apply.Deps{Store: e.st, Todoist: noTodoist{}, Vault: e.v, Mode: mode, ObsidianVaultName: "My Vault",
		Now: func() time.Time { return now }, Location: ny}).Apply(context.Background(), r)
	if err != nil {
		e.t.Fatal(err)
	}
	return res
}

func captureNote(path, mode string) *proposer.Proposal {
	return prop("note", func(p *proposer.Proposal) {
		p.Note = &proposer.NoteProposal{Path: path, Mode: mode, Title: "Lifts", Body: "Bench 5x5 at 80 kg."}
	})
}

func TestCaptureCreate(t *testing.T) {
	e := newEnv(t)
	p := e.addCapture(captureNote("Swole/bench.md", "create"))
	res := e.applyCapture(config.WriteLive, apply.Request{ProposalID: p.ID, Kind: apply.KindApply})
	eq(t, "status", res.Status, apply.StatusApplied)
	eq(t, "steps", stepNames(res), "write_note:ok")
	eq(t, "outcome", res.Outcome, "noted")
	body := e.v.notes["Swole/bench.md"]
	for _, want := range []string{"# Lifts", "Bench 5x5 at 80 kg.", "**Created:** 2026-11-30", "**Source:** Discord — bench 5x5 at 80kg", "**Original capture:** bench 5x5 at 80kg"} {
		if !strings.Contains(body, want) {
			t.Errorf("note lacks %q:\n%s", want, body)
		}
	}
	got, _ := e.st.GetProposal(context.Background(), p.ID)
	eq(t, "db", got.Status+"/"+got.Outcome, "applied/noted")
	if steps, _ := e.st.ApplySteps(context.Background(), p.ID); len(steps) != 1 || steps[0].TaskFingerprintAfter != "" || steps[0].Detail != "create Swole/bench.md" {
		t.Errorf("steps = %+v", steps)
	}
}

func TestCaptureAppendKeepsRawOnlyWhenItAdds(t *testing.T) {
	e := newEnv(t)
	e.v.notes["Daily Notes/11-30-2026.md"] = "old"
	p := e.addCapture(prop("note", func(p *proposer.Proposal) {
		p.Note = &proposer.NoteProposal{Path: "Daily Notes/11-30-2026.md", Mode: "append", Title: "", Body: "bench 5x5 at 80kg"}
	}))
	res := e.applyCapture(config.WriteLive, apply.Request{ProposalID: p.ID, Kind: apply.KindApply})
	eq(t, "status", res.Status, apply.StatusApplied)
	if c := e.v.calls[0]; c.Mode != "append" || c.Body != "bench 5x5 at 80kg\n" {
		t.Errorf("request = %+v", c)
	}
}

func TestCaptureWriteFailureRetries(t *testing.T) {
	e := newEnv(t)
	e.v.errs = []error{errors.New("disk full")}
	p := e.addCapture(captureNote("Swole/bench.md", "create"))
	res := e.applyCapture(config.WriteLive, apply.Request{ProposalID: p.ID, Kind: apply.KindApply})
	eq(t, "status", res.Status, apply.StatusFailed)
	eq(t, "db", e.status(p.ID), "failed")
	res = e.applyCapture(config.WriteLive, apply.Request{ProposalID: p.ID, Kind: apply.KindApply})
	eq(t, "retry", res.Status, apply.StatusApplied)
	eq(t, "calls", len(e.v.calls), 2)
}

func TestCaptureAppendNotRepeatedOnRetry(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	e.v.notes["Swole/bench.md"] = "old"
	p := e.addCapture(captureNote("Swole/bench.md", "append"))
	// The state after a crash between the vault write and the finish: step ok recorded, row failed.
	if _, ok, err := e.st.ClaimForApply(ctx, p.ID); err != nil || !ok {
		t.Fatal(ok, err)
	}
	if _, err := e.st.RecordApplyStep(ctx, store.ApplyStep{ProposalID: p.ID, Step: "write_note", Status: "ok", Detail: "append Swole/bench.md"}); err != nil {
		t.Fatal(err)
	}
	if err := e.st.FinishApply(ctx, p.ID, "failed", ""); err != nil {
		t.Fatal(err)
	}
	res := e.applyCapture(config.WriteLive, apply.Request{ProposalID: p.ID, Kind: apply.KindApply})
	eq(t, "retry", stepNames(res), "write_note:ok")
	eq(t, "status", res.Status, apply.StatusApplied)
	eq(t, "WriteNote calls", len(e.v.calls), 0)
}

func TestCaptureDryRunWritesNothing(t *testing.T) {
	e := newEnv(t)
	p := e.addCapture(captureNote("Swole/bench.md", "create"))
	res := e.applyCapture(config.WriteDryRun, apply.Request{ProposalID: p.ID, Kind: apply.KindApply})
	eq(t, "status", res.Status, apply.StatusApplied)
	eq(t, "steps", stepNames(res), "write_note:dry_run")
	if !res.DryRun || len(e.v.calls) != 0 || len(e.v.notes) != 0 {
		t.Errorf("dry run wrote: %+v %v", e.v.calls, e.v.notes)
	}
}

func TestCaptureDiscard(t *testing.T) {
	for _, mode := range []config.WriteMode{config.WriteLive, config.WriteDryRun} {
		e := newEnv(t)
		p := e.addCapture(captureNote("Swole/bench.md", "create"))
		res := e.applyCapture(mode, apply.Request{ProposalID: p.ID, Kind: apply.KindTrash})
		eq(t, "status", res.Status, apply.StatusApplied)
		eq(t, "outcome", res.Outcome, "discarded")
		eq(t, "steps", len(res.Steps), 0)
		got, _ := e.st.GetProposal(context.Background(), p.ID)
		eq(t, "db", got.Status+"/"+got.Outcome, "applied/discarded")
		eq(t, "vault calls", len(e.v.calls), 0)
	}
}

func TestCaptureRefusals(t *testing.T) {
	e := newEnv(t)
	unsure := e.addCapture(prop("unsure", func(p *proposer.Proposal) { p.Question = new("where?") }))
	res := e.applyCapture(config.WriteLive, apply.Request{ProposalID: unsure.ID, Kind: apply.KindApply})
	eq(t, "unsure", res.Status, apply.StatusRefused)
	noProp := e.addCapture(nil)
	res = e.applyCapture(config.WriteLive, apply.Request{ProposalID: noProp.ID, Kind: apply.KindApply})
	eq(t, "no proposal", res.Status, apply.StatusRefused)
	bad := e.addCapture(captureNote("00-System/x.md", "create"))
	res = e.applyCapture(config.WriteLive, apply.Request{ProposalID: bad.ID, Kind: apply.KindApply})
	eq(t, "bad root", res.Status, apply.StatusRefused)
	for _, k := range []apply.Kind{apply.KindSomeday, apply.KindKeepToday, apply.KindReschedule, apply.KindSetNext} {
		p := e.addCapture(captureNote("Swole/bench.md", "create"))
		res = e.applyCapture(config.WriteLive, apply.Request{ProposalID: p.ID, Kind: k, DueDate: "2026-12-01", NextTaskID: "x"})
		eq(t, string(k), res.Status, apply.StatusRefused)
	}
	eq(t, "vault calls", len(e.v.calls), 0)
}

// addRow inserts a row of the given kind for task (nil: no task) with an optional stored proposal JSON.
func (e *env) addRow(kind string, task *todoist.Task, project, raw string, stored any) store.Proposal {
	e.t.Helper()
	p := store.Proposal{ReviewID: e.rev.ID, Kind: kind, TodoistProjectID: project, RawContent: raw}
	if task != nil {
		e.td.tasks[task.ID] = *task
		p.TodoistTaskID, p.Fingerprint = task.ID, todoist.Fingerprint(*task)
		if project == "" {
			p.TodoistProjectID = task.ProjectID
		}
	}
	if stored != nil {
		b, err := json.Marshal(stored)
		if err != nil {
			e.t.Fatal(err)
		}
		p.Proposal = b
	}
	got, err := e.st.InsertProposal(context.Background(), p)
	if err != nil {
		e.t.Fatal(err)
	}
	return got
}

func waiting() todoist.Task {
	return todoist.Task{ID: "w", Content: "wait for Bob", Description: "details", ProjectID: "pSoft", SectionID: "sec1", Labels: []string{"waiting_for"}}
}

func TestResolve(t *testing.T) {
	e := newEnv(t)
	w := waiting()
	p := e.addRow(store.ProposalWaitingFor, &w, "", "wait for Bob", nil)
	res := e.apply(config.WriteLive, apply.Request{ProposalID: p.ID, Kind: apply.KindResolve})
	eq(t, "status", res.Status, apply.StatusApplied)
	eq(t, "outcome", res.Outcome, "resolved")
	eq(t, "writes", e.td.writes, []string{"close w"})
}

func TestCompleteClosesTheTaskWhateverTheProposalSays(t *testing.T) {
	recurring := inbox("t1")
	recurring.Due = &todoist.Due{String: "every week", Date: "2026-11-23", IsRecurring: true}
	for name, c := range map[string]struct {
		kind string
		task todoist.Task
		prop any
	}{
		"inbox trash proposal": {store.ProposalInbox, inbox("t1"), prop("trash", nil)},
		"recurring overdue":    {store.ProposalOverdue, recurring, nil},
		"zombie":               {store.ProposalZombie, inbox("t1"), nil},
		"stale someday":        {store.ProposalSomedayStale, inbox("t1"), nil},
		"someday activation":   {store.ProposalSomedayActivate, inbox("t1"), nil},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			p := e.addRow(c.kind, &c.task, "", "x", c.prop)
			res := e.apply(config.WriteLive, apply.Request{ProposalID: p.ID, Kind: apply.KindComplete})
			eq(t, "status", res.Status, apply.StatusApplied)
			eq(t, "outcome", res.Outcome, "done_now")
			eq(t, "writes", e.td.writes, []string{"close t1"})
			eq(t, "second tap", e.apply(config.WriteLive, apply.Request{ProposalID: p.ID, Kind: apply.KindComplete}).Status, apply.StatusDuplicate)
			eq(t, "writes after second tap", len(e.td.writes), 1)
		})
	}
}

// A recurring task that was completed in Todoist has a new due date: a tap on the old message must not skip an occurrence.
func TestCompleteOfAnAlreadyAdvancedRecurringTaskIsStale(t *testing.T) {
	e := newEnv(t)
	task := inbox("t1")
	task.Due = &todoist.Due{String: "every week", Date: "2026-11-23", IsRecurring: true}
	p := e.addRow(store.ProposalOverdue, &task, "", "x", nil)
	task.Due = &todoist.Due{String: "every week", Date: "2026-12-07", IsRecurring: true}
	e.td.tasks["t1"] = task
	res := e.apply(config.WriteLive, apply.Request{ProposalID: p.ID, Kind: apply.KindComplete})
	eq(t, "status", res.Status, apply.StatusStale)
	eq(t, "writes", len(e.td.writes), 0)
}

func TestFollowUp(t *testing.T) {
	e := newEnv(t)
	e.td.labels = []todoist.Label{{Name: "next"}, {Name: "calls"}, {Name: "waiting_for"}, {Name: "en"}}
	w := waiting()
	p := e.addRow(store.ProposalWaitingFor, &w, "", "wait for Bob", nil)
	res := e.apply(config.WriteLive, apply.Request{ProposalID: p.ID, Kind: apply.KindFollowUp, Text: "  call Bob  ", Labels: []string{"@next", "calls"}})
	eq(t, "status", res.Status, apply.StatusApplied)
	eq(t, "outcome", res.Outcome, "followed_up")
	eq(t, "steps", stepNames(res), "create:ok,close:ok")
	eq(t, "writes", e.td.writes, []string{"create", "close w"})
	eq(t, "created", e.td.created, []todoist.CreateParams{{
		Content: "call Bob", Description: "Follow-up of: wait for Bob\n\ndetails", ProjectID: "pSoft", SectionID: "sec1", Labels: []string{"calls", "next"},
	}})
}

func TestFollowUpNoLabelsNoDescription(t *testing.T) {
	e := newEnv(t)
	w := waiting()
	w.Description = ""
	p := e.addRow(store.ProposalWaitingFor, &w, "", "x", nil)
	res := e.apply(config.WriteLive, apply.Request{ProposalID: p.ID, Kind: apply.KindFollowUp, Text: "ping"})
	eq(t, "status", res.Status, apply.StatusApplied)
	eq(t, "desc", e.td.created[0].Description, "Follow-up of: wait for Bob")
	eq(t, "labels", len(e.td.created[0].Labels), 0)
}

func TestFollowUpRefusals(t *testing.T) {
	cases := []struct {
		name    string
		req     apply.Request
		problem string
	}{
		{"empty", apply.Request{Text: "  "}, "next step is empty"},
		{"too long", apply.Request{Text: strings.Repeat("x", 501)}, "next step is longer than 500 characters"},
		{"en", apply.Request{Text: "a", Labels: []string{"en"}}, "label en is not allowed"},
		{"unknown", apply.Request{Text: "a", Labels: []string{"nope"}}, "unknown label nope"},
		{"next+waiting", apply.Request{Text: "a", Labels: []string{"next", "waiting_for"}}, "next and waiting_for cannot go together"},
		{"next rule", apply.Request{Text: "a", Labels: []string{"next"}}, "project Software already has next: holder"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := newEnv(t)
			e.td.labels = []todoist.Label{{Name: "next"}, {Name: "waiting_for"}}
			e.td.tasks["h"] = todoist.Task{ID: "h", Content: "holder", ProjectID: "pSoft", Labels: []string{"next"}}
			w := waiting()
			p := e.addRow(store.ProposalWaitingFor, &w, "", "x", nil)
			c.req.ProposalID, c.req.Kind = p.ID, apply.KindFollowUp
			res := e.apply(config.WriteLive, c.req)
			eq(t, "status", res.Status, apply.StatusRefused)
			eq(t, "problem", res.Problem, c.problem)
			eq(t, "writes", len(e.td.writes), 0)
		})
	}
}

func TestFollowUpRetryDoesNotCreateTwice(t *testing.T) {
	e := newEnv(t)
	w := waiting()
	p := e.addRow(store.ProposalWaitingFor, &w, "", "x", nil)
	e.td.failOn["close"] = errors.New("HTTP 503")
	req := apply.Request{ProposalID: p.ID, Kind: apply.KindFollowUp, Text: "call Bob"}
	res := e.apply(config.WriteLive, req)
	eq(t, "first", stepNames(res), "create:ok,close:failed")
	res = e.apply(config.WriteLive, req)
	eq(t, "status", res.Status, apply.StatusApplied)
	eq(t, "retry", stepNames(res), "create:ok,close:ok")
	eq(t, "created", len(e.td.created), 1)
}

func TestKeepNext(t *testing.T) {
	e := newEnv(t)
	k := todoist.Task{ID: "k", Content: "keeper", ProjectID: "pSoft", Labels: []string{"next", "en"}}
	e.td.tasks["h1"] = todoist.Task{ID: "h1", ProjectID: "pSoft", Labels: []string{"next", "work", "en"}}
	e.td.tasks["h2"] = todoist.Task{ID: "h2", ProjectID: "pSoft", Labels: []string{"next"}}
	e.td.tasks["o"] = todoist.Task{ID: "o", ProjectID: "pSoft", Labels: []string{"work"}}
	p := e.addRow(store.ProposalNextMultiple, &k, "", "Project Software has 3 next actions",
		map[string]any{"holders": []string{"k", "h1", "h2"}})
	res := e.apply(config.WriteLive, apply.Request{ProposalID: p.ID, Kind: apply.KindKeepNext, NextTaskID: "k"})
	eq(t, "status", res.Status, apply.StatusApplied)
	eq(t, "outcome", res.Outcome, "next_set")
	eq(t, "steps", stepNames(res), "update:ok,update:ok")
	eq(t, "h1", e.td.tasks["h1"].Labels, []string{"en", "work"})
	eq(t, "h2", len(e.td.tasks["h2"].Labels), 0)
	eq(t, "keeper", e.td.tasks["k"].Labels, []string{"next", "en"})
	eq(t, "other", e.td.tasks["o"].Labels, []string{"work"})
	eq(t, "writes", len(e.td.writes), 2)
}

func TestKeepNextHolderLostNextSkipped(t *testing.T) {
	e := newEnv(t)
	k := todoist.Task{ID: "k", ProjectID: "pSoft", Labels: []string{"next"}}
	e.td.tasks["h"] = todoist.Task{ID: "h", ProjectID: "pSoft", Labels: []string{"next"}}
	p := e.addRow(store.ProposalNextMultiple, &k, "", "x", map[string]any{"holders": []string{"k", "h"}})
	// GetTask 1 is the keeper fetch; GetTask 2 is the holder step's own re-read. The holder loses next in between.
	gets := 0
	e.td.onGet = func() {
		gets++
		if gets == 2 {
			h := e.td.tasks["h"]
			h.Labels = nil
			e.td.tasks["h"] = h
		}
	}
	res := e.apply(config.WriteLive, apply.Request{ProposalID: p.ID, Kind: apply.KindKeepNext, NextTaskID: "k"})
	eq(t, "status", res.Status, apply.StatusApplied)
	eq(t, "steps", stepNames(res), "update:ok")
	eq(t, "writes", len(e.td.writes), 0)
}

// A next holder the sweep did not count (a Clients customer-build subtask) keeps next.
func TestKeepNextLeavesHoldersTheSweepDidNotCount(t *testing.T) {
	e := newEnv(t)
	k := todoist.Task{ID: "k", ProjectID: "pSoft", Labels: []string{"next"}}
	e.td.tasks["h1"] = todoist.Task{ID: "h1", ProjectID: "pSoft", Labels: []string{"next"}}
	e.td.tasks["m3"] = todoist.Task{ID: "m3", ProjectID: "pSoft", ParentID: "h1", Labels: []string{"next"}}
	p := e.addRow(store.ProposalNextMultiple, &k, "", "x", map[string]any{"holders": []string{"h1", "k"}})
	res := e.apply(config.WriteLive, apply.Request{ProposalID: p.ID, Kind: apply.KindKeepNext, NextTaskID: "k"})
	eq(t, "status", res.Status, apply.StatusApplied)
	eq(t, "steps", stepNames(res), "update:ok")
	eq(t, "h1", len(e.td.tasks["h1"].Labels), 0)
	eq(t, "m3", e.td.tasks["m3"].Labels, []string{"next"})
	eq(t, "writes", len(e.td.writes), 1)
}

func TestKeepNextWithoutStoredHoldersRefuses(t *testing.T) {
	e := newEnv(t)
	k := todoist.Task{ID: "k", ProjectID: "pSoft", Labels: []string{"next"}}
	e.td.tasks["h"] = todoist.Task{ID: "h", ProjectID: "pSoft", Labels: []string{"next"}}
	p := e.addRow(store.ProposalNextMultiple, &k, "", "x", nil)
	res := e.apply(config.WriteLive, apply.Request{ProposalID: p.ID, Kind: apply.KindKeepNext, NextTaskID: "k"})
	eq(t, "status", res.Status, apply.StatusRefused)
	eq(t, "problem", res.Problem, "this item predates holder tracking; take next off the others by hand or run a new weekly review")
	eq(t, "writes", len(e.td.writes), 0)
}

func TestKeepNextSkipsAHolderMovedToAnotherProject(t *testing.T) {
	e := newEnv(t)
	k := todoist.Task{ID: "k", ProjectID: "pSoft", Labels: []string{"next"}}
	e.td.tasks["h"] = todoist.Task{ID: "h", ProjectID: "pPrint", Labels: []string{"next"}}
	p := e.addRow(store.ProposalNextMultiple, &k, "", "x", map[string]any{"holders": []string{"h", "k"}})
	res := e.apply(config.WriteLive, apply.Request{ProposalID: p.ID, Kind: apply.KindKeepNext, NextTaskID: "k"})
	eq(t, "status", res.Status, apply.StatusApplied)
	eq(t, "steps", stepNames(res), "update:ok")
	eq(t, "h", e.td.tasks["h"].Labels, []string{"next"})
	eq(t, "writes", len(e.td.writes), 0)
}

func TestKeepNextRefusals(t *testing.T) {
	e := newEnv(t)
	k := todoist.Task{ID: "k", ProjectID: "pSoft", Labels: []string{"next"}}
	e.td.tasks["z"] = todoist.Task{ID: "z", ProjectID: "pPrint", Labels: []string{"next"}}
	e.td.tasks["n"] = todoist.Task{ID: "n", ProjectID: "pSoft"}
	row := e.addRow(store.ProposalNextMultiple, &k, "", "x", nil)
	cover := e.addRow(store.ProposalNextCoverage, &k, "", "x", nil)
	for _, c := range []struct {
		name, problem string
		id            int64
		task          string
	}{
		{"other kind", "keep_next needs a next-multiple item with a project", cover.ID, "k"},
		{"other project", "the chosen task is not in the project", row.ID, "z"},
		{"no next", "the chosen task no longer has next", row.ID, "n"},
	} {
		res := e.apply(config.WriteLive, apply.Request{ProposalID: c.id, Kind: apply.KindKeepNext, NextTaskID: c.task})
		eq(t, c.name, res.Status, apply.StatusRefused)
		eq(t, c.name+" problem", res.Problem, c.problem)
	}
	eq(t, "writes", len(e.td.writes), 0)
}

func TestToInboxNotesCandidate(t *testing.T) {
	e := newEnv(t)
	p := e.addRow(store.ProposalNotesCandidate, nil, "", "Call the dentist",
		map[string]string{"text": "Call the dentist", "note_path": "Daily Notes/11-29-2026.md", "quote": "- [ ] dentist?"})
	res := e.apply(config.WriteLive, apply.Request{ProposalID: p.ID, Kind: apply.KindToInbox})
	eq(t, "status", res.Status, apply.StatusApplied)
	eq(t, "outcome", res.Outcome, "captured")
	eq(t, "steps", stepNames(res), "create:ok")
	eq(t, "created", len(e.td.created), 1)
	c := e.td.created[0]
	eq(t, "content", c.Content, "Call the dentist")
	eq(t, "project", c.ProjectID, "pInbox")
	want := "From daily note: obsidian://open?vault=My%20Vault&file=Daily%20Notes%2F11-29-2026\n> - [ ] dentist?"
	eq(t, "description", c.Description, want)
}

func TestToInboxBrainDump(t *testing.T) {
	e := newEnv(t)
	p := e.addRow(store.ProposalBrainDump, nil, "", "  buy coffee filters ", nil)
	res := e.apply(config.WriteLive, apply.Request{ProposalID: p.ID, Kind: apply.KindToInbox})
	eq(t, "status", res.Status, apply.StatusApplied)
	eq(t, "outcome", res.Outcome, "captured")
	eq(t, "created", e.td.created, []todoist.CreateParams{{Content: "buy coffee filters", ProjectID: "pInbox"}})
}

func TestToInboxDryRun(t *testing.T) {
	e := newEnv(t)
	p := e.addRow(store.ProposalBrainDump, nil, "", "buy coffee filters", nil)
	res := e.apply(config.WriteDryRun, apply.Request{ProposalID: p.ID, Kind: apply.KindToInbox})
	eq(t, "status", res.Status, apply.StatusApplied)
	if !res.DryRun {
		t.Error("DryRun = false")
	}
	eq(t, "steps", stepNames(res), "create:dry_run")
	eq(t, "writes", len(e.td.writes), 0)
	rows, _ := e.st.ApplySteps(context.Background(), p.ID)
	eq(t, "row", rows[0].Status, "dry_run")
}

func TestToInboxRetryDoesNotCreateTwice(t *testing.T) {
	e := newEnv(t)
	p := e.addRow(store.ProposalBrainDump, nil, "", "x", nil)
	res := e.apply(config.WriteLive, apply.Request{ProposalID: p.ID, Kind: apply.KindToInbox})
	eq(t, "status", res.Status, apply.StatusApplied)
	// An applied row cannot be claimed again, so the duplicate tap creates nothing.
	res = e.apply(config.WriteLive, apply.Request{ProposalID: p.ID, Kind: apply.KindToInbox})
	eq(t, "dup", res.Status, apply.StatusDuplicate)
	eq(t, "created", len(e.td.created), 1)
}

func TestToInboxRefusals(t *testing.T) {
	e := newEnv(t)
	blank := e.addRow(store.ProposalBrainDump, nil, "", "   ", nil)
	res := e.apply(config.WriteLive, apply.Request{ProposalID: blank.ID, Kind: apply.KindToInbox})
	eq(t, "blank", res.Problem, "nothing to add")

	trash := e.addRow(store.ProposalBrainDump, nil, "", "x", nil)
	res = e.apply(config.WriteLive, apply.Request{ProposalID: trash.ID, Kind: apply.KindTrash})
	eq(t, "trash status", res.Status, apply.StatusRefused)
	eq(t, "trash", res.Problem, `"trash" does not apply to this item`)

	noProp := e.addRow(store.ProposalNotesCandidate, nil, "", "x", nil)
	res = e.apply(config.WriteLive, apply.Request{ProposalID: noProp.ID, Kind: apply.KindToInbox})
	eq(t, "no proposal", res.Problem, "proposal has no stored action")

	e.td.projects = nil
	noInbox := e.addRow(store.ProposalBrainDump, nil, "", "x", nil)
	res = e.apply(config.WriteLive, apply.Request{ProposalID: noInbox.ID, Kind: apply.KindToInbox})
	eq(t, "no inbox", res.Problem, "Inbox project not found")
	eq(t, "writes", len(e.td.writes), 0)
}

func TestSomedayActivateOutcome(t *testing.T) {
	e := newEnv(t)
	task := todoist.Task{ID: "s1", Content: "learn lute", ProjectID: "pSome", Labels: []string{"en"}}
	p := e.addRow(store.ProposalSomedayActivate, &task, "", "learn lute", prop("task", func(p *proposer.Proposal) {
		p.Project = new("Software")
		p.Next = true
	}))
	res := e.apply(config.WriteLive, apply.Request{ProposalID: p.ID, Kind: apply.KindApply})
	eq(t, "status", res.Status, apply.StatusApplied)
	eq(t, "outcome", res.Outcome, "activated")
	eq(t, "project", e.td.tasks["s1"].ProjectID, "pSoft")
	eq(t, "labels", e.td.tasks["s1"].Labels, []string{"en", "next"})
}
