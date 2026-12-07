package proposer

import (
	"fmt"
	"path"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/mononendev/gtd-review/internal/vault"
)

// ValidationContext is the live data a proposal is checked against.
type ValidationContext struct {
	Projects   []ProjectInfo
	Labels     []string        // live Todoist labels; see ProposalLabels
	PlanDirs   []string        // allowed plan_dir values; empty means plan_dir must be null
	Candidates []NoteCandidate // this item's candidate notes
	Source     string          // SourceInbox (default), SourceCapture or SourceActivate
	// NoteExists reports whether a vault-relative path exists (create needs it absent, append present).
	NoteExists func(path string) bool
	// ResolveLink returns the vault paths a wikilink target names (see vault.Graph.Resolve).
	ResolveLink func(target string) []string
}

// Validation builds the context for one item from the review's prompt context.
func (pc PromptContext) Validation(candidates []NoteCandidate, noteExists func(string) bool, resolveLink func(string) []string) ValidationContext {
	return ValidationContext{
		Projects:    pc.Projects,
		Labels:      pc.Labels,
		PlanDirs:    pc.PlanDirs,
		Candidates:  candidates,
		NoteExists:  noteExists,
		ResolveLink: resolveLink,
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

// MaxReply is the longest reply text Validate accepts.
const MaxReply = 1000

// MaxAssist is the longest assist offer Validate accepts.
const MaxAssist = 200

// MaxTitle is the longest task title Validate accepts, in runes.
const MaxTitle = 500

// MinFirstActions and MaxFirstActions bound the breakout of a project proposal.
const (
	MinFirstActions = 2
	MaxFirstActions = 10
)

func blank(s *string) bool { return s == nil || strings.TrimSpace(*s) == "" }

// Validate checks a proposal against the contract and live data. It rejects and never repairs: the error text is
// shown to the user under a ❓. Callers canonicalize first (Canonicalize).
func Validate(p Proposal, vc ValidationContext) error {
	if !slices.Contains(Actions, p.Action) {
		return fmt.Errorf("unknown action %q", p.Action)
	}
	switch vc.Source {
	case SourceCapture:
		if err := validateCapture(p); err != nil {
			return err
		}
	case SourceActivate:
		if err := validateActivate(p); err != nil {
			return err
		}
	}
	if p.Reply != nil && utf8.RuneCountInString(*p.Reply) > MaxReply {
		return fmt.Errorf("reply is longer than %d characters", MaxReply)
	}
	if p.Assist != nil {
		switch {
		case strings.TrimSpace(*p.Assist) == "":
			return fmt.Errorf("assist is empty; use null")
		case utf8.RuneCountInString(*p.Assist) > MaxAssist:
			return fmt.Errorf("assist is longer than %d characters", MaxAssist)
		case p.Action != ActionTask && p.Action != ActionProject:
			return fmt.Errorf("assist is only valid for action=task or action=project")
		}
	}
	if strings.TrimSpace(p.Reason) == "" {
		return fmt.Errorf("reason is empty")
	}
	if p.Title != nil && strings.TrimSpace(*p.Title) == "" {
		return fmt.Errorf("title is empty; use null to keep the capture text")
	}
	if p.Title != nil && utf8.RuneCountInString(*p.Title) > MaxTitle {
		return fmt.Errorf("title is longer than %d characters", MaxTitle)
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
		if p.Note != nil && p.Note.Path == *p.RelatedNote {
			return fmt.Errorf("related_note and note.path are the same note; drop related_note")
		}
	}
	if p.Note != nil && p.Action != ActionNote && p.Action != ActionTask {
		return fmt.Errorf("note is only valid for action=note or action=task")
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
		if p.Note != nil {
			return validateNote(p.Note, vc)
		}
	case ActionNote:
		return validateNote(p.Note, vc)
	case ActionProject:
		if p.Project == nil {
			return fmt.Errorf("project needs a project")
		}
		if *p.Project == SomedayProject {
			return fmt.Errorf("project cannot go to %s; use action=someday", SomedayProject)
		}
		if *p.Project == PrintProject && blank(p.Section) {
			return fmt.Errorf("%s needs a section", PrintProject)
		}
		for i, a := range p.FirstActions {
			if strings.TrimSpace(a) == "" {
				return fmt.Errorf("first_actions has an empty entry")
			}
			if utf8.RuneCountInString(a) > MaxTitle {
				return fmt.Errorf("first_actions entry %d is longer than %d characters", i+1, MaxTitle)
			}
		}
		if n := len(p.FirstActions); n < MinFirstActions || n > MaxFirstActions {
			return fmt.Errorf("project needs %d-%d first_actions, got %d", MinFirstActions, MaxFirstActions, n)
		}
	case ActionUnsure:
		if blank(p.Question) {
			return fmt.Errorf("unsure needs a question")
		}
	}
	return nil
}

// validateCapture checks the capture-only rules: note or unsure, and nothing that belongs to a Todoist task.
func validateCapture(p Proposal) error {
	if !slices.Contains(CaptureActions, p.Action) {
		return fmt.Errorf("a vault capture can only be note or unsure, not %q", p.Action)
	}
	switch {
	case p.Project != nil, p.Section != nil:
		return fmt.Errorf("project and section must be null for a vault capture")
	case len(p.Labels) > 0, p.Next, p.Priority != nil, p.Due != nil:
		return fmt.Errorf("labels, next, priority and due must be empty for a vault capture")
	case len(p.FirstActions) > 0, p.PlanDir != nil, p.RelatedNote != nil, p.Assist != nil:
		return fmt.Errorf("first_actions, plan_dir, related_note and assist must be empty for a vault capture")
	}
	return nil
}

// validateActivate checks the activation-only rules: a next action in a real project, or one question.
func validateActivate(p Proposal) error {
	if !slices.Contains(ActivateActions, p.Action) {
		return fmt.Errorf("an activation can only be task or unsure, not %q", p.Action)
	}
	if len(p.FirstActions) > 0 || p.Note != nil {
		return fmt.Errorf("first_actions and note must be empty for an activation")
	}
	if p.Assist != nil {
		return fmt.Errorf("assist must be null for an activation")
	}
	if p.Action != ActionTask {
		return nil
	}
	if !p.Next {
		return fmt.Errorf("activation needs next=true")
	}
	if p.Project == nil || *p.Project == InboxProject || *p.Project == SomedayProject {
		return fmt.Errorf("activation needs a project other than %s and %s", InboxProject, SomedayProject)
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

var dailyNoteName = regexp.MustCompile(`^\d{2}-\d{2}-\d{4}\.md$`)

func validateNote(n *NoteProposal, vc ValidationContext) error {
	if n == nil {
		return fmt.Errorf("note needs a note object")
	}
	switch {
	case !slices.ContainsFunc(vault.WriteRoots, func(r string) bool { return strings.HasPrefix(n.Path, r+"/") }):
		return fmt.Errorf("note.path %q must be under one of %s", n.Path, strings.Join(vault.WriteRoots, "/, ")+"/")
	case !strings.HasSuffix(n.Path, ".md"):
		return fmt.Errorf("note.path %q must end in .md", n.Path)
	}
	if err := vault.CheckPath(n.Path); err != nil {
		return fmt.Errorf("note.path %q: %v", n.Path, err)
	}
	if rest, ok := strings.CutPrefix(n.Path, vault.DailyDir+"/"); ok && !dailyNoteName.MatchString(rest) {
		return fmt.Errorf("note.path %q: a Daily Notes file is named MM-DD-YYYY.md with real digits", n.Path)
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
	return validateNoteLinks(n, vc)
}

// validateNoteLinks checks the wikilinks in the body, the new note's name and link_from.
func validateNoteLinks(n *NoteProposal, vc ValidationContext) error {
	links := vault.ParseWikiLinks(n.Body)
	if vc.ResolveLink == nil {
		if n.Mode == NoteCreate || len(links) > 0 || n.LinkFrom != nil {
			return fmt.Errorf("note links cannot be checked: no vault lookup")
		}
		return nil
	}
	for _, l := range links {
		if vault.IsAttachment(l.Target) {
			continue
		}
		switch got := vc.ResolveLink(l.Target); len(got) {
		case 0:
			return fmt.Errorf("note.body links [[%s]], but no vault note has that name; link only notes from <vault_notes> or the candidate notes", l.Target)
		case 1:
		default:
			return fmt.Errorf("note.body links [[%s]], which names several notes (%s); write [[folder/%s]]", l.Target, strings.Join(got, ", "), l.Target)
		}
	}
	if n.Mode == NoteCreate {
		name := strings.TrimSuffix(path.Base(n.Path), ".md")
		if got := vc.ResolveLink(name); len(got) > 0 {
			return fmt.Errorf("note.path %q: a note named %q already exists at %s; choose another file name", n.Path, name, got[0])
		}
	}
	if n.LinkFrom == nil {
		return nil
	}
	lf := *n.LinkFrom
	switch {
	case n.Mode == NoteAppend || vault.IsDaily(n.Path):
		return fmt.Errorf("note.link_from must be null for append and for Daily Notes files")
	case vault.CheckPath(lf) != nil:
		return fmt.Errorf("note.link_from %q: %v", lf, vault.CheckPath(lf))
	case vault.IsDaily(lf):
		return fmt.Errorf("note.link_from %q: a Daily Notes file cannot be a hub", lf)
	case lf == n.Path:
		return fmt.Errorf("note.link_from %q: must differ from note.path", lf)
	case !vc.NoteExists(lf):
		return fmt.Errorf("note.link_from %q: that note does not exist", lf)
	}
	return nil
}
