package review

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/anthropics/anthropic-sdk-go/v2/option"
	"github.com/mononendev/gtd-review/internal/proposer"
	"github.com/mononendev/gtd-review/internal/todoist"
	"github.com/mononendev/gtd-review/internal/vault"
)

type fakeTodo struct {
	todoist.API // unimplemented calls panic: the runner must not make them
	captureErr  error
	commentsErr error
}

func (f fakeTodo) ListProjects(context.Context) ([]todoist.Project, error) {
	return []todoist.Project{{ID: "p0", Name: "Inbox", InboxProject: true}, {ID: "p1", Name: "Cars"}}, nil
}
func (f fakeTodo) ListTasks(_ context.Context, q todoist.TaskQuery) ([]todoist.Task, error) {
	t := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	return []todoist.Task{
		{ID: "b", Content: "second", ProjectID: "p0", AddedAt: t.Add(time.Hour)},
		{ID: "a", Content: "first", ProjectID: "p0", AddedAt: t},
		{ID: "c", Content: "done", ProjectID: "p0", Checked: true},
	}, nil
}
func (f fakeTodo) CreateTask(context.Context, todoist.CreateParams) (todoist.Task, error) {
	return todoist.Task{}, errors.New("not used")
}
func (f fakeTodo) CaptureText(context.Context, string) (string, error) { return "", f.captureErr }
func (f fakeTodo) ListComments(context.Context, string) ([]todoist.Comment, error) {
	if f.commentsErr != nil {
		return nil, f.commentsErr
	}
	return []todoist.Comment{{Content: "kept"}, {Content: "gone", IsDeleted: true}}, nil
}

type fakeProposer struct{ p proposer.Proposal }

func (f fakeProposer) Propose(context.Context, proposer.ProposalInput) (proposer.Proposal, error) {
	return f.p, nil
}
func (f fakeProposer) Revise(context.Context, proposer.ProposalInput, []proposer.Turn, string) (proposer.Proposal, error) {
	return f.p, nil
}

