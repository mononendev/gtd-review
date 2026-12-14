// Package review gathers the live data for one GTD review and runs the proposer over Inbox items. The review
// command and the Discord bot share it. It reads Todoist and the vault and never writes either.
package review

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"slices"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	"github.com/mononendev/gtd-review/internal/proposer"
	"github.com/mononendev/gtd-review/internal/todoist"
	"github.com/mononendev/gtd-review/internal/vault"
)

// InvalidPrefix starts a problem text that comes from proposer.Validate.
const InvalidPrefix = "invalid: "

const (
	maxSearchCandidates   = 5
	maxLinkedCandidates   = 3
	maxNeighborCandidates = 2
	maxCandidates         = 8 // total cap, enforced by candidates and again by dated after the daily note
	maxExamples           = 8
)

// Options configures a Runner. Zero values give time.Now, slog.Default and no plan directories.
type Options struct {
	Now      func() time.Time
	Logger   *slog.Logger
	PlanDirs []string // allowed plan_dir values; empty turns plan_dir off
	// Location is the zone of "today" (the Daily Notes file name and the date in the prompt); default: the zone of Now().
	Location *time.Location
	// ExcludeTaskIDs lists open tasks that LoadContext leaves out of the example titles and next holders (the eval
	// replays tasks that are still open; their own titles would leak the answer).
	ExcludeTaskIDs []string
	// SubtaskProjects names the projects whose subtasks never hold next (todoist.IsNextHolder).
	SubtaskProjects []string
}

// Runner proposes for Inbox items.
type Runner struct {
	todo   todoist.API
	v      *vault.Vault
	routes proposer.Routes
	opts   Options

	retries atomic.Int64 // validation retries so far
}

// New returns a Runner.
func New(todo todoist.API, v *vault.Vault, routes proposer.Routes, opts Options) *Runner {
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	return &Runner{todo: todo, v: v, routes: routes, opts: opts}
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
	entries, err := r.v.NoteEntries()
	if err != nil {
		return nil, err
	}
	index := make([]string, len(entries))
	for i, e := range entries {
		index[i] = e.Path
	}
	pc := proposer.PromptContext{
		Instructions: proposer.Instructions,
		SkillMD:      refs.Skill,
		LabelRules:   refs.LabelRules,
		ProjectMap:   refs.ProjectMap,
		PlanDirs:     r.opts.PlanDirs,
		NoteIndex:    index,
		RecentNotes:  recentNotes(entries, proposer.LocalRecentNotes),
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
		if !t.Checked && !t.IsDeleted && !slices.Contains(r.opts.ExcludeTaskIDs, t.ID) {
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
		subtask := slices.Contains(r.opts.SubtaskProjects, p.Name)
		for _, t := range byProject[p.ID] {
			if len(info.ExampleTasks) < maxExamples {
				info.ExampleTasks = append(info.ExampleTasks, t.Content)
			}
			if todoist.IsNextHolder(t, subtask) {
				info.NextHolders = append(info.NextHolders, proposer.TaskRef{
					ID: t.ID, Content: t.Content, WaitingFor: slices.Contains(t.Labels, proposer.LabelWaitingFor),
				})
			}
		}
		pc.Projects = append(pc.Projects, info)
	}
	return &Context{Prompt: pc, Refs: refs, LoadedAt: r.opts.Now()}, nil
}

// Inbox returns the open Inbox tasks, oldest first, each with its comments, its raw capture text (the task content
// when the activity log has none or fails) and up to 8 candidate vault notes.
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
	g, err := r.v.Graph()
	if err != nil {
		return nil, fmt.Errorf("review: vault links: %w", err)
	}
	items := make([]Item, 0, len(tasks))
	for _, t := range tasks {
		it, err := r.item(ctx, t, g)
		if err != nil {
			return nil, err
		}
		items = append(items, it)
	}
	return items, nil
}

// Item builds the item for one task (the bot uses it to re-propose a changed task).
func (r *Runner) Item(ctx context.Context, t todoist.Task) (Item, error) {
	g, err := r.v.Graph()
	if err != nil {
		return Item{}, fmt.Errorf("review: vault links: %w", err)
	}
	return r.item(ctx, t, g)
}

func (r *Runner) item(ctx context.Context, t todoist.Task, g *vault.Graph) (Item, error) {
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
	in.Candidates = r.candidates(g, strings.TrimSpace(capture+" "+t.Content),
		append([]string{t.Content, capture, t.Description}, in.Comments...)...)
	r.dated(&in)
	return Item{Task: t, Capture: capture, Fingerprint: todoist.Fingerprint(t), Input: in}, nil
}

