package todoist

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"slices"
	"strings"
)

// NormalizeLabels maps "@next" to "next", drops empties and duplicates, and
// sorts. Other labels, including "en", are unchanged.
func NormalizeLabels(labels []string) []string {
	out := make([]string, 0, len(labels))
	for _, l := range labels {
		l = strings.TrimSpace(l)
		if l == "@next" {
			l = "next"
		}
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

// PriorityFromAPI converts the API value 1..4 to "p4".."p1"; other values
// return "".
func PriorityFromAPI(v int) string {
	if v < 1 || v > 4 {
		return ""
	}
	return "p" + string(rune('0'+5-v))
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