func TestInboxOrderCaptureFallbackAndFingerprint(t *testing.T) {
	v, err := vault.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	r := New(fakeTodo{captureErr: errors.New("activity log down")}, v, proposer.Single(fakeProposer{}), Options{})
	items, err := r.Inbox(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 2 || items[0].Task.ID != "a" || items[1].Task.ID != "b" {
		t.Fatalf("items = %+v, want a then b (oldest first, closed task dropped)", items)
	}
	if items[0].Input.Content != "first" {
		t.Errorf("capture fallback = %q, want task content", items[0].Input.Content)
	}
	if got := items[0].Input.Comments; len(got) != 1 || got[0] != "kept" {
		t.Errorf("comments = %v", got)
	}
	if items[0].Fingerprint != todoist.Fingerprint(items[0].Task) || items[0].Fingerprint == "" {
		t.Errorf("fingerprint = %q", items[0].Fingerprint)
	}
}

func TestProposeAndReviseUpdateState(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "00-System/Utility/skills/daily-review/references")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"../SKILL.md", "label-rules.md", "project-map.md", "obsidian-note-template.md"} {
		if err := os.WriteFile(filepath.Join(dir, f), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	v, _ := vault.Open(root)
	next := proposer.Proposal{
		Action: proposer.ActionTask, Project: ptr("Cars"), Priority: ptr("p1"), Next: true,
		Labels: []string{}, FirstActions: []string{}, Reason: "r",
	}
	r := New(fakeTodo{}, v, proposer.Single(fakeProposer{p: next}), Options{})
	c, err := r.LoadContext(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	state := c.NewRuleState()
	it := Item{Task: todoist.Task{ID: "a", Content: "first"}}
	if _, problem, err := r.ProposeItem(context.Background(), c, it, state); err != nil || problem != "" {
		t.Fatalf("first: problem %q err %v", problem, err)
	}
	// The accepted next now holds the project; the next item's proposal is a problem.
	it2 := Item{Task: todoist.Task{ID: "b", Content: "second"}}
	if _, problem, _ := r.ProposeItem(context.Background(), c, it2, state); problem != "project Cars already has next: first" {
		t.Errorf("second: problem %q", problem)
	}
	// Revise with a fresh state passes; invalid proposals come back as a problem, not an error.
	if _, problem, err := r.ReviseItem(context.Background(), c, it, nil, "again", c.NewRuleState()); err != nil || problem != "" {
		t.Errorf("revise: problem %q err %v", problem, err)
	}
	bad := next
	bad.Priority = nil
	r = New(fakeTodo{}, v, proposer.Single(fakeProposer{p: bad}), Options{})
	if _, problem, err := r.ProposeItem(context.Background(), c, it, c.NewRuleState()); err != nil || problem != "invalid: task needs a priority" {
		t.Errorf("invalid: problem %q err %v", problem, err)
	}
}

func ptr[T any](v T) *T { return &v }

func (f fakeTodo) ListSections(context.Context, string) ([]todoist.Section, error) { return nil, nil }
func (f fakeTodo) ListLabels(context.Context) ([]todoist.Label, error) {
	return []todoist.Label{{Name: "home"}}, nil
}

func TestCaptureItemAndProposal(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "Swole"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "Swole", "Bench press.md"), []byte("# Bench press\nlog"), 0o644); err != nil {
		t.Fatal(err)
	}
	v, _ := vault.Open(root)
	note := proposer.Proposal{
		Action: proposer.ActionNote, Labels: []string{}, FirstActions: []string{}, Reason: "r",
		Note: &proposer.NoteProposal{Path: "Swole/Bench press.md", Mode: proposer.NoteAppend, Title: "11-30", Body: "5x5 at 80kg"},
	}
	r := New(fakeTodo{}, v, proposer.Single(fakeProposer{p: note}), Options{})
	it, err := r.Capture(context.Background(), "  bench press 5x5 at 80kg ")
	if err != nil {
		t.Fatal(err)
	}
	if !it.IsCapture() || it.Task.ID != "" || it.Fingerprint != "" || it.Capture != "bench press 5x5 at 80kg" ||
		it.Input.Source != proposer.SourceCapture || it.Input.Content != it.Capture {
		t.Fatalf("capture item = %+v", it)
	}
	if len(it.Input.Candidates) != 1 || it.Input.Candidates[0].Path != "Swole/Bench press.md" {
		t.Fatalf("candidates = %+v", it.Input.Candidates)
	}
	if _, err := r.Capture(context.Background(), "  "); err == nil {
		t.Error("empty capture accepted")
	}

	// A capture never touches the rule state, which may be nil.
	c := &Context{}
	c.Prompt.Projects = []proposer.ProjectInfo{{Name: "Inbox"}}
	if _, problem, err := r.ProposeItem(context.Background(), c, it, nil); err != nil || problem != "" {
		t.Fatalf("propose: problem %q err %v", problem, err)
	}
	if _, problem, err := r.ReviseItem(context.Background(), c, it, nil, "again", nil); err != nil || problem != "" {
		t.Fatalf("revise: problem %q err %v", problem, err)
	}

	// Capture validation: a task answer is a problem, and a missing append target too.
	task := proposer.Proposal{Action: proposer.ActionTask, Project: ptr("Cars"), Priority: ptr("p3"), Labels: []string{}, FirstActions: []string{}, Reason: "r"}
	r = New(fakeTodo{}, v, proposer.Single(fakeProposer{p: task}), Options{})
	if _, problem, _ := r.ProposeItem(context.Background(), c, it, nil); problem != "invalid: a vault capture can only be note or unsure, not \"task\"" {
		t.Errorf("task answer: problem %q", problem)
	}
	missing := note
	missing.Note = &proposer.NoteProposal{Path: "Swole/none.md", Mode: proposer.NoteAppend, Title: "t", Body: "b"}
	r = New(fakeTodo{}, v, proposer.Single(fakeProposer{p: missing}), Options{})
	if _, problem, _ := r.ProposeItem(context.Background(), c, it, nil); problem == "" {
		t.Error("append to a missing note accepted")
	}
}

