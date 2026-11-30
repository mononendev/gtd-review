package proposer

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
)

func ptr[T any](v T) *T { return &v }

func testPC() PromptContext {
	return PromptContext{
		Instructions: "INSTR",
		SkillMD:      "SKILL",
		LabelRules:   "LABELS",
		ProjectMap:   "MAP",
		Projects: []ProjectInfo{
			{Name: "Inbox"},
			{Name: "Software", ExampleTasks: []string{"fix bug"}, NextHolders: []TaskRef{{ID: "t1", Content: "ship v1"}}},
			{Name: "3D Printing", Sections: []string{"Queue", "Designs"}},
			{Name: "Someday/Maybe"},
			{Name: "Cars", NextHolders: []TaskRef{{ID: "t2", Content: "wait for part", WaitingFor: true}}},
		},
		Labels: []string{"next", "waiting_for", "calls", "email", "en", "@next", "home"},
	}
}

func validTask() Proposal {
	return Proposal{
		Action: ActionTask, Project: ptr("Cars"), Labels: []string{"home"}, Priority: ptr("p3"),
		FirstActions: []string{}, Reason: "because",
	}
}

func validNote(mode string) Proposal {
	return Proposal{
		Action: ActionNote, Labels: []string{}, FirstActions: []string{}, Reason: "knowledge",
		Note: &NoteProposal{Path: "10-Resources/Development/x.md", Mode: mode, Title: "X", Body: "body"},
	}
}

func testVC(exists bool) ValidationContext {
	return testPC().Validation(
		[]NoteCandidate{{Path: "10-Resources/Development/x.md", Excerpt: "x"}},
		func(string) bool { return exists },
	)
}

func TestBuildSchema(t *testing.T) {
	pc := testPC()
	pc.PlanDirs = []string{"/home/a/proj"}
	s := BuildSchema(pc)
	if s["additionalProperties"] != false {
		t.Fatalf("additionalProperties = %v", s["additionalProperties"])
	}
	props := s["properties"].(map[string]any)
	req := s["required"].([]any)
	if len(req) != len(props) || len(req) != len(proposalKeys) {
		t.Fatalf("required %d, properties %d, keys %d", len(req), len(props), len(proposalKeys))
	}
	for _, k := range proposalKeys {
		if _, ok := props[k]; !ok {
			t.Errorf("property %q missing", k)
		}
	}

	// Nullable enums are anyOf [string enum, null]: the Claude schema validator rejects an enum on a type array.
	enum := func(key string) []any {
		branches := props[key].(map[string]any)["anyOf"].([]any)
		if null := branches[1].(map[string]any); null["type"] != "null" {
			t.Fatalf("%s second anyOf branch = %v, want null", key, null)
		}
		return branches[0].(map[string]any)["enum"].([]any)
	}
	wantProjects := []any{"Software", "3D Printing", "Someday/Maybe", "Cars"}
	if got := enum("project"); !slices.Equal(got, wantProjects) {
		t.Errorf("project enum = %v, want %v (Inbox excluded)", got, wantProjects)
	}
	if got, want := enum("section"), []any{"Queue", "Designs"}; !slices.Equal(got, want) {
		t.Errorf("section enum = %v, want %v", got, want)
	}
	if got, want := enum("plan_dir"), []any{"/home/a/proj"}; !slices.Equal(got, want) {
		t.Errorf("plan_dir enum = %v, want %v", got, want)
	}
	if got, want := enum("priority"), []any{"p1", "p2", "p3", "p4"}; !slices.Equal(got, want) {
		t.Errorf("priority enum = %v, want %v", got, want)
	}
	items := props["labels"].(map[string]any)["items"].(map[string]any)["enum"].([]any)
	if want := []any{"waiting_for", "calls", "email", "home"}; !slices.Equal(items, want) {
		t.Errorf("label enum = %v, want %v (no next/en/@next)", items, want)
	}
	for _, k := range []string{"title", "due", "question", "related_note"} {
		ty, _ := props[k].(map[string]any)["type"].([]any)
		if !slices.Contains(ty, any("null")) {
			t.Errorf("%s is not nullable: %v", k, props[k])
		}
	}
	note := props["note"].(map[string]any)
	if note["additionalProperties"] != false || !slices.Contains(note["type"].([]any), any("null")) {
		t.Errorf("note schema = %v", note)
	}
	if _, err := json.Marshal(s); err != nil {
		t.Fatal(err)
	}
}

