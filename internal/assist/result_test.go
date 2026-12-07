package assist

import (
	"strings"
	"testing"
)

const fullResult = `{
  "summary": "Three cardiologists near 78701 take Aetna.",
  "note": {"path": "10-Resources/Health/Cardiologists.md", "mode": "create", "title": "Cardiologists", "body": "- Dr. Lee", "link_from": null},
  "comment": "Options are in the vault note.",
  "subtasks": ["Call Dr. Lee (555-0100) to book a first visit"],
  "profile_facts": ["ZIP: 78701"]
}`

func TestParseAndValidate(t *testing.T) {
	long := func(n int) string { return strings.Repeat("x", n) }
	many := func(n int) string { return `[` + strings.TrimSuffix(strings.Repeat(`"a",`, n), ",") + `]` }
	note := func(fields string) string {
		return `{"summary":"s","note":{"path":"10-Resources/A.md","mode":"create","title":"A","body":"b"` + fields + `}}`
	}
	cases := []struct {
		name, raw, want string // want "" = valid; else the error text
	}{
		{"full", fullResult, ""},
		{"summary only", `{"summary":"x"}`, ""},
		{"append without title", `{"summary":"s","note":{"path":"10-Resources/A.md","mode":"append","title":"","body":"b"}}`, ""},
		{"summary missing", `{}`, "summary is empty"},
		{"summary blank", `{"summary":"  "}`, "summary is empty"},
		{"summary long", `{"summary":"` + long(MaxSummary+1) + `"}`, "summary is longer than 1500 characters"},
		{"note path", `{"summary":"s","note":{"path":"Notes/A.md","mode":"create","title":"A","body":"b"}}`, "note path: "},
		{"note mode", `{"summary":"s","note":{"path":"10-Resources/A.md","mode":"replace","title":"A","body":"b"}}`, `note mode "replace" is not create or append`},
		{"note title", `{"summary":"s","note":{"path":"10-Resources/A.md","mode":"create","title":" ","body":"b"}}`, "note title is empty"},
		{"note body", `{"summary":"s","note":{"path":"10-Resources/A.md","mode":"create","title":"A","body":"\n"}}`, "note body is empty"},
		{"note body long", `{"summary":"s","note":{"path":"10-Resources/A.md","mode":"create","title":"A","body":"` + long(MaxNoteBody+1) + `"}}`, "note body is longer than 20000 characters"},
		{"note link_from", note(`,"link_from":"10-Resources/B.md"`), "note link_from must be null"},
		{"note profile", `{"summary":"s","note":{"path":"10-Resources/Personal/Profile.md","mode":"append","title":"","body":"b"}}`, "use profile_facts for 10-Resources/Personal/Profile.md, not note"},
		{"comment empty", `{"summary":"s","comment":" "}`, "comment is empty; use null"},
		{"comment long", `{"summary":"s","comment":"` + long(MaxComment+1) + `"}`, "comment is longer than 2000 characters"},
		{"subtasks many", `{"summary":"s","subtasks":` + many(MaxSubtasks+1) + `}`, "more than 10 subtasks"},
		{"subtask empty", `{"summary":"s","subtasks":["a",""]}`, "subtask 2 is empty"},
		{"subtask long", `{"summary":"s","subtasks":["` + long(501) + `"]}`, "subtask 1 is longer than 500 characters"},
		{"subtask newline", `{"summary":"s","subtasks":["a\nb"]}`, "subtask 1 has a line break"},
		{"facts many", `{"summary":"s","profile_facts":` + many(MaxProfileFacts+1) + `}`, "more than 10 profile facts"},
		{"fact empty", `{"summary":"s","profile_facts":[" "]}`, "profile fact 1 is empty"},
		{"fact long", `{"summary":"s","profile_facts":["` + long(MaxProfileFact+1) + `"]}`, "profile fact 1 is longer than 300 characters"},
		{"fact newline", `{"summary":"s","profile_facts":["a","b\nc"]}`, "profile fact 2 has a line break"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r, err := Parse([]byte(c.raw))
			if err != nil {
				t.Fatalf("Parse: %v", err)
			}
			err = r.Validate()
			switch {
			case c.want == "" && err != nil:
				t.Fatalf("Validate = %v, want nil", err)
			case c.want != "" && (err == nil || !strings.HasPrefix(err.Error(), c.want)):
				t.Fatalf("Validate = %v, want %q", err, c.want)
			}
		})
	}
}

func TestParseRejects(t *testing.T) {
	for name, raw := range map[string]string{
		"unknown key": `{"summary":"s","extra":1}`,
		"trailing":    `{"summary":"s"} {}`,
		"too large":   `{"summary":"` + strings.Repeat("x", MaxResultBytes) + `"}`,
		"not json":    `summary`,
	} {
		if _, err := Parse([]byte(raw)); err == nil {
			t.Errorf("%s: Parse accepted %.40q", name, raw)
		}
	}
}