func TestCaptureDailyNoteFirstAndLocation(t *testing.T) {
	root := t.TempDir()
	v, _ := vault.Open(root)
	// 2026-12-01 03:30 UTC is still Nov 30 in New York.
	utc := time.Date(2026, 12, 1, 3, 30, 0, 0, time.UTC)
	ny, _ := time.LoadLocation("America/New_York")
	newRunner := func(p proposer.Proposal) *Runner {
		return New(fakeTodo{}, v, proposer.Single(fakeProposer{p: p}), Options{Now: func() time.Time { return utc }, Location: ny})
	}
	journal := proposer.Proposal{Action: proposer.ActionNote, Labels: []string{}, FirstActions: []string{}, Reason: "r"}
	journal.Note = &proposer.NoteProposal{Path: vault.DailyDir + "/11-30-2026.md", Mode: proposer.NoteCreate, Title: "Day", Body: "walk"}
	r := newRunner(journal)
	c := &Context{}

	it, err := r.Capture(context.Background(), "journal: walked")
	if err != nil {
		t.Fatal(err)
	}
	in := it.Input
	if in.DailyNotePath != vault.DailyDir+"/11-30-2026.md" || in.DailyNoteExists || in.Today.Format("2006-01-02") != "2026-11-30" {
		t.Fatalf("first capture input = %+v", in)
	}
	if _, problem, _ := r.ProposeItem(context.Background(), c, it, nil); problem != "" {
		t.Fatalf("create: %q", problem)
	}
	msg := proposer.BuildUserMessage(in)
	if !strings.Contains(msg, "does not exist yet") {
		t.Errorf("message = %s", msg)
	}

	// The day's note now exists: the second journal capture sees it first, and an append validates.
	if err := v.WriteNote(vault.NoteRequest{Path: vault.DailyDir + "/11-30-2026.md", Mode: vault.ModeCreate, Body: "# Day\nwalk"}); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "10-Resources"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "10-Resources", "Journal ideas.md"), []byte("# Journal ideas"), 0o644); err != nil {
		t.Fatal(err)
	}
	journal.Note = &proposer.NoteProposal{Path: vault.DailyDir + "/11-30-2026.md", Mode: proposer.NoteAppend, Title: "Evening", Body: "tea"}
	r = newRunner(journal)
	it, err = r.Capture(context.Background(), "journal ideas: tea")
	if err != nil {
		t.Fatal(err)
	}
	if !it.Input.DailyNoteExists || it.Input.Candidates[0].Path != vault.DailyDir+"/11-30-2026.md" {
		t.Fatalf("candidates = %+v exists %v", it.Input.Candidates, it.Input.DailyNoteExists)
	}
	n := 0
	for _, x := range it.Input.Candidates {
		if x.Path == vault.DailyDir+"/11-30-2026.md" {
			n++
		}
	}
	if n != 1 || len(it.Input.Candidates) > maxCandidates {
		t.Errorf("candidates not deduplicated or capped: %+v", it.Input.Candidates)
	}
	if _, problem, err := r.ProposeItem(context.Background(), c, it, nil); err != nil || problem != "" {
		t.Fatalf("append: problem %q err %v", problem, err)
	}
	if msg := proposer.BuildUserMessage(it.Input); !strings.Contains(msg, "exists (it is the first candidate note)") {
		t.Errorf("message = %s", msg)
	}

	// Inbox items get the same date and daily note.
	items, err := r.Inbox(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if items[0].Input.DailyNotePath != vault.DailyDir+"/11-30-2026.md" || !items[0].Input.DailyNoteExists {
		t.Errorf("inbox input = %+v", items[0].Input)
	}
}

const noNoteJSON = `{"action":"note","title":null,"project":null,"section":null,"labels":[],"next":false,"priority":null,"due":null,"note":null,"first_actions":[],"question":null,"reason":"r","related_note":null,"plan_dir":null,"reply":null,"assist":null}`
const goodNoteJSON = `{"action":"note","title":null,"project":null,"section":null,"labels":[],"next":false,"priority":null,"due":null,"note":{"path":"10-Resources/Personal/Quotes.md","mode":"create","title":"Quote","body":"fetched text"},"first_actions":[],"question":null,"reason":"r","related_note":null,"plan_dir":null,"reply":null,"assist":null}`

// retryServer answers with the given texts in order and records the request bodies.
func retryServer(t *testing.T, texts ...string) (*proposer.Claude, *[]map[string]any) {
	t.Helper()
	var bodies []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		json.Unmarshal(raw, &body)
		bodies = append(bodies, body)
		text := texts[min(len(bodies), len(texts))-1]
		out, _ := json.Marshal(map[string]any{
			"id": "m", "type": "message", "role": "assistant", "model": "x", "stop_reason": "end_turn", "stop_sequence": nil,
			"content": []any{map[string]any{"type": "text", "text": text}},
			"usage":   map[string]any{"input_tokens": 10, "output_tokens": 5, "cache_read_input_tokens": 0, "cache_creation_input_tokens": 0},
		})
		w.Header().Set("Content-Type", "application/json")
		w.Write(out)
	}))
	t.Cleanup(srv.Close)
	return proposer.NewClaude("k", "m", option.WithBaseURL(srv.URL), option.WithMaxRetries(0)), &bodies
}

