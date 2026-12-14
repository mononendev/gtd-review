package todoist

import (
	"reflect"
	"testing"
	"time"
)

func at(d int) time.Time { return time.Date(2026, 11, d, 9, 0, 0, 0, time.UTC) }

func TestForestLineage(t *testing.T) {
	tasks := []Task{
		{ID: "root", Content: "root", AddedAt: at(1)},
		{ID: "mid", Content: "mid", ParentID: "root", AddedAt: at(2)},
		{ID: "focus", Content: "focus", ParentID: "mid", AddedAt: at(3)},
		{ID: "late", Content: "late", ParentID: "focus", AddedAt: at(9)},
		{ID: "early", Content: "early", ParentID: "focus", AddedAt: at(4)},
		{ID: "deep", Content: "deep", ParentID: "late", AddedAt: at(10)},
		{ID: "done", Content: "done", ParentID: "focus", AddedAt: at(5), Checked: true},
		{ID: "gone", Content: "gone", ParentID: "focus", AddedAt: at(6), IsDeleted: true},
		{ID: "under-done", Content: "under done", ParentID: "done", AddedAt: at(7)},
	}
	f := NewForest(tasks)
	got := f.Lineage(tasks[2])
	want := Lineage{
		Ancestors: []TreeNode{{ID: "root", Content: "root"}, {ID: "mid", Content: "mid"}},
		Subtasks: []TreeNode{
			{ID: "early", Content: "early"},
			{ID: "late", Content: "late", Children: []TreeNode{{ID: "deep", Content: "deep"}}},
		},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Lineage = %+v, want %+v", got, want)
	}
	if l := f.Lineage(Task{ID: "x", ParentID: "nowhere"}); !l.IsZero() {
		t.Errorf("Lineage of a task outside the forest = %+v, want zero", l)
	}
}

func TestForestAncestorsStopAtMissingParent(t *testing.T) {
	f := NewForest([]Task{
		{ID: "top", Content: "top"},
		{ID: "closed", Content: "closed", ParentID: "top", Checked: true},
		{ID: "mid", Content: "mid", ParentID: "closed"},
	})
	got := f.Ancestors(Task{ID: "leaf", ParentID: "mid"})
	if want := []TreeNode{{ID: "mid", Content: "mid"}}; !reflect.DeepEqual(got, want) {
		t.Fatalf("Ancestors = %+v, want %+v", got, want)
	}
}

func TestForestRootsIncludeOrphans(t *testing.T) {
	f := NewForest([]Task{
		{ID: "b", Content: "b", AddedAt: at(2)},
		{ID: "orphan", Content: "orphan", ParentID: "elsewhere", AddedAt: at(1)},
		{ID: "a", Content: "a", AddedAt: at(2)},
		{ID: "a1", Content: "a1", ParentID: "a", AddedAt: at(3)},
	})
	want := []TreeNode{
		{ID: "orphan", Content: "orphan"},
		{ID: "a", Content: "a", Children: []TreeNode{{ID: "a1", Content: "a1"}}},
		{ID: "b", Content: "b"},
	}
	if got := f.Roots(); !reflect.DeepEqual(got, want) {
		t.Fatalf("Roots = %+v, want %+v", got, want)
	}
}
