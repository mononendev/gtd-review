// Package apply turns a stored proposal (or a button) into Todoist and vault writes. It is the only package that
// calls Todoist write methods or the vault writer, and it honors GTD_REVIEW_WRITE_MODE.
//
// Every Apply claims the proposal row, re-fetches the task, compares its fingerprint with the one the proposal
// (or the last successful step) left, re-checks the bot-side rules against live data, and only then runs the steps
// in order, recording each in Postgres. Todoist and vault failures are reported as Result{Status: StatusFailed};
// the error return is for infrastructure faults (the database).
package apply

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/mononendev/gtd-review/internal/config"
	"github.com/mononendev/gtd-review/internal/proposer"
	"github.com/mononendev/gtd-review/internal/store"
	"github.com/mononendev/gtd-review/internal/todoist"
	"github.com/mononendev/gtd-review/internal/vault"
)

// Kind says what to apply.
type Kind string

const (
	KindApply      Kind = "apply"      // the proposal's action: task | someday | note | trash | do_now (a capture: note)
	KindSomeday    Kind = "someday"    // 💤 button, any item except a capture
	KindTrash      Kind = "trash"      // 🗑 button, any item; on a capture it discards the capture and touches nothing
	KindKeepToday  Kind = "keep_today" // phase 2 overdue
	KindReschedule Kind = "reschedule" // phase 2 overdue; Request.DueDate YYYY-MM-DD
	KindSetNext    Kind = "set_next"   // phase 2 next coverage; Request.NextTaskID
)

// Request is one apply call. Retry is informational for the caller; with Retry set, steps already ok for this
// proposal are skipped.
type Request struct {
	ProposalID int64
	Kind       Kind
	DueDate    string
	NextTaskID string
	Retry      bool
}

// Status is the overall result of an Apply.
type Status string

const (
	StatusApplied   Status = "applied"
	StatusFailed    Status = "failed"
	StatusStale     Status = "stale"
	StatusGone      Status = "gone"
	StatusDuplicate Status = "duplicate"
	StatusRefused   Status = "refused"
)

// Step names are the apply_steps.step values.
const (
	StepFetch     = "fetch"
	StepPlan      = "plan"
	StepMove      = "move"
	StepUpdate    = "update"
	StepWriteNote = "write_note"
	StepDelete    = "delete"
	StepClose     = "close"
	StepUpdateDue = "update_due"
)

// ProblemRecurring is the refusal text for a date change on a recurring task.
const ProblemRecurring = "recurring task: change the date in Todoist"

// StepResult is one step of an apply. Status is ok, failed or dry_run.
type StepResult struct {
	Step   string
	Status string
	Error  string
}

// Result is what Apply reports to the bot.
type Result struct {
	Status  Status
	Steps   []StepResult
	Task    *todoist.Task // fresh task state when Status is stale
	Problem string        // why refused
	Outcome string        // store outcome on success
	DryRun  bool
}

// Applier is what the bot calls.
type Applier interface {
	Apply(ctx context.Context, req Request) (Result, error)
	// Comment adds a comment to the proposal's task; see service.Comment.
	Comment(ctx context.Context, proposalID int64, text string) (StepResult, bool, error)
}

// NoteWriter is the vault surface apply needs; *vault.Vault implements it.
type NoteWriter interface {
	References() (vault.References, error)
	Exists(p string) (bool, error)
	WriteNote(req vault.NoteRequest) error
}

// Deps are the collaborators of an Apply.
type Deps struct {
	Store             *store.Store
	Todoist           todoist.API
	Vault             NoteWriter
	Mode              config.WriteMode
	ObsidianVaultName string
	Now               func() time.Time
	Location          *time.Location // zone of "today" for keep_today; default: the location of Now()
	Logger            *slog.Logger
}

type service struct {
	Deps
}

// New returns an Applier.
func New(d Deps) Applier {
	if d.Now == nil {
		d.Now = time.Now
	}
	if d.Logger == nil {
		d.Logger = slog.Default()
	}
	return &service{d}
}

