package proposer

import (
	"context"
	"time"
)

// Chat ops: what a chat answer may ask the bot to do. The bot runs them only after Alex approves.
const (
	ChatOpSetDue         = "set_due"         // task_id, date (YYYY-MM-DD)
	ChatOpClearDue       = "clear_due"       // task_id
	ChatOpComplete       = "complete"        // task_id
	ChatOpDelete         = "delete"          // task_id
	ChatOpSetPriority    = "set_priority"    // task_id, priority
	ChatOpAddLabels      = "add_labels"      // task_id, labels
	ChatOpRemoveLabels   = "remove_labels"   // task_id, labels
	ChatOpMove           = "move"            // task_id, project, section (null: the project root)
	ChatOpRename         = "rename"          // task_id, text
	ChatOpSetDescription = "set_description" // task_id, text
	ChatOpComment        = "comment"         // task_id, text
	ChatOpCreateSubtask  = "create_subtask"  // task_id (the parent), text
	ChatOpCreateTask     = "create_task"     // text, project (null: Inbox), section, labels
	ChatOpRelink         = "relink"          // note_path, one of the item's note options
	ChatOpUnlink         = "unlink"          // no fields
	ChatOpLinkFrom       = "link_from"       // note_path, one of the item's note options
	ChatOpApplyLinkEdit  = "apply_link_edit" // no fields
	ChatOpCloseItem      = "close_item"      // no fields: leave everything as it is and close the item
)

// ChatTaskOps are the ops that write to Todoist, in schema order.
var ChatTaskOps = []string{
	ChatOpSetDue, ChatOpClearDue, ChatOpComplete, ChatOpDelete, ChatOpSetPriority, ChatOpAddLabels,
	ChatOpRemoveLabels, ChatOpMove, ChatOpRename, ChatOpSetDescription, ChatOpComment, ChatOpCreateSubtask,
	ChatOpCreateTask,
}

// ChatVaultOps run one of a link row's existing fixes; a plan holds at most one, and nothing else.
var ChatVaultOps = []string{ChatOpRelink, ChatOpUnlink, ChatOpLinkFrom, ChatOpApplyLinkEdit}

const (
	MaxChatActions = 10   // actions per answer
	MaxChatText    = 4000 // description and comment text, in runes
)

// ChatAction is one proposed action. Every key is required in the JSON; fields the type does not use are null or [].
type ChatAction struct {
	Type     string   `json:"type"`
	TaskID   *string  `json:"task_id"`
	Date     *string  `json:"date"`
	Text     *string  `json:"text"`
	Project  *string  `json:"project"`
	Section  *string  `json:"section"`
	Priority *string  `json:"priority"`
	Labels   []string `json:"labels"`
	NotePath *string  `json:"note_path"`
}

// ChatAnswer is the model's answer to a reply on a review item.
type ChatAnswer struct {
	Reply   string       `json:"reply"`
	Actions []ChatAction `json:"actions"`
	// AnsweredBy is set only by Fallback when Claude answered; never part of the model schema.
	AnsweredBy string `json:"answered_by,omitempty"`
}

// ChatTask is a Todoist task the item covers, as the model sees it.
type ChatTask struct {
	ID          string
	Content     string
	Description string
	Project     string
	Section     string
	Labels      []string
	Priority    string // p1..p4
	Due         string // YYYY-MM-DD, "" when none
	DueString   string
	Recurring   bool
	AddedAt     time.Time
	Comments    []string // only when the item covers one task
	Subtasks    []string // titles of open subtasks; only when the item covers one task
}

// ChatInput is one reply on a review item.
type ChatInput struct {
	Kind        string     // store proposal kind ("overdue", ...); picks the route
	LogID       string     // names the call in logs and errors, e.g. "proposal 42"
	About       string     // one sentence: what the review asks about this kind of item
	Item        string     // the item's text as Discord shows it
	Tasks       []ChatTask // the tasks actions may touch; the item's own task first when it has one
	Ops         []string   // allowed ChatOp* values
	NoteOptions []string   // note paths relink / link_from may name
	Today       time.Time
	Rejected    *ChatRejection // set only on the validation retry
}

// ChatRejection is an answer that failed ValidateChat, sent back once with the error.
type ChatRejection struct {
	Answer  string // the rejected answer as JSON
	Problem string // the validation error
}

// ChatTurn is one earlier exchange on the same item. Status is the chat plan status
// (answered, pending, done, failed, cancelled, superseded).
type ChatTurn struct {
	Message string
	Answer  ChatAnswer
	Status  string
}

// Chatter is implemented by proposers that answer replies on review items.
type Chatter interface {
	Chat(ctx context.Context, in ChatInput, history []ChatTurn, userMessage string) (ChatAnswer, error)
}
