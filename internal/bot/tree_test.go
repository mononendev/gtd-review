package bot

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mononendev/gtd-review/internal/todoist"
)

// flatTasks returns n top-level tasks named <prefix>NN, added one hour apart from start.
func flatTasks(prefix string, n int, start time.Time) []todoist.Task {
	out := make([]todoist.Task, n)
	for i := range out {
		out[i] = todoist.Task{ID: fmt.Sprintf("%s%02d", prefix, i), Content: fmt.Sprintf("%s %02d", prefix, i), AddedAt: start.Add(time.Duration(i) * time.Hour)}
	}
	return out
}

// chainTasks returns a tree of n tasks under one root named <prefix>00: each next task is a subtask of the root.
func chainTasks(prefix string, n int, start time.Time) []todoist.Task {
	out := flatTasks(prefix, n, start)
	for i := 1; i < n; i++ {
		out[i].ParentID = out[0].ID
	}
	return out
}

func chunkSizes(chunks [][]todoist.Task) []int {
	var out []int
	for _, c := range chunks {
		out = append(out, len(c))
	}
	return out
}

func TestTreeChunks(t *testing.T) {
	tree := chainTasks("tree", 3, day(1, 1))
	tasks := append(slices.Clone(tree), flatTasks("flat", 24, day(2, 1))...)
	chunks := treeChunks(tasks, 25)
	if got := chunkSizes(chunks); !slices.Equal(got, []int{25, 2}) {
		t.Fatalf("tree + 24 roots: sizes = %v, want [25 2]", got)
	}
	if got := ids(chunks[0][:3]); !slices.Equal(got, ids(tree)) {
		t.Fatalf("first chunk starts with %v, want the whole tree %v", got, ids(tree))
	}

	// A tree that does not fit after 23 roots starts the next chunk.
	tasks = append(flatTasks("flat", 23, day(1, 1)), chainTasks("tree", 3, day(2, 1))...)
	chunks = treeChunks(tasks, 25)
	if got := chunkSizes(chunks); !slices.Equal(got, []int{23, 3}) {
		t.Fatalf("23 roots + tree: sizes = %v, want [23 3]", got)
	}

	if got := chunkSizes(treeChunks(chainTasks("big", 30, day(1, 1)), 25)); !slices.Equal(got, []int{25, 5}) {
		t.Fatalf("30-node tree: sizes = %v, want [25 5]", got)
	}
	if got := chunkSizes(treeChunks(flatTasks("flat", 30, day(1, 1)), 25)); !slices.Equal(got, []int{25, 5}) {
		t.Fatalf("30 roots: sizes = %v, want [25 5]", got)
	}
}

func TestTreeAround(t *testing.T) {
	var subs []todoist.TreeNode
	for i := range 10 {
		subs = append(subs, todoist.TreeNode{ID: fmt.Sprint(i), Content: fmt.Sprintf("sub %d", i)})
	}
	l := todoist.Lineage{Ancestors: []todoist.TreeNode{{ID: "a", Content: "area"}, {ID: "b", Content: "project"}}, Subtasks: subs}
	want := []string{"area", treeLast + "project", treeGap + treeLast + "**focus**"}
	for i := range 8 {
		want = append(want, treeGap+treeGap+treeBranch+fmt.Sprintf("sub %d", i))
	}
	want = append(want, treeGap+treeGap+"… and 2 more subtasks")
	if got := treeAround(l, "**focus**"); got != strings.Join(want, "\n") {
		t.Fatalf("treeAround =\n%s\nwant\n%s", got, strings.Join(want, "\n"))
	}

	nested := todoist.Lineage{Subtasks: []todoist.TreeNode{
		{ID: "x", Content: "x", Children: []todoist.TreeNode{{ID: "y", Content: "y"}}},
		{ID: "z", Content: "z"},
	}}
	want = []string{"**focus**", treeBranch + "x", treeRail + treeLast + "y", treeLast + "z"}
	if got := treeAround(nested, "**focus**"); got != strings.Join(want, "\n") {
		t.Fatalf("nested treeAround =\n%s\nwant\n%s", got, strings.Join(want, "\n"))
	}
	if got := treeAround(todoist.Lineage{}, "**focus**"); got != "**focus**" {
		t.Fatalf("zero lineage = %q", got)
	}
}

func TestTreeOptions(t *testing.T) {
	parent := todoist.Task{ID: "p", Content: "parent", AddedAt: day(1, 1)}
	child := todoist.Task{ID: "c", Content: "child", ParentID: "p", AddedAt: day(1, 2)}
	all := todoist.NewForest([]todoist.Task{parent, child})
	label := func(t todoist.Task) string { return t.Content }

	opts := treeOptions([]todoist.Task{child}, all, label)
	if len(opts) != 1 || opts[0].Tree != "" || opts[0].Path != "parent" {
		t.Fatalf("orphan options = %+v", opts)
	}
	if got := optionLine(opts[0]); got != "• parent"+treePathSep+"child" {
		t.Fatalf("orphan line = %q", got)
	}

	opts = treeOptions([]todoist.Task{child, parent}, all, label)
	if len(opts) != 2 || opts[0].ID != "p" || opts[1].Tree != treeListIndent+treeLast || opts[1].Path != "parent" {
		t.Fatalf("tree options = %+v", opts)
	}
	if got := optionLine(opts[1]); got != treeListIndent+treeLast+"child" {
		t.Fatalf("child line = %q", got)
	}
	if s := selectOption(opts[1]); s.Label != "↳ child" || s.Description != "parent" || s.Value != "c" {
		t.Fatalf("child select option = %+v", s)
	}
}

func TestPathChoiceName(t *testing.T) {
	long := strings.Repeat("x", 90)
	got := pathChoiceName([]todoist.TreeNode{{Content: long}, {Content: "parent"}}, "child")
	if want := "…" + treePathSep + "parent" + treePathSep + "child"; got != want {
		t.Fatalf("long path = %q, want %q", got, want)
	}
	if got := pathChoiceName(nil, "  plain\ntitle "); got != "plain title" {
		t.Fatalf("no ancestors = %q", got)
	}
}