// ActivationItem builds the item for a Someday/Maybe task that the user wants to activate. It is an Inbox-style item
// whose proposal must be a next action in a real project.
func (r *Runner) ActivationItem(ctx context.Context, t todoist.Task) (Item, error) {
	g, err := r.v.Graph()
	if err != nil {
		return Item{}, fmt.Errorf("review: vault links: %w", err)
	}
	it, err := r.item(ctx, t, g)
	if err != nil {
		return Item{}, err
	}
	it.Input.Source = proposer.SourceActivate
	return it, nil
}

// recentNotes returns the paths of the n most recently modified entries (ties by path), sorted by path so the prompt
// bytes stay the same when only the modification order changes.
func recentNotes(entries []vault.NoteEntry, n int) []string {
	s := slices.Clone(entries)
	sort.Slice(s, func(i, j int) bool {
		if !s[i].ModTime.Equal(s[j].ModTime) {
			return s[i].ModTime.After(s[j].ModTime)
		}
		return s[i].Path < s[j].Path
	})
	if len(s) > n {
		s = s[:n]
	}
	out := make([]string, len(s))
	for i, e := range s {
		out[i] = e.Path
	}
	sort.Strings(out)
	return out
}

// Warms reports whether the proposer gains from Warm.
func (r *Runner) Warms() bool {
	_, ok := r.routes.For("inbox").(proposer.Warmer)
	return ok
}

// Warm loads the review's system prompt into the proposer's cache. It does nothing when the proposer is not a
// proposer.Warmer. c is not changed.
func (r *Runner) Warm(ctx context.Context, c *Context) error {
	w, ok := r.routes.For("inbox").(proposer.Warmer)
	if !ok {
		return nil
	}
	return w.Warm(ctx, c.Prompt)
}

// NoteIndex lists every note path under the vault's write roots, sorted. A vault read error fails the call.
func (r *Runner) NoteIndex() ([]string, error) { return r.v.NoteIndex() }

const (
	scanDays      = 7
	maxScanRunes  = 12000
	maxActionText = 500
)

// ScanDailyNotes reads the daily notes of the last 7 days (not today), newest first, and asks the proposer for
// actions that no open task covers. It returns the actions and the paths of the notes it read. With no notes
// there is no API call. The notes are not changed.
func (r *Runner) ScanDailyNotes(ctx context.Context) (actions []proposer.ScannedAction, notePaths []string, err error) {
	today := r.today()
	var notes []proposer.DailyNote
	for d := 1; d <= scanDays; d++ {
		day := today.AddDate(0, 0, -d)
		p := vault.DailyPath(day)
		body, err := r.v.ReadNote(p)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, nil, err
		}
		if strings.TrimSpace(body) == "" {
			continue
		}
		if rs := []rune(body); len(rs) > maxScanRunes {
			body = string(rs[:maxScanRunes])
		}
		notes = append(notes, proposer.DailyNote{Path: p, Date: day, Body: body})
		notePaths = append(notePaths, p)
	}
	if len(notes) == 0 {
		return nil, nil, nil
	}
	scanner, ok := r.routes.For("notes_candidate").(proposer.NoteScanner)
	if !ok {
		return nil, nil, errors.New("review: the proposer cannot scan notes")
	}
	tasks, err := r.todo.ListTasks(ctx, todoist.TaskQuery{})
	if err != nil {
		return nil, nil, fmt.Errorf("review: tasks: %w", err)
	}
	var open []string
	for _, t := range tasks {
		if !t.Checked && !t.IsDeleted {
			open = append(open, t.Content)
		}
	}
	found, err := scanner.ScanNotes(ctx, proposer.ScanInput{Today: today, Notes: notes, OpenTasks: open})
	if err != nil {
		return nil, nil, err
	}
	for _, a := range found {
		if !slices.Contains(notePaths, a.NotePath) || strings.TrimSpace(a.Text) == "" {
			continue
		}
		if rs := []rune(a.Text); len(rs) > maxActionText {
			a.Text = string(rs[:maxActionText])
		}
		actions = append(actions, a)
		if len(actions) == proposer.MaxScannedActions {
			break
		}
	}
	return actions, notePaths, nil
}

// IsCapture reports whether the item is a vault capture rather than an Inbox task.
func (it Item) IsCapture() bool { return it.Input.Source == proposer.SourceCapture }

// Capture builds the item for text that the user sent to the bot to put in the vault. There is no task; the candidate
// notes come from a vault search on the text. Propose it with ProposeItem and revise it with ReviseItem.
func (r *Runner) Capture(ctx context.Context, text string) (Item, error) {
	text = strings.TrimSpace(text)
	if text == "" {
		return Item{}, fmt.Errorf("review: empty capture")
	}
	g, err := r.v.Graph()
	if err != nil {
		return Item{}, fmt.Errorf("review: vault links: %w", err)
	}
	in := proposer.ProposalInput{Source: proposer.SourceCapture, Content: text, AddedAt: r.opts.Now()}
	in.Candidates = r.candidates(g, text, text)
	r.dated(&in)
	return Item{Capture: text, Input: in}, nil
}

