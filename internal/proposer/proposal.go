// Package proposer asks an LLM for one proposal per Inbox item and checks what comes back.
//
// The model only produces a Proposal. Validate and CheckRules decide whether the bot may show it as appliable;
// nothing here writes to Todoist or the vault.
package proposer

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"time"
)

// Action values, mapped to the daily-review skill's branches (note = A/B, someday = C, trash = D, do_now = E,
// task = F, project = G).
const (
	ActionTask    = "task"
	ActionSomeday = "someday"
	ActionNote    = "note"
	ActionTrash   = "trash"
	ActionDoNow   = "do_now"
	ActionProject = "project"
	ActionUnsure  = "unsure"
)

// Actions lists every action in schema order.
var Actions = []string{ActionTask, ActionSomeday, ActionNote, ActionTrash, ActionDoNow, ActionProject, ActionUnsure}

// Priorities in Todoist text form (p1 is the most urgent).
var Priorities = []string{"p1", "p2", "p3", "p4"}

// Note modes.
const (
	NoteCreate = "create"
	NoteAppend = "append"
)

// Project and label names the rules depend on.
const (
	InboxProject   = "Inbox"
	SomedayProject = "Someday/Maybe"
	PrintProject   = "3D Printing"

	LabelNext       = "next"
	LabelWaitingFor = "waiting_for"
	LabelEn         = "en"
)

// Item sources. An inbox item is a Todoist Inbox task; a capture is text the user sent to the bot to put in the vault,
// with no Todoist task behind it.
const (
	SourceInbox   = "inbox"
	SourceCapture = "capture"
	// SourceActivate is a Someday/Maybe task that the user wants to activate in the weekly review.
	SourceActivate = "activate"
)

// CaptureActions lists the actions a capture may get.
var CaptureActions = []string{ActionNote, ActionUnsure}

// ActivateActions lists the actions an activation may get.
var ActivateActions = []string{ActionTask, ActionUnsure}

// NoteProposal is a vault note to create or append to.
type NoteProposal struct {
	Path  string `json:"path"`
	Mode  string `json:"mode"`
	Title string `json:"title"`
	Body  string `json:"body"`
	// LinkFrom is the existing note that gets a link to a new note (create only); null otherwise. ParseProposal does
	// not require the key, so rows stored before it existed still parse.
	LinkFrom *string `json:"link_from"`
}

// Proposal is the only thing the LLM produces. Every key is required in the JSON; null means "not set".
type Proposal struct {
	Action       string        `json:"action"`
	Title        *string       `json:"title"`
	Project      *string       `json:"project"`
	Section      *string       `json:"section"`
	Labels       []string      `json:"labels"`
	Next         bool          `json:"next"`
	Priority     *string       `json:"priority"`
	Due          *string       `json:"due"`
	Note         *NoteProposal `json:"note"`
	FirstActions []string      `json:"first_actions"`
	Question     *string       `json:"question"`
	Reason       string        `json:"reason"`
	RelatedNote  *string       `json:"related_note"`
	PlanDir      *string       `json:"plan_dir"`
	Reply        *string       `json:"reply"`
	Assist       *string       `json:"assist"`

	// AnsweredBy is set only by Fallback when the secondary proposer answered; never part of the model schema.
	AnsweredBy string `json:"answered_by,omitempty"`
}

// proposalKeys are the JSON keys a response must carry, in schema order.
var proposalKeys = []string{
	"action", "title", "project", "section", "labels", "next", "priority", "due", "note",
	"first_actions", "question", "reason", "related_note", "plan_dir", "reply", "assist",
}

