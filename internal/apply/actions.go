package apply

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/mononendev/gtd-review/internal/proposer"
	"github.com/mononendev/gtd-review/internal/store"
	"github.com/mononendev/gtd-review/internal/todoist"
)

// chatResolved is what an action's project and section names resolve to.
type chatResolved struct {
	projectID string
	sectionID string
}

// runActions applies an approved chat plan: the actions Alex saw, in order, on the item's own task(s), their
// subtasks and new tasks. Each action has its own detail, so a retry skips the ones that already succeeded. Each
// target task must be unchanged since the plan was made, unless an earlier action of this plan already wrote to it.
func (s *service) runActions(ctx context.Context, p store.Proposal, req Request) (Result, error) {
	cp, err := s.Store.GetChatPlan(ctx, req.ChatPlanID)
	if errors.Is(err, store.ErrNotFound) || (err == nil && cp.ProposalID != p.ID) {
		return s.refused(ctx, p, nil, "chat plan not found")
	}
	if err != nil {
		return Result{}, err
	}
	var actions []proposer.ChatAction
	if err := json.Unmarshal(cp.Actions, &actions); err != nil {
		return s.refused(ctx, p, nil, "chat plan not found")
	}
	if len(actions) == 0 {
		return s.refused(ctx, p, nil, "this plan has no Todoist actions")
	}
	for n, a := range actions {
		if !slices.Contains(proposer.ChatTaskOps, a.Type) {
			return s.refused(ctx, p, nil, "this plan has no Todoist actions")
		}
		if problem := checkChatAction(n+1, a); problem != "" {
			return s.refused(ctx, p, nil, problem)
		}
	}

	steps, err := s.Store.ApplySteps(ctx, p.ID)
	if err != nil {
		return Result{}, err
	}
	detail := func(n int) string { return fmt.Sprintf("chat %d action %d", cp.ID, n) }
	isDone := func(n int) bool {
		return slices.ContainsFunc(steps, func(st store.ApplyStep) bool { return st.Status == store.StepOK && st.Detail == detail(n) })
	}
	touched := map[string]bool{} // targets an earlier action of this plan already wrote to
	var targets []string         // distinct targets of the actions still to run, in order
	for i, a := range actions {
		if a.TaskID == nil {
			continue
		}
		id := *a.TaskID
		if isDone(i + 1) {
			touched[id] = true
		} else if !slices.Contains(targets, id) {
			targets = append(targets, id)
		}
	}

	// Fetch and guard.
	live := map[string]todoist.Task{}
	for _, id := range targets {
		t, err := s.Todoist.GetTask(ctx, id)
		switch {
		case todoist.IsGone(t, err):
			return s.refused(ctx, p, nil, fmt.Sprintf("task %s is gone in Todoist", id))
		case err != nil:
			if err := s.record(ctx, p, StepFetch, store.StepFailed, err.Error(), "", ""); err != nil {
				return Result{}, err
			}
			return s.failed(ctx, p, []StepResult{{Step: StepFetch, Status: store.StepFailed, Error: err.Error()}})
		}
		if !touched[id] && todoist.Fingerprint(t) != cp.TaskFingerprints[id] {
			return s.refused(ctx, p, nil, fmt.Sprintf("%q changed in Todoist after this plan; reply again for a new one", t.Content))
		}
		live[id] = t
	}

	// Resolve project, section and label names against live data.
	var projects []todoist.Project
	resolved := map[int]chatResolved{}
	sections := map[string][]todoist.Section{}
	for i, a := range actions {
		if isDone(i + 1) {
			continue
		}
		if len(a.Labels) > 0 && (a.Type == proposer.ChatOpAddLabels || a.Type == proposer.ChatOpCreateTask) {
			l, err := s.unknownLabel(ctx, a.Labels)
			if err != nil {
				return s.planFailed(ctx, p, err)
			}
			if l != "" {
				return s.refused(ctx, p, nil, fmt.Sprintf("label %q does not exist", l))
			}
		}
		if a.Type != proposer.ChatOpMove && a.Type != proposer.ChatOpCreateTask {
			continue
		}
		if projects == nil {
			if projects, err = s.Todoist.ListProjects(ctx); err != nil {
				return s.planFailed(ctx, p, err)
			}
		}
		name := proposer.InboxProject
		if a.Project != nil {
			name = *a.Project
		}
		pr, ok := findProject(projects, name)
		if !ok {
			return s.refused(ctx, p, nil, fmt.Sprintf("unknown project %q", name))
		}
		r := chatResolved{projectID: pr.ID}
		if a.Section != nil {
			secs, cached := sections[pr.ID]
			if !cached {
				if secs, err = s.Todoist.ListSections(ctx, pr.ID); err != nil {
					return s.planFailed(ctx, p, err)
				}
				sections[pr.ID] = secs
			}
			i := slices.IndexFunc(secs, func(sec todoist.Section) bool {
				return !sec.IsArchived && !sec.IsDeleted && strings.EqualFold(sec.Name, *a.Section)
			})
			if i < 0 {
				return s.refused(ctx, p, nil, fmt.Sprintf("section %q not found in %q", *a.Section, name))
			}
			r.sectionID = secs[i].ID
		}
		resolved[i] = r
	}

	var built []step
	for i, a := range actions {
		if !isDone(i + 1) {
			built = append(built, s.chatStep(p, a, detail(i+1), resolved[i]))
		}
	}
	rowTask := todoist.Task{}
	if t, ok := live[p.TodoistTaskID]; ok && p.TodoistTaskID != "" {
		rowTask = t
	}
	return s.execute(ctx, p, steps, plan{steps: built, outcome: store.OutcomeActioned}, rowTask)
}