// ReplayItem builds an Inbox-style item for text that was captured earlier, without a live task: id stands in for
// the task ID. Propose it with ProposeItem and revise it with ReviseItem.
func (r *Runner) ReplayItem(id, text string, addedAt time.Time) Item {
	in := proposer.ProposalInput{TaskID: id, Content: text, AddedAt: addedAt}
	g, err := r.v.Graph()
	if err != nil {
		r.opts.Logger.Warn("vault links unavailable", "err", err)
		g = nil
	}
	in.Candidates = r.candidates(g, text, text)
	r.dated(&in)
	return Item{Task: todoist.Task{ID: id}, Capture: text, Input: in}
}

// candidates builds the candidate notes of an item: the notes that a [[wikilink]] in linkText names (at most
// maxLinkedCandidates, in text order), then the search hits for search, then the link neighbours of the hits (at most
// maxNeighborCandidates, best connected first). g may be nil; then only the search hits are returned.
func (r *Runner) candidates(g *vault.Graph, search string, linkText ...string) []proposer.NoteCandidate {
	var out []proposer.NoteCandidate
	seen := map[string]bool{}
	add := func(c vault.Candidate) {
		if !seen[c.Path] {
			seen[c.Path] = true
			out = append(out, proposer.NoteCandidate{Path: c.Path, Excerpt: c.Excerpt})
		}
	}
	addPath := func(p string) {
		if seen[p] {
			return
		}
		if c, ok := r.v.Note(p); ok {
			add(c)
		}
	}
	if g != nil {
		linked := 0
		for _, text := range linkText {
			for _, l := range vault.ParseWikiLinks(text) {
				if linked >= maxLinkedCandidates {
					break
				}
				got := g.Resolve(l.Target)
				if len(got) != 1 || vault.CheckPath(got[0]) != nil || seen[got[0]] {
					continue
				}
				before := len(out)
				addPath(got[0])
				if len(out) > before {
					linked++
				}
			}
		}
	}
	hits := r.v.Search(search, maxSearchCandidates)
	for _, h := range hits {
		add(h)
	}
	if g == nil {
		return out
	}
	score := map[string]int{}
	for _, h := range hits {
		for _, n := range g.Neighbors(h.Path) {
			score[n]++
		}
	}
	var nbrs []string
	for p := range score {
		if !seen[p] && vault.CheckPath(p) == nil && !vault.IsDaily(p) {
			nbrs = append(nbrs, p)
		}
	}
	sort.Slice(nbrs, func(i, j int) bool {
		a, b := nbrs[i], nbrs[j]
		if score[a] != score[b] {
			return score[a] > score[b]
		}
		if ia, ib := len(g.Inbound(a)), len(g.Inbound(b)); ia != ib {
			return ia > ib
		}
		return a < b
	})
	taken := 0
	for _, p := range nbrs {
		if taken >= maxNeighborCandidates {
			break
		}
		before := len(out)
		addPath(p)
		if len(out) > before {
			taken++
		}
	}
	if len(out) > maxCandidates {
		out = out[:maxCandidates]
	}
	return out
}

// CheckLinks scans the vault notes changed in the last 7 days for link fixes (the weekly review's Vault links phase).
func (r *Runner) CheckLinks(context.Context) (vault.LinkReport, error) {
	return r.v.CheckLinks(r.opts.Now().Add(-7 * 24 * time.Hour))
}