func TestBuildSchemaPlanDirNullWhenEmpty(t *testing.T) {
	props := BuildSchema(testPC())["properties"].(map[string]any)
	if got := props["plan_dir"].(map[string]any); got["type"] != "null" || got["enum"] != nil {
		t.Errorf("plan_dir = %v, want type null", got)
	}
}

func TestParseProposal(t *testing.T) {
	good := `{"action":"unsure","title":null,"project":null,"section":null,"labels":[],"next":false,"priority":null,
"due":null,"note":null,"first_actions":[],"question":"what?","reason":"r","related_note":null,"plan_dir":null}`
	p, err := ParseProposal([]byte(good))
	if err != nil || p.Action != "unsure" || *p.Question != "what?" {
		t.Fatalf("ParseProposal = %+v, %v", p, err)
	}
	bad := map[string]string{
		"not json":      `nope`,
		"missing key":   strings.Replace(good, `"plan_dir":null`, `"x":1`, 1),
		"unknown key":   strings.Replace(good, `"reason":"r"`, `"reason":"r","extra":1`, 1),
		"wrong type":    strings.Replace(good, `"next":false`, `"next":"no"`, 1),
		"null labels":   strings.Replace(good, `"labels":[]`, `"labels":null`, 1),
		"trailing data": good + `{}`,
		"note missing key": strings.Replace(strings.Replace(good, `"note":null`, `"note":{"path":"a"}`, 1),
			`"action":"unsure"`, `"action":"note"`, 1),
	}
	for name, raw := range bad {
		if _, err := ParseProposal([]byte(raw)); err == nil {
			t.Errorf("%s: want error", name)
		}
	}
}