// checkChatAction refuses an action with a missing or malformed field; the proposer's validation already prevents
// these, so a refusal means the stored plan is damaged. n is the 1-based action number.
func checkChatAction(n int, a proposer.ChatAction) string {
	bad := func(what string) string { return fmt.Sprintf("action %d (%s) has no %s", n, a.Type, what) }
	text := a.Text != nil && strings.TrimSpace(*a.Text) != ""
	if a.Type != proposer.ChatOpCreateTask && (a.TaskID == nil || *a.TaskID == "") {
		return bad("task")
	}
	switch a.Type {
	case proposer.ChatOpSetDue:
		if a.Date == nil {
			return bad("date")
		}
		if _, err := time.Parse("2006-01-02", *a.Date); err != nil {
			return fmt.Sprintf("action %d: date %q is not YYYY-MM-DD", n, *a.Date)
		}
	case proposer.ChatOpSetPriority:
		if a.Priority == nil {
			return bad("priority")
		}
		if _, ok := todoist.PriorityToAPI(*a.Priority); !ok {
			return fmt.Sprintf("action %d: priority %q is not p1..p4", n, *a.Priority)
		}
	case proposer.ChatOpAddLabels, proposer.ChatOpRemoveLabels:
		if len(a.Labels) == 0 {
			return bad("labels")
		}
	case proposer.ChatOpMove:
		if a.Project == nil {
			return bad("project")
		}
	case proposer.ChatOpRename, proposer.ChatOpComment, proposer.ChatOpCreateSubtask, proposer.ChatOpCreateTask:
		if !text {
			return bad("text")
		}
	case proposer.ChatOpSetDescription:
		if a.Text == nil {
			return bad("text")
		}
	}
	return ""
}