// ParseProposal decodes one model response. It rejects unknown keys, missing keys, wrong types and trailing
// data, and never repairs anything.
func ParseProposal(raw []byte) (Proposal, error) {
	var keys map[string]json.RawMessage
	if err := json.Unmarshal(raw, &keys); err != nil {
		return Proposal{}, fmt.Errorf("proposal is not a JSON object: %w", err)
	}
	for _, k := range proposalKeys {
		if _, ok := keys[k]; !ok {
			return Proposal{}, fmt.Errorf("proposal is missing key %q", k)
		}
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var p Proposal
	if err := dec.Decode(&p); err != nil {
		return Proposal{}, fmt.Errorf("proposal does not match the schema: %w", err)
	}
	if _, err := dec.Token(); err != io.EOF {
		return Proposal{}, fmt.Errorf("proposal has data after the JSON object")
	}
	if p.Labels == nil || p.FirstActions == nil {
		return Proposal{}, fmt.Errorf("proposal labels and first_actions must be arrays")
	}
	if p.Note != nil {
		var note map[string]json.RawMessage
		if err := json.Unmarshal(keys["note"], &note); err != nil {
			return Proposal{}, fmt.Errorf("proposal note: %w", err)
		}
		for _, k := range []string{"path", "mode", "title", "body"} {
			if _, ok := note[k]; !ok {
				return Proposal{}, fmt.Errorf("proposal note is missing key %q", k)
			}
		}
	}
	return p, nil
}

// parseAnswer decodes the JSON text a provider ("claude" or "local") returned for task taskID.
func parseAnswer(text, provider, taskID string) (Proposal, error) {
	p, err := ParseProposal([]byte(text))
	if err != nil {
		return Proposal{}, fmt.Errorf("%s response for task %s: %w", provider, taskID, err)
	}
	return p, nil
}

// ParseStored decodes a proposal stored in a row. Rows written by older versions may lack keys; they decode to zero
// values. Unknown keys and an unknown action are errors.
func ParseStored(raw []byte) (Proposal, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var p Proposal
	if err := dec.Decode(&p); err != nil {
		return Proposal{}, fmt.Errorf("stored proposal does not match the schema: %w", err)
	}
	if _, err := dec.Token(); err != io.EOF {
		return Proposal{}, fmt.Errorf("stored proposal has data after the JSON object")
	}
	if !slices.Contains(Actions, p.Action) {
		return Proposal{}, fmt.Errorf("stored proposal has no valid action")
	}
	return p, nil
}

// TaskRef names a task in a prompt or a rule check.
type TaskRef struct {
	ID         string
	Content    string
	WaitingFor bool // the task carries the waiting_for label
}

// ProjectInfo describes one live Todoist project.
type ProjectInfo struct {
	Name         string
	Sections     []string
	ExampleTasks []string  // up to 8 open task titles
	NextHolders  []TaskRef // open tasks that carry the next label
}

// NoteCandidate is a vault note that may match an item.
type NoteCandidate struct {
	Path    string // vault-relative path
	Excerpt string // first 300 characters
}

// ProposalInput is the raw item under review.
type ProposalInput struct {
	// Source is SourceInbox (default when empty), SourceCapture or SourceActivate. A capture has no TaskID; Content is the text
	// to put in the vault.
	Source  string
	TaskID  string
	Content string // the task's current content
	// OriginalCapture is the raw capture text when it differs from Content (the task was edited after capture).
	OriginalCapture string
	Description     string
	Comments        []string
	AddedAt         time.Time
	// Today is the current date; the model needs it for Daily Notes file names. Zero omits it.
	Today time.Time
	// DailyNotePath is today's Daily Notes file (Daily Notes/MM-DD-YYYY.md); DailyNoteExists says whether it is
	// there. Empty DailyNotePath omits both from the message.
	DailyNotePath   string
	DailyNoteExists bool
	Candidates      []NoteCandidate
}

// Turn roles.
const (
	RoleUser      = "user"      // The user's correction
	RoleAssistant = "assistant" // a proposal as JSON (see AssistantTurn)
	RoleRejected  = "rejected"  // the validation error of the preceding assistant proposal; the model gets one retry
)

// Turn is one message of an item's conversation. Role is RoleUser, RoleAssistant or RoleRejected; an assistant
// turn carries the proposal as JSON (see AssistantTurn) and a rejected turn the validation error text.
type Turn struct {
	Role    string
	Content string
}

// AssistantTurn renders a proposal as the assistant turn that a later Revise call expects in its history.
func AssistantTurn(p Proposal) (Turn, error) {
	p.AnsweredBy = "" // bookkeeping, not part of the proposal the model sees
	b, err := json.Marshal(p)
	if err != nil {
		return Turn{}, err
	}
	return Turn{Role: RoleAssistant, Content: string(b)}, nil
}

// Warmer is implemented by proposers that gain from loading the review's system prompt before the first item (a local
// server fills its prompt cache). Claude does not implement it.
type Warmer interface {
	// Warm sends the system prompt of pc once so the next calls reuse the cached prefix.
	Warm(ctx context.Context, pc PromptContext) error
}

// UsageReporter is implemented by proposers that count the tokens they use.
type UsageReporter interface {
	// Totals returns the token usage summed over every call so far.
	Totals() Usage
}

// Proposer is the swap point between LLM back ends. The review's PromptContext travels in ctx
// (see WithPromptContext).
type Proposer interface {
	// Propose returns one proposal for one Inbox item. ctx carries the review's prompt context.
	Propose(ctx context.Context, in ProposalInput) (Proposal, error)
	// Revise returns a new proposal for the same item after a user message, given the item's conversation so far.
	Revise(ctx context.Context, in ProposalInput, history []Turn, userMessage string) (Proposal, error)
}
