package proposer

import (
	"fmt"
	"slices"
	"strings"
)

// ValidationContext is the live data a proposal is checked against.
type ValidationContext struct {
	Projects   []ProjectInfo
	Labels     []string        // live Todoist labels; see ProposalLabels
	PlanDirs   []string        // allowed plan_dir values; empty means plan_dir must be null
	Candidates []NoteCandidate // this item's candidate notes
	// NoteExists reports whether a vault-relative path exists (create needs it absent, append present).
	NoteExists func(path string) bool
}

// Validation builds the context for one item from the review's prompt context.
func (pc PromptContext) Validation(candidates []NoteCandidate, noteExists func(string) bool) ValidationContext {
	return ValidationContext{
		Projects:   pc.Projects,
		Labels:     pc.Labels,
		PlanDirs:   pc.PlanDirs,
		Candidates: candidates,
		NoteExists: noteExists,
	}
}

// Canonicalize rewrites project, section and label names that differ from the live ones only in case to the live
// spelling (a structured-output enum can drift in capitalization). Unknown names are left for Validate to reject.
// It returns a copy; p is not changed.
func Canonicalize(p Proposal, vc ValidationContext) Proposal {
	pi := -1
	if p.Project != nil {
		pi = slices.IndexFunc(vc.Projects, func(x ProjectInfo) bool { return strings.EqualFold(x.Name, *p.Project) })
		if pi >= 0 {
			p.Project = ptrTo(vc.Projects[pi].Name)
		}
	}
	if p.Section != nil && pi >= 0 {
		secs := vc.Projects[pi].Sections
		if i := slices.IndexFunc(secs, func(s string) bool { return strings.EqualFold(s, *p.Section) }); i >= 0 {
			p.Section = ptrTo(secs[i])
		}
	}
	if len(p.Labels) > 0 {
		allowed := ProposalLabels(vc.Labels)
		labels := make([]string, len(p.Labels))
		for i, l := range p.Labels {
			labels[i] = l
			if j := slices.IndexFunc(allowed, func(a string) bool { return strings.EqualFold(a, l) }); j >= 0 {
				labels[i] = allowed[j]
			}
		}
		p.Labels = labels
	}
	return p
}

func ptrTo[T any](v T) *T { return &v }

func blank(s *string) bool { return s == nil || strings.TrimSpace(*s) == "" }

// Validate checks a proposal against the contract and live data. It rejects and never repairs: the error text is
// shown to Alex under a ❓.
func Validate(p Proposal, vc ValidationContext) error {
	p = Canonicalize(p, vc)
	if !slices.Contains(Actions, p.Action) {
		return fmt.Errorf("unknown action %q", p.Action)
	}
	if strings.TrimSpace(p.Reason) == "" {
		return fmt.Errorf("reason is empty")
	}
	if p.Title != nil && strings.TrimSpace(*p.Title) == "" {
		return fmt.Errorf("title is empty; use null to keep the capture text")
	}
	if p.Priority != nil && !slices.Contains(Priorities, *p.Priority) {
		return fmt.Errorf("unknown priority %q", *p.Priority)
	}
	allowed := ProposalLabels(vc.Labels)
	for _, l := range p.Labels {
		if !slices.Contains(allowed, l) {
			return fmt.Errorf("unknown label %q", l)
		}
	}
	if p.Action != ActionTask {
		switch {
		case p.Next:
			return fmt.Errorf("next is only valid for action=task")
		case p.Priority != nil:
			return fmt.Errorf("priority must be null unless action=task")
		case len(p.Labels) > 0:
			return fmt.Errorf("labels must be empty unless action=task")
		}
	}
	if err := validateProjectSection(p, vc); err != nil {
		return err
	}
	if p.RelatedNote != nil {
		if p.Action != ActionTask {
			return fmt.Errorf("related_note is only valid for action=task")
		}
		if !slices.ContainsFunc(vc.Candidates, func(c NoteCandidate) bool { return c.Path == *p.RelatedNote }) {
			return fmt.Errorf("related_note %q is not one of the candidate notes", *p.RelatedNote)
		}
	}
	if p.PlanDir != nil && !slices.Contains(vc.PlanDirs, *p.PlanDir) {
		return fmt.Errorf("plan_dir %q is not an allowed directory", *p.PlanDir)
	}

	switch p.Action {
	case ActionTask:
		if p.Project == nil {
			return fmt.Errorf("task needs a project")
		}
		if *p.Project == SomedayProject {
			return fmt.Errorf("task cannot go to %s; use action=someday", SomedayProject)
		}
		if p.Priority == nil {
			return fmt.Errorf("task needs a priority")
		}
		if *p.Project == PrintProject && blank(p.Section) {
			return fmt.Errorf("%s needs a section", PrintProject)
		}
	case ActionNote:
		return validateNote(p.Note, vc)
	case ActionProject:
		if p.Project == nil {
			return fmt.Errorf("project needs a project")
		}
		n := 0
		for _, a := range p.FirstActions {
			if strings.TrimSpace(a) == "" {
				return fmt.Errorf("first_actions has an empty entry")
			}
			n++
		}
		if n < 2 || n > 3 {
			return fmt.Errorf("project needs 2-3 first_actions, got %d", n)
		}
	case ActionUnsure:
		if blank(p.Question) {
			return fmt.Errorf("unsure needs a question")
		}
	}
	return nil
}

func validateProjectSection(p Proposal, vc ValidationContext) error {
	if p.Project == nil {
		if p.Section != nil {
			return fmt.Errorf("section %q without a project", *p.Section)
		}
		return nil
	}
	i := slices.IndexFunc(vc.Projects, func(pi ProjectInfo) bool { return pi.Name == *p.Project })
	if i < 0 || *p.Project == InboxProject {
		return fmt.Errorf("unknown project %q", *p.Project)
	}
	if p.Section != nil && !slices.Contains(vc.Projects[i].Sections, *p.Section) {
		return fmt.Errorf("section %q does not belong to project %q", *p.Section, *p.Project)
	}
	return nil
}

func validateNote(n *NoteProposal, vc ValidationContext) error {
	if n == nil {
		return fmt.Errorf("note needs a note object")
	}
	switch {
	case !strings.HasPrefix(n.Path, NotePathPrefix):
		return fmt.Errorf("note.path %q must be under %s", n.Path, NotePathPrefix)
	case !strings.HasSuffix(n.Path, ".md"):
		return fmt.Errorf("note.path %q must end in .md", n.Path)
	case strings.Contains(n.Path, ".."), strings.Contains(n.Path, `\`), strings.Contains(n.Path, "\x00"):
		return fmt.Errorf("note.path %q is not a plain vault path", n.Path)
	}
	if strings.TrimSpace(n.Title) == "" || strings.TrimSpace(n.Body) == "" {
		return fmt.Errorf("note needs a title and a body")
	}
	switch n.Mode {
	case NoteCreate, NoteAppend:
	default:
		return fmt.Errorf("note.mode %q must be create or append", n.Mode)
	}
	if vc.NoteExists == nil {
		return fmt.Errorf("note.path cannot be checked: no vault lookup")
	}
	exists := vc.NoteExists(n.Path)
	if n.Mode == NoteCreate && exists {
		return fmt.Errorf("note.path %q already exists; use append or another path", n.Path)
	}
	if n.Mode == NoteAppend && !exists {
		return fmt.Errorf("note.path %q does not exist; use create or an existing path", n.Path)
	}
	return nil
}