var _ Applier = (*service)(nil)

// step is one planned write. run gets the task as the previous step left it and returns the task the write
// returned (nil when the call returns none). A non-nil err is recorded and stops the apply.
type step struct {
	name    string
	request map[string]any
	detail  string // recorded with the step; see store.ApplyStep.Detail
	err     error  // set at plan time when the step cannot be built
	run     func(ctx context.Context, cur todoist.Task) (*todoist.Task, error)
}

type plan struct {
	steps   []step
	outcome string
	problem string // non-empty: refuse
}

func refuse(problem string) plan { return plan{problem: problem} }

// Apply implements Applier.
func (s *service) Apply(ctx context.Context, req Request) (Result, error) {
	p, ok, err := s.Store.ClaimForApply(ctx, req.ProposalID)
	if err != nil {
		return Result{}, err
	}
	if !ok {
		return Result{Status: StatusDuplicate}, nil
	}
	res, err := s.run(ctx, p, req)
	if err != nil {
		// Infrastructure fault: do not leave the row applying. Best effort; the original error wins.
		_ = s.finish(ctx, p, store.StatusFailed, "")
	}
	return res, err
}

func (s *service) dry() bool { return s.Mode != config.WriteLive }

// finish ends the claimed apply.
func (s *service) finish(ctx context.Context, p store.Proposal, status, outcome string) error {
	return s.Store.FinishApply(context.WithoutCancel(ctx), p.ID, status, outcome)
}

func (s *service) refused(ctx context.Context, p store.Proposal, steps []StepResult, problem string) (Result, error) {
	if err := s.finish(ctx, p, store.StatusFailed, ""); err != nil {
		return Result{}, err
	}
	return Result{Status: StatusRefused, Steps: steps, Problem: problem, DryRun: s.dry()}, nil
}

func (s *service) failed(ctx context.Context, p store.Proposal, steps []StepResult) (Result, error) {
	if err := s.finish(ctx, p, store.StatusFailed, ""); err != nil {
		return Result{}, err
	}
	return Result{Status: StatusFailed, Steps: steps, DryRun: s.dry()}, nil
}

// record persists a step. It ignores cancellation of ctx: what already happened in Todoist must be stored.
func (s *service) record(ctx context.Context, p store.Proposal, name, status, errText, fp, detail string) error {
	_, err := s.Store.RecordApplyStep(context.WithoutCancel(ctx), store.ApplyStep{
		ProposalID: p.ID, Step: name, Status: status, Error: errText, TaskFingerprintAfter: fp, Detail: detail,
	})
	return err
}

