package todoist

import (
	"encoding/json"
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
