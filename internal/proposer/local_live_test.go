package proposer

import (
	"context"
	"encoding/json"
	"os"
	"slices"
	"testing"
	"time"
)

// TestLocalSchemaOnRealServer sends the production schema, with awkward names in every enum, to a real llama-server and
// checks that the server compiled the grammar and the answer passed ParseProposal. Set GTD_REVIEW_TEST_LOCAL_URL to the
// OpenAI-compatible root (ending in /v1); GTD_REVIEW_TEST_LOCAL_MODEL is optional.
func TestLocalSchemaOnRealServer(t *testing.T) {
	url := os.Getenv("GTD_REVIEW_TEST_LOCAL_URL")
	if url == "" {
		t.Skip("GTD_REVIEW_TEST_LOCAL_URL not set")
	}
	model := os.Getenv("GTD_REVIEW_TEST_LOCAL_MODEL")
	if model == "" {
		model = "qwen3.6-35b-a3b"
	}
	pc := PromptContext{
		Instructions: Instructions,
		Projects: []ProjectInfo{
			{Name: InboxProject},
			{Name: "Café ☕ & Co", Sections: []string{"Focus - Personal", "a \"quoted\" name"}},
			{Name: "3D Printing", Sections: []string{"Back\\slash"}},
			{Name: "Focus - Personal"},
			{Name: "Someday/Maybe"},
			{Name: "a \"quoted\" name"},
		},
		Labels:   []string{"calls", "home", "Café ☕", "a \"quoted\" label", "x/y & z"},
		PlanDirs: []string{"/home/x/dir with space", "/home/x/back\\slash"},
		NoteIndex: []string{
			"Notes/Café ☕ & Co/Plan.md",
			"Notes/a \"quoted\" name.md",
		},
	}
	today := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	for _, source := range []string{SourceInbox, SourceCapture, SourceActivate} {
		t.Run(source, func(t *testing.T) {
			l := NewLocal(LocalConfig{BaseURL: url, Model: model, Timeout: 10 * time.Minute})
			in := ProposalInput{
				Source:          source,
				Content:         "Order filament for the 3D printer from Café ☕ & Co",
				AddedAt:         today.Add(-24 * time.Hour),
				Today:           today,
				DailyNotePath:   "Daily Notes/12-01-2026.md",
				DailyNoteExists: true,
				Candidates:      []NoteCandidate{{Path: "Notes/a \"quoted\" name.md", Excerpt: "Printer notes."}},
			}
			if source != SourceCapture {
				in.TaskID = "live-" + source
			}
			ctx := WithPromptContext(context.Background(), &pc)
			p, err := l.Propose(ctx, in)
			if err != nil {
				t.Fatalf("Propose: %v", err)
			}
			b, _ := json.Marshal(p)
			t.Logf("proposal: %s", b)
			// The grammar must keep every enum value byte-exact, escapes included.
			var projects, sections []string
			for _, pi := range pc.Projects {
				projects = append(projects, pi.Name)
				sections = append(sections, pi.Sections...)
			}
			inEnum := func(field string, v *string, enum []string) {
				if v != nil && !slices.Contains(enum, *v) {
					t.Errorf("%s %q is not in the enum %q", field, *v, enum)
				}
			}
			inEnum("project", p.Project, projects)
			inEnum("section", p.Section, sections)
			inEnum("plan_dir", p.PlanDir, pc.PlanDirs)
			for _, l := range p.Labels {
				inEnum("label", &l, pc.Labels)
			}
		})
	}
}
