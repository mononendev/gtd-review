package todoist

import (
	"slices"
	"testing"
)

func TestNormalizeLabels(t *testing.T) {
	tests := []struct {
		name string
		in   []string
		want []string
	}{
		{"nil", nil, []string{}},
		{"@next to next and dedupe", []string{"@next", "next", "calls"}, []string{"calls", "next"}},
		{"keeps en", []string{"next", "en", "@waiting_for"}, []string{"en", "next", "waiting_for"}},
		{"drops empty", []string{"", " home "}, []string{"home"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := NormalizeLabels(tt.in)
			if !slices.Equal(got, tt.want) || got == nil {
				t.Errorf("got %#v want %#v", got, tt.want)
			}
		})
	}
}

func TestPriorityHelpers(t *testing.T) {
	for p, api := range map[string]int{"p1": 4, "p2": 3, "p3": 2, "p4": 1} {
		if got, ok := PriorityToAPI(p); !ok || got != api {
			t.Errorf("PriorityToAPI(%q)=%d,%v", p, got, ok)
		}
	}
	if _, ok := PriorityToAPI("p5"); ok {
		t.Error("p5 accepted")
	}
}

func baseTask() Task {
	return Task{
		ID: "1", Content: "buy milk", Description: "2%", ProjectID: "P", SectionID: "S", ParentID: "",
		Labels: []string{"next", "calls"}, Priority: 4, NoteCount: 1,
		Due: &Due{Date: "2026-12-01", String: "tomorrow", Lang: "en"},
	}
}

func TestFingerprintStable(t *testing.T) {
	a := baseTask()
	b := baseTask()
	b.Labels = []string{"@next", "calls", "calls"}
	if Fingerprint(a) != Fingerprint(b) {
		t.Error("label order, @next or duplicates changed the fingerprint")
	}
	b.Labels = []string{"calls", "next"}
	if Fingerprint(a) != Fingerprint(b) {
		t.Error("label order changed the fingerprint")
	}
	c := baseTask()
	c.UpdatedAt = c.UpdatedAt.AddDate(1, 0, 0)
	c.ID = "other"
	if Fingerprint(a) != Fingerprint(c) {
		t.Error("updated_at or id changed the fingerprint")
	}
	if len(Fingerprint(a)) != 64 {
		t.Errorf("len=%d", len(Fingerprint(a)))
	}
}

func TestFingerprintChanges(t *testing.T) {
	base := Fingerprint(baseTask())
	tz := "America/New_York"
	mut := map[string]func(*Task){
		"content":      func(t *Task) { t.Content = "buy oat milk" },
		"description":  func(t *Task) { t.Description = "" },
		"project":      func(t *Task) { t.ProjectID = "Q" },
		"section":      func(t *Task) { t.SectionID = "" },
		"parent":       func(t *Task) { t.ParentID = "X" },
		"label added":  func(t *Task) { t.Labels = append(t.Labels, "en") },
		"label gone":   func(t *Task) { t.Labels = []string{"calls"} },
		"due date":     func(t *Task) { t.Due = &Due{Date: "2026-12-02", String: "tomorrow", Lang: "en"} },
		"due string":   func(t *Task) { t.Due = &Due{Date: "2026-12-01", String: "Dec 1", Lang: "en"} },
		"due recur":    func(t *Task) { t.Due = &Due{Date: "2026-12-01", String: "tomorrow", Lang: "en", IsRecurring: true} },
		"due timezone": func(t *Task) { t.Due = &Due{Date: "2026-12-01", String: "tomorrow", Lang: "en", Timezone: &tz} },
		"due removed":  func(t *Task) { t.Due = nil },
		"priority":     func(t *Task) { t.Priority = 1 },
		"checked":      func(t *Task) { t.Checked = true },
		"deleted":      func(t *Task) { t.IsDeleted = true },
		"note count":   func(t *Task) { t.NoteCount = 2 },
	}
	for name, f := range mut {
		t.Run(name, func(t *testing.T) {
			tk := baseTask()
			f(&tk)
			if Fingerprint(tk) == base {
				t.Error("fingerprint did not change")
			}
		})
	}
}

func TestIsNextHolder(t *testing.T) {
	tests := []struct {
		name    string
		task    Task
		subtask bool
		want    bool
	}{
		{"next", Task{Labels: []string{"next"}}, false, true},
		{"no next", Task{Labels: []string{"home"}}, false, false},
		{"subtask in a normal project", Task{Labels: []string{"next"}, ParentID: "p"}, false, true},
		{"subtask in a subtask project", Task{Labels: []string{"next"}, ParentID: "p"}, true, false},
		{"top-level in a subtask project", Task{Labels: []string{"next"}}, true, true},
	}
	for _, tt := range tests {
		if got := IsNextHolder(tt.task, tt.subtask); got != tt.want {
			t.Errorf("%s: got %v, want %v", tt.name, got, tt.want)
		}
	}
}

func TestPriorityFromAPI(t *testing.T) {
	for api, want := range map[int]string{4: "p1", 3: "p2", 2: "p3", 1: "p4", 0: "", 5: ""} {
		if got := PriorityFromAPI(api); got != want {
			t.Errorf("PriorityFromAPI(%d) = %q, want %q", api, got, want)
		}
	}
}