func (s *service) run(ctx context.Context, p store.Proposal, req Request) (Result, error) {
	if p.Kind == store.ProposalCapture {
		return s.runCapture(ctx, p, req)
	}
	// What to do, decided from the request and the stored proposal; no reads yet.
	var prop proposer.Proposal
	action := ""
	switch req.Kind {
	case KindApply:
		if len(p.Proposal) == 0 {
			return s.refused(ctx, p, nil, "proposal has no stored action")
		}
		var err error
		if prop, err = proposer.ParseProposal(p.Proposal); err != nil {
			return s.refused(ctx, p, nil, "stored proposal is invalid: "+err.Error())
		}
		action = prop.Action
		switch action {
		case proposer.ActionTask, proposer.ActionSomeday, proposer.ActionNote, proposer.ActionTrash, proposer.ActionDoNow:
		default:
			return s.refused(ctx, p, nil, fmt.Sprintf("action %q cannot be applied", action))
		}
	case KindSomeday:
		action = proposer.ActionSomeday
	case KindTrash:
		action = proposer.ActionTrash
	case KindKeepToday, KindReschedule:
		if req.Kind == KindReschedule {
			if _, err := time.Parse("2006-01-02", req.DueDate); err != nil {
				return s.refused(ctx, p, nil, fmt.Sprintf("due date %q is not YYYY-MM-DD", req.DueDate))
			}
		}
	case KindSetNext:
		if req.NextTaskID == "" {
			return s.refused(ctx, p, nil, "no task chosen")
		}
	default:
		return s.refused(ctx, p, nil, fmt.Sprintf("unknown kind %q", req.Kind))
	}
	taskID := p.TodoistTaskID
	if req.Kind == KindSetNext {
		taskID = req.NextTaskID
	}
	if taskID == "" {
		return s.refused(ctx, p, nil, "proposal has no task")
	}

	// Fetch.
	task, err := s.Todoist.GetTask(ctx, taskID)
	switch {
	case errors.Is(err, todoist.ErrNotFound) || (err == nil && (task.Checked || task.IsDeleted)):
		if req.Kind == KindSetNext {
			return s.refused(ctx, p, nil, "the chosen task is gone")
		}
		if err := s.Store.MarkGone(context.WithoutCancel(ctx), p.ID); err != nil {
			return Result{}, err
		}
		return Result{Status: StatusGone, DryRun: s.dry()}, nil
	case err != nil:
		if err := s.record(ctx, p, StepFetch, store.StepFailed, err.Error(), "", ""); err != nil {
			return Result{}, err
		}
		return s.failed(ctx, p, []StepResult{{Step: StepFetch, Status: store.StepFailed, Error: err.Error()}})
	}

	// Guard.
	steps, err := s.Store.ApplySteps(ctx, p.ID)
	if err != nil {
		return Result{}, err
	}
	expected, err := s.Store.LastFingerprint(ctx, p.ID)
	if err != nil {
		return Result{}, err
	}
	if req.Kind == KindSetNext {
		// The proposal's fingerprint is not the chosen task's; only a step of this proposal left one.
		expected = ""
		for _, st := range steps {
			if st.Status == store.StepOK && st.TaskFingerprintAfter != "" {
				expected = st.TaskFingerprintAfter
			}
		}
	}
	if (expected != "" || req.Kind != KindSetNext) && todoist.Fingerprint(task) != expected {
		fresh := task
		return Result{Status: StatusStale, Task: &fresh, DryRun: s.dry()}, nil
	}

	// Plan.
	pl, err := s.plan(ctx, p, req, prop, action, task)
	if err != nil {
		if err := s.record(ctx, p, StepPlan, store.StepFailed, err.Error(), "", ""); err != nil {
			return Result{}, err
		}
		return s.failed(ctx, p, []StepResult{{Step: StepPlan, Status: store.StepFailed, Error: err.Error()}})
	}
	if pl.problem != "" {
		return s.refused(ctx, p, nil, pl.problem)
	}

	return s.execute(ctx, p, steps, pl, task)
}

// runCapture applies a vault capture. There is no task: no Todoist call, no fingerprint guard. Apply writes the
// proposal's note; the trash button discards the capture. Nothing else applies.
func (s *service) runCapture(ctx context.Context, p store.Proposal, req Request) (Result, error) {
	var pl plan
	switch req.Kind {
	case KindApply:
		if len(p.Proposal) == 0 {
			return s.refused(ctx, p, nil, "proposal has no stored action")
		}
		prop, err := proposer.ParseProposal(p.Proposal)
		if err != nil {
			return s.refused(ctx, p, nil, "stored proposal is invalid: "+err.Error())
		}
		if prop.Action != proposer.ActionNote {
			return s.refused(ctx, p, nil, fmt.Sprintf("action %q cannot be applied to a vault capture", prop.Action))
		}
		if pl, err = s.planCapture(p, prop); err != nil {
			return s.refused(ctx, p, nil, err.Error())
		}
	case KindTrash:
		pl = plan{outcome: store.OutcomeDiscarded}
	default:
		return s.refused(ctx, p, nil, fmt.Sprintf("%q does not apply to a vault capture", req.Kind))
	}
	steps, err := s.Store.ApplySteps(ctx, p.ID)
	if err != nil {
		return Result{}, err
	}
	return s.execute(ctx, p, steps, pl, todoist.Task{})
}

