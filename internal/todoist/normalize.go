package todoist

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"
	"strings"
)

// normalizeLabel trims space and maps "@next", "@waiting_for" and "@en" to
// their plain names. Other labels are unchanged.
func normalizeLabel(l string) string {
	l = strings.TrimSpace(l)
	switch l {
	case "@next", "@waiting_for", "@en":
		return l[1:]
	}
	return l
}

// NormalizeLabels applies normalizeLabel to each label, drops empties and
// duplicates, and sorts. Task and Label values are already normalized at
// decode.
func NormalizeLabels(labels []string) []string {
	out := make([]string, 0, len(labels))
	for _, l := range labels {
		l = normalizeLabel(l)
		if l != "" {
			out = append(out, l)
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// PriorityToAPI converts "p1".."p4" to the API value (p1 is 4, p4 is 1).
func PriorityToAPI(p string) (int, bool) {
	switch strings.ToLower(strings.TrimSpace(p)) {
	case "p1":
		return 4, true
	case "p2":
		return 3, true
	case "p3":
		return 2, true
	case "p4":
		return 1, true
	}
	return 0, false
}

// PriorityFromAPI converts the API value to "p1".."p4" (4 is p1); "" for any other value.
func PriorityFromAPI(api int) string {
	switch api {
	case 4:
		return "p1"
	case 3:
		return "p2"
	case 2:
		return "p3"
	case 1:
		return "p4"
	}
	return ""
}

// fingerprintView fixes field order and shape for Fingerprint.
type fingerprintView struct {
	Content     string   `json:"content"`
	Description string   `json:"description"`
	ProjectID   string   `json:"project_id"`
	SectionID   string   `json:"section_id"`
	ParentID    string   `json:"parent_id"`
	Labels      []string `json:"labels"`
	Due         *Due     `json:"due"`
	Priority    int      `json:"priority"`
	Checked     bool     `json:"checked"`
	IsDeleted   bool     `json:"is_deleted"`
	NoteCount   int      `json:"note_count"`
}

// Fingerprint is the hex sha256 of the task's reviewable state: it changes
// when content, description, location, labels, due, priority, completion,
// deletion or comment count change. It does not use updated_at.
func Fingerprint(t Task) string {
	b, err := json.Marshal(fingerprintView{
		Content:     t.Content,
		Description: t.Description,
		ProjectID:   t.ProjectID,
		SectionID:   t.SectionID,
		ParentID:    t.ParentID,
		Labels:      NormalizeLabels(t.Labels),
		Due:         t.Due,
		Priority:    t.Priority,
		Checked:     t.Checked,
		IsDeleted:   t.IsDeleted,
		NoteCount:   t.NoteCount,
	})
	if err != nil {
		// fingerprintView holds only strings, ints, bools and a plain struct.
		panic("todoist: fingerprint marshal: " + err.Error())
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// IsNextHolder reports whether t holds its project's next: it carries the next label, and it is not a subtask of a
// project whose subtasks never hold next (subtaskProject).
func IsNextHolder(t Task, subtaskProject bool) bool {
	return slices.Contains(t.Labels, "next") && !(subtaskProject && t.ParentID != "")
}

// TaskURL is the Todoist web app page of a task.
func TaskURL(taskID string) string {
	return "https://app.todoist.com/app/task/" + taskID
}

// IsGone reports whether a GetTask result means the task no longer exists for review purposes: Todoist answered 404,
// or the task is completed or deleted.
func IsGone(t Task, err error) bool {
	return errors.Is(err, ErrNotFound) || (err == nil && (t.Checked || t.IsDeleted))
}
