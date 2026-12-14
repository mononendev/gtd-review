package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mononendev/gtd-review/internal/proposer"
	"github.com/mononendev/gtd-review/internal/review"
)

// evalProposer answers by item key (the task ID, or the text of a capture). Revise answers a rejection from retries
// and a correction from revisions.
type evalProposer struct {
	proposals, retries, revisions map[string]proposer.Proposal
	warms                         int
}

func key(in proposer.ProposalInput) string {
	if in.TaskID != "" {
		return in.TaskID
	}
	return in.Content
}

func (f *evalProposer) Propose(_ context.Context, in proposer.ProposalInput) (proposer.Proposal, error) {
	p, ok := f.proposals[key(in)]
	if !ok {
		return proposer.Proposal{}, context.DeadlineExceeded
	}
	return p, nil
}

func (f *evalProposer) Revise(_ context.Context, in proposer.ProposalInput, h []proposer.Turn, msg string) (proposer.Proposal, error) {
	if h[len(h)-1].Role == proposer.RoleRejected {
		return f.retries[key(in)], nil
	}
	if msg != "These are for the printer." {
		return proposer.Proposal{}, fmt.Errorf("revise got message %q, want the item's correction", msg)
	}
	return f.revisions[key(in)], nil
}

func (f *evalProposer) Warm(context.Context, proposer.PromptContext) error { f.warms++; return nil }

func (f *evalProposer) Totals() proposer.Usage { return proposer.Usage{Calls: 12, InputTokens: 7} }

func evalTask(project string) proposer.Proposal {
	p := base(proposer.ActionTask)
	p.Project, p.Priority = ptr(project), ptr("p3")
	if project == "3D Printing" {
		p.Section = ptr("Queue")
	}
	return p
}

func TestRunEval(t *testing.T) {
	items, err := loadEvalItems("testdata/eval-items.json")
	if err != nil {
		t.Fatal(err)
	}
	unsure := base(proposer.ActionUnsure)
	unsure.Question = ptr("which one?")
	noNote := base(proposer.ActionNote) // note without a note object: invalid, twice
	someday := base(proposer.ActionSomeday)
	note := base(proposer.ActionNote)
	note.Note = &proposer.NoteProposal{Path: "10-Resources/Development/printer.md", Mode: "append", Title: "Printer", Body: "b"}
	fixed := evalTask("3D Printing")
	fixed.AnsweredBy = "claude"
	fp := &evalProposer{
		proposals: map[string]proposer.Proposal{
			"i-correct": evalTask("3D Printing"), "i-wrong": evalTask("3D Printing"), "i-asked": unsure,
			"i-invalid": noNote, "i-retried": noNote, "i-someday": someday, // i-error: none
			"rev-fixed":                 evalTask("Software"),
			"printer bed leveling idea": note,
			"printer enclosure sketch":  note,
		},
		retries:   map[string]proposer.Proposal{"i-invalid": noNote, "i-retried": evalTask("3D Printing")},
		revisions: map[string]proposer.Proposal{"rev-fixed": fixed},
	}
	ids := make([]string, len(items))
	for i, it := range items {
		ids[i] = it.ID
	}
	td := fakeTodoist{}
	r := review.New(td.serve(t), testVault(t), proposer.Single(fp), review.Options{ExcludeTaskIDs: ids})
	var out, jsonl bytes.Buffer
	if err := runEval(context.Background(), r, items, "local", "qwen", &out, &jsonl); err != nil {
		t.Fatal(err)
	}
	got := out.String()
	for _, want := range []string{
		"[1/10] inbox i-correct correct",
		"[2/10] inbox i-wrong wrong",
		"[3/10] inbox i-asked asked",
		"[4/10] inbox i-invalid invalid",
		"[5/10] inbox i-retried correct",
		"[6/10] inbox i-error error",
		"[7/10] inbox i-someday correct",
		"[8/10] revise rev-fixed correct",
		"[9/10] capture cap-ok correct",
		"[10/10] capture cap-wrong wrong",
		"proposer: local (qwen)  items: 10\n",
		"correct 5  wrong 2  asked 1  invalid 1  error 1\n",
		"validation retries: 2 (20% of items)\n",
		"warm-up ",
		"tokens: 12 calls, input 7, cached input 0 (cache writes 0), output 0\n",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("output lacks %q\n%s", want, got)
		}
	}
	if fp.warms != 1 {
		t.Errorf("warm-ups = %d, want 1", fp.warms)
	}
	lines := strings.Split(strings.TrimSpace(jsonl.String()), "\n")
	if len(lines) != 10 {
		t.Fatalf("%d out lines, want 10", len(lines))
	}
	byID := map[string]map[string]any{}
	for _, l := range lines {
		var m map[string]any
		if err := json.Unmarshal([]byte(l), &m); err != nil {
			t.Fatal(err)
		}
		byID[m["id"].(string)] = m
	}
	if m := byID["i-retried"]; m["retried"] != true || m["outcome"] != "correct" || m["project"] != "3D Printing" {
		t.Errorf("i-retried = %v", m)
	}
	if m := byID["i-correct"]; m["retried"] != false {
		t.Errorf("i-correct retried = %v", m["retried"])
	}
	if m := byID["rev-fixed"]; m["answered_by"] != "claude" || m["project"] != "3D Printing" {
		t.Errorf("rev-fixed = %v", m)
	}
	if m := byID["i-asked"]; m["question"] != "which one?" {
		t.Errorf("i-asked = %v", m)
	}
	if m := byID["i-error"]; m["outcome"] != "error" || m["problem"] == "" {
		t.Errorf("i-error = %v", m)
	}
	if m := byID["i-invalid"]; !strings.HasPrefix(m["problem"].(string), "invalid: ") {
		t.Errorf("i-invalid = %v", m)
	}
}

func TestParseEvalItemsErrors(t *testing.T) {
	for name, tc := range map[string]struct{ json, want string }{
		"unknown kind":     {`{"items":[{"id":"a","kind":"x","text":"t"}]}`, `item "a" has unknown kind "x"`},
		"missing project":  {`{"items":[{"id":"a","kind":"inbox","text":"t"}]}`, `item "a" (inbox) needs expected_project`},
		"missing revision": {`{"items":[{"id":"a","kind":"revise","text":"t","expected_project":"P"}]}`, `item "a" (revise) needs correction`},
		"missing action":   {`{"items":[{"id":"a","kind":"capture","text":"t"}]}`, `item "a" (capture) needs expected_action`},
		"duplicate":        {`{"items":[{"id":"a","kind":"capture","text":"t","expected_action":"note"},{"id":"a","kind":"capture","text":"t","expected_action":"note"}]}`, `duplicate item id "a"`},
		"empty text":       {`{"items":[{"id":"a","kind":"capture","text":"","expected_action":"note"}]}`, `item "a" has empty text`},
		"empty list":       {`{"items":[]}`, "no items"},
		"unknown field":    {`{"items":[{"id":"a","kind":"capture","text":"t","expected_action":"note","extra":1}]}`, "unknown field"},
	} {
		if _, err := parseEvalItems([]byte(tc.json)); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want %q", name, err, tc.want)
		}
	}
	if _, err := loadEvalItems(filepath.Join(t.TempDir(), "none.json")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("missing file: %v", err)
	}
}