// planCapture builds the single write_note step of a capture. The body is the proposal's body and, when it adds
// anything, the raw capture text stored in the row.
func (s *service) planCapture(p store.Proposal, prop proposer.Proposal) (plan, error) {
	n := prop.Note
	if n == nil {
		return plan{}, errors.New("note action has no note")
	}
	if err := checkNote(n); err != nil {
		return plan{}, err
	}
	write := s.noteStep(n)
	body := strings.TrimRight(n.Body, "\n")
	if raw := strings.TrimSpace(p.RawContent); raw != "" && raw != strings.TrimSpace(body) {
		body += "\n\n**Original capture:** " + raw
	}
	if n.Mode == proposer.NoteCreate {
		refs, err := s.Vault.References()
		if err != nil {
			write.err = err
		} else if body, err = vault.RenderNote(refs.NoteTemplate, vault.NoteFields{
			Title: n.Title, Created: s.Now(), Source: p.RawContent, SourceName: "Discord", Project: "Discord capture", Notes: body,
		}); err != nil {
			write.err = err
		}
	} else {
		body += "\n"
	}
	s.bindNote(&write, n, body)
	return plan{outcome: "noted", steps: []step{write}}, nil
}

// execute runs the planned steps in order, records them and finishes the claimed row.
func (s *service) execute(ctx context.Context, p store.Proposal, steps []store.ApplyStep, pl plan, task todoist.Task) (Result, error) {
	// Steps are re-planned from the live task, so a retry repeats nothing that already took effect (a move is only
	// planned when the location differs). The one write that is not idempotent is a note append, so a note write
	// that was already recorded ok for the same mode and path is not repeated.
	noteDone := map[string]bool{}
	for _, st := range steps {
		if st.Step == StepWriteNote && st.Status == store.StepOK && st.Detail != "" {
			noteDone[st.Detail] = true
		}
	}
	var results []StepResult
	cur := task
	for _, st := range pl.steps {
		if st.name == StepWriteNote && noteDone[st.detail] {
			results = append(results, StepResult{Step: st.name, Status: store.StepOK})
			continue
		}
		if s.dry() && st.err == nil {
			s.Logger.Info("dry-run step", "proposal_id", p.ID, "step", st.name, "request", st.request)
			if err := s.record(ctx, p, st.name, store.StepDryRun, "", "", st.detail); err != nil {
				return Result{}, err
			}
			results = append(results, StepResult{Step: st.name, Status: store.StepDryRun})
			continue
		}
		var got *todoist.Task
		err := st.err
		if err == nil {
			got, err = st.run(ctx, cur)
		}
		if err != nil {
			if err := s.record(ctx, p, st.name, store.StepFailed, err.Error(), "", st.detail); err != nil {
				return Result{}, err
			}
			results = append(results, StepResult{Step: st.name, Status: store.StepFailed, Error: err.Error()})
			if errors.Is(err, todoist.ErrRecurringDateChange) {
				return s.refused(ctx, p, results, ProblemRecurring)
			}
			return s.failed(ctx, p, results)
		}
		fp := ""
		if got != nil {
			cur = *got
			fp = todoist.Fingerprint(cur)
		}
		if err := s.record(ctx, p, st.name, store.StepOK, "", fp, st.detail); err != nil {
			return Result{}, err
		}
		results = append(results, StepResult{Step: st.name, Status: store.StepOK})
	}
	if err := s.finish(ctx, p, store.StatusApplied, pl.outcome); err != nil {
		return Result{}, err
	}
	return Result{Status: StatusApplied, Steps: results, Outcome: pl.outcome, DryRun: s.dry()}, nil
}

