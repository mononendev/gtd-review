// Package review gathers the live data for one GTD review and runs the proposer over Inbox items. The review
// command and the Discord bot share it. It reads Todoist and the vault and never writes either.
package review

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/mononendev/gtd-review/internal/proposer"
	"github.com/mononendev/gtd-review/internal/todoist"
	"github.com/mononendev/gtd-review/internal/vault"
)

const (
	maxCandidates = 5
	maxExamples   = 8
)

// Options configures a Runner. Zero values give time.Now, slog.Default and no plan directories.
type Options struct {
	Now      func() time.Time
	Logger   *slog.Logger
	PlanDirs []string // allowed plan_dir values; empty turns plan_dir off
	// Location is the zone of "today" (the Daily Notes file name and the date in the prompt); default: the zone of Now().
	Location *time.Location
}

// Runner proposes for Inbox items.
type Runner struct {
	todo todoist.API
	v    *vault.Vault
	p    proposer.Proposer
	opts Options
}

// New returns a Runner.
func New(todo todoist.API, v *vault.Vault, p proposer.Proposer, opts Options) *Runner {
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	return &Runner{todo: todo, v: v, p: p, opts: opts}
}

// Context is the live data of one review: the cached prompt context plus what the rules need.
type Context struct {
	Prompt   proposer.PromptContext
	Refs     vault.References
	LoadedAt time.Time
}

// NewRuleState returns a rule state seeded with the live next holders; use one per review, in item order.
func (c *Context) NewRuleState() *proposer.RuleState { return proposer.NewRuleState(c.Prompt.Projects) }

// Item is one Inbox task with everything the proposer sees. A vault capture (see Runner.Capture) is an Item too:
// Task is zero, Fingerprint is empty and Input.Source is proposer.SourceCapture.
type Item struct {
	Task        todoist.Task
	Capture     string // raw capture text for display; the task content when the activity log has none
	Fingerprint string // todoist.Fingerprint(Task), stored with the proposal for the stale guard
	Input       proposer.ProposalInput
}

// LoadContext reads the vault references and the live projects, sections, labels, open tasks (example titles and next
// holders per project). Inbox is listed in the prompt context but carries no examples.
func (r *Runner) LoadContext(ctx context.Context) (*Context, error) {
	refs, err := r.v.References()
	if err != nil {
		return nil, err
	}
	pc := proposer.PromptContext{
		Instructions: proposer.Instructions,
		SkillMD:      refs.Skill,
		LabelRules:   refs.LabelRules,
		ProjectMap:   refs.ProjectMap,
		PlanDirs:     r.opts.PlanDirs,
	}
	projects, err := r.todo.ListProjects(ctx)
	if err != nil {
		return nil, fmt.Errorf("review: projects: %w", err)
	}
	sections, err := r.todo.ListSections(ctx, "")
	if err != nil {
		return nil, fmt.Errorf("review: sections: %w", err)
	}
	labels, err := r.todo.ListLabels(ctx)
	if err != nil {
		return nil, fmt.Errorf("review: labels: %w", err)
	}
	tasks, err := r.todo.ListTasks(ctx, todoist.TaskQuery{})
	if err != nil {
		return nil, fmt.Errorf("review: tasks: %w", err)
	}
	for _, l := range labels {
		pc.Labels = append(pc.Labels, l.Name)
	}
	byProject := map[string][]todoist.Task{}
	for _, t := range tasks {
		if !t.Checked && !t.IsDeleted {
			byProject[t.ProjectID] = append(byProject[t.ProjectID], t)
		}
	}
	for _, p := range projects {
		if p.IsArchived || p.IsDeleted {
			continue
		}
		info := proposer.ProjectInfo{Name: p.Name}
		if p.InboxProject {
			info.Name = proposer.InboxProject
			pc.Projects = append(pc.Projects, info)
			continue
		}
		for _, s := range sections {
			if s.ProjectID == p.ID && !s.IsArchived && !s.IsDeleted {
				info.Sections = append(info.Sections, s.Name)
			}
		}
		for _, t := range byProject[p.ID] {
			if len(info.ExampleTasks) < maxExamples {
				info.ExampleTasks = append(info.ExampleTasks, t.Content)
			}
			l := todoist.NormalizeLabels(t.Labels)
			if slices.Contains(l, proposer.LabelNext) {
				info.NextHolders = append(info.NextHolders, proposer.TaskRef{
					ID: t.ID, Content: t.Content, WaitingFor: slices.Contains(l, proposer.LabelWaitingFor),
				})
			}
		}
		pc.Projects = append(pc.Projects, info)
	}
	return &Context{Prompt: pc, Refs: refs, LoadedAt: r.opts.Now()}, nil
}

