package bot

import (
	"testing"
	"time"

	"github.com/mononendev/gtd-review/internal/store"
	"github.com/mononendev/gtd-review/internal/todoist"
)

func TestTaskRow(t *testing.T) {
	task := todoist.Task{ID: "t1", Content: "buy milk", ProjectID: "p1"}
	row := taskRow(7, store.ProposalOverdue, task, []byte(`{"x":1}`))
	if row.TaskAddedAt != nil {
		t.Errorf("zero AddedAt stored as %v, want nil", row.TaskAddedAt)
	}
	if row.ReviewID != 7 || row.Kind != store.ProposalOverdue || row.TodoistTaskID != "t1" || row.TodoistProjectID != "p1" ||
		row.RawContent != "buy milk" || row.Fingerprint != todoist.Fingerprint(task) || string(row.Proposal) != `{"x":1}` {
		t.Errorf("row = %+v", row)
	}
	task.AddedAt = day(11, 3)
	row = taskRow(7, store.ProposalOverdue, task, nil)
	if row.TaskAddedAt == nil || !row.TaskAddedAt.Equal(day(11, 3)) {
		t.Errorf("TaskAddedAt = %v, want %v", row.TaskAddedAt, day(11, 3))
	}
}

func TestSomedayIDsIncludesArchived(t *testing.T) {
	got := somedayIDs([]todoist.Project{
		{ID: "a", Name: "Someday/Maybe"},
		{ID: "b", Name: "someday/maybe", IsArchived: true},
		{ID: "c", Name: "Software"},
	})
	if len(got) != 2 || !got["a"] || !got["b"] || got["c"] {
		t.Fatalf("somedayIDs = %v", got)
	}
}

func TestCoverageGapsSkipWaitingFor(t *testing.T) {
	projects := []todoist.Project{{ID: "p1", Name: "Mixed"}, {ID: "p2", Name: "OnlyWaiting"}}
	tasks := []todoist.Task{
		{ID: "a", ProjectID: "p1", Content: "a", AddedAt: day(11, 1), Labels: []string{"waiting_for"}},
		{ID: "b", ProjectID: "p1", Content: "b", AddedAt: day(11, 2)},
		{ID: "c", ProjectID: "p2", Content: "c", AddedAt: day(11, 1), Labels: []string{"waiting_for"}},
	}
	gaps := coverageGaps(ProjectRules{}, projects, tasks)
	if len(gaps) != 1 || gaps[0].Project != "Mixed" || len(gaps[0].Options) != 1 || gaps[0].Options[0].ID != "b" {
		t.Fatalf("gaps = %+v", gaps)
	}
}

func TestIsZombie(t *testing.T) {
	now := day(12, 1)
	old := now.Add(-zombieAge)
	base := todoist.Task{ID: "z", Content: "z", AddedAt: old}
	with := func(f func(*todoist.Task)) todoist.Task { c := base; f(&c); return c }
	for _, tc := range []struct {
		name string
		task todoist.Task
		want bool
	}{
		{"exactly 14 days", base, true},
		{"13 days", with(func(c *todoist.Task) { c.AddedAt = old.Add(time.Hour) }), false},
		{"only en", with(func(c *todoist.Task) { c.Labels = []string{"en"} }), true},
		{"other label", with(func(c *todoist.Task) { c.Labels = []string{"home"} }), false},
		{"due", with(func(c *todoist.Task) { c.Due = &todoist.Due{Date: "2026-12-05"} }), false},
		{"subtask", with(func(c *todoist.Task) { c.ParentID = "p" }), false},
		{"recently updated", with(func(c *todoist.Task) { c.UpdatedAt = now.Add(-time.Hour) }), false},
		{"checked", with(func(c *todoist.Task) { c.Checked = true }), false},
		{"unknown age", with(func(c *todoist.Task) { c.AddedAt = time.Time{} }), false},
	} {
		if got := isZombie(now, tc.task); got != tc.want {
			t.Errorf("%s: isZombie = %v, want %v", tc.name, got, tc.want)
		}
	}
}
