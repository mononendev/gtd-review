package proposer

import (
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

// chatFields are the action fields a type may set; every other field must be null or [].
var chatFields = map[string][]string{
	ChatOpSetDue:         {"task_id", "date"},
	ChatOpClearDue:       {"task_id"},
	ChatOpComplete:       {"task_id"},
	ChatOpDelete:         {"task_id"},
	ChatOpSetPriority:    {"task_id", "priority"},
	ChatOpAddLabels:      {"task_id", "labels"},
	ChatOpRemoveLabels:   {"task_id", "labels"},
	ChatOpMove:           {"task_id", "project", "section"},
	ChatOpRename:         {"task_id", "text"},
	ChatOpSetDescription: {"task_id", "text"},
	ChatOpComment:        {"task_id", "text"},
	ChatOpCreateSubtask:  {"task_id", "text"},
	ChatOpCreateTask:     {"text", "project", "section", "labels"},
	ChatOpRelink:         {"note_path"},
	ChatOpUnlink:         {},
	ChatOpLinkFrom:       {"note_path"},
	ChatOpApplyLinkEdit:  {},
	ChatOpCloseItem:      {},
}

// ValidateChat checks an answer against the contract and live data. It rejects and never repairs; the error names
// the action (1-based) and is sent back to the model once.
func ValidateChat(a ChatAnswer, in ChatInput, pc PromptContext) error {
	if strings.TrimSpace(a.Reply) == "" {
		return fmt.Errorf("reply is empty")
	}
	if utf8.RuneCountInString(a.Reply) > MaxReply {
		return fmt.Errorf("reply is longer than %d characters", MaxReply)
	}
	if len(a.Actions) > MaxChatActions {
		return fmt.Errorf("more than %d actions", MaxChatActions)
	}
	labels := ChatLabels(pc.Labels)
	gone := map[string]bool{} // tasks an earlier action completed or deleted
	for i, act := range a.Actions {
		if err := validateChatAction(act, in, pc, labels); err != nil {
			return fmt.Errorf("action %d (%s): %w", i+1, act.Type, err)
		}
		if act.TaskID != nil {
			if gone[*act.TaskID] {
				return fmt.Errorf("action %d (%s): task %q was already completed or deleted by an earlier action", i+1, act.Type, *act.TaskID)
			}
			if act.Type == ChatOpComplete || act.Type == ChatOpDelete {
				gone[*act.TaskID] = true
			}
		}
	}
	for i, act := range a.Actions {
		alone := act.Type == ChatOpCloseItem || slices.Contains(ChatVaultOps, act.Type)
		if alone && len(a.Actions) > 1 {
			return fmt.Errorf("action %d (%s) must be the only action", i+1, act.Type)
		}
	}
	return nil
}

func validateChatAction(act ChatAction, in ChatInput, pc PromptContext, labels []string) error {
	if !slices.Contains(in.Ops, act.Type) {
		return fmt.Errorf("type is not allowed here (allowed: %s)", strings.Join(in.Ops, ", "))
	}
	used, ok := chatFields[act.Type]
	if !ok {
		return fmt.Errorf("unknown type")
	}
	set := map[string]bool{
		"task_id": act.TaskID != nil, "date": act.Date != nil, "text": act.Text != nil, "project": act.Project != nil,
		"section": act.Section != nil, "priority": act.Priority != nil, "labels": len(act.Labels) > 0,
		"note_path": act.NotePath != nil,
	}
	for _, k := range chatActionKeys[1:] {
		if set[k] && !slices.Contains(used, k) {
			return fmt.Errorf("%s must be null (or [] for labels) for this type", k)
		}
	}

	var task *ChatTask
	if slices.Contains(used, "task_id") {
		if act.TaskID == nil {
			return fmt.Errorf("task_id is required")
		}
		i := slices.IndexFunc(in.Tasks, func(t ChatTask) bool { return t.ID == *act.TaskID })
		if i < 0 {
			return fmt.Errorf("unknown task_id %q", *act.TaskID)
		}
		task = &in.Tasks[i]
	}
	switch act.Type {
	case ChatOpSetDue, ChatOpClearDue:
		if task.Recurring {
			return fmt.Errorf("task %q is recurring: its date must be changed in Todoist", task.Content)
		}
	}
	if act.Type == ChatOpSetDue {
		if act.Date == nil {
			return fmt.Errorf("date is required")
		}
		if _, err := time.Parse("2006-01-02", *act.Date); err != nil {
			return fmt.Errorf("date %q is not YYYY-MM-DD", *act.Date)
		}
	}
	if slices.Contains(used, "text") {
		if blank(act.Text) {
			return fmt.Errorf("text is required")
		}
		limit, what := MaxChatText, "text"
		switch act.Type {
		case ChatOpRename, ChatOpCreateSubtask, ChatOpCreateTask:
			limit, what = MaxTitle, "title"
		}
		if utf8.RuneCountInString(*act.Text) > limit {
			return fmt.Errorf("%s is longer than %d characters", what, limit)
		}
	}
	switch {
	case act.Type == ChatOpMove && act.Project == nil:
		return fmt.Errorf("project is required")
	case act.Project == nil && act.Section != nil:
		return fmt.Errorf("section needs a project")
	}
	if act.Project != nil {
		pi := slices.IndexFunc(pc.Projects, func(p ProjectInfo) bool { return p.Name == *act.Project })
		if pi < 0 && *act.Project != InboxProject {
			return fmt.Errorf("unknown project %q", *act.Project)
		}
		if act.Section != nil && (pi < 0 || !slices.Contains(pc.Projects[pi].Sections, *act.Section)) {
			return fmt.Errorf("section %q is not a section of project %q", *act.Section, *act.Project)
		}
	}
	if act.Type == ChatOpSetPriority {
		if act.Priority == nil || !slices.Contains(Priorities, *act.Priority) {
			return fmt.Errorf("priority must be one of %s", strings.Join(Priorities, ", "))
		}
	}
	if act.Type == ChatOpAddLabels || act.Type == ChatOpRemoveLabels {
		if len(act.Labels) == 0 {
			return fmt.Errorf("labels is empty")
		}
	}
	for _, l := range act.Labels {
		if !slices.Contains(labels, l) {
			return fmt.Errorf("unknown label %q", l)
		}
	}
	if slices.Contains(used, "note_path") {
		if act.NotePath == nil || !slices.Contains(in.NoteOptions, *act.NotePath) {
			return fmt.Errorf("note_path must be one of the note options")
		}
	}
	return nil
}
