package todoist

import (
	"encoding/json"
	"time"
)

// Due is Todoist's due object. Timezone is null for floating times.
type Due struct {
	Date        string  `json:"date"`
	Timezone    *string `json:"timezone"`
	String      string  `json:"string"`
	Lang        string  `json:"lang"`
	IsRecurring bool    `json:"is_recurring"`
}

// Task is the subset of a Todoist task the review uses. Nullable IDs are
// empty strings when null.
type Task struct {
	ID          string    `json:"id"`
	Content     string    `json:"content"`
	Description string    `json:"description"`
	ProjectID   string    `json:"project_id"`
	SectionID   string    `json:"section_id"`
	ParentID    string    `json:"parent_id"`
	Labels      []string  `json:"labels"` // normalized at decode (NormalizeLabels)
	Due         *Due      `json:"due"`
	Priority    int       `json:"priority"` // API value: 4 is p1, 1 is p4
	Checked     bool      `json:"checked"`
	IsDeleted   bool      `json:"is_deleted"`
	NoteCount   int       `json:"note_count"`
	AddedAt     time.Time `json:"added_at"`
	UpdatedAt   time.Time `json:"updated_at"`
	CompletedAt time.Time `json:"completed_at"` // set only on tasks from ListCompletedTasks
}

// UnmarshalJSON decodes a task and normalizes its labels.
func (t *Task) UnmarshalJSON(b []byte) error {
	type plain Task
	if err := json.Unmarshal(b, (*plain)(t)); err != nil {
		return err
	}
	t.Labels = NormalizeLabels(t.Labels)
	return nil
}

// Project is a Todoist project.
type Project struct {
	ID           string `json:"id"`
	Name         string `json:"name"`
	ParentID     string `json:"parent_id"`
	InboxProject bool   `json:"inbox_project"`
	IsArchived   bool   `json:"is_archived"`
	IsDeleted    bool   `json:"is_deleted"`
}

// Section is a section of a project.
type Section struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	ProjectID  string `json:"project_id"`
	IsArchived bool   `json:"is_archived"`
	IsDeleted  bool   `json:"is_deleted"`
}

// Label is a personal label.
type Label struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// UnmarshalJSON decodes a label and normalizes its name.
func (l *Label) UnmarshalJSON(b []byte) error {
	type plain Label
	if err := json.Unmarshal(b, (*plain)(l)); err != nil {
		return err
	}
	l.Name = normalizeLabel(l.Name)
	return nil
}

// FileAttachment is the file of a comment. Todoist v1 documents file_name, file_url and file_type; resource_type
// is read when present.
type FileAttachment struct {
	FileName     string `json:"file_name"`
	FileURL      string `json:"file_url"`
	FileType     string `json:"file_type"`
	ResourceType string `json:"resource_type"`
}

// Comment is a task comment. The API names the task ID field item_id.
type Comment struct {
	ID        string    `json:"id"`
	TaskID    string    `json:"item_id"`
	ProjectID string    `json:"project_id"`
	Content   string    `json:"content"`
	PostedAt  time.Time `json:"posted_at"`
	IsDeleted bool      `json:"is_deleted"`
	// FileAttachment is nil for a comment without a file.
	FileAttachment *FileAttachment `json:"file_attachment"`
}

// TaskQuery narrows ListTasks. All set fields are ANDed by the API.
type TaskQuery struct {
	ProjectID string
	SectionID string
	ParentID  string
	Label     string
}

// MoveParams names the new location of a task. Exactly one field must be set;
// ProjectID moves to the project root (no section).
type MoveParams struct {
	ProjectID string
	SectionID string
	ParentID  string
}

// CreateParams holds the fields of CreateTask. Empty fields are not sent.
type CreateParams struct {
	Content     string
	Description string
	ProjectID   string
	SectionID   string
	ParentID    string
	Labels      []string
}

// UpdateParams holds the optional fields of UpdateTask. Nil fields are not
// sent. Labels are normalized (NormalizeLabels) before sending, and UpdateTask
// keeps "en" exactly as the task has it. DueString and ClearDue change the due
// date and are refused for recurring tasks; use UpdateDue for those.
type UpdateParams struct {
	Content     *string
	Description *string
	Labels      *[]string
	Priority    *int // API value, see PriorityToAPI
	DueString   *string
	ClearDue    bool
}

// Recurring reports whether the task has a recurring due date.
func (t Task) Recurring() bool { return t.Due != nil && t.Due.IsRecurring }
