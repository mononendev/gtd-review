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
		if slices.Contains(p.Labels, LabelWaitingFor) {
			return "next and waiting_for never go together"
		}
		if p.Project != nil && *p.Project == SomedayProject {
			return "next is never set on " + SomedayProject
		}
		if p.Action != ActionTask {
			return "next is only valid for action=task"
		}
		if p.Project != nil {
			for _, h := range st.NextHolders[*p.Project] {
				if !h.WaitingFor {
					return fmt.Sprintf("project %s already has next: %s", *p.Project, h.Content)
				}
			}
		}
	}
	if p.Action == ActionTask && p.Priority != nil && *p.Priority == "p1" && st.P1 >= MaxP1 {
		return fmt.Sprintf("more than %d p1 proposals in this review", MaxP1)
	}
	return ""
}