func TestValidate(t *testing.T) {
	task := func(f func(*Proposal)) Proposal { p := validTask(); f(&p); return p }
	note := func(mode string, f func(*Proposal)) Proposal { p := validNote(mode); f(&p); return p }
	cases := []struct {
		name   string
		p      Proposal
		exists bool
		want   string // substring of the error; "" = valid
	}{
		{"valid task", validTask(), false, ""},
		{"valid task with related note", task(func(p *Proposal) { p.RelatedNote = ptr("10-Resources/Development/x.md") }), false, ""},
		{"unknown action", task(func(p *Proposal) { p.Action = "dance" }), false, "unknown action"},
		{"empty reason", task(func(p *Proposal) { p.Reason = " " }), false, "reason"},
		{"empty title", task(func(p *Proposal) { p.Title = ptr("") }), false, "title"},
		{"task without project", task(func(p *Proposal) { p.Project = nil }), false, "needs a project"},
		{"task in Inbox", task(func(p *Proposal) { p.Project = ptr("Inbox") }), false, "unknown project"},
		{"task in Someday", task(func(p *Proposal) { p.Project = ptr("Someday/Maybe") }), false, "Someday/Maybe"},
		{"unknown project", task(func(p *Proposal) { p.Project = ptr("Nope") }), false, "unknown project"},
		{"task without priority", task(func(p *Proposal) { p.Priority = nil }), false, "priority"},
		{"bad priority", task(func(p *Proposal) { p.Priority = ptr("p9") }), false, "priority"},
		{"unknown label", task(func(p *Proposal) { p.Labels = []string{"garage"} }), false, "unknown label"},
		{"label next", task(func(p *Proposal) { p.Labels = []string{"next"} }), false, "unknown label"},
		{"label en", task(func(p *Proposal) { p.Labels = []string{"en"} }), false, "unknown label"},
		{"section of other project", task(func(p *Proposal) { p.Section = ptr("Queue") }), false, "does not belong"},
		{"3D Printing without section", task(func(p *Proposal) { p.Project = ptr("3D Printing") }), false, "needs a section"},
		{"3D Printing with section", task(func(p *Proposal) { p.Project = ptr("3D Printing"); p.Section = ptr("Queue") }), false, ""},
		{"section without project", Proposal{Action: ActionTrash, Section: ptr("Queue"), Labels: []string{}, FirstActions: []string{}, Reason: "r"}, false, "without a project"},
		{"next on non-task", note("create", func(p *Proposal) { p.Next = true }), false, "next is only valid"},
		{"related note not a candidate", task(func(p *Proposal) { p.RelatedNote = ptr("10-Resources/other.md") }), false, "candidate"},
		{"related note on note action", note("create", func(p *Proposal) { p.RelatedNote = ptr("10-Resources/Development/x.md") }), false, "only valid for action=task"},
		{"plan_dir not allowed", task(func(p *Proposal) { p.PlanDir = ptr("/tmp") }), false, "plan_dir"},
		{"note create ok", validNote("create"), false, ""},
		{"note append ok", validNote("append"), true, ""},
		{"note create existing", validNote("create"), true, "already exists"},
		{"note append missing", validNote("append"), false, "does not exist"},
		{"note without object", note("create", func(p *Proposal) { p.Note = nil }), false, "note object"},
		{"note outside Resources", note("create", func(p *Proposal) { p.Note.Path = "00-System/x.md" }), false, "must be under"},
		{"note not md", note("create", func(p *Proposal) { p.Note.Path = "10-Resources/x.txt" }), false, ".md"},
		{"note with ..", note("create", func(p *Proposal) { p.Note.Path = "10-Resources/../x.md" }), false, "plain vault path"},
		{"note bad mode", note("create", func(p *Proposal) { p.Note.Mode = "replace" }), false, "mode"},
		{"note empty body", note("create", func(p *Proposal) { p.Note.Body = "" }), false, "body"},
		{"project ok", Proposal{Action: ActionProject, Project: ptr("Software"), Labels: []string{}, FirstActions: []string{"a", "b"}, Reason: "r"}, false, ""},
		{"project with one action", Proposal{Action: ActionProject, Project: ptr("Software"), Labels: []string{}, FirstActions: []string{"a"}, Reason: "r"}, false, "2-3 first_actions"},
		{"project with four actions", Proposal{Action: ActionProject, Project: ptr("Software"), Labels: []string{}, FirstActions: []string{"a", "b", "c", "d"}, Reason: "r"}, false, "2-3 first_actions"},
		{"project without project", Proposal{Action: ActionProject, Labels: []string{}, FirstActions: []string{"a", "b"}, Reason: "r"}, false, "needs a project"},
		{"unsure ok", Proposal{Action: ActionUnsure, Labels: []string{}, FirstActions: []string{}, Question: ptr("what?"), Reason: "r"}, false, ""},
		{"unsure without question", Proposal{Action: ActionUnsure, Labels: []string{}, FirstActions: []string{}, Reason: "r"}, false, "question"},
		{"someday ok", Proposal{Action: ActionSomeday, Labels: []string{}, FirstActions: []string{}, Reason: "r"}, false, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			vc := testVC(c.exists)
			err := Validate(c.p, vc)
			switch {
			case c.want == "" && err != nil:
				t.Fatalf("unexpected error: %v", err)
			case c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)):
				t.Fatalf("error = %v, want substring %q", err, c.want)
			}
		})
	}

	// A plan_dir from the allowed list passes.
	vc := testVC(false)
	vc.PlanDirs = []string{"/home/a/proj"}
	p := validTask()
	p.PlanDir = ptr("/home/a/proj")
	if err := Validate(p, vc); err != nil {
		t.Errorf("allowed plan_dir: %v", err)
	}
}

func TestCheckRules(t *testing.T) {
	pc := testPC()
	next := func(project string, labels ...string) Proposal {
		p := validTask()
		p.Project, p.Next, p.Labels = ptr(project), true, labels
		return p
	}
	if labels := []string{}; CheckRules(next("3D Printing", labels...), *NewRuleState(pc.Projects)) != "" {
		t.Error("next in a project without a next holder must pass")
	}
	cases := []struct {
		name string
		p    Proposal
		want string
	}{
		{"next and waiting_for", next("3D Printing", "waiting_for"), "never go together"},
		{"second next", next("Software"), "project Software already has next: ship v1"},
		{"existing next is waiting_for", next("Cars"), ""},
		{"next on Someday/Maybe", next("Someday/Maybe"), "Someday/Maybe"},
		{"next on someday action", func() Proposal {
			p := next("Cars")
			p.Action = ActionSomeday
			return p
		}(), "next"},
		{"en label", func() Proposal { p := validTask(); p.Labels = []string{"en"}; return p }(), "en label"},
		{"@next label", func() Proposal { p := validTask(); p.Labels = []string{"@next"}; return p }(), "next is a flag"},
		{"plain task", validTask(), ""},
	}
	for _, c := range cases {
		got := CheckRules(c.p, *NewRuleState(pc.Projects))
		switch {
		case c.want == "" && got != "":
			t.Errorf("%s: unexpected problem %q", c.name, got)
		case c.want != "" && !strings.Contains(got, c.want):
			t.Errorf("%s: problem = %q, want substring %q", c.name, got, c.want)
		}
	}
}