// plan builds the steps. A non-nil error is a failed read.
func (s *service) plan(ctx context.Context, p store.Proposal, req Request, prop proposer.Proposal, action string, task todoist.Task) (plan, error) {
	switch req.Kind {
	case KindKeepToday:
		loc := s.Location
		if loc == nil {
			loc = s.Now().Location()
		}
		return s.planDue(task, s.Now().In(loc).Format("2006-01-02"), "kept"), nil
	case KindReschedule:
		return s.planDue(task, req.DueDate, "rescheduled"), nil
	case KindSetNext:
		return s.planSetNext(ctx, p, task)
	}
	switch action {
	case proposer.ActionTrash:
		return plan{outcome: "deleted", steps: []step{s.deleteStep()}}, nil
	case proposer.ActionDoNow:
		return plan{outcome: "done_now", steps: []step{{
			name: StepClose, request: map[string]any{"task_id": task.ID},
			run: func(ctx context.Context, cur todoist.Task) (*todoist.Task, error) {
				return nil, s.Todoist.CloseTask(ctx, cur.ID)
			},
		}}}, nil
	case proposer.ActionNote:
		return s.planNote(ctx, p, prop, task)
	case proposer.ActionSomeday:
		return s.planSomeday(ctx, task)
	default:
		return s.planTask(ctx, p, prop, task)
	}
}

func (s *service) deleteStep() step {
	return step{
		name: StepDelete,
		run: func(ctx context.Context, cur todoist.Task) (*todoist.Task, error) {
			return nil, s.Todoist.DeleteTask(ctx, cur.ID)
		},
	}
}

func (s *service) planDue(task todoist.Task, date, outcome string) plan {
	return plan{outcome: outcome, steps: []step{{
		name: StepUpdateDue, request: map[string]any{"task_id": task.ID, "due_date": date},
		run: func(ctx context.Context, cur todoist.Task) (*todoist.Task, error) {
			t, err := s.Todoist.UpdateDue(ctx, cur, date)
			if err != nil {
				return nil, err
			}
			return &t, nil
		},
	}}}
}

func isRecurring(t todoist.Task) bool { return t.Due != nil && t.Due.IsRecurring }

func hasLabel(labels []string, l string) bool {
	return slices.Contains(todoist.NormalizeLabels(labels), l)
}

// lookup resolves projects and sections by name, case-insensitively.
func findProject(projects []todoist.Project, name string) (todoist.Project, bool) {
	for _, pr := range projects {
		if pr.IsArchived || pr.IsDeleted {
			continue
		}
		n := pr.Name
		if pr.InboxProject {
			n = proposer.InboxProject
		}
		if strings.EqualFold(n, name) {
			return pr, true
		}
	}
	return todoist.Project{}, false
}

func projectName(projects []todoist.Project, id string) string {
	for _, pr := range projects {
		if pr.ID == id {
			if pr.InboxProject {
				return proposer.InboxProject
			}
			return pr.Name
		}
	}
	return ""
}

// liveHolders lists the open tasks of a project that carry next, other than self.
func (s *service) liveHolders(ctx context.Context, projectID, self string) ([]proposer.TaskRef, error) {
	tasks, err := s.Todoist.ListTasks(ctx, todoist.TaskQuery{ProjectID: projectID})
	if err != nil {
		return nil, err
	}
	var out []proposer.TaskRef
	for _, t := range tasks {
		if t.ID == self || t.Checked || t.IsDeleted || !hasLabel(t.Labels, proposer.LabelNext) {
			continue
		}
		out = append(out, proposer.TaskRef{ID: t.ID, Content: t.Content, WaitingFor: hasLabel(t.Labels, proposer.LabelWaitingFor)})
	}
	return out, nil
}

func (s *service) moveStep(mv todoist.MoveParams) step {
	return step{
		name: StepMove, request: map[string]any{"project_id": mv.ProjectID, "section_id": mv.SectionID},
		run: func(ctx context.Context, cur todoist.Task) (*todoist.Task, error) {
			t, err := s.Todoist.MoveTask(ctx, cur.ID, mv)
			if err != nil {
				return nil, err
			}
			return &t, nil
		},
	}
}

