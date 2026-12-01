package proposer

import (
	"fmt"
	"slices"
)

// MaxP1 is how many p1 proposals one review may carry; the next ones become problems.
const MaxP1 = 3

// RuleState is what CheckRules compares a proposal against: the live next holders per project plus the proposals
// accepted earlier in the same review. Build it with NewRuleState and call Accept after each proposal that passed.
type RuleState struct {
	NextHolders map[string][]TaskRef // project name -> open tasks that carry next
	P1          int                  // accepted p1 proposals so far
}

// NewRuleState seeds a state from the live projects' next holders.
func NewRuleState(projects []ProjectInfo) *RuleState {
	s := &RuleState{NextHolders: map[string][]TaskRef{}}
	for _, p := range projects {
		if len(p.NextHolders) > 0 {
			s.NextHolders[p.Name] = slices.Clone(p.NextHolders)
		}
	}
	return s
}

// Accept records a proposal that passed Validate and CheckRules; ref names its task. Call it in item order.
func (s *RuleState) Accept(p Proposal, ref TaskRef) {
	if p.Action == ActionTask && p.Priority != nil && *p.Priority == "p1" {
		s.P1++
	}
	if p.Action == ActionTask && p.Next && p.Project != nil {
		if s.NextHolders == nil {
			s.NextHolders = map[string][]TaskRef{}
		}
		s.NextHolders[*p.Project] = append(s.NextHolders[*p.Project], ref)
	}
}

// CheckNext applies the rules of a task that carries next: it is not waiting_for, it is not in Someday/Maybe and
// no other open task of the project holds next (a waiting_for holder does not count; holders are the project's
// live holders). It returns the problem, or "" when the rules pass. project is "" when the task has none.
func CheckNext(project string, waitingFor bool, holders []TaskRef) string {
	if waitingFor {
		return "next and waiting_for never go together"
	}
	if project == SomedayProject {
		return "next is never set on " + SomedayProject
	}
	for _, h := range holders {
		if !h.WaitingFor {
			return fmt.Sprintf("project %s already has next: %s", project, h.Content)
		}
	}
	return ""
}

// CheckRules applies the bot-side rules, which the code enforces and never trusts the model for. It returns the
// problem to show under a ❓, or "" when the proposal passes. The apply step re-runs it against live tasks.
func CheckRules(p Proposal, st RuleState) string {
	if slices.Contains(p.Labels, LabelEn) {
		return "the en label is never written"
	}
	if slices.Contains(p.Labels, LabelNext) || slices.Contains(p.Labels, "@next") {
		return "next is a flag, not a label"
	}
	if p.Next {
		if p.Action != ActionTask {
			return "next is only valid for action=task"
		}
		project, holders := "", []TaskRef(nil)
		if p.Project != nil {
			project, holders = *p.Project, st.NextHolders[*p.Project]
		}
		if problem := CheckNext(project, slices.Contains(p.Labels, LabelWaitingFor), holders); problem != "" {
			return problem
		}
	}
	if p.Action == ActionTask && p.Priority != nil && *p.Priority == "p1" && st.P1 >= MaxP1 {
		return fmt.Sprintf("more than %d p1 proposals in this review", MaxP1)
	}
	return ""
}