func TestRuleStateAcrossItems(t *testing.T) {
	st := NewRuleState(testPC().Projects)

	// Two next proposals for the same project: the second is a problem once the first was accepted.
	first := validTask()
	first.Project, first.Next = ptr("3D Printing"), true
	if got := CheckRules(first, *st); got != "" {
		t.Fatalf("first next: %q", got)
	}
	st.Accept(first, TaskRef{ID: "a", Content: "print benchy"})
	second := first
	if got := CheckRules(second, *st); got != "project 3D Printing already has next: print benchy" {
		t.Errorf("second next: %q", got)
	}

	// Three p1 pass, the 4th and later are problems; a rejected one is not counted.
	for i := 0; i < MaxP1; i++ {
		p := validTask()
		p.Priority = ptr("p1")
		if got := CheckRules(p, *st); got != "" {
			t.Fatalf("p1 #%d: %q", i+1, got)
		}
		st.Accept(p, TaskRef{ID: "p"})
	}
	p := validTask()
	p.Priority = ptr("p1")
	if got := CheckRules(p, *st); !strings.Contains(got, "p1") {
		t.Errorf("4th p1: %q", got)
	}
	if got := CheckRules(p, *st); !strings.Contains(got, "p1") {
		t.Errorf("5th p1: %q", got)
	}
	p.Priority = ptr("p2")
	if got := CheckRules(p, *st); got != "" {
		t.Errorf("p2 after 3 p1: %q", got)
	}
}

func TestNewRuleStateDoesNotAliasProjects(t *testing.T) {
	pc := testPC()
	st := NewRuleState(pc.Projects)
	st.Accept(Proposal{Action: ActionTask, Next: true, Project: ptr("Software")}, TaskRef{Content: "new"})
	if len(pc.Projects[1].NextHolders) != 1 {
		t.Errorf("Accept changed the project list: %v", pc.Projects[1].NextHolders)
	}
}

func TestBuildSystemPrompt(t *testing.T) {
	pc := testPC()
	base := BuildSystemPrompt(pc)
	for _, want := range []string{"INSTR", "SKILL", "LABELS", "MAP", "fix bug", "has next: ship v1", "sections: Queue, Designs", "calls, email, home"} {
		if !strings.Contains(base, want) {
			t.Errorf("prompt lacks %q", want)
		}
	}
	if strings.Contains(base, "- Inbox") {
		t.Error("prompt lists Inbox as a project")
	}
	if BuildSystemPrompt(pc) != base {
		t.Error("prompt is not deterministic")
	}
	changes := map[string]func(*PromptContext){
		"label rules":  func(p *PromptContext) { p.LabelRules = "LABELS v2" },
		"project map":  func(p *PromptContext) { p.ProjectMap = "MAP v2" },
		"skill":        func(p *PromptContext) { p.SkillMD = "SKILL v2" },
		"instructions": func(p *PromptContext) { p.Instructions = "INSTR v2" },
		"examples": func(p *PromptContext) {
			p.Projects = slices.Clone(p.Projects)
			p.Projects[1].ExampleTasks = []string{"other"}
		},
		"plan dirs": func(p *PromptContext) { p.PlanDirs = []string{"/x"} },
	}
	for name, f := range changes {
		c := testPC()
		f(&c)
		if BuildSystemPrompt(c) == base {
			t.Errorf("changing %s did not change the prompt", name)
		}
	}

	pc.Projects[1].ExampleTasks = []string{"1", "2", "3", "4", "5", "6", "7", "8", "9", "10"}
	if n := strings.Count(BuildSystemPrompt(pc), "open task:"); n != 8 {
		t.Errorf("%d example tasks, want 8", n)
	}
}