// msgTexts returns the roles of the request's messages and the text blocks of all of them in order.
func msgTexts(body map[string]any) (roles, texts []string) {
	for _, m := range body["messages"].([]any) {
		mm := m.(map[string]any)
		roles = append(roles, mm["role"].(string))
		for _, b := range mm["content"].([]any) {
			texts = append(texts, b.(map[string]any)["text"].(string))
		}
	}
	return
}

func TestValidationRetry(t *testing.T) {
	v, _ := vault.Open(t.TempDir())
	ctx := context.Background()
	c := &Context{}
	c.Prompt.Projects = []proposer.ProjectInfo{{Name: "Inbox"}}
	it := Item{Task: todoist.Task{ID: "a", Content: "https://example.com"}, Input: proposer.ProposalInput{TaskID: "a", Content: "https://example.com"}}

	// Propose: the first answer has no note object; the retry carries the error and the rejected answer.
	cl, bodies := retryServer(t, noNoteJSON, goodNoteJSON)
	r := New(fakeTodo{}, v, proposer.Single(cl), Options{})
	p, problem, err := r.ProposeItem(ctx, c, it, c.NewRuleState())
	if err != nil || problem != "" || p.Note == nil || p.Note.Body != "fetched text" {
		t.Fatalf("propose: %+v problem %q err %v", p, problem, err)
	}
	if len(*bodies) != 2 {
		t.Fatalf("requests = %d, want 2", len(*bodies))
	}
	roles, texts := msgTexts((*bodies)[1])
	if strings.Join(roles, ",") != "user" || len(texts) != 3 || !strings.Contains(texts[1], "action: \"note\"") ||
		texts[2] != "Your proposal was rejected: note needs a note object. Return a corrected proposal." {
		t.Errorf("retry conversation = %v %q", roles, texts)
	}
	if u := r.Usage(); u.Calls != 2 || u.InputTokens != 20 {
		t.Errorf("usage = %+v, want both calls counted", u)
	}

	// Revise: the retry keeps the history and the user's message before the rejected answer.
	cl, bodies = retryServer(t, noNoteJSON, goodNoteJSON)
	r = New(fakeTodo{}, v, proposer.Single(cl), Options{})
	hist := []proposer.Turn{{Role: proposer.RoleAssistant, Content: "{}"}}
	p, problem, err = r.ReviseItem(ctx, c, it, hist, "note the linked content", c.NewRuleState())
	if err != nil || problem != "" || p.Note == nil {
		t.Fatalf("revise: %+v problem %q err %v", p, problem, err)
	}
	roles, texts = msgTexts((*bodies)[1])
	// item, earlier proposal, the user's message, the rejected answer, the rejection
	if strings.Join(roles, ",") != "user" || len(texts) != 5 ||
		!strings.Contains(texts[2], "note the linked content") || !strings.Contains(texts[3], "action: \"note\"") ||
		!strings.HasPrefix(texts[4], "Your proposal was rejected: note needs a note object") {
		t.Errorf("revise retry conversation = %v %q", roles, texts)
	}

	// A second invalid answer is returned as the problem (one retry only).
	cl, bodies = retryServer(t, noNoteJSON)
	r = New(fakeTodo{}, v, proposer.Single(cl), Options{})
	if _, problem, err = r.ProposeItem(ctx, c, it, c.NewRuleState()); err != nil || problem != "invalid: note needs a note object" {
		t.Errorf("second failure: problem %q err %v", problem, err)
	}
	if len(*bodies) != 2 {
		t.Errorf("requests = %d, want exactly one retry", len(*bodies))
	}

	// A rule problem (valid proposal) is not retried.
	cl, bodies = retryServer(t, goodNoteJSON)
	r = New(fakeTodo{}, v, proposer.Single(cl), Options{})
	if _, problem, _ = r.ProposeItem(ctx, c, it, c.NewRuleState()); problem != "" || len(*bodies) != 1 {
		t.Errorf("valid answer retried: problem %q requests %d", problem, len(*bodies))
	}
}