// Inbox returns the open Inbox tasks, oldest first, each with its comments, its raw capture text (the task content
// when the activity log has none or fails) and up to 5 candidate vault notes.
func (r *Runner) Inbox(ctx context.Context) ([]Item, error) {
	projects, err := r.todo.ListProjects(ctx)
	if err != nil {
		return nil, fmt.Errorf("review: projects: %w", err)
	}
	i := slices.IndexFunc(projects, func(p todoist.Project) bool { return p.InboxProject })
	if i < 0 {
		return nil, fmt.Errorf("review: no Inbox project")
	}
	tasks, err := r.todo.ListTasks(ctx, todoist.TaskQuery{ProjectID: projects[i].ID})
	if err != nil {
		return nil, fmt.Errorf("review: inbox tasks: %w", err)
	}
	tasks = slices.DeleteFunc(tasks, func(t todoist.Task) bool { return t.Checked || t.IsDeleted })
	sort.SliceStable(tasks, func(a, b int) bool {
		if !tasks[a].AddedAt.Equal(tasks[b].AddedAt) {
			return tasks[a].AddedAt.Before(tasks[b].AddedAt)
		}
		return tasks[a].ID < tasks[b].ID
	})
	items := make([]Item, 0, len(tasks))
	for _, t := range tasks {
		it, err := r.item(ctx, t)
		if err != nil {
			return nil, err
		}
		items = append(items, it)
	}
	return items, nil
}

// Item builds the item for one task (the bot uses it to re-propose a changed task).
func (r *Runner) Item(ctx context.Context, t todoist.Task) (Item, error) { return r.item(ctx, t) }

func (r *Runner) item(ctx context.Context, t todoist.Task) (Item, error) {
	capture, err := r.todo.CaptureText(ctx, t.ID)
	if err != nil {
		r.opts.Logger.Warn("capture text unavailable; using task content", "task_id", t.ID, "err", err)
		capture = ""
	}
	if capture == "" {
		capture = t.Content
	}
	comments, err := r.todo.ListComments(ctx, t.ID)
	if err != nil {
		return Item{}, fmt.Errorf("review: comments of task %s: %w", t.ID, err)
	}
	in := proposer.ProposalInput{TaskID: t.ID, Content: t.Content, Description: t.Description, AddedAt: t.AddedAt}
	if capture != t.Content {
		in.OriginalCapture = capture
	}
	for _, c := range comments {
		if !c.IsDeleted {
			in.Comments = append(in.Comments, c.Content)
		}
	}
	for _, c := range r.v.Search(strings.TrimSpace(capture+" "+t.Content), maxCandidates) {
		in.Candidates = append(in.Candidates, proposer.NoteCandidate{Path: c.Path, Excerpt: c.Excerpt})
	}
	r.dated(&in)
	return Item{Task: t, Capture: capture, Fingerprint: todoist.Fingerprint(t), Input: in}, nil
}

// IsCapture reports whether the item is a vault capture rather than an Inbox task.
func (it Item) IsCapture() bool { return it.Input.Source == proposer.SourceCapture }