func (s *service) updateStep(params todoist.UpdateParams, request map[string]any) step {
	return step{
		name: StepUpdate, request: request,
		run: func(ctx context.Context, cur todoist.Task) (*todoist.Task, error) {
			t, err := s.Todoist.UpdateTask(ctx, cur, params)
			if err != nil {
				return nil, err
			}
			return &t, nil
		},
	}
}

func (s *service) planTask(ctx context.Context, p store.Proposal, prop proposer.Proposal, task todoist.Task) (plan, error) {
	if prop.Due != nil && isRecurring(task) {
		return refuse(ProblemRecurring), nil
	}
	projects, err := s.Todoist.ListProjects(ctx)
	if err != nil {
		return plan{}, err
	}
	targetID := task.ProjectID
	targetName := projectName(projects, targetID)
	if prop.Project != nil {
		pr, ok := findProject(projects, *prop.Project)
		if !ok {
			return refuse(fmt.Sprintf("unknown project %q", *prop.Project)), nil
		}
		targetID, targetName = pr.ID, *prop.Project
	}
	state := proposer.RuleState{}
	if prop.Next {
		holders, err := s.liveHolders(ctx, targetID, task.ID)
		if err != nil {
			return plan{}, err
		}
		state.NextHolders = map[string][]proposer.TaskRef{}
		if prop.Project != nil {
			state.NextHolders[*prop.Project] = holders
		} else {
			// CheckRules keys holders by the proposal's project; without one the task stays where it is.
			p := targetName
			prop.Project = &p
			state.NextHolders[p] = holders
		}
	}
	if problem := proposer.CheckRules(prop, state); problem != "" {
		return refuse(problem), nil
	}

	var pl plan
	pl.outcome = "filed"
	// The note goes first: when the write fails nothing in Todoist changes, and when a later Todoist step fails the
	// retry does not repeat the write (see the noteDone skip in execute).
	var links []string
	if prop.RelatedNote != nil {
		if err := vault.CheckPath(*prop.RelatedNote); err != nil {
			return refuse("related note: " + err.Error()), nil
		}
		links = append(links, s.noteURI(*prop.RelatedNote))
	}
	if n := prop.Note; n != nil {
		if err := checkNote(n); err != nil {
			return refuse(err.Error()), nil
		}
		if prop.RelatedNote != nil && *prop.RelatedNote == n.Path {
			return refuse("related note and note are the same note"), nil
		}
		write := s.noteStep(n)
		body, err := s.noteBody(ctx, p, *n, task)
		if err != nil {
			write.err = err
		} else {
			s.bindNote(&write, n, body)
		}
		pl.steps = append(pl.steps, write)
		links = append(links, s.noteURI(n.Path))
	}
	sectionID := ""
	if prop.Section != nil {
		sections, err := s.Todoist.ListSections(ctx, targetID)
		if err != nil {
			return plan{}, err
		}
		for _, sec := range sections {
			if !sec.IsArchived && !sec.IsDeleted && strings.EqualFold(sec.Name, *prop.Section) {
				sectionID = sec.ID
			}
		}
		if sectionID == "" {
			return refuse(fmt.Sprintf("unknown section %q in project %s", *prop.Section, targetName)), nil
		}
	}
	switch {
	case sectionID != "":
		if sectionID != task.SectionID {
			pl.steps = append(pl.steps, s.moveStep(todoist.MoveParams{SectionID: sectionID}))
		}
	case targetID != task.ProjectID:
		pl.steps = append(pl.steps, s.moveStep(todoist.MoveParams{ProjectID: targetID}))
	}

	labels := slices.Clone(prop.Labels)
	if prop.Next {
		labels = append(labels, proposer.LabelNext)
	}
	labels = todoist.NormalizeLabels(labels)
	params := todoist.UpdateParams{Labels: &labels}
	reqLog := map[string]any{"task_id": task.ID, "labels": labels}
	if prop.Title != nil && *prop.Title != "" {
		params.Content = prop.Title
		reqLog["content"] = *prop.Title
	}
	if prop.Priority != nil {
		v, ok := todoist.PriorityToAPI(*prop.Priority)
		if !ok {
			return refuse(fmt.Sprintf("invalid priority %q", *prop.Priority)), nil
		}
		params.Priority = &v
		reqLog["priority"] = v
	}
	if prop.Due != nil {
		params.DueString = prop.Due
		reqLog["due_string"] = *prop.Due
	}
	d := strings.TrimRight(task.Description, "\n")
	changed := false
	for _, uri := range links {
		if strings.Contains(d, uri) {
			continue
		}
		if d != "" {
			d += "\n\n"
		}
		d += uri
		changed = true
	}
	if changed {
		params.Description = &d
		reqLog["description"] = d
	}
	pl.steps = append(pl.steps, s.updateStep(params, reqLog))
	return pl, nil
}

