package bot

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"slices"
	"strings"

	"github.com/bwmarrin/discordgo"

	"github.com/mononendev/gtd-review/internal/store"
	"github.com/mononendev/gtd-review/internal/todoist"
)

const (
	treeBranch     = "├─ "
	treeLast       = "└─ "
	treeRail       = "│\u2003"      // column under a subtask that has more siblings below
	treeGap        = "\u2003\u2002" // column under a last subtask
	treeListIndent = "\u2002\u2002" // first tree level of a list, under the text after "• "
	treePathSep    = " › "

	maxTreeLabel    = 80 // runes per tree line
	maxTreeSubtasks = 8  // subtask lines under one item before "… and N more subtasks"
)

// treeJSON is the stored form of a lineage; nil when the task has no open ancestor or subtask.
func treeJSON(l todoist.Lineage) json.RawMessage {
	if l.IsZero() {
		return nil
	}
	raw, err := json.Marshal(l)
	if err != nil {
		panic(err) // a Lineage holds only strings
	}
	return raw
}

// lineageOf decodes the stored tree of a row; zero when the row has none or it does not decode (logged).
func lineageOf(p store.Proposal) todoist.Lineage {
	var l todoist.Lineage
	if len(p.TaskTree) == 0 {
		return l
	}
	if err := json.Unmarshal(p.TaskTree, &l); err != nil {
		slog.Warn("bot: stored task tree does not decode", "proposal_id", p.ID, "err", err)
		return todoist.Lineage{}
	}
	return l
}

func treeLabel(s string) string { return truncate(oneLine(s), maxTreeLabel) }

// treeAround draws one task inside its tree: the ancestors root first, then focus (the task's formatted line), then
// its subtasks, at most maxTreeSubtasks lines. A zero lineage returns focus unchanged.
func treeAround(l todoist.Lineage, focus string) string {
	if l.IsZero() {
		return focus
	}
	var lines []string
	for d, a := range l.Ancestors {
		if d == 0 {
			lines = append(lines, treeLabel(a.Content))
			continue
		}
		lines = append(lines, strings.Repeat(treeGap, d-1)+treeLast+treeLabel(a.Content))
	}
	depth := len(l.Ancestors)
	if depth == 0 {
		lines = append(lines, focus)
	} else {
		lines = append(lines, strings.Repeat(treeGap, depth-1)+treeLast+focus)
	}
	written := 0
	var walk func(nodes []todoist.TreeNode, indent string)
	walk = func(nodes []todoist.TreeNode, indent string) {
		for i, n := range nodes {
			if written == maxTreeSubtasks {
				return
			}
			last := i == len(nodes)-1
			glyph, next := treeBranch, treeRail
			if last {
				glyph, next = treeLast, treeGap
			}
			lines = append(lines, indent+glyph+treeLabel(n.Content))
			written++
			walk(n.Children, indent+next)
		}
	}
	walk(l.Subtasks, strings.Repeat(treeGap, depth))
	if rest := countNodes(l.Subtasks) - written; rest > 0 {
		lines = append(lines, strings.Repeat(treeGap, depth)+fmt.Sprintf("… and %s", plural(rest, "more subtask")))
	}
	return strings.Join(lines, "\n")
}

func countNodes(nodes []todoist.TreeNode) int {
	n := len(nodes)
	for _, c := range nodes {
		n += countNodes(c.Children)
	}
	return n
}

// flattenTree appends the IDs of nodes and their subtasks, depth first.
func flattenTree(nodes []todoist.TreeNode, out []string) []string {
	for _, n := range nodes {
		out = append(out, n.ID)
		out = flattenTree(n.Children, out)
	}
	return out
}

// treeOrder orders the open tasks of tasks as their trees: each root, oldest first, followed by its subtasks, depth
// first.
func treeOrder(tasks []todoist.Task) []todoist.Task {
	byID := make(map[string]todoist.Task, len(tasks))
	for _, t := range tasks {
		byID[t.ID] = t
	}
	ids := flattenTree(todoist.NewForest(tasks).Roots(), nil)
	out := make([]todoist.Task, len(ids))
	for i, id := range ids {
		out[i] = byID[id]
	}
	return out
}