// Capture builds the item for text that Alex sent to the bot to put in the vault. There is no task; the candidate
// notes come from a vault search on the text. Propose it with ProposeItem and revise it with ReviseItem.
func (r *Runner) Capture(ctx context.Context, text string) (Item, error) {
	text = strings.TrimSpace(text)
	if text == "" {
		return Item{}, fmt.Errorf("review: empty capture")
	}
	in := proposer.ProposalInput{Source: proposer.SourceCapture, Content: text, AddedAt: r.opts.Now()}
	for _, c := range r.v.Search(text, maxCandidates) {
		in.Candidates = append(in.Candidates, proposer.NoteCandidate{Path: c.Path, Excerpt: c.Excerpt})
	}
	r.dated(&in)
	return Item{Capture: text, Input: in}, nil
}

// today returns the current date in the review's zone.
func (r *Runner) today() time.Time {
	now := r.opts.Now()
	if r.opts.Location != nil {
		now = now.In(r.opts.Location)
	}
	return now
}

// dated fills in's date and today's daily note: when Daily Notes/MM-DD-YYYY.md exists it becomes the first candidate.
func (r *Runner) dated(in *proposer.ProposalInput) {
	in.Today = r.today()
	in.DailyNotePath = "Daily Notes/" + in.Today.Format("01-02-2006") + ".md"
	c, ok := r.v.Note(in.DailyNotePath)
	in.DailyNoteExists = ok
	if !ok {
		return
	}
	cands := []proposer.NoteCandidate{{Path: c.Path, Excerpt: c.Excerpt}}
	for _, x := range in.Candidates {
		if x.Path != c.Path && len(cands) < maxCandidates {
			cands = append(cands, x)
		}
	}
	in.Candidates = cands
}

func (r *Runner) noteExists(path string) bool {
	ok, err := r.v.Exists(path)
	if err != nil {
		r.opts.Logger.Warn("vault exists check failed", "path", path, "err", err)
		return false
	}
	return ok
}

// check validates p and applies the bot-side rules. A proposal that passes is recorded in state.
func (r *Runner) check(c *Context, it Item, p proposer.Proposal, state *proposer.RuleState) (proposer.Proposal, string) {
	vc := c.Prompt.Validation(it.Input.Candidates, r.noteExists)
	vc.Source = it.Input.Source
	p = proposer.Canonicalize(p, vc)
	if err := proposer.Validate(p, vc); err != nil {
		return p, "invalid: " + err.Error()
	}
	if it.IsCapture() {
		return p, "" // no task: the next-action and p1 rules and the review's rule state do not apply
	}
	if problem := proposer.CheckRules(p, *state); problem != "" {
		return p, problem
	}
	state.Accept(p, proposer.TaskRef{ID: it.Task.ID, Content: it.Task.Content})
	return p, ""
}

// ProposeItem asks the proposer, validates the answer and applies the bot-side rules. A non-empty problem means
// show the item as ❓ with that text; the proposal is returned anyway so it can be stored, with project, section and label names in the live spelling. err is a proposer
// failure. Call it in item order with one state per review. For a capture, state is not used and may be nil.
func (r *Runner) ProposeItem(ctx context.Context, c *Context, it Item, state *proposer.RuleState) (proposer.Proposal, string, error) {
	p, err := r.p.Propose(proposer.WithPromptContext(ctx, &c.Prompt), it.Input)
	if err != nil {
		return proposer.Proposal{}, "", err
	}
	p, problem := r.check(c, it, p, state)
	return p, problem, nil
}

// ReviseItem is ProposeItem for a correction. history should start with the current proposal (see
// proposer.AssistantTurn). state must not already hold this item's earlier proposal, or its own next would count
// against it.
func (r *Runner) ReviseItem(ctx context.Context, c *Context, it Item, history []proposer.Turn, userMessage string, state *proposer.RuleState) (proposer.Proposal, string, error) {
	p, err := r.p.Revise(proposer.WithPromptContext(ctx, &c.Prompt), it.Input, history, userMessage)
	if err != nil {
		return proposer.Proposal{}, "", err
	}
	p, problem := r.check(c, it, p, state)
	return p, problem, nil
}

// Usage returns the proposer's token totals so far, or zero when the proposer does not count tokens.
func (r *Runner) Usage() proposer.Usage {
	if u, ok := r.p.(interface{ Totals() proposer.Usage }); ok {
		return u.Totals()
	}
	return proposer.Usage{}
}