// obsidianEscape percent-encodes a query value with %20 for spaces, as Obsidian expects.
func obsidianEscape(x string) string { return strings.ReplaceAll(url.QueryEscape(x), "+", "%20") }

// noteURI is the Obsidian link to a vault note: vault name and the path without .md, percent-encoded.
func (s *service) noteURI(path string) string {
	return "obsidian://open?vault=" + obsidianEscape(s.ObsidianVaultName) + "&file=" + obsidianEscape(strings.TrimSuffix(path, ".md"))
}

func (s *service) planSomeday(ctx context.Context, task todoist.Task) (plan, error) {
	if isRecurring(task) {
		return refuse(ProblemRecurring), nil
	}
	projects, err := s.Todoist.ListProjects(ctx)
	if err != nil {
		return plan{}, err
	}
	pr, ok := findProject(projects, proposer.SomedayProject)
	if !ok {
		return refuse("project " + proposer.SomedayProject + " not found"), nil
	}
	pl := plan{outcome: "someday"}
	if task.ProjectID != pr.ID || task.SectionID != "" {
		pl.steps = append(pl.steps, s.moveStep(todoist.MoveParams{ProjectID: pr.ID}))
	}
	labels := []string{}
	params := todoist.UpdateParams{Labels: &labels, ClearDue: task.Due != nil}
	pl.steps = append(pl.steps, s.updateStep(params, map[string]any{"task_id": task.ID, "labels": labels, "clear_due": task.Due != nil}))
	return pl, nil
}

func (s *service) planSetNext(ctx context.Context, p store.Proposal, task todoist.Task) (plan, error) {
	if p.Kind != "next_coverage" || p.TodoistProjectID == "" {
		return refuse("set_next needs a next-coverage item with a project"), nil
	}
	if task.ProjectID != p.TodoistProjectID {
		return refuse("the chosen task is not in the project"), nil
	}
	projects, err := s.Todoist.ListProjects(ctx)
	if err != nil {
		return plan{}, err
	}
	name := projectName(projects, task.ProjectID)
	holders, err := s.liveHolders(ctx, task.ProjectID, task.ID)
	if err != nil {
		return plan{}, err
	}
	labels := append(slices.Clone(todoist.NormalizeLabels(task.Labels)), proposer.LabelNext)
	labels = slices.DeleteFunc(labels, func(l string) bool { return l == proposer.LabelEn })
	if problem := proposer.CheckRules(proposer.Proposal{
		Action: proposer.ActionTask, Project: &name, Labels: slices.DeleteFunc(slices.Clone(labels), func(l string) bool { return l == proposer.LabelNext }), Next: true,
	}, proposer.RuleState{NextHolders: map[string][]proposer.TaskRef{name: holders}}); problem != "" {
		return refuse(problem), nil
	}
	labels = todoist.NormalizeLabels(labels)
	return plan{outcome: "next_set", steps: []step{s.updateStep(
		todoist.UpdateParams{Labels: &labels},
		map[string]any{"task_id": task.ID, "labels": labels},
	)}}, nil
}