// treeChunks splits the open tasks of tasks, in treeOrder, into chunks of at most size tasks. A tree starts a new
// chunk when it does not fit in the current one; a tree larger than size fills whole chunks of its own.
func treeChunks(tasks []todoist.Task, size int) [][]todoist.Task {
	byID := make(map[string]todoist.Task, len(tasks))
	for _, t := range tasks {
		byID[t.ID] = t
	}
	var chunks [][]todoist.Task
	var cur []todoist.Task
	flush := func(c []todoist.Task) {
		chunks = append(chunks, slices.Clone(c))
	}
	for _, root := range todoist.NewForest(tasks).Roots() {
		ids := flattenTree([]todoist.TreeNode{root}, nil)
		tree := make([]todoist.Task, len(ids))
		for i, id := range ids {
			tree[i] = byID[id]
		}
		if len(cur) > 0 && len(cur)+len(tree) > size {
			flush(cur)
			cur = nil
		}
		for len(tree) > size {
			flush(tree[:size])
			tree = tree[size:]
		}
		cur = append(cur, tree...)
	}
	if len(cur) > 0 {
		flush(cur)
	}
	return chunks
}

// treeOptions lists the open tasks of tasks as their trees, in treeOrder. all is the forest that names each option's
// ancestors in its Path; a subtask whose parent is not in tasks is a root line that shows its Path.
func treeOptions(tasks []todoist.Task, all todoist.Forest, label func(todoist.Task) string) []pickOption {
	byID := make(map[string]todoist.Task, len(tasks))
	for _, t := range tasks {
		byID[t.ID] = t
	}
	var opts []pickOption
	add := func(id, tree string) {
		t := byID[id]
		var path []string
		for _, a := range all.Ancestors(t) {
			path = append(path, oneLine(a.Content))
		}
		opts = append(opts, pickOption{ID: t.ID, Label: label(t), Tree: tree, Path: strings.Join(path, treePathSep)})
	}
	var walk func(nodes []todoist.TreeNode, indent string)
	walk = func(nodes []todoist.TreeNode, indent string) {
		for i, n := range nodes {
			glyph, next := treeBranch, treeRail
			if i == len(nodes)-1 {
				glyph, next = treeLast, treeGap
			}
			add(n.ID, indent+glyph)
			walk(n.Children, indent+next)
		}
	}
	for _, root := range todoist.NewForest(tasks).Roots() {
		add(root.ID, "")
		walk(root.Children, treeListIndent)
	}
	return opts
}

// optionLine is the line of an option in a list message: a tree line, or a bullet that names the option's ancestors.
func optionLine(o pickOption) string {
	switch {
	case o.Tree != "":
		return o.Tree + o.Label
	case o.Path != "":
		return "• " + truncate(o.Path, maxTreeLabel) + treePathSep + o.Label
	default:
		return "• " + o.Label
	}
}

func writeOptionLines(sb *strings.Builder, opts []pickOption) {
	for _, o := range opts {
		sb.WriteString("\n" + optionLine(o))
	}
}

// selectOption is the select menu option of o: a subtask is marked ↳ and its description names its ancestors.
func selectOption(o pickOption) discordgo.SelectMenuOption {
	label := o.Label
	if o.Path != "" {
		label = "↳ " + label
	}
	return discordgo.SelectMenuOption{Label: truncate(label, maxOptionText), Value: o.ID, Description: truncate(o.Path, maxOptionText)}
}

func menuOptions(opts []pickOption) []discordgo.SelectMenuOption {
	out := make([]discordgo.SelectMenuOption, len(opts))
	for i, o := range opts {
		out[i] = selectOption(o)
	}
	return out
}

// pathChoiceName is an autocomplete choice name: the task's ancestors and its title, joined by " › ". A path too long
// for Discord keeps only the parent and the title.
func pathChoiceName(ancestors []todoist.TreeNode, content string) string {
	if len(ancestors) == 0 {
		return truncate(oneLine(content), maxOptionText)
	}
	parts := make([]string, 0, len(ancestors)+1)
	for _, a := range ancestors {
		parts = append(parts, oneLine(a.Content))
	}
	parts = append(parts, oneLine(content))
	if full := strings.Join(parts, treePathSep); len([]rune(full)) <= maxOptionText {
		return full
	}
	return truncate("…"+treePathSep+oneLine(ancestors[len(ancestors)-1].Content)+treePathSep+oneLine(content), maxOptionText)
}

// readLineage reads the tree around t from its project; a Todoist subtask is always in its parent's project.
func (b *Bot) readLineage(ctx context.Context, t todoist.Task) (todoist.Lineage, error) {
	tasks, err := b.todo.ListTasks(ctx, todoist.TaskQuery{ProjectID: t.ProjectID})
	if err != nil {
		return todoist.Lineage{}, fmt.Errorf("read the tasks of project %s: %w", t.ProjectID, err)
	}
	return todoist.NewForest(tasks).Lineage(t), nil
}
