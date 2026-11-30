package review

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mononendev/gtd-review/internal/proposer"
	"github.com/mononendev/gtd-review/internal/todoist"
	"github.com/mononendev/gtd-review/internal/vault"
)

type fakeTodo struct {
	todoist.API // unimplemented calls panic: the runner must not make them
	captureErr  error
}

func (f fakeTodo) ListProjects(context.Context) ([]todoist.Project, error) {
	return []todoist.Project{{ID: "p0", Name: "Inbox", InboxProject: true}, {ID: "p1", Name: "Cars"}}, nil
}
func (f fakeTodo) ListTasks(_ context.Context, q todoist.TaskQuery) ([]todoist.Task, error) {
	t := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	return []todoist.Task{
		{ID: "b", Content: "second", ProjectID: "p0", AddedAt: t.Add(time.Hour)},
		{ID: "a", Content: "first", ProjectID: "p0", AddedAt: t},
		{ID: "c", Content: "done", ProjectID: "p0", Checked: true},
	}, nil
}
func (f fakeTodo) CaptureText(context.Context, string) (string, error) { return "", f.captureErr }
func (f fakeTodo) ListComments(context.Context, string) ([]todoist.Comment, error) {
	return []todoist.Comment{{Content: "kept"}, {Content: "gone", IsDeleted: true}}, nil
}

type fakeProposer struct{ p proposer.Proposal }

func (f fakeProposer) Propose(context.Context, proposer.ProposalInput) (proposer.Proposal, error) {
	return f.p, nil
}
func (f fakeProposer) Revise(context.Context, proposer.ProposalInput, []proposer.Turn, string) (proposer.Proposal, error) {
	return f.p, nil
}

func TestInboxOrderCaptureFallbackAndFingerprint(t *testing.T) {
	v, err := vault.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	r := New(fakeTodo{captureErr: errors.New("activity log down")}, v, fakeProposer{}, Options{})
	items, err := r.Inbox(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 2 || items[0].Task.ID != "a" || items[1].Task.ID != "b" {
		t.Fatalf("items = %+v, want a then b (oldest first, closed task dropped)", items)
	}
	if items[0].Input.Content != "first" {
		t.Errorf("capture fallback = %q, want task content", items[0].Input.Content)
	}
	if got := items[0].Input.Comments; len(got) != 1 || got[0] != "kept" {
		t.Errorf("comments = %v", got)
	}
	if items[0].Fingerprint != todoist.Fingerprint(items[0].Task) || items[0].Fingerprint == "" {
		t.Errorf("fingerprint = %q", items[0].Fingerprint)
	}
}

func TestProposeAndReviseUpdateState(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "00-System/Utility/skills/daily-review/references")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"../SKILL.md", "label-rules.md", "project-map.md", "obsidian-note-template.md"} {
		if err := os.WriteFile(filepath.Join(dir, f), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	v, _ := vault.Open(root)
	next := proposer.Proposal{
		Action: proposer.ActionTask, Project: ptr("Cars"), Priority: ptr("p1"), Next: true,
		Labels: []string{}, FirstActions: []string{}, Reason: "r",
	}
	r := New(fakeTodo{}, v, fakeProposer{p: next}, Options{})
	c, err := r.LoadContext(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	state := c.NewRuleState()
	it := Item{Task: todoist.Task{ID: "a", Content: "first"}}
	if _, problem, err := r.ProposeItem(context.Background(), c, it, state); err != nil || problem != "" {
		t.Fatalf("first: problem %q err %v", problem, err)
	}
	// The accepted next now holds the project; the next item's proposal is a problem.
	it2 := Item{Task: todoist.Task{ID: "b", Content: "second"}}
	if _, problem, _ := r.ProposeItem(context.Background(), c, it2, state); problem != "project Cars already has next: first" {
		t.Errorf("second: problem %q", problem)
	}
	// Revise with a fresh state passes; invalid proposals come back as a problem, not an error.
	if _, problem, err := r.ReviseItem(context.Background(), c, it, nil, "again", c.NewRuleState()); err != nil || problem != "" {
		t.Errorf("revise: problem %q err %v", problem, err)
	}
	bad := next
	bad.Priority = nil
	r = New(fakeTodo{}, v, fakeProposer{p: bad}, Options{})
	if _, problem, err := r.ProposeItem(context.Background(), c, it, c.NewRuleState()); err != nil || problem != "invalid: task needs a priority" {
		t.Errorf("invalid: problem %q err %v", problem, err)
	}
}

func ptr[T any](v T) *T { return &v }

func (f fakeTodo) ListSections(context.Context, string) ([]todoist.Section, error) { return nil, nil }
func (f fakeTodo) ListLabels(context.Context) ([]todoist.Label, error) {
	return []todoist.Label{{Name: "home"}}, nil
}

func TestCaptureItemAndProposal(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "Swole"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "Swole", "Bench press.md"), []byte("# Bench press\nlog"), 0o644); err != nil {
		t.Fatal(err)
	}
	v, _ := vault.Open(root)
	note := proposer.Proposal{
		Action: proposer.ActionNote, Labels: []string{}, FirstActions: []string{}, Reason: "r",
		Note: &proposer.NoteProposal{Path: "Swole/Bench press.md", Mode: proposer.NoteAppend, Title: "11-30", Body: "5x5 at 80kg"},
	}
	r := New(fakeTodo{}, v, fakeProposer{p: note}, Options{})
	it, err := r.Capture(context.Background(), "  bench press 5x5 at 80kg ")
	if err != nil {
		t.Fatal(err)
	}
	if !it.IsCapture() || it.Task.ID != "" || it.Fingerprint != "" || it.Capture != "bench press 5x5 at 80kg" ||
		it.Input.Source != proposer.SourceCapture || it.Input.Content != it.Capture {
		t.Fatalf("capture item = %+v", it)
	}
	if len(it.Input.Candidates) != 1 || it.Input.Candidates[0].Path != "Swole/Bench press.md" {
		t.Fatalf("candidates = %+v", it.Input.Candidates)
	}
	if _, err := r.Capture(context.Background(), "  "); err == nil {
		t.Error("empty capture accepted")
	}

	// A capture never touches the rule state, which may be nil.
	c := &Context{}
	c.Prompt.Projects = []proposer.ProjectInfo{{Name: "Inbox"}}
	if _, problem, err := r.ProposeItem(context.Background(), c, it, nil); err != nil || problem != "" {
		t.Fatalf("propose: problem %q err %v", problem, err)
	}
	if _, problem, err := r.ReviseItem(context.Background(), c, it, nil, "again", nil); err != nil || problem != "" {
		t.Fatalf("revise: problem %q err %v", problem, err)
	}

	// Capture validation: a task answer is a problem, and a missing append target too.
	task := proposer.Proposal{Action: proposer.ActionTask, Project: ptr("Cars"), Priority: ptr("p3"), Labels: []string{}, FirstActions: []string{}, Reason: "r"}
	r = New(fakeTodo{}, v, fakeProposer{p: task}, Options{})
	if _, problem, _ := r.ProposeItem(context.Background(), c, it, nil); problem != "invalid: a vault capture can only be note or unsure, not \"task\"" {
		t.Errorf("task answer: problem %q", problem)
	}
	missing := note
	missing.Note = &proposer.NoteProposal{Path: "Swole/none.md", Mode: proposer.NoteAppend, Title: "t", Body: "b"}
	r = New(fakeTodo{}, v, fakeProposer{p: missing}, Options{})
	if _, problem, _ := r.ProposeItem(context.Background(), c, it, nil); problem == "" {
		t.Error("append to a missing note accepted")
	}
}