// chatStep builds the step of one action. Its run reads the target again, so it works on what earlier steps left.
func (s *service) chatStep(p store.Proposal, a proposer.ChatAction, detail string, r chatResolved) step {
	id := ""
	if a.TaskID != nil {
		id = *a.TaskID
	}
	text := ""
	if a.Text != nil {
		text = strings.TrimSpace(*a.Text)
	}
	request := map[string]any{"type": a.Type, "task_id": id}
	// onRow: the step reports the task after its write to the row's own task, so the recorded fingerprint follows it.
	onRow := id != "" && id == p.TodoistTaskID
	// target runs write on the freshly read task. The returned task is kept only for a write that leaves the task.
	target := func(name string, keep bool, write func(ctx context.Context, t todoist.Task) (*todoist.Task, error)) step {
		return step{name: name, detail: detail, request: request,
			run: func(ctx context.Context, _ todoist.Task) (*todoist.Task, error) {
				t, err := s.Todoist.GetTask(ctx, id)
				if todoist.IsGone(t, err) {
					return nil, fmt.Errorf("task %s is gone in Todoist", id)
				}
				if err != nil {
					return nil, err
				}
				got, err := write(ctx, t)
				if err != nil {
					return nil, err
				}
				if !keep || !onRow {
					return nil, nil
				}
				return got, nil
			}}
	}
	// writes: a write that returns no task; the row's task is read again for the fingerprint.
	reread := func(ctx context.Context) *todoist.Task {
		if !onRow {
			return nil
		}
		t, err := s.Todoist.GetTask(ctx, id)
		if err != nil {
			return nil // the write took effect; only the recorded fingerprint is lost
		}
		return &t
	}
	returned := func(t todoist.Task, err error) (*todoist.Task, error) {
		if err != nil {
			return nil, err
		}
		return &t, nil
	}
	update := func(params todoist.UpdateParams) step {
		return target(StepUpdate, true, func(ctx context.Context, t todoist.Task) (*todoist.Task, error) {
			return returned(s.Todoist.UpdateTask(ctx, t, params))
		})
	}

	switch a.Type {
	case proposer.ChatOpSetDue:
		request["due_date"] = *a.Date
		return target(StepUpdateDue, true, func(ctx context.Context, t todoist.Task) (*todoist.Task, error) {
			return returned(s.Todoist.UpdateDue(ctx, t, *a.Date))
		})
	case proposer.ChatOpClearDue:
		request["clear_due"] = true
		return update(todoist.UpdateParams{ClearDue: true})
	case proposer.ChatOpComplete:
		return target(StepClose, false, func(ctx context.Context, t todoist.Task) (*todoist.Task, error) {
			return nil, s.Todoist.CloseTask(ctx, t.ID)
		})
	case proposer.ChatOpDelete:
		return target(StepDelete, false, func(ctx context.Context, t todoist.Task) (*todoist.Task, error) {
			return nil, s.Todoist.DeleteTask(ctx, t.ID)
		})
	case proposer.ChatOpSetPriority:
		prio, _ := todoist.PriorityToAPI(*a.Priority)
		request["priority"] = *a.Priority
		return update(todoist.UpdateParams{Priority: &prio})
	case proposer.ChatOpAddLabels, proposer.ChatOpRemoveLabels:
		request["labels"] = a.Labels
		add := a.Type == proposer.ChatOpAddLabels
		return target(StepUpdate, true, func(ctx context.Context, t todoist.Task) (*todoist.Task, error) {
			labels := slices.Clone(t.Labels)
			if add {
				for _, l := range a.Labels {
					if !slices.Contains(labels, l) {
						labels = append(labels, l)
					}
				}
			} else {
				labels = slices.DeleteFunc(labels, func(l string) bool { return slices.Contains(a.Labels, l) })
			}
			if len(labels) == len(t.Labels) {
				return &t, nil // nothing to change: add only grows the list and remove only shrinks it
			}
			return returned(s.Todoist.UpdateTask(ctx, t, todoist.UpdateParams{Labels: &labels}))
		})
	case proposer.ChatOpMove:
		request["project_id"], request["section_id"] = r.projectID, r.sectionID
		return target(StepMove, true, func(ctx context.Context, t todoist.Task) (*todoist.Task, error) {
			if t.ProjectID == r.projectID && t.SectionID == r.sectionID {
				return &t, nil // already there
			}
			mv := todoist.MoveParams{ProjectID: r.projectID}
			if r.sectionID != "" {
				mv = todoist.MoveParams{SectionID: r.sectionID}
			}
			return returned(s.Todoist.MoveTask(ctx, t.ID, mv))
		})
	case proposer.ChatOpRename:
		request["content"] = text
		return update(todoist.UpdateParams{Content: &text})
	case proposer.ChatOpSetDescription:
		desc := *a.Text
		request["description"] = desc
		return update(todoist.UpdateParams{Description: &desc})
	case proposer.ChatOpComment:
		request["comment"] = text
		return target(StepComment, true, func(ctx context.Context, t todoist.Task) (*todoist.Task, error) {
			if _, err := s.Todoist.CreateComment(ctx, t.ID, text); err != nil {
				return nil, err
			}
			return reread(ctx), nil
		})
	case proposer.ChatOpCreateSubtask:
		request["content"] = text
		return target(StepCreate, true, func(ctx context.Context, t todoist.Task) (*todoist.Task, error) {
			if _, err := s.Todoist.CreateTask(ctx, todoist.CreateParams{Content: text, ParentID: t.ID}); err != nil {
				return nil, err
			}
			return reread(ctx), nil
		})
	default: // create_task
		return s.createStep(todoist.CreateParams{Content: text, ProjectID: r.projectID, SectionID: r.sectionID, Labels: a.Labels}, detail)
	}
}