func TestValidationRetryFailureKeepsFirstProblem(t *testing.T) {
	v, _ := vault.Open(t.TempDir())
	c := &Context{}
	c.Prompt.Projects = []proposer.ProjectInfo{{Name: "Inbox"}}
	it := Item{Task: todoist.Task{ID: "a", Content: "x"}, Input: proposer.ProposalInput{TaskID: "a", Content: "x"}}
	// The second response is not JSON: the retry call errors, the first problem stands.
	cl, _ := retryServer(t, noNoteJSON, "not json")
	r := New(fakeTodo{}, v, proposer.Single(cl), Options{})
	_, problem, err := r.ProposeItem(context.Background(), c, it, c.NewRuleState())
	if err != nil || problem != "invalid: note needs a note object" {
		t.Errorf("problem %q err %v", problem, err)
	}
	if u := r.Usage(); u.Calls != 2 {
		t.Errorf("usage = %+v", u)
	}
}

func TestLoadContextNoteIndex(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "00-System/Utility/skills/daily-review/references")
	os.MkdirAll(dir, 0o755)
	for _, f := range []string{"../SKILL.md", "label-rules.md", "project-map.md", "obsidian-note-template.md"} {
		os.WriteFile(filepath.Join(dir, f), []byte("x"), 0o644)
	}
	os.MkdirAll(filepath.Join(root, "10-Resources/Personal"), 0o755)
	os.WriteFile(filepath.Join(root, "10-Resources/Personal/Social & Philosophy.md"), []byte("# S"), 0o644)
	v, _ := vault.Open(root)
	c, err := New(fakeTodo{}, v, proposer.Single(fakeProposer{}), Options{}).LoadContext(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(c.Prompt.NoteIndex, "|"); got != "10-Resources/Personal/Social & Philosophy.md" {
		t.Errorf("NoteIndex = %q", got)
	}
}

func TestRecentNotes(t *testing.T) {
	base := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	entries := []vault.NoteEntry{
		{Path: "a.md", ModTime: base},
		{Path: "b.md", ModTime: base.Add(3 * time.Hour)},
		{Path: "c.md", ModTime: base.Add(2 * time.Hour)},
		{Path: "d.md", ModTime: base.Add(2 * time.Hour)},
		{Path: "e.md", ModTime: base.Add(time.Hour)},
	}
	if got := strings.Join(recentNotes(entries, 3), "|"); got != "b.md|c.md|d.md" {
		t.Errorf("recentNotes(3) = %q, want the newest three sorted by path", got)
	}
	// A tie at the cut keeps the smaller path.
	if got := strings.Join(recentNotes(entries, 2), "|"); got != "b.md|c.md" {
		t.Errorf("recentNotes(2) = %q", got)
	}
	if got := strings.Join(recentNotes(entries, 10), "|"); got != "a.md|b.md|c.md|d.md|e.md" {
		t.Errorf("recentNotes(10) = %q", got)
	}
	if entries[0].Path != "a.md" || entries[1].Path != "b.md" {
		t.Error("recentNotes reordered its input")
	}
}

func TestLoadContextRecentNotes(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "00-System/Utility/skills/daily-review/references")
	os.MkdirAll(dir, 0o755)
	for _, f := range []string{"../SKILL.md", "label-rules.md", "project-map.md", "obsidian-note-template.md"} {
		os.WriteFile(filepath.Join(dir, f), []byte("x"), 0o644)
	}
	os.MkdirAll(filepath.Join(root, "10-Resources"), 0o755)
	for i := 0; i < proposer.LocalRecentNotes+5; i++ {
		p := filepath.Join(root, "10-Resources", fmt.Sprintf("n%03d.md", i))
		os.WriteFile(p, []byte("# n"), 0o644)
		mt := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC).Add(time.Duration(i) * time.Minute)
		os.Chtimes(p, mt, mt)
	}
	v, _ := vault.Open(root)
	c, err := New(fakeTodo{}, v, proposer.Single(fakeProposer{}), Options{}).LoadContext(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(c.Prompt.NoteIndex) != proposer.LocalRecentNotes+5 || len(c.Prompt.RecentNotes) != proposer.LocalRecentNotes {
		t.Fatalf("index %d, recent %d", len(c.Prompt.NoteIndex), len(c.Prompt.RecentNotes))
	}
	if c.Prompt.RecentNotes[0] != "10-Resources/n005.md" {
		t.Errorf("first recent note = %q, want the oldest of the newest 200", c.Prompt.RecentNotes[0])
	}
}

type exampleTodo struct{ fakeTodo }