func (s *service) planNote(ctx context.Context, p store.Proposal, prop proposer.Proposal, task todoist.Task) (plan, error) {
	n := prop.Note
	if n == nil {
		return refuse("note action has no note"), nil
	}
	if err := checkNote(n); err != nil {
		return refuse(err.Error()), nil
	}
	write := s.noteStep(n)
	body, err := s.noteBody(ctx, p, *n, task)
	if err != nil {
		write.err = err
	} else {
		s.bindNote(&write, n, body)
	}
	return plan{outcome: "noted", steps: []step{write, s.deleteStep()}}, nil
}

// checkNote refuses a note whose path or mode the vault writer would not take.
func checkNote(n *proposer.NoteProposal) error {
	if err := vault.CheckPath(n.Path); err != nil {
		return fmt.Errorf("note path: %w", err)
	}
	if n.Mode != proposer.NoteCreate && n.Mode != proposer.NoteAppend {
		return fmt.Errorf("note mode %q is not create or append", n.Mode)
	}
	return nil
}

// noteStep is the write_note step of n without its body; bindNote adds the body and the writer call. Its detail
// (mode and path) is what a retry compares to skip a write that already succeeded.
func (s *service) noteStep(n *proposer.NoteProposal) step {
	return step{name: StepWriteNote, detail: n.Mode + " " + n.Path, request: map[string]any{"path": n.Path, "mode": n.Mode, "title": n.Title}}
}

func (s *service) bindNote(st *step, n *proposer.NoteProposal, body string) {
	if st.err != nil {
		return
	}
	st.request["body"] = body
	req := vault.NoteRequest{Path: n.Path, Mode: n.Mode, Title: n.Title, Body: body}
	st.run = func(context.Context, todoist.Task) (*todoist.Task, error) {
		return nil, s.Vault.WriteNote(req)
	}
}

// noteBody builds the text written to the vault: the proposal's body, the task description, every comment and the
// raw capture. For create it fills the note template.
func (s *service) noteBody(ctx context.Context, p store.Proposal, n proposer.NoteProposal, task todoist.Task) (string, error) {
	comments, err := s.Todoist.ListComments(ctx, task.ID)
	if err != nil {
		return "", fmt.Errorf("read comments: %w", err)
	}
	var b strings.Builder
	if n.Body != "" {
		b.WriteString(strings.TrimRight(n.Body, "\n"))
		b.WriteString("\n\n")
	}
	if task.Description != "" {
		b.WriteString("**Task description:**\n\n" + strings.TrimRight(task.Description, "\n") + "\n\n")
	}
	var lines []string
	for _, c := range comments {
		if !c.IsDeleted {
			line := fmt.Sprintf("- %s: %s", c.PostedAt.Format(time.RFC3339), c.Content)
			if a := c.FileAttachment; a != nil && a.FileURL != "" {
				name := a.FileName
				if name == "" {
					name = a.FileURL
				}
				line += fmt.Sprintf(" [%s](%s)", name, a.FileURL)
			}
			lines = append(lines, line)
		}
	}
	if len(lines) > 0 {
		b.WriteString("**Task comments:**\n\n" + strings.Join(lines, "\n") + "\n\n")
	}
	b.WriteString("**Original capture:** " + p.RawContent)
	notes := b.String()
	if n.Mode == proposer.NoteAppend {
		return notes + "\n", nil
	}
	refs, err := s.Vault.References()
	if err != nil {
		return "", err
	}
	projects, err := s.Todoist.ListProjects(ctx)
	if err != nil {
		return "", fmt.Errorf("read projects: %w", err)
	}
	return vault.RenderNote(refs.NoteTemplate, vault.NoteFields{
		Title: n.Title, Created: s.Now(), Source: p.RawContent, Project: projectName(projects, task.ProjectID), Notes: notes,
	})
}
