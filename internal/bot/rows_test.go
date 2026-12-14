package bot

import (
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/mononendev/gtd-review/internal/store"
	"github.com/mononendev/gtd-review/internal/todoist"
)

func TestTaskRow(t *testing.T) {
	task := todoist.Task{ID: "t1", Content: "buy milk", ProjectID: "p1"}
	row := taskRow(7, store.ProposalOverdue, task, todoist.Lineage{}, []byte(`{"x":1}`))
	if row.TaskAddedAt != nil {
		t.Errorf("zero AddedAt stored as %v, want nil", row.TaskAddedAt)
	}
	if row.TaskTree != nil {
		t.Errorf("TaskTree of a task without a tree = %s, want nil", row.TaskTree)
	}
	if row.ReviewID != 7 || row.Kind != store.ProposalOverdue || row.TodoistTaskID != "t1" || row.TodoistProjectID != "p1" ||
		row.RawContent != "buy milk" || row.Fingerprint != todoist.Fingerprint(task) || string(row.Proposal) != `{"x":1}` {
		t.Errorf("row = %+v", row)
	}
	task.AddedAt = day(11, 3)
	lineage := todoist.Lineage{
		Ancestors: []todoist.TreeNode{{ID: "p", Content: "parent"}},
		Subtasks:  []todoist.TreeNode{{ID: "c", Content: "child", Children: []todoist.TreeNode{{ID: "g", Content: "grandchild"}}}},
	}
	row = taskRow(7, store.ProposalOverdue, task, lineage, nil)
	if row.TaskAddedAt == nil || !row.TaskAddedAt.Equal(day(11, 3)) {
		t.Errorf("TaskAddedAt = %v, want %v", row.TaskAddedAt, day(11, 3))
	}
	if got := lineageOf(row); !reflect.DeepEqual(got, lineage) {
		t.Errorf("stored lineage = %+v, want %+v", got, lineage)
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
		if got := isZombie(now, tc.task, lastTouched(tc.task)); got != tc.want {
			t.Errorf("%s: isZombie = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestLastActivityCountsTheSubtree(t *testing.T) {
	now := day(12, 14)
	old := now.Add(-100 * 24 * time.Hour)
	open := []todoist.Task{
		{ID: "builds", AddedAt: old},
		{ID: "dave", ParentID: "builds", AddedAt: old},
		{ID: "tire", ParentID: "dave", AddedAt: now.Add(-13 * 24 * time.Hour)},
		{ID: "quiet", AddedAt: old},
		{ID: "quiet-sub", ParentID: "quiet", AddedAt: old},
		{ID: "done-recently", AddedAt: old},
		{ID: "stale", AddedAt: old},
		{ID: "stale-sub", ParentID: "stale", AddedAt: old.Add(24 * time.Hour)},
	}
	completed := []todoist.Task{
		{ID: "patty", ParentID: "done-recently", CompletedAt: now.Add(-2 * 24 * time.Hour)},
	}
	act := lastActivity(open, completed)
	for _, tc := range []struct {
		id     string
		zombie bool
		days   int
	}{
		{"builds", false, 13},       // a grandchild was added 13 days ago
		{"quiet", true, 100},        // nothing moved below it
		{"done-recently", false, 2}, // a subtask was completed 2 days ago
		{"stale", true, 99},         // the newest activity is its subtask's
	} {
		task := open[slices.IndexFunc(open, func(x todoist.Task) bool { return x.ID == tc.id })]
		if got := isZombie(now, task, act[tc.id]); got != tc.zombie {
			t.Errorf("%s: isZombie = %v, want %v", tc.id, got, tc.zombie)
		}
		if got := zombieDays(now, act[tc.id]); got != tc.days {
			t.Errorf("%s: days = %d, want %d", tc.id, got, tc.days)
		}
	}
}
