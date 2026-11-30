package review

import (
	"context"
	"errors"
	"os"
	"path/filepath"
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