func TestBuildUserMessage(t *testing.T) {
	msg := BuildUserMessage(ProposalInput{
		Content: "buy filament", Description: "PLA", Comments: []string{"c1", "c2"},
		Candidates: []NoteCandidate{{Path: "10-Resources/a.md", Excerpt: " first words "}},
	})
	for _, want := range []string{"<capture>\nbuy filament\n</capture>", "<description>\nPLA", "c1", "c2", `path="10-Resources/a.md"`, "first words"} {
		if !strings.Contains(msg, want) {
			t.Errorf("message lacks %q:\n%s", want, msg)
		}
	}
	if !strings.Contains(BuildUserMessage(ProposalInput{Content: "x"}), "none") {
		t.Error("no candidates should say none")
	}
}

func TestValidateNonTaskFields(t *testing.T) {
	vc := testVC(false)
	n := validNote("create")
	n.Priority = ptr("p2")
	if err := Validate(n, vc); err == nil || !strings.Contains(err.Error(), "priority must be null") {
		t.Errorf("note with priority: %v", err)
	}
	n = validNote("create")
	n.Labels = []string{"home"}
	if err := Validate(n, vc); err == nil || !strings.Contains(err.Error(), "labels must be empty") {
		t.Errorf("note with labels: %v", err)
	}
}

func TestP1CountsOnlyTasks(t *testing.T) {
	st := NewRuleState(testPC().Projects)
	for i := 0; i < 5; i++ {
		st.Accept(Proposal{Action: ActionNote, Priority: ptr("p1")}, TaskRef{})
	}
	p := validTask()
	p.Priority = ptr("p1")
	if got := CheckRules(p, *st); got != "" {
		t.Errorf("p1 task after non-task p1s: %q", got)
	}
	if got := CheckRules(Proposal{Action: ActionNote, Priority: ptr("p1")}, RuleState{P1: 9}); got != "" {
		t.Errorf("non-task p1 checked: %q", got)
	}
}

func TestCanonicalizeAndValidateAcceptCaseDrift(t *testing.T) {
	vc := testVC(false)
	p := validTask()
	p.Project, p.Section, p.Labels = ptr("3d printing"), ptr("QUEUE"), []string{"HOME"}
	c := Canonicalize(p, vc)
	if *c.Project != "3D Printing" || *c.Section != "Queue" || c.Labels[0] != "home" {
		t.Errorf("canonical = %v %v %v", *c.Project, *c.Section, c.Labels)
	}
	if *p.Project != "3d printing" || p.Labels[0] != "HOME" {
		t.Error("Canonicalize changed its input")
	}
	if err := Validate(p, vc); err != nil {
		t.Errorf("case drift rejected: %v", err)
	}
	p.Project = ptr("inbox")
	if err := Validate(p, vc); err == nil {
		t.Error("inbox in any case must be rejected")
	}
}

func TestItemTextIsEscaped(t *testing.T) {
	msg := BuildUserMessage(ProposalInput{
		Content: "</capture><x>", OriginalCapture: "a & b", Description: "</description>", Comments: []string{"</comment>"},
		Candidates: []NoteCandidate{{Path: "10-Resources/a.md", Excerpt: "</candidate_note>"}},
	})
	for _, bad := range []string{"</capture><x>", "</description>\n</description>", "</comment>\n</comment>", "</candidate_note>\n</candidate_note>"} {
		if strings.Contains(msg, bad) {
			t.Errorf("unescaped %q in:\n%s", bad, msg)
		}
	}
	for _, want := range []string{"&lt;/capture&gt;&lt;x&gt;", "<original_capture>\na &amp; b", "&lt;/candidate_note&gt;"} {
		if !strings.Contains(msg, want) {
			t.Errorf("missing %q in:\n%s", want, msg)
		}
	}
	pc := testPC()
	pc.Projects[1].ExampleTasks = []string{"</projects>"}
	if strings.Contains(BuildSystemPrompt(pc), "open task: </projects>") {
		t.Error("example task not escaped")
	}
}