// ValidationRetries counts the validation retries (second calls after an invalid answer) so far.
func (r *Runner) ValidationRetries() int64 { return r.retries.Load() }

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
	in.DailyNotePath = vault.DailyPath(in.Today)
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
	g, err := r.v.Graph()
	if err != nil {
		return p, "vault link check failed: " + err.Error()
	}
	vc := c.Prompt.Validation(it.Input.Candidates, r.noteExists, g.Resolve)
	vc.Source = it.Input.Source
	p = proposer.Canonicalize(p, vc)
	if err := proposer.Validate(p, vc); err != nil {
		return p, InvalidPrefix + err.Error()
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
//
// When the answer fails Validate, the proposer gets one more call in the same conversation with the exact error
// (see retry). The code never repairs a proposal itself.
func (r *Runner) ProposeItem(ctx context.Context, c *Context, it Item, state *proposer.RuleState) (proposer.Proposal, string, error) {
	ctx = proposer.WithPromptContext(ctx, &c.Prompt)
	raw, err := r.routes.For(sourceKind(it.Input.Source)).Propose(ctx, it.Input)
	if err != nil {
		return proposer.Proposal{}, "", err
	}
	p, problem := r.check(c, it, raw, state)
	p, problem = r.retry(ctx, c, it, nil, raw, p, problem, state)
	return p, problem, nil
}

// ReviseItem is ProposeItem for a correction. history should start with the current proposal (see
// proposer.AssistantTurn). state must not already hold this item's earlier proposal, or its own next would count
// against it.
func (r *Runner) ReviseItem(ctx context.Context, c *Context, it Item, history []proposer.Turn, userMessage string, state *proposer.RuleState) (proposer.Proposal, string, error) {
	ctx = proposer.WithPromptContext(ctx, &c.Prompt)
	raw, err := r.routes.For(sourceKind(it.Input.Source)).Revise(ctx, it.Input, history, userMessage)
	if err != nil {
		return proposer.Proposal{}, "", err
	}
	p, problem := r.check(c, it, raw, state)
	// The retry's conversation: the history, the user's message, then the rejected answer.
	turns := append(slices.Clone(history), proposer.Turn{Role: proposer.RoleUser, Content: userMessage})
	p, problem = r.retry(ctx, c, it, turns, raw, p, problem, state)
	return p, problem, nil
}

// retry gives the model one more call when its answer raw failed Validate (problem starts with "invalid: "; rule
// problems are not retried). The call repeats the conversation, adds raw as the assistant turn and the validation
// error as the next turn. If that call fails, the first answer and its problem stand; otherwise the second
// answer's result does, valid or not.
func (r *Runner) retry(ctx context.Context, c *Context, it Item, turns []proposer.Turn, raw, p proposer.Proposal, problem string, state *proposer.RuleState) (proposer.Proposal, string) {
	validationErr, ok := strings.CutPrefix(problem, InvalidPrefix)
	if !ok {
		return p, problem
	}
	at, err := proposer.AssistantTurn(raw)
	if err != nil {
		return p, problem
	}
	turns = append(turns, at, proposer.Turn{Role: proposer.RoleRejected, Content: validationErr})
	r.retries.Add(1)
	again, err := r.routes.For(sourceKind(it.Input.Source)).Revise(ctx, it.Input, turns, "")
	if err != nil {
		r.opts.Logger.Warn("validation retry failed", "task_id", it.Task.ID, "err", err)
		return p, problem
	}
	r.opts.Logger.Info("validation retry", "task_id", it.Task.ID, "rejected", validationErr)
	return r.check(c, it, again, state)
}

// ChatItem answers a reply on a review item. An answer that fails proposer.ValidateChat is sent back once with the
// error; a second invalid answer is an error.
func (r *Runner) ChatItem(ctx context.Context, c *Context, in proposer.ChatInput, history []proposer.ChatTurn, userMessage string) (proposer.ChatAnswer, error) {
	ctx = proposer.WithPromptContext(ctx, &c.Prompt)
	in.Today = r.today()
	ch, ok := r.routes.For(in.Kind).(proposer.Chatter)
	if !ok {
		return proposer.ChatAnswer{}, fmt.Errorf("the proposer for %s items cannot chat", in.Kind)
	}
	ans, err := ch.Chat(ctx, in, history, userMessage)
	if err != nil {
		return proposer.ChatAnswer{}, err
	}
	verr := proposer.ValidateChat(ans, in, c.Prompt)
	if verr == nil {
		return ans, nil
	}
	rejected := ans
	rejected.AnsweredBy = ""
	raw, err := json.Marshal(rejected)
	if err != nil {
		return proposer.ChatAnswer{}, err
	}
	in.Rejected = &proposer.ChatRejection{Answer: string(raw), Problem: verr.Error()}
	r.retries.Add(1)
	ans, err = ch.Chat(ctx, in, history, userMessage)
	if err != nil {
		return proposer.ChatAnswer{}, err
	}
	if verr := proposer.ValidateChat(ans, in, c.Prompt); verr != nil {
		return proposer.ChatAnswer{}, fmt.Errorf("the model's answer is invalid: %w", verr)
	}
	return ans, nil
}

// sourceKind maps an item source to the review kind whose route answers it.
func sourceKind(source string) string {
	switch source {
	case proposer.SourceCapture:
		return "capture"
	case proposer.SourceActivate:
		return "someday_activate"
	}
	return "inbox"
}

// Usage returns the token totals so far of every distinct proposer that counts tokens.
func (r *Runner) Usage() proposer.Usage {
	var sum proposer.Usage
	for _, p := range r.routes.Distinct() {
		if u, ok := p.(proposer.UsageReporter); ok {
			sum = sum.Add(u.Totals())
		}
	}
	return sum
}
