package todoist

import (
	"encoding/json"
	"errors"
	"fmt"
	"testing"
)

func TestCommentFileAttachmentDecodes(t *testing.T) {
	var c Comment
	raw := `{"id":"c1","item_id":"7","content":"x","file_attachment":{"file_name":"a.pdf","file_url":"https://f/a.pdf","file_type":"application/pdf","resource_type":"file"}}`
	if err := json.Unmarshal([]byte(raw), &c); err != nil {
		t.Fatal(err)
	}
	if a := c.FileAttachment; a == nil || a.FileName != "a.pdf" || a.FileURL != "https://f/a.pdf" || a.ResourceType != "file" {
		t.Errorf("attachment = %+v", a)
	}
	var n Comment
	if err := json.Unmarshal([]byte(`{"id":"c2","file_attachment":null}`), &n); err != nil || n.FileAttachment != nil {
		t.Errorf("null attachment = %+v, err %v", n.FileAttachment, err)
	}
}

func TestIsGone(t *testing.T) {
	cases := []struct {
		name string
		task Task
		err  error
		want bool
	}{
		{"404", Task{}, fmt.Errorf("%w: GET /tasks/1", ErrNotFound), true},
		{"checked", Task{ID: "1", Checked: true}, nil, true},
		{"deleted", Task{ID: "1", IsDeleted: true}, nil, true},
		{"open", Task{ID: "1"}, nil, false},
		{"other error", Task{}, errors.New("boom"), false},
	}
	for _, c := range cases {
		if got := IsGone(c.task, c.err); got != c.want {
			t.Errorf("%s: IsGone = %v, want %v", c.name, got, c.want)
		}
	}
}

func TestRecurring(t *testing.T) {
	if (Task{}).Recurring() || (Task{Due: &Due{Date: "2026-12-01"}}).Recurring() {
		t.Error("a task without a recurring due is not recurring")
	}
	if !(Task{Due: &Due{Date: "2026-12-01", IsRecurring: true}}).Recurring() {
		t.Error("a recurring due is recurring")
	}
}
