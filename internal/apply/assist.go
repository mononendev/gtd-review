package apply

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/mononendev/gtd-review/internal/assist"
	"github.com/mononendev/gtd-review/internal/proposer"
	"github.com/mononendev/gtd-review/internal/store"
	"github.com/mononendev/gtd-review/internal/todoist"
	"github.com/mononendev/gtd-review/internal/vault"
)

// profileHeader starts the profile note when the first facts create it.
const profileHeader = "# Profile\n\nFacts the user gave to assist sessions. Edit freely.\n\n"

// planAssist builds the steps of an assist result: vault note, profile facts, task description link, subtasks and
// comment, in that order, so that a failed vault write leaves Todoist unchanged. A non-nil error is a failed read.
func (s *service) planAssist(ctx context.Context, p store.Proposal, task todoist.Task) (plan, error) {
	r, err := assist.Parse([]byte(p.Proposal))
	if err == nil {
		err = r.Validate()
	}
	if err != nil {
		return refuse("assist result is invalid: " + err.Error()), nil
	}
	steps, err := s.Store.ApplySteps(ctx, p.ID)
	if err != nil {
		return plan{}, err
	}
	pl := plan{outcome: store.OutcomeAssisted}
	noteLink := ""
	if n := r.Note; n != nil {
		if err := checkNote(n); err != nil {
			return refuse(err.Error()), nil
		}
		write := s.noteStep(n)
		// A retry after the write succeeded must not trip over its own note; execute skips that step.
		if !wroteOK(steps, write) {
			exists, err := s.Vault.Exists(n.Path)
			if err != nil {
				return plan{}, err
			}
			switch {
			case n.Mode == proposer.NoteCreate && exists:
				return refuse(fmt.Sprintf("note %s already exists", n.Path)), nil
			case n.Mode == proposer.NoteAppend && !exists:
				return refuse(fmt.Sprintf("note %s does not exist", n.Path)), nil
			}
		}
		body := strings.TrimRight(n.Body, "\n") + "\n"
		if n.Mode == proposer.NoteCreate {
			refs, err := s.Vault.References()
			if err != nil {
				return plan{}, err
			}
			projects, err := s.Todoist.ListProjects(ctx)
			if err != nil {
				return plan{}, fmt.Errorf("read projects: %w", err)
			}
			body, err = vault.RenderNote(refs.NoteTemplate, vault.NoteFields{
				Title: n.Title, Created: s.Now(), Source: task.Content, SourceName: "omp assist",
				Project: projectName(projects, task.ProjectID), Notes: strings.TrimRight(n.Body, "\n"),
			})
			if err != nil {
				write.err = err
			}
		}
		s.bindNote(&write, n, body)
		pl.steps = append(pl.steps, write)
		noteLink = s.noteURI(n.Path)
	}
	if len(r.ProfileFacts) > 0 {
		exists, err := s.Vault.Exists(assist.ProfileNotePath)
		if err != nil {
			return plan{}, err
		}
		bullets := "- " + strings.Join(r.ProfileFacts, "\n- ")
		req := vault.NoteRequest{Path: assist.ProfileNotePath, Mode: proposer.NoteAppend, Body: bullets}
		if !exists {
			req = vault.NoteRequest{Path: assist.ProfileNotePath, Mode: proposer.NoteCreate, Title: "Profile", Body: profileHeader + bullets}
		}
		pl.steps = append(pl.steps, step{
			name: StepWriteNote, detail: "profile " + assist.ProfileNotePath,
			request: map[string]any{"path": req.Path, "mode": req.Mode, "body": req.Body},
			run: func(context.Context, todoist.Task) (*todoist.Task, error) {
				return nil, s.Vault.WriteNote(req)
			},
		})
	}
	if noteLink != "" {
		d := strings.TrimRight(task.Description, "\n")
		if !strings.Contains(d, noteLink) {
			if d != "" {
				d += "\n\n"
			}
			d += noteLink
			pl.steps = append(pl.steps, s.updateStep(todoist.UpdateParams{Description: &d}, map[string]any{"task_id": task.ID, "description": d}))
		}
	}
	for i, a := range r.Subtasks {
		pl.steps = append(pl.steps, s.createStep(todoist.CreateParams{Content: strings.TrimSpace(a), ParentID: task.ID}, fmt.Sprintf("assist subtask %d", i+1)))
	}
	if r.Comment != nil {
		text := *r.Comment
		if noteLink != "" {
			text += "\n\nNote: " + noteLink
		}
		pl.steps = append(pl.steps, step{
			name: StepComment, detail: "assist comment",
			request: map[string]any{"task_id": task.ID, "content": text},
			run: func(ctx context.Context, cur todoist.Task) (*todoist.Task, error) {
				_, err := s.Todoist.CreateComment(ctx, cur.ID, text)
				return nil, err
			},
		})
	}
	return pl, nil
}

// wroteOK reports whether an earlier attempt already recorded st (same name and detail) as ok.
func wroteOK(steps []store.ApplyStep, st step) bool {
	return slices.ContainsFunc(steps, func(r store.ApplyStep) bool {
		return r.Status == store.StepOK && r.Step == st.name && r.Detail == st.detail
	})
}
