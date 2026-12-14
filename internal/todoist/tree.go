package todoist

import (
	"cmp"
	"slices"
	"strings"
)

// ByAddedThenID orders tasks oldest added first, then by ID.
func ByAddedThenID(a, b Task) int {
	return cmp.Or(a.AddedAt.Compare(b.AddedAt), strings.Compare(a.ID, b.ID))
}

// TreeNode is one open task in a subtask tree.
type TreeNode struct {
	ID       string     `json:"id"`
	Content  string     `json:"content"`
	Children []TreeNode `json:"children,omitempty"`
}

// Lineage is the tree around one task: its open ancestors, root first (no Children), and its open subtasks, nested.
type Lineage struct {
	Ancestors []TreeNode `json:"ancestors,omitempty"`
	Subtasks  []TreeNode `json:"subtasks,omitempty"`
}

// IsZero reports whether the task has no open ancestor and no open subtask.
func (l Lineage) IsZero() bool { return len(l.Ancestors) == 0 && len(l.Subtasks) == 0 }

// Forest indexes the open tasks of a set by ID and by parent.
type Forest struct {
	byID     map[string]Task
	children map[string][]Task // by ParentID, each slice in ByAddedThenID order
}

// NewForest indexes the open (not checked, not deleted) tasks of tasks.
func NewForest(tasks []Task) Forest {
	f := Forest{byID: make(map[string]Task, len(tasks)), children: map[string][]Task{}}
	for _, t := range tasks {
		if t.Checked || t.IsDeleted {
			continue
		}
		f.byID[t.ID] = t
		f.children[t.ParentID] = append(f.children[t.ParentID], t)
	}
	for _, c := range f.children {
		slices.SortStableFunc(c, ByAddedThenID)
	}
	return f
}

// Ancestors returns the open ancestors of t, root first. The chain stops at the first parent the forest lacks.
// t need not be in the forest.
func (f Forest) Ancestors(t Task) []TreeNode {
	var chain []TreeNode
	for id := t.ParentID; id != ""; {
		p, ok := f.byID[id]
		if !ok {
			break
		}
		chain = append(chain, TreeNode{ID: p.ID, Content: p.Content})
		id = p.ParentID
	}
	slices.Reverse(chain)
	return chain
}

// Lineage returns the tree around t. t need not be in the forest.
func (f Forest) Lineage(t Task) Lineage {
	return Lineage{Ancestors: f.Ancestors(t), Subtasks: f.subtree(t.ID)}
}

// Roots returns every task whose parent is not in the forest, in ByAddedThenID order, with its subtasks nested.
func (f Forest) Roots() []TreeNode {
	var roots []Task
	for parent, c := range f.children {
		if _, ok := f.byID[parent]; parent == "" || !ok {
			roots = append(roots, c...)
		}
	}
	slices.SortStableFunc(roots, ByAddedThenID)
	nodes := make([]TreeNode, len(roots))
	for i, t := range roots {
		nodes[i] = TreeNode{ID: t.ID, Content: t.Content, Children: f.subtree(t.ID)}
	}
	return nodes
}

// subtree returns the open subtasks of the task id, nested.
func (f Forest) subtree(id string) []TreeNode {
	c := f.children[id]
	if len(c) == 0 {
		return nil
	}
	nodes := make([]TreeNode, len(c))
	for i, t := range c {
		nodes[i] = TreeNode{ID: t.ID, Content: t.Content, Children: f.subtree(t.ID)}
	}
	return nodes
}