func TestCaptureDailyNoteFirstAndLocation(t *testing.T) {
	root := t.TempDir()
	v, _ := vault.Open(root)
	// 2026-12-01 03:30 UTC is still Nov 30 in New York.
	utc := time.Date(2026, 12, 1, 3, 30, 0, 0, time.UTC)
	ny, _ := time.LoadLocation("America/New_York")
	newRunner := func(p proposer.Proposal) *Runner {
		return New(fakeTodo{}, v, fakeProposer{p: p}, Options{Now: func() time.Time { return utc }, Location: ny})
	}
	journal := proposer.Proposal{Action: proposer.ActionNote, Labels: []string{}, FirstActions: []string{}, Reason: "r"}
	journal.Note = &proposer.NoteProposal{Path: "Daily Notes/11-30-2026.md", Mode: proposer.NoteCreate, Title: "Day", Body: "walk"}
	r := newRunner(journal)
	c := &Context{}

	it, err := r.Capture(context.Background(), "journal: walked")
	if err != nil {
		t.Fatal(err)
	}
	in := it.Input
	if in.DailyNotePath != "Daily Notes/11-30-2026.md" || in.DailyNoteExists || in.Today.Format("2006-01-02") != "2026-11-30" {
		t.Fatalf("first capture input = %+v", in)
	}
	if _, problem, _ := r.ProposeItem(context.Background(), c, it, nil); problem != "" {
		t.Fatalf("create: %q", problem)
	}
	msg := proposer.BuildUserMessage(in)
	if !strings.Contains(msg, "does not exist yet") {
		t.Errorf("message = %s", msg)
	}

	// The day's note now exists: the second journal capture sees it first, and an append validates.
	if err := v.WriteNote(vault.NoteRequest{Path: "Daily Notes/11-30-2026.md", Mode: vault.ModeCreate, Body: "# Day\nwalk"}); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "10-Resources"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "10-Resources", "Journal ideas.md"), []byte("# Journal ideas"), 0o644); err != nil {
		t.Fatal(err)
	}
	journal.Note = &proposer.NoteProposal{Path: "Daily Notes/11-30-2026.md", Mode: proposer.NoteAppend, Title: "Evening", Body: "tea"}
	r = newRunner(journal)
	it, err = r.Capture(context.Background(), "journal ideas: tea")
	if err != nil {
		t.Fatal(err)
	}
	if !it.Input.DailyNoteExists || it.Input.Candidates[0].Path != "Daily Notes/11-30-2026.md" {
		t.Fatalf("candidates = %+v exists %v", it.Input.Candidates, it.Input.DailyNoteExists)
	}
	n := 0
	for _, x := range it.Input.Candidates {
		if x.Path == "Daily Notes/11-30-2026.md" {
			n++
		}
	}
	if n != 1 || len(it.Input.Candidates) > maxCandidates {
		t.Errorf("candidates not deduplicated or capped: %+v", it.Input.Candidates)
	}
	if _, problem, err := r.ProposeItem(context.Background(), c, it, nil); err != nil || problem != "" {
		t.Fatalf("append: problem %q err %v", problem, err)
	}
	if msg := proposer.BuildUserMessage(it.Input); !strings.Contains(msg, "exists (it is the first candidate note)") {
		t.Errorf("message = %s", msg)
	}

	// Inbox items get the same date and daily note.
	items, err := r.Inbox(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if items[0].Input.DailyNotePath != "Daily Notes/11-30-2026.md" || !items[0].Input.DailyNoteExists {
		t.Errorf("inbox input = %+v", items[0].Input)
	}
}
