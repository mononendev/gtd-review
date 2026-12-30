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
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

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
	KindComplete   Kind = "complete"   // ✔ button, any item about one task: the task is already done, close it
	KindKeepToday  Kind = "keep_today" // phase 2 overdue
	KindReschedule Kind = "reschedule" // phase 2 overdue; Request.DueDate YYYY-MM-DD
	KindSetNext    Kind = "set_next"   // phase 2 next coverage; Request.NextTaskID
	KindResolve    Kind = "resolve"    // weekly waiting-for: the thing came, close the task
	KindFollowUp   Kind = "follow_up"  // weekly waiting-for: create Request.Text as a task beside it, close it
	KindKeepNext   Kind = "keep_next"  // weekly next_multiple: Request.NextTaskID keeps next, the other holders lose it
	KindToInbox    Kind = "to_inbox"   // weekly notes candidate or brain dump line: create an Inbox task
	KindLinkEdit   Kind = "link_edit"  // weekly link_edit: rewrite the note with the stored edits
	KindRelink     Kind = "relink"     // weekly dead_link: point the link at Request.NotePath (one of the options)
	KindUnlink     Kind = "unlink"     // weekly dead_link: replace the link with its display text
	KindLinkFrom   Kind = "link_from"  // weekly orphan_note: append a link to the note on hub Request.NotePath
	KindActions    Kind = "actions"    // an approved chat plan: Request.ChatPlanID
)

// Request is one apply call. Steps already ok for this proposal are skipped, so a repeated request resumes.
type Request struct {
	ProposalID int64
	Kind       Kind
	DueDate    string
	NextTaskID string
	Text       string   // follow_up: the new task's title
	Labels     []string // follow_up: the new task's labels
	NotePath   string   // link_from: the hub note that gets the link; relink: the note the dead link points to
	ChatPlanID int64    // actions: the chat plan to run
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
	StepCreate    = "create"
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
	RewriteNote(p string, edit func(string) (string, error)) error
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
	SubtaskProjects   []string // projects whose subtasks never hold next (todoist.IsNextHolder)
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
		// Do not leave the row applying; the original error is returned.
		if ferr := s.finish(ctx, p, store.StatusFailed, ""); ferr != nil {
			s.Logger.Error("apply: release claimed proposal", "proposal_id", p.ID, "err", ferr)
		}
	}
	return res, err
}

func (s *service) dry() bool { return s.Mode != config.WriteLive }

