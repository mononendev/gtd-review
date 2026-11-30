package apply

import (
	"context"
	"errors"
	"fmt"

	"github.com/mononendev/gtd-review/internal/store"
	"github.com/mononendev/gtd-review/internal/todoist"
)

// StepComment is the apply_steps.step value of a task comment.
const StepComment = "comment"

// Comment adds a comment to the proposal's task and records it as a `comment` step of the proposal. A task that is
// gone (deleted, completed, or unknown) records nothing and reports gone. In dry-run it logs what it would write and
// records a dry_run step. A Todoist failure is recorded and returned as a failed StepResult; err is for the database.
//
// The comment changes the task's note count, so the step records the new fingerprint when the task still matched the
// proposal's last fingerprint before it; otherwise it records none and the stale guard keeps comparing with the
// older one.
func (s *service) Comment(ctx context.Context, proposalID int64, text string) (StepResult, bool, error) {
	p, err := s.Store.GetProposal(ctx, proposalID)
	if err != nil {
		return StepResult{}, false, err
	}
	task, err := s.Todoist.GetTask(ctx, p.TodoistTaskID)
	switch {
	case errors.Is(err, todoist.ErrNotFound) || (err == nil && (task.Checked || task.IsDeleted)):
		return StepResult{}, true, nil
	case err != nil:
		return s.commentFailed(ctx, p, fmt.Errorf("fetch task: %w", err))
	}
	if s.dry() {
		s.Logger.Info("dry-run step", "proposal_id", p.ID, "step", StepComment, "request", map[string]any{"task_id": task.ID, "content": text})
		if err := s.record(ctx, p, StepComment, store.StepDryRun, "", "", ""); err != nil {
			return StepResult{}, false, err
		}
		return StepResult{Step: StepComment, Status: store.StepDryRun}, false, nil
	}
	expected, err := s.Store.LastFingerprint(ctx, p.ID)
	if err != nil {
		return StepResult{}, false, err
	}
	matched := todoist.Fingerprint(task) == expected
	if _, err := s.Todoist.CreateComment(ctx, task.ID, text); err != nil {
		if errors.Is(err, todoist.ErrNotFound) {
			return StepResult{}, true, nil
		}
		return s.commentFailed(ctx, p, err)
	}
	fp := ""
	if matched {
		if fresh, err := s.Todoist.GetTask(ctx, task.ID); err != nil {
			s.Logger.Warn("apply: re-fetch after comment", "task_id", task.ID, "err", err)
		} else {
			fp = todoist.Fingerprint(fresh)
		}
	}
	if err := s.record(ctx, p, StepComment, store.StepOK, "", fp, ""); err != nil {
		return StepResult{}, false, err
	}
	return StepResult{Step: StepComment, Status: store.StepOK}, false, nil
}

func (s *service) commentFailed(ctx context.Context, p store.Proposal, cause error) (StepResult, bool, error) {
	if err := s.record(ctx, p, StepComment, store.StepFailed, cause.Error(), "", ""); err != nil {
		return StepResult{}, false, err
	}
	return StepResult{Step: StepComment, Status: store.StepFailed, Error: cause.Error()}, false, nil
}