func (exampleTodo) ListTasks(context.Context, todoist.TaskQuery) ([]todoist.Task, error) {
	return []todoist.Task{
		{ID: "x1", Content: "keep me", ProjectID: "p1", Labels: []string{"next"}},
		{ID: "x2", Content: "leak me", ProjectID: "p1", Labels: []string{"next"}},
	}, nil
}

func TestExcludeTaskIDsSkipsExamplesAndNextHolders(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "00-System/Utility/skills/daily-review/references")
	os.MkdirAll(dir, 0o755)
	for _, f := range []string{"../SKILL.md", "label-rules.md", "project-map.md", "obsidian-note-template.md"} {
		os.WriteFile(filepath.Join(dir, f), []byte("x"), 0o644)
	}
	v, _ := vault.Open(root)
	r := New(exampleTodo{}, v, proposer.Single(fakeProposer{}), Options{ExcludeTaskIDs: []string{"x2"}})
	c, err := r.LoadContext(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var cars proposer.ProjectInfo
	for _, p := range c.Prompt.Projects {
		if p.Name == "Cars" {
			cars = p
		}
	}
	if len(cars.ExampleTasks) != 1 || cars.ExampleTasks[0] != "keep me" || len(cars.NextHolders) != 1 || cars.NextHolders[0].ID != "x1" {
		t.Errorf("Cars = %+v, want only x1", cars)
	}
}

func TestReplayItem(t *testing.T) {
	root := t.TempDir()
	os.MkdirAll(filepath.Join(root, "10-Resources"), 0o755)
	os.WriteFile(filepath.Join(root, "10-Resources/printer.md"), []byte("# Printer calibration\nbed leveling steps\n"), 0o644)
	v, _ := vault.Open(root)
	r := New(fakeTodo{}, v, proposer.Single(fakeProposer{}), Options{Now: func() time.Time { return time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC) }})
	added := time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC)
	it := r.ReplayItem("e1", "printer bed leveling", added)
	if it.Task.ID != "e1" || it.Capture != "printer bed leveling" || it.Input.TaskID != "e1" || it.Input.Content != "printer bed leveling" ||
		!it.Input.AddedAt.Equal(added) || it.IsCapture() {
		t.Errorf("item = %+v", it)
	}
	if len(it.Input.Candidates) == 0 || it.Input.Candidates[0].Path != "10-Resources/printer.md" {
		t.Errorf("candidates = %+v", it.Input.Candidates)
	}
	if it.Input.DailyNotePath != vault.DailyDir+"/12-01-2026.md" || it.Input.Today.IsZero() {
		t.Errorf("date not set: %+v", it.Input)
	}
}

func TestValidationRetriesCounter(t *testing.T) {
	v, _ := vault.Open(t.TempDir())
	c := &Context{}
	c.Prompt.Projects = []proposer.ProjectInfo{{Name: "Inbox"}}
	it := Item{Task: todoist.Task{ID: "a", Content: "x"}, Input: proposer.ProposalInput{TaskID: "a", Content: "x"}}
	cl, _ := retryServer(t, noNoteJSON, goodNoteJSON)
	r := New(fakeTodo{}, v, proposer.Single(cl), Options{})
	if _, _, err := r.ProposeItem(context.Background(), c, it, c.NewRuleState()); err != nil {
		t.Fatal(err)
	}
	if n := r.ValidationRetries(); n != 1 {
		t.Errorf("retries = %d, want 1", n)
	}
	cl, _ = retryServer(t, goodNoteJSON)
	r = New(fakeTodo{}, v, proposer.Single(cl), Options{})
	r.ProposeItem(context.Background(), c, it, c.NewRuleState())
	if n := r.ValidationRetries(); n != 0 {
		t.Errorf("retries = %d, want 0", n)
	}
}