// finish ends the claimed apply.
func (s *service) finish(ctx context.Context, p store.Proposal, status, outcome string) error {
	return s.Store.FinishApply(ctx, p.ID, status, outcome)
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

// record persists a step.
func (s *service) record(ctx context.Context, p store.Proposal, name, status, errText, fp, detail string) error {
	_, err := s.Store.RecordApplyStep(ctx, store.ApplyStep{
		ProposalID: p.ID, Step: name, Status: status, Error: errText, TaskFingerprintAfter: fp, Detail: detail,
	})
	return err
}

func (s *service) run(ctx context.Context, p store.Proposal, req Request) (Result, error) {
	if req.Kind == KindActions {
		return s.runActions(ctx, p, req)
	}
	if noTask[p.Kind] {
		return s.runNoTask(ctx, p, req)
	}
	if p.Kind == store.ProposalAssistResult {
		switch req.Kind {
		case KindApply: // the task path below: fetch, guard, planAssist
		case KindTrash:
			// Discarding a result must not run the trash action, which deletes the task.
			steps, err := s.Store.ApplySteps(ctx, p.ID)
			if err != nil {
				return Result{}, err
			}
			return s.execute(ctx, p, steps, plan{outcome: store.OutcomeDiscarded}, todoist.Task{})
		default:
			return s.refused(ctx, p, nil, fmt.Sprintf("%q does not apply to an assist result", req.Kind))
		}
	}
	// What to do, decided from the request and the stored proposal; no reads yet.
	var prop proposer.Proposal
	action := ""
	switch req.Kind {
	case KindApply:
		if p.Kind == store.ProposalAssistResult {
			break
		}
		var problem string
		if prop, problem = storedProposal(p); problem != "" {
			return s.refused(ctx, p, nil, problem)
		}
		action = prop.Action
		switch action {
		case proposer.ActionTask, proposer.ActionSomeday, proposer.ActionNote, proposer.ActionTrash, proposer.ActionDoNow, proposer.ActionProject:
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
	case KindResolve, KindComplete:
	case KindFollowUp:
		switch n := utf8.RuneCountInString(strings.TrimSpace(req.Text)); {
		case n == 0:
			return s.refused(ctx, p, nil, "next step is empty")
		case n > proposer.MaxTitle:
			return s.refused(ctx, p, nil, fmt.Sprintf("next step is longer than %d characters", proposer.MaxTitle))
		}
	case KindSetNext, KindKeepNext:
		if req.NextTaskID == "" {
			return s.refused(ctx, p, nil, "no task chosen")
		}
	default:
		return s.refused(ctx, p, nil, fmt.Sprintf("unknown kind %q", req.Kind))
	}
	// set_next and keep_next act on the task the user picked, not on the row's own task.
	chosen := req.Kind == KindSetNext || req.Kind == KindKeepNext
	taskID := p.TodoistTaskID
	if chosen {
		taskID = req.NextTaskID
	}
	if taskID == "" {
		return s.refused(ctx, p, nil, "proposal has no task")
	}

	// Fetch.
	task, err := s.Todoist.GetTask(ctx, taskID)
	switch {
	case todoist.IsGone(task, err):
		if chosen {
			return s.refused(ctx, p, nil, "the chosen task is gone")
		}
		if err := s.Store.MarkGone(ctx, p.ID); err != nil {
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
	if !chosen && todoist.Fingerprint(task) != expectedFingerprint(p, steps) {
		if err := s.finish(ctx, p, store.StatusFailed, ""); err != nil {
			return Result{}, err
		}
		fresh := task
		return Result{Status: StatusStale, Task: &fresh, DryRun: s.dry()}, nil
	}

	// Plan.
	pl, err := s.plan(ctx, p, req, prop, action, task)
	if err != nil {
		return s.planFailed(ctx, p, err)
	}
	if pl.problem != "" {
		return s.refused(ctx, p, nil, pl.problem)
	}

	return s.execute(ctx, p, steps, pl, task)
}

// expectedFingerprint is the fingerprint the task must still have: the one after the latest ok step that recorded
// one, else the proposal's own.
func expectedFingerprint(p store.Proposal, steps []store.ApplyStep) string {
	expected := p.Fingerprint
	for _, st := range steps {
		if st.Status == store.StepOK && st.TaskFingerprintAfter != "" {
			expected = st.TaskFingerprintAfter
		}
	}
	return expected
}

// noTask lists the row kinds that have no Todoist task: no fetch, no fingerprint guard.
var noTask = map[string]bool{
	store.ProposalCapture:        true,
	store.ProposalNotesCandidate: true,
	store.ProposalBrainDump:      true,
	store.ProposalLinkEdit:       true,
	store.ProposalDeadLink:       true,
	store.ProposalOrphanNote:     true,
}

// storedProposal decodes the proposal stored in the row. The string is the refusal text, "" when the proposal is
// usable.
func storedProposal(p store.Proposal) (proposer.Proposal, string) {
	if len(p.Proposal) == 0 {
		return proposer.Proposal{}, "proposal has no stored action"
	}
	prop, err := proposer.ParseStored(p.Proposal)
	if err != nil {
		return proposer.Proposal{}, "stored proposal is invalid: " + err.Error()
	}
	return prop, ""
}

// planFailed records a failed read while planning and ends the apply as failed.
func (s *service) planFailed(ctx context.Context, p store.Proposal, err error) (Result, error) {
	if err := s.record(ctx, p, StepPlan, store.StepFailed, err.Error(), "", ""); err != nil {
		return Result{}, err
	}
	return s.failed(ctx, p, []StepResult{{Step: StepPlan, Status: store.StepFailed, Error: err.Error()}})
}

// runNoTask applies a row that has no task: a vault capture, a notes candidate or a brain dump line. A capture's
// apply writes the proposal's note and its trash button discards it; the others only add an Inbox task.
func (s *service) runNoTask(ctx context.Context, p store.Proposal, req Request) (Result, error) {
	var pl plan
	if p.Kind == store.ProposalCapture {
		switch req.Kind {
		case KindApply:
			prop, problem := storedProposal(p)
			if problem != "" {
				return s.refused(ctx, p, nil, problem)
			}
			if prop.Action != proposer.ActionNote {
				return s.refused(ctx, p, nil, fmt.Sprintf("action %q cannot be applied to a vault capture", prop.Action))
			}
			var err error
			if pl, err = s.planCapture(p, prop); err != nil {
				return s.refused(ctx, p, nil, err.Error())
			}
		case KindTrash:
			pl = plan{outcome: store.OutcomeDiscarded}
		default:
			return s.refused(ctx, p, nil, fmt.Sprintf("%q does not apply to a vault capture", req.Kind))
		}
	} else if p.Kind == store.ProposalLinkEdit || p.Kind == store.ProposalDeadLink || p.Kind == store.ProposalOrphanNote {
		if pl = s.planLink(p, req); pl.problem != "" {
			return s.refused(ctx, p, nil, pl.problem)
		}
	} else {
		if req.Kind != KindToInbox {
			return s.refused(ctx, p, nil, fmt.Sprintf("%q does not apply to this item", req.Kind))
		}
		var err error
		if pl, err = s.planToInbox(ctx, p); err != nil {
			return s.planFailed(ctx, p, err)
		}
		if pl.problem != "" {
			return s.refused(ctx, p, nil, pl.problem)
		}
	}
	steps, err := s.Store.ApplySteps(ctx, p.ID)
	if err != nil {
		return Result{}, err
	}
	return s.execute(ctx, p, steps, pl, todoist.Task{})
}

// planToInbox builds the create step of a notes candidate or brain dump line: a task in the Inbox project whose
// title is the row's raw text. A candidate links its daily note and quotes the source line.
func (s *service) planToInbox(ctx context.Context, p store.Proposal) (plan, error) {
	projects, err := s.Todoist.ListProjects(ctx)
	if err != nil {
		return plan{}, err
	}
	inboxID := ""
	for _, pr := range projects {
		if pr.InboxProject && !pr.IsArchived && !pr.IsDeleted {
			inboxID = pr.ID
		}
	}
	if inboxID == "" {
		return refuse("Inbox project not found"), nil
	}
	content := strings.TrimSpace(p.RawContent)
	if content == "" {
		return refuse("nothing to add"), nil
	}
	desc := ""
	if p.Kind == store.ProposalNotesCandidate {
		if len(p.Proposal) == 0 {
			return refuse("proposal has no stored action"), nil
		}
		var a proposer.ScannedAction
		if err := json.Unmarshal(p.Proposal, &a); err != nil {
			return refuse("stored proposal is invalid: " + err.Error()), nil
		}
		desc = "From daily note: " + s.noteURI(a.NotePath)
		if a.Quote != "" {
			desc += "\n> " + a.Quote
		}
	}
	return plan{outcome: store.OutcomeCaptured, steps: []step{s.createStep(todoist.CreateParams{
		Content: content, Description: desc, ProjectID: inboxID,
	}, "create")}}, nil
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
	pl := plan{outcome: "noted", steps: []step{write}}
	if n.Mode == proposer.NoteCreate && n.LinkFrom != nil {
		pl.steps = append(pl.steps, s.linkFromStep(n))
	}
	return pl, nil
}

// execute runs the planned steps in order, records them and finishes the claimed row.
func (s *service) execute(ctx context.Context, p store.Proposal, steps []store.ApplyStep, pl plan, task todoist.Task) (Result, error) {
	// Steps are re-planned from the live task, so a retry repeats nothing that already took effect (a move is only
	// planned when the location differs). The writes that are not idempotent carry a detail (a note append: mode
	// and path; a create: "create", or "subtask N" for a project breakout), so a step with the same name and detail
	// that was already recorded ok is not repeated.
	done := map[[2]string]bool{}
	for _, st := range steps {
		if st.Status == store.StepOK && st.Detail != "" {
			done[[2]string{st.Step, st.Detail}] = true
		}
	}
	var results []StepResult
	cur := task
	for _, st := range pl.steps {
		if st.detail != "" && done[[2]string{st.name, st.detail}] {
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
	if p.Kind == store.ProposalAssistResult {
		return s.planAssist(ctx, p, task)
	}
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
	case KindKeepNext:
		return s.planKeepNext(ctx, p, task)
	case KindResolve:
		return plan{outcome: store.OutcomeResolved, steps: []step{s.closeStep()}}, nil
	case KindComplete:
		return plan{outcome: "done_now", steps: []step{s.closeStep()}}, nil
	case KindFollowUp:
		return s.planFollowUp(ctx, req, task)
	}
	switch action {
	case proposer.ActionTrash:
		return plan{outcome: "deleted", steps: []step{s.deleteStep()}}, nil
	case proposer.ActionDoNow:
		return plan{outcome: "done_now", steps: []step{s.closeStep()}}, nil
	case proposer.ActionNote:
		return s.planNote(ctx, p, prop, task)
	case proposer.ActionSomeday:
		return s.planSomeday(ctx, task)
	default:
		pl, err := s.planTask(ctx, p, prop, task)
		if err == nil && pl.problem == "" && p.Kind == store.ProposalSomedayActivate {
			pl.outcome = store.OutcomeActivated
		}
		return pl, err
	}
}

func (s *service) closeStep() step {
	return step{
		name: StepClose,
		run: func(ctx context.Context, cur todoist.Task) (*todoist.Task, error) {
			return nil, s.Todoist.CloseTask(ctx, cur.ID)
		},
	}
}

// createStep creates a task. It returns no task, so the steps after it still see the task they started from. Its
// detail makes a retry skip it once it succeeded (a second create would duplicate the task); each create of one
// apply needs its own detail.
func (s *service) createStep(params todoist.CreateParams, detail string) step {
	return step{
		name: StepCreate, detail: detail,
		request: map[string]any{
			"content": params.Content, "description": params.Description, "project_id": params.ProjectID,
			"section_id": params.SectionID, "parent_id": params.ParentID, "labels": params.Labels,
		},
		run: func(ctx context.Context, _ todoist.Task) (*todoist.Task, error) {
			_, err := s.Todoist.CreateTask(ctx, params)
			return nil, err
		},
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

// findProject returns the live project named name, case-insensitively. An Inbox project matches proposer.InboxProject.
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

// liveHolders lists the open tasks of the project (name as projectName returns it) that hold next, other than self.
func (s *service) liveHolders(ctx context.Context, projectID, name, self string) ([]proposer.TaskRef, error) {
	tasks, err := s.Todoist.ListTasks(ctx, todoist.TaskQuery{ProjectID: projectID})
	if err != nil {
		return nil, err
	}
	subtask := slices.Contains(s.SubtaskProjects, name)
	var out []proposer.TaskRef
	for _, t := range tasks {
		if t.ID == self || t.Checked || t.IsDeleted || !todoist.IsNextHolder(t, subtask) {
			continue
		}
		out = append(out, proposer.TaskRef{ID: t.ID, Content: t.Content, WaitingFor: slices.Contains(t.Labels, proposer.LabelWaitingFor)})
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
	if prop.Due != nil && task.Recurring() {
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
	// The live name of the target project, as liveHolders and SubtaskProjects expect it.
	liveTargetName := projectName(projects, targetID)
	if problem := proposer.CheckRules(prop, proposer.RuleState{}); problem != "" {
		return refuse(problem), nil
	}
	if prop.Next {
		holders, err := s.liveHolders(ctx, targetID, liveTargetName, task.ID)
		if err != nil {
			return plan{}, err
		}
		if problem := proposer.CheckNext(targetName, false, holders); problem != "" {
			return refuse(problem), nil
		}
	}
	if len(prop.Labels) > 0 {
		l, err := s.unknownLabel(ctx, prop.Labels)
		if err != nil {
			return plan{}, err
		}
		if l != "" {
			return refuse("unknown label " + l), nil
		}
	}

	var pl plan
	pl.outcome = "filed"
	// The note goes first: when the write fails nothing in Todoist changes, and when a later Todoist step fails the
	// retry does not repeat the write (see the skip by detail in execute).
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
		body, err := s.noteBody(ctx, p, *n, task, projectName(projects, task.ProjectID))
		if err != nil {
			write.err = err
		} else {
			s.bindNote(&write, n, body)
		}
		pl.steps = append(pl.steps, write)
		if n.Mode == proposer.NoteCreate && n.LinkFrom != nil {
			pl.steps = append(pl.steps, s.linkFromStep(n))
		}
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
	if prop.Action == proposer.ActionProject {
		subtasks, err := s.subtaskSteps(ctx, prop, task, targetID, liveTargetName)
		if err != nil {
			return plan{}, err
		}
		pl.steps = append(pl.steps, subtasks...)
	}
	return pl, nil
}

// subtaskSteps creates the breakout of a project proposal as subtasks of the filed task, in order. The first one
// gets next when the project takes a next holder and has none. targetName is the project name as projectName
// returns it.
func (s *service) subtaskSteps(ctx context.Context, prop proposer.Proposal, task todoist.Task, targetID, targetName string) ([]step, error) {
	firstNext := false
	// Subtasks of a subtask project never hold next.
	if !slices.Contains(s.SubtaskProjects, targetName) {
		holders, err := s.liveHolders(ctx, targetID, targetName, task.ID)
		if err != nil {
			return nil, err
		}
		firstNext = proposer.CheckNext(targetName, false, holders) == ""
	}
	steps := make([]step, 0, len(prop.FirstActions))
	for i, a := range prop.FirstActions {
		params := todoist.CreateParams{Content: strings.TrimSpace(a), ParentID: task.ID}
		if i == 0 && firstNext {
			params.Labels = []string{proposer.LabelNext}
		}
		steps = append(steps, s.createStep(params, fmt.Sprintf("subtask %d", i+1)))
	}
	return steps, nil
}

// obsidianEscape percent-encodes a query value with %20 for spaces, as Obsidian expects.
func obsidianEscape(x string) string { return strings.ReplaceAll(url.QueryEscape(x), "+", "%20") }

// noteURI is the Obsidian link to a vault note: vault name and the path without .md, percent-encoded.
func (s *service) noteURI(path string) string {
	return "obsidian://open?vault=" + obsidianEscape(s.ObsidianVaultName) + "&file=" + obsidianEscape(strings.TrimSuffix(path, ".md"))
}

func (s *service) planSomeday(ctx context.Context, task todoist.Task) (plan, error) {
	if task.Recurring() {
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
	if p.Kind != store.ProposalNextCoverage || p.TodoistProjectID == "" {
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
	holders, err := s.liveHolders(ctx, task.ProjectID, name, task.ID)
	if err != nil {
		return plan{}, err
	}
	if problem := proposer.CheckNext(name, slices.Contains(task.Labels, proposer.LabelWaitingFor), holders); problem != "" {
		return refuse(problem), nil
	}
	labels := todoist.NormalizeLabels(append(slices.Clone(task.Labels), proposer.LabelNext))
	return plan{outcome: store.OutcomeNextSet, steps: []step{s.updateStep(
		todoist.UpdateParams{Labels: &labels},
		map[string]any{"task_id": task.ID, "labels": labels},
	)}}, nil
}

// planKeepNext keeps next on the chosen task of a next_multiple row and takes it off the other holders the sweep
// counted, which the row stores. Tasks the sweep did not count (Clients customer-build subtasks) are never touched.
func (s *service) planKeepNext(_ context.Context, p store.Proposal, task todoist.Task) (plan, error) {
	if p.Kind != store.ProposalNextMultiple || p.TodoistProjectID == "" {
		return refuse("keep_next needs a next-multiple item with a project"), nil
	}
	if task.ProjectID != p.TodoistProjectID {
		return refuse("the chosen task is not in the project"), nil
	}
	if !slices.Contains(task.Labels, proposer.LabelNext) {
		return refuse("the chosen task no longer has next"), nil
	}
	var stored struct {
		Holders []string `json:"holders"`
	}
	if len(p.Proposal) > 0 {
		if err := json.Unmarshal(p.Proposal, &stored); err != nil {
			return plan{}, fmt.Errorf("decode next-multiple item: %w", err)
		}
	}
	if len(stored.Holders) == 0 {
		return refuse("this item predates holder tracking; take next off the others by hand or run a new weekly review"), nil
	}
	pl := plan{outcome: store.OutcomeNextSet}
	for _, id := range stored.Holders {
		if id != task.ID {
			pl.steps = append(pl.steps, s.unNextStep(id, p.TodoistProjectID))
		}
	}
	return pl, nil
}

// unNextStep takes next off a task. The task is read again first: a holder that is gone, lost next or moved out of
// the project meanwhile needs no write. It returns no task, so the keeper stays the current task.
func (s *service) unNextStep(id, projectID string) step {
	return step{
		name: StepUpdate, detail: "unnext " + id,
		request: map[string]any{"task_id": id, "remove_label": proposer.LabelNext},
		run: func(ctx context.Context, _ todoist.Task) (*todoist.Task, error) {
			t, err := s.Todoist.GetTask(ctx, id)
			if errors.Is(err, todoist.ErrNotFound) {
				return nil, nil
			}
			if err != nil {
				return nil, err
			}
			if t.Checked || t.IsDeleted || t.ProjectID != projectID || !slices.Contains(t.Labels, proposer.LabelNext) {
				return nil, nil
			}
			labels := slices.DeleteFunc(todoist.NormalizeLabels(t.Labels), func(l string) bool {
				return l == proposer.LabelNext || l == proposer.LabelEn
			})
			_, err = s.Todoist.UpdateTask(ctx, t, todoist.UpdateParams{Labels: &labels})
			return nil, err
		},
	}
}

// unknownLabel returns the first of labels that is not a live Todoist label, "" when all exist.
func (s *service) unknownLabel(ctx context.Context, labels []string) (string, error) {
	known, err := s.Todoist.ListLabels(ctx)
	if err != nil {
		return "", err
	}
	for _, l := range labels {
		if !slices.ContainsFunc(known, func(k todoist.Label) bool { return k.Name == l }) {
			return l, nil
		}
	}
	return "", nil
}

// planFollowUp creates req.Text as a task next to the waiting task, in its project and section, then closes the
// waiting task.
func (s *service) planFollowUp(ctx context.Context, req Request, task todoist.Task) (plan, error) {
	labels := todoist.NormalizeLabels(req.Labels)
	if slices.Contains(labels, proposer.LabelEn) {
		return refuse("label en is not allowed"), nil
	}
	if l, err := s.unknownLabel(ctx, labels); err != nil {
		return plan{}, err
	} else if l != "" {
		return refuse("unknown label " + l), nil
	}
	if slices.Contains(labels, proposer.LabelNext) {
		if slices.Contains(labels, proposer.LabelWaitingFor) {
			return refuse("next and waiting_for cannot go together"), nil
		}
		projects, err := s.Todoist.ListProjects(ctx)
		if err != nil {
			return plan{}, err
		}
		name := projectName(projects, task.ProjectID)
		holders, err := s.liveHolders(ctx, task.ProjectID, name, "")
		if err != nil {
			return plan{}, err
		}
		if problem := proposer.CheckNext(name, false, holders); problem != "" {
			return refuse(problem), nil
		}
	}
	desc := "Follow-up of: " + task.Content
	if task.Description != "" {
		desc += "\n\n" + task.Description
	}
	return plan{outcome: store.OutcomeFollowedUp, steps: []step{
		s.createStep(todoist.CreateParams{
			Content: strings.TrimSpace(req.Text), Description: desc, ProjectID: task.ProjectID, SectionID: task.SectionID, Labels: labels,
		}, "create"),
		s.closeStep(),
	}}, nil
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
	if body, err := s.noteActionBody(ctx, p, *n, task); err != nil {
		write.err = err
	} else {
		s.bindNote(&write, n, body)
	}
	pl := plan{outcome: "noted", steps: []step{write}}
	if n.Mode == proposer.NoteCreate && n.LinkFrom != nil {
		pl.steps = append(pl.steps, s.linkFromStep(n))
	}
	pl.steps = append(pl.steps, s.deleteStep())
	return pl, nil
}

// noteActionBody is noteBody for a note action: only a created note names the task's project.
func (s *service) noteActionBody(ctx context.Context, p store.Proposal, n proposer.NoteProposal, task todoist.Task) (string, error) {
	project := ""
	if n.Mode == proposer.NoteCreate {
		projects, err := s.Todoist.ListProjects(ctx)
		if err != nil {
			return "", fmt.Errorf("read projects: %w", err)
		}
		project = projectName(projects, task.ProjectID)
	}
	return s.noteBody(ctx, p, n, task, project)
}

// checkNote refuses a note whose path or mode the vault writer would not take.
func checkNote(n *proposer.NoteProposal) error {
	if err := vault.CheckPath(n.Path); err != nil {
		return fmt.Errorf("note path: %w", err)
	}
	if n.Mode != proposer.NoteCreate && n.Mode != proposer.NoteAppend {
		return fmt.Errorf("note mode %q is not create or append", n.Mode)
	}
	if n.LinkFrom != nil && n.Mode != proposer.NoteCreate {
		return errors.New("note link_from is only valid for create")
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

// linkFromStep appends a bullet link to the new note n at the end of its hub note n.LinkFrom. It follows n's write
// step. The note name is safe to link by basename because validation keeps a new note's basename unique.
func (s *service) linkFromStep(n *proposer.NoteProposal) step {
	return s.appendLinkStep(*n.LinkFrom, n.Path, strings.TrimSuffix(n.Path[strings.LastIndex(n.Path, "/")+1:], ".md"))
}

// appendLinkStep is the write_note step that appends "- [[name]]" to the hub note; target is the path it links to.
func (s *service) appendLinkStep(hub, target, name string) step {
	st := step{
		name: StepWriteNote, detail: "link " + hub + " -> " + target,
		request: map[string]any{"path": hub, "mode": vault.ModeAppend, "link_to": target},
	}
	if err := vault.CheckPath(hub); err != nil {
		st.err = fmt.Errorf("link_from: %w", err)
		return st
	}
	req := vault.NoteRequest{Path: hub, Mode: vault.ModeAppend, Body: "- " + vault.FormatWikiLink(name, "", "", false)}
	st.run = func(context.Context, todoist.Task) (*todoist.Task, error) {
		return nil, s.Vault.WriteNote(req)
	}
	return st
}

// rewriteStep is the write_note step that applies link edits to the note p in place.
func (s *service) rewriteStep(p string, edits []vault.LinkEdit) step {
	st := step{name: StepWriteNote, detail: "rewrite " + p, request: map[string]any{"path": p, "mode": "rewrite", "edits": edits}}
	if err := vault.CheckPath(p); err != nil {
		st.err = fmt.Errorf("note path: %w", err)
		return st
	}
	st.run = func(context.Context, todoist.Task) (*todoist.Task, error) {
		return nil, s.Vault.RewriteNote(p, func(cur string) (string, error) { return vault.ApplyEdits(cur, edits) })
	}
	return st
}

// planLink builds the steps of a weekly link row: link_edit (a fix that needs no choice), dead_link (relink to one
// of its options, or unlink) and orphan_note (link it from one of its hubs).
func (s *service) planLink(p store.Proposal, req Request) plan {
	invalid := func(err error) plan { return refuse("stored proposal is invalid: " + err.Error()) }
	switch {
	case p.Kind == store.ProposalLinkEdit && req.Kind == KindLinkEdit:
		var ne vault.NoteEdits
		if err := json.Unmarshal(p.Proposal, &ne); err != nil {
			return invalid(err)
		}
		return plan{outcome: store.OutcomeLinked, steps: []step{s.rewriteStep(ne.Path, ne.Edits)}}
	case p.Kind == store.ProposalDeadLink && (req.Kind == KindRelink || req.Kind == KindUnlink):
		var d vault.DeadLink
		if err := json.Unmarshal(p.Proposal, &d); err != nil {
			return invalid(err)
		}
		edit := vault.LinkEdit{Start: d.Link.Start, End: d.Link.End, Old: d.Old}
		outcome := store.OutcomeLinked
		if req.Kind == KindUnlink {
			edit.New, edit.Why, outcome = d.Link.Display(), "unlink", store.OutcomeUnlinked
		} else {
			i := slices.IndexFunc(d.Options, func(o vault.LinkOption) bool { return o.Path == req.NotePath })
			if i < 0 {
				return refuse("that note is not one of the options")
			}
			opt := d.Options[i]
			alias := d.Link.Alias
			if alias == "" && d.Link.Target != opt.Name {
				alias = d.Link.Target
			}
			edit.New, edit.Why = vault.FormatWikiLink(opt.Name, d.Link.Heading, alias, d.Link.Embed), "relink"
		}
		return plan{outcome: outcome, steps: []step{s.rewriteStep(d.Path, []vault.LinkEdit{edit})}}
	case p.Kind == store.ProposalOrphanNote && req.Kind == KindLinkFrom:
		var o vault.Orphan
		if err := json.Unmarshal(p.Proposal, &o); err != nil {
			return invalid(err)
		}
		if !slices.ContainsFunc(o.Hubs, func(h vault.LinkOption) bool { return h.Path == req.NotePath }) {
			return refuse("that note is not one of the options")
		}
		return plan{outcome: store.OutcomeLinked, steps: []step{s.appendLinkStep(req.NotePath, o.Path, o.Name)}}
	}
	return refuse(fmt.Sprintf("%q does not apply to this item", req.Kind))
}

// noteBody builds the text written to the vault: the proposal's body, the task description, every comment and the
// raw capture. For create it fills the note template.
func (s *service) noteBody(ctx context.Context, p store.Proposal, n proposer.NoteProposal, task todoist.Task, project string) (string, error) {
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
	return vault.RenderNote(refs.NoteTemplate, vault.NoteFields{
		Title: n.Title, Created: s.Now(), Source: p.RawContent, Project: project, Notes: notes,
	})
}
