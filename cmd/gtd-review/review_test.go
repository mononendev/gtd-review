package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mononendev/gtd-review/internal/proposer"
	"github.com/mononendev/gtd-review/internal/review"
	"github.com/mononendev/gtd-review/internal/todoist"
	"github.com/mononendev/gtd-review/internal/vault"
)

func ptr[T any](v T) *T { return &v }

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func testVault(t *testing.T) *vault.Vault {
	t.Helper()
	root := t.TempDir()
	dir := filepath.Join(root, "00-System/Utility/skills/daily-review")
	writeFile(t, filepath.Join(dir, "SKILL.md"), "SKILL TEXT")
	writeFile(t, filepath.Join(dir, "references/label-rules.md"), "LABEL RULES TEXT")
	writeFile(t, filepath.Join(dir, "references/project-map.md"), "PROJECT MAP TEXT")
	writeFile(t, filepath.Join(dir, "references/obsidian-note-template.md"), "TEMPLATE")
	writeFile(t, filepath.Join(root, "10-Resources/Development/printer.md"), "# Printer calibration\nbed leveling steps\n")
	v, err := vault.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

type fakeTodoist struct {
	captures map[string]string
	comments map[string][]map[string]any
}

func (f fakeTodoist) serve(t *testing.T) *todoist.Client {
	t.Helper()
	page := func(w http.ResponseWriter, results any) {
		json.NewEncoder(w).Encode(map[string]any{"results": results, "next_cursor": nil})
	}
	task := func(id, content, project string, labels ...string) map[string]any {
		if labels == nil {
			labels = []string{}
		}
		return map[string]any{
			"id": id, "content": content, "description": "", "project_id": project, "labels": labels,
			"priority": 1, "added_at": "2026-11-2" + id[1:] + "T10:00:00Z",
		}
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /projects", func(w http.ResponseWriter, _ *http.Request) {
		page(w, []map[string]any{
			{"id": "p0", "name": "Inbox", "inbox_project": true},
			{"id": "p1", "name": "Software"},
			{"id": "p2", "name": "3D Printing"},
			{"id": "p3", "name": "Someday/Maybe"},
		})
	})
	mux.HandleFunc("GET /sections", func(w http.ResponseWriter, _ *http.Request) {
		page(w, []map[string]any{{"id": "s1", "name": "Queue", "project_id": "p2"}})
	})
	mux.HandleFunc("GET /labels", func(w http.ResponseWriter, _ *http.Request) {
		page(w, []map[string]any{{"name": "next"}, {"name": "waiting_for"}, {"name": "home"}, {"name": "en"}})
	})
	mux.HandleFunc("GET /tasks", func(w http.ResponseWriter, r *http.Request) {
		all := []map[string]any{
			task("t1", "inbox one", "p0"), task("t2", "inbox two", "p0"), task("t3", "inbox three", "p0"),
			task("t4", "inbox four", "p0"), task("t5", "inbox five", "p0"), task("t6", "inbox six", "p0"),
			task("t7", "inbox seven", "p0"),
			task("o1", "ship v1", "p1", "@next"),
			task("o2", "write docs", "p1"),
		}
		var res []map[string]any
		for _, t := range all {
			if pid := r.URL.Query().Get("project_id"); pid == "" || pid == t["project_id"] {
				res = append(res, t)
			}
		}
		page(w, res)
	})
	mux.HandleFunc("GET /activities", func(w http.ResponseWriter, r *http.Request) {
		text, ok := f.captures[r.URL.Query().Get("object_id")]
		if !ok {
			page(w, []any{})
			return
		}
		page(w, []map[string]any{{"event_date": "2026-11-20T10:00:00Z", "extra_data": map[string]any{"content": text}}})
	})
	mux.HandleFunc("GET /comments", func(w http.ResponseWriter, r *http.Request) {
		page(w, f.comments[r.URL.Query().Get("task_id")])
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected Todoist request %s %s (a dry run never writes)", r.Method, r.URL.Path)
		http.Error(w, "no", 500)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return todoist.New("tok", todoist.WithBaseURL(srv.URL))
}

type fakeProposer struct {
	proposals map[string]proposer.Proposal
	inputs    map[string]proposer.ProposalInput
	pc        *proposer.PromptContext
	usage     proposer.Usage
}

func (f *fakeProposer) Propose(ctx context.Context, in proposer.ProposalInput) (proposer.Proposal, error) {
	f.pc, _ = proposer.PromptContextFrom(ctx)
	if f.inputs == nil {
		f.inputs = map[string]proposer.ProposalInput{}
	}
	f.inputs[in.TaskID] = in
	p, ok := f.proposals[in.TaskID]
	if !ok {
		return proposer.Proposal{}, errors.New("model unavailable")
	}
	return p, nil
}

func (f *fakeProposer) Totals() proposer.Usage { return f.usage }

func (f *fakeProposer) Revise(context.Context, proposer.ProposalInput, []proposer.Turn, string) (proposer.Proposal, error) {
	return proposer.Proposal{}, errors.New("not used")
}

func base(action string) proposer.Proposal {
	return proposer.Proposal{Action: action, Labels: []string{}, FirstActions: []string{}, Reason: "reason for " + action}
}

func TestRunReview(t *testing.T) {
	td := fakeTodoist{
		captures: map[string]string{"t1": "buy filament", "t3": "printer bed leveling notes"},
		comments: map[string][]map[string]any{"t1": {{"id": "c1", "item_id": "t1", "content": "PLA 1kg"}}},
	}
	task1 := base(proposer.ActionTask)
	task1.Project, task1.Section, task1.Priority, task1.Next = ptr("3D Printing"), ptr("Queue"), ptr("p1"), true
	task1.Labels = []string{"home"}
	task2 := task1 // second next in 3D Printing
	task2.Priority = ptr("p2")
	note3 := base(proposer.ActionNote)
	note3.Note = &proposer.NoteProposal{Path: "10-Resources/Development/printer.md", Mode: "append", Title: "Printer", Body: "b"}
	note4 := base(proposer.ActionNote) // create over an existing file: invalid
	note4.Note = &proposer.NoteProposal{Path: "10-Resources/Development/printer.md", Mode: "create", Title: "Printer", Body: "b"}
	unsure6 := base(proposer.ActionUnsure)
	unsure6.Question = ptr("which printer?")
	task7 := base(proposer.ActionTask) // Software already has next: ship v1 (label written as @next)
	task7.Project, task7.Priority, task7.Next = ptr("Software"), ptr("p3"), true

	fp := &fakeProposer{proposals: map[string]proposer.Proposal{
		"t1": task1, "t2": task2, "t3": note3, "t4": note4, "t6": unsure6, "t7": task7, // t5: proposer error
	}}
	var out bytes.Buffer
	fp.usage = proposer.Usage{Calls: 6, InputTokens: 100, CacheReadTokens: 500, OutputTokens: 60}
	err := runReview(context.Background(), review.New(td.serve(t), testVault(t), proposer.Single(fp), review.Options{}), &out)
	if err != nil {
		t.Fatal(err)
	}
	got := out.String()
	for _, want := range []string{
		"Inbox: 7 items",
		"[1/7] buy filament", // raw capture text from the activity log, not the task content
		"proposal: task · 3D Printing / Queue · @home · next · p1",
		"[2/7] inbox two", // no activity: falls back to the task content
		"result: ❓ project 3D Printing already has next: inbox one",
		"[3/7] printer bed leveling notes",
		"proposal: note · append 10-Resources/Development/printer.md",
		"result: ❓ invalid: note.path \"10-Resources/Development/printer.md\" already exists",
		"result: ❓ proposer error: model unavailable",
		"result: ❓ question: which printer?",
		"result: ❓ project Software already has next: ship v1",
		"tokens: 6 calls, input 100, cached input 500 (cache writes 0), output 60",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("output lacks %q\n%s", want, got)
		}
	}
	if n := strings.Count(got, "result: ok"); n != 2 {
		t.Errorf("%d ok results, want 2 (t1, t3)\n%s", n, got)
	}

	// The prompt context carries live data and the vault references.
	pc := fp.pc
	if pc == nil {
		t.Fatal("proposer got no prompt context")
	}
	system := proposer.BuildSystemPrompt(*pc)
	for _, want := range []string{"SKILL TEXT", "LABEL RULES TEXT", "PROJECT MAP TEXT", "sections: Queue", "has next: ship v1", "open task: write docs"} {
		if !strings.Contains(system, want) {
			t.Errorf("system prompt lacks %q", want)
		}
	}
	if len(pc.PlanDirs) != 0 {
		t.Errorf("PlanDirs = %v, want empty", pc.PlanDirs)
	}
	// The model sees the current content; the raw capture rides along when it differs.
	if in := fp.inputs["t1"]; in.Content != "inbox one" || in.OriginalCapture != "buy filament" {
		t.Errorf("t1 content %q original %q", in.Content, in.OriginalCapture)
	}
	if in := fp.inputs["t2"]; in.OriginalCapture != "" {
		t.Errorf("t2 original capture %q, want none", in.OriginalCapture)
	}
	// Item input: comments and vault candidates.
	if in := fp.inputs["t1"]; len(in.Comments) != 1 || in.Comments[0] != "PLA 1kg" {
		t.Errorf("t1 comments = %v", in.Comments)
	}
	if in := fp.inputs["t3"]; len(in.Candidates) == 0 || in.Candidates[0].Path != "10-Resources/Development/printer.md" {
		t.Errorf("t3 candidates = %v", in.Candidates)
	}
	// ("notes" folds to "note", so the note template file name matches too, after the printer note.)
	// Items are proposed oldest first.
	if fmt.Sprint(fp.inputs["t1"].AddedAt.Before(fp.inputs["t7"].AddedAt)) != "true" {
		t.Error("added_at not carried")
	}
}