func TestCandidatesFollowLinks(t *testing.T) {
	root := t.TempDir()
	for p, body := range map[string]string{
		"10-Resources/Dev/Ceph.md":        "# Ceph\ncluster",
		"10-Resources/Zebra.md":           "# Zebra\nstripes, see [[Hub]]",
		"10-Resources/Hub.md":             "# Hub\nindex",
		"10-Resources/Unrelated.md":       "# Unrelated\nnothing",
		vault.DailyDir + "/11-29-2026.md": "zebra [[Hub]]",
	} {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(root, p)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, p), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	v, _ := vault.Open(root)
	r := New(fakeTodo{}, v, proposer.Single(fakeProposer{}), Options{})
	it, err := r.Item(context.Background(), todoist.Task{ID: "t", Content: "zebra", Description: "check [[Ceph]] and [[Missing]]"})
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, c := range it.Input.Candidates {
		got = append(got, c.Path)
	}
	// Linked note first, then the search hit (the daily note ranks as a hit too), then the neighbour of the hit.
	want := []string{"10-Resources/Dev/Ceph.md", "10-Resources/Zebra.md", vault.DailyDir + "/11-29-2026.md", "10-Resources/Hub.md"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("candidates = %v, want %v", got, want)
	}

	// Without a graph only the search hits remain.
	for _, c := range r.candidates(nil, "zebra", "[[Ceph]]") {
		if c.Path == "10-Resources/Dev/Ceph.md" || c.Path == "10-Resources/Hub.md" {
			t.Errorf("nil graph added %s", c.Path)
		}
	}
}

type archivedTodo struct{ fakeTodo }

func (archivedTodo) ListProjects(context.Context) ([]todoist.Project, error) {
	return []todoist.Project{
		{ID: "p0", Name: "Inbox", InboxProject: true},
		{ID: "p1", Name: "Cars"},
		{ID: "p2", Name: "Old", IsArchived: true},
		{ID: "p3", Name: "Gone", IsDeleted: true},
	}, nil
}
func (archivedTodo) ListSections(_ context.Context, project string) ([]todoist.Section, error) {
	return []todoist.Section{
		{ID: "s1", ProjectID: "p1", Name: "Live"},
		{ID: "s2", ProjectID: "p1", Name: "Archived", IsArchived: true},
		{ID: "s3", ProjectID: "p1", Name: "Deleted", IsDeleted: true},
	}, nil
}
func (archivedTodo) ListTasks(context.Context, todoist.TaskQuery) ([]todoist.Task, error) {
	return []todoist.Task{
		{ID: "x1", Content: "waiting on bob", ProjectID: "p1", Labels: []string{"next", "waiting_for"}},
		{ID: "x2", Content: "old task", ProjectID: "p2", Labels: []string{"next"}},
	}, nil
}

func TestLoadContextSkipsArchivedAndDeleted(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "00-System/Utility/skills/daily-review/references")
	os.MkdirAll(dir, 0o755)
	for _, f := range []string{"../SKILL.md", "label-rules.md", "project-map.md", "obsidian-note-template.md"} {
		os.WriteFile(filepath.Join(dir, f), []byte("x"), 0o644)
	}
	v, _ := vault.Open(root)
	c, err := New(archivedTodo{}, v, proposer.Single(fakeProposer{}), Options{}).LoadContext(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	var cars proposer.ProjectInfo
	for _, p := range c.Prompt.Projects {
		names = append(names, p.Name)
		if p.Name == "Cars" {
			cars = p
		}
	}
	if got := strings.Join(names, "|"); got != proposer.InboxProject+"|Cars" {
		t.Errorf("projects = %q, want only live ones", got)
	}
	if len(cars.Sections) != 1 || cars.Sections[0] != "Live" {
		t.Errorf("sections = %v, want [Live]", cars.Sections)
	}
	if len(cars.NextHolders) != 1 || cars.NextHolders[0].ID != "x1" || !cars.NextHolders[0].WaitingFor {
		t.Errorf("next holders = %+v, want x1 with WaitingFor", cars.NextHolders)
	}
}

func TestInboxCommentErrorFails(t *testing.T) {
	v, err := vault.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	r := New(fakeTodo{commentsErr: errors.New("boom")}, v, proposer.Single(fakeProposer{}), Options{})
	_, err = r.Inbox(context.Background())
	if err == nil || !strings.Contains(err.Error(), "review: comments of task") {
		t.Fatalf("err = %v, want review: comments of task", err)
	}
}

// namedProposer answers with its own name in the proposal's question so tests see which route ran.
type namedProposer struct {
	name  string
	calls *[]string
	usage proposer.Usage
}

func (n *namedProposer) Propose(context.Context, proposer.ProposalInput) (proposer.Proposal, error) {
	*n.calls = append(*n.calls, n.name)
	return proposer.Proposal{}, nil
}
func (n *namedProposer) Revise(ctx context.Context, in proposer.ProposalInput, _ []proposer.Turn, _ string) (proposer.Proposal, error) {
	return n.Propose(ctx, in)
}
func (n *namedProposer) Totals() proposer.Usage { return n.usage }

func TestProposeItemUsesRouteOfSource(t *testing.T) {
	v, _ := vault.Open(t.TempDir())
	var calls []string
	def := &namedProposer{name: "default", calls: &calls}
	capt := &namedProposer{name: "capture", calls: &calls}
	act := &namedProposer{name: "activate", calls: &calls}
	r := New(fakeTodo{}, v, proposer.Routes{Default: def, ByKind: map[string]proposer.Proposer{"capture": capt, "someday_activate": act}}, Options{})
	c := &Context{}
	for _, src := range []string{proposer.SourceCapture, proposer.SourceInbox, proposer.SourceActivate} {
		it := Item{Input: proposer.ProposalInput{Source: src, Content: "x"}}
		if _, _, err := r.ProposeItem(context.Background(), c, it, c.NewRuleState()); err != nil {
			t.Fatal(err)
		}
	}
	// The empty proposal fails validation, so each item is asked twice (propose, then the retry), on the same route.
	if got := strings.Join(calls, ","); got != "capture,capture,default,default,activate,activate" {
		t.Errorf("routes called = %s", got)
	}
}

func TestUsageCountsSharedProposerOnce(t *testing.T) {
	v, _ := vault.Open(t.TempDir())
	var calls []string
	shared := &namedProposer{name: "s", calls: &calls, usage: proposer.Usage{Calls: 3}}
	other := &namedProposer{name: "o", calls: &calls, usage: proposer.Usage{Calls: 2}}
	r := New(fakeTodo{}, v, proposer.Routes{Default: shared, ByKind: map[string]proposer.Proposer{"overdue": shared, "zombie": other}}, Options{})
	if u := r.Usage(); u.Calls != 5 {
		t.Errorf("usage calls = %d, want 5", u.Calls)
	}
}

// chatProposer answers chats from a script and records the inputs it got.
type chatProposer struct {
	fakeProposer
	answers []proposer.ChatAnswer
	inputs  []proposer.ChatInput
}

func (c *chatProposer) Chat(_ context.Context, in proposer.ChatInput, _ []proposer.ChatTurn, _ string) (proposer.ChatAnswer, error) {
	c.inputs = append(c.inputs, in)
	a := c.answers[0]
	c.answers = c.answers[1:]
	return a, nil
}

func TestChatItemRetriesAnInvalidAnswerOnce(t *testing.T) {
	v, _ := vault.Open(t.TempDir())
	id := "t1"
	date := func(d string) proposer.ChatAction {
		return proposer.ChatAction{Type: proposer.ChatOpSetDue, TaskID: &id, Date: &d, Labels: []string{}}
	}
	in := proposer.ChatInput{Kind: "overdue", Tasks: []proposer.ChatTask{{ID: id, Content: "call"}}, Ops: []string{proposer.ChatOpSetDue}}

	cp := &chatProposer{answers: []proposer.ChatAnswer{
		{Reply: "ok", Actions: []proposer.ChatAction{date("next week")}},
		{Reply: "ok", Actions: []proposer.ChatAction{date("2026-12-17")}},
	}}
	r := New(fakeTodo{}, v, proposer.Routes{Default: fakeProposer{}, ByKind: map[string]proposer.Proposer{"overdue": cp}}, Options{})
	ans, err := r.ChatItem(context.Background(), &Context{}, in, nil, "push it")
	if err != nil {
		t.Fatalf("ChatItem: %v", err)
	}
	if got := *ans.Actions[0].Date; got != "2026-12-17" {
		t.Fatalf("date = %s", got)
	}
	if len(cp.inputs) != 2 || cp.inputs[0].Rejected != nil || cp.inputs[1].Rejected == nil ||
		!strings.Contains(cp.inputs[1].Rejected.Answer, "next week") {
		t.Fatalf("inputs = %+v", cp.inputs)
	}

	cp = &chatProposer{answers: []proposer.ChatAnswer{
		{Reply: "ok", Actions: []proposer.ChatAction{date("soon")}},
		{Reply: "ok", Actions: []proposer.ChatAction{date("later")}},
	}}
	r = New(fakeTodo{}, v, proposer.Routes{Default: fakeProposer{}, ByKind: map[string]proposer.Proposer{"overdue": cp}}, Options{})
	if _, err := r.ChatItem(context.Background(), &Context{}, in, nil, "push it"); err == nil ||
		!strings.Contains(err.Error(), "the model's answer is invalid") {
		t.Fatalf("err = %v", err)
	}
}
