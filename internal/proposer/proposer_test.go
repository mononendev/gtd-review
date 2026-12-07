package proposer

import (
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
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
		Labels: []string{"next", "waiting_for", "calls", "email", "en", "home"},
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
		func(target string) []string {
			if strings.EqualFold(target, "x") && !exists {
				return nil // x.md is not in the vault yet
			}
			return testResolve(target)
		},
	)
}

// testResolve is a tiny vault: Ceph is unique, Dup is ambiguous, x exists once.
func testResolve(target string) []string {
	switch strings.ToLower(strings.TrimSuffix(target, ".md")) {
	case "ceph":
		return []string{"10-Resources/Dev/Ceph.md"}
	case "dup":
		return []string{"10-Resources/A/Dup.md", "10-Resources/B/Dup.md"}
	case "x":
		return []string{"10-Resources/Development/x.md"}
	case "taken":
		return []string{"10-Resources/Other/Taken.md"}
	}
	return nil
}

func TestBuildSchema(t *testing.T) {
	pc := testPC()
	pc.PlanDirs = []string{"/home/a/proj"}
	s := BuildSchema(pc, SourceInbox)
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
		t.Errorf("label enum = %v, want %v (no next/en)", items, want)
	}
	for _, k := range []string{"title", "due", "question", "related_note", "assist"} {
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
	props := BuildSchema(testPC(), "")["properties"].(map[string]any)
	if got := props["plan_dir"].(map[string]any); got["type"] != "null" || got["enum"] != nil {
		t.Errorf("plan_dir = %v, want type null", got)
	}
}

func TestParseProposal(t *testing.T) {
	good := `{"action":"unsure","title":null,"project":null,"section":null,"labels":[],"next":false,"priority":null,
"due":null,"note":null,"first_actions":[],"question":"what?","reason":"r","related_note":null,"plan_dir":null,"reply":null,"assist":null}`
	p, err := ParseProposal([]byte(good))
	if err != nil || p.Action != "unsure" || *p.Question != "what?" {
		t.Fatalf("ParseProposal = %+v, %v", p, err)
	}
	bad := map[string]string{
		"not json":      `nope`,
		"missing key":   strings.Replace(good, `"reply":null`, `"x":1`, 1),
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
	taskNote := func(mode string, f func(*Proposal)) Proposal {
		p := validTask()
		p.Note = validNote(mode).Note
		if mode == NoteAppend {
			p.Note.Path = "10-Resources/Development/other.md"
		}
		if f != nil {
			f(&p)
		}
		return p
	}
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
		{"title of 500 runes", task(func(p *Proposal) { p.Title = ptr(strings.Repeat("é", 500)) }), false, ""},
		{"title of 501 runes", task(func(p *Proposal) { p.Title = ptr(strings.Repeat("é", 501)) }), false, "title is longer than 500 characters"},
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
		{"body links existing note", note("create", func(p *Proposal) {
			p.Note.Path = "10-Resources/Development/n.md"
			p.Note.Body = "see [[Ceph#Pools|pools]] and ![[a.png]]"
		}), false, ""},
		{"body links missing note", note("create", func(p *Proposal) { p.Note.Path = "10-Resources/Development/n.md"; p.Note.Body = "see [[Nope]]" }), false, "no vault note has that name"},
		{"body links ambiguous note", note("create", func(p *Proposal) { p.Note.Path = "10-Resources/Development/n.md"; p.Note.Body = "see [[Dup]]" }), false, "write [[folder/Dup]]"},
		{"create with existing basename", note("create", func(p *Proposal) { p.Note.Path = "10-Resources/Elsewhere/Taken.md" }), false, "already exists at 10-Resources/Other/Taken.md"},
		{"link_from on append", note("append", func(p *Proposal) { p.Note.LinkFrom = ptr("10-Resources/Dev/Ceph.md") }), true, "link_from must be null"},
		{"link_from on Daily Notes", note("create", func(p *Proposal) {
			p.Note.Path = "Daily Notes/11-30-2026.md"
			p.Note.LinkFrom = ptr("10-Resources/Dev/Ceph.md")
		}), false, "link_from must be null"},
		{"link_from is Daily Notes", note("create", func(p *Proposal) {
			p.Note.Path = "10-Resources/Development/n.md"
			p.Note.LinkFrom = ptr("Daily Notes/11-30-2026.md")
		}), false, "link_from"},
		{"link_from is the note itself", note("create", func(p *Proposal) {
			p.Note.Path = "10-Resources/Development/n.md"
			p.Note.LinkFrom = ptr(p.Note.Path)
		}), false, "must differ"},
		{"note append ok", validNote("append"), true, ""},
		{"note create existing", validNote("create"), true, "already exists"},
		{"note append missing", validNote("append"), false, "does not exist"},
		{"note without object", note("create", func(p *Proposal) { p.Note = nil }), false, "note object"},
		{"note outside Resources", note("create", func(p *Proposal) { p.Note.Path = "00-System/x.md" }), false, "must be under"},
		{"note not md", note("create", func(p *Proposal) { p.Note.Path = "10-Resources/x.txt" }), false, ".md"},
		{"note with ..", note("create", func(p *Proposal) { p.Note.Path = "10-Resources/../x.md" }), false, "path must be relative and clean"},
		{"note under Daily Notes", note("append", func(p *Proposal) { p.Note.Path = "Daily Notes/11-30-2026.md" }), true, ""},
		{"daily note placeholder", note("create", func(p *Proposal) { p.Note.Path = "Daily Notes/MM-DD-YYYY.md" }), false, "real digits"},
		{"daily note in subfolder", note("create", func(p *Proposal) { p.Note.Path = "Daily Notes/2026/11-30-2026.md" }), false, "real digits"},
		{"note under Swole", note("create", func(p *Proposal) { p.Note.Path = "Swole/bench.md" }), false, ""},
		{"note under 20-Archive", note("create", func(p *Proposal) { p.Note.Path = "20-Archive/x.md" }), false, "must be under"},
		{"note under Utility", note("create", func(p *Proposal) { p.Note.Path = "Utility/x.md" }), false, "must be under"},
		{"note hidden segment", note("create", func(p *Proposal) { p.Note.Path = "Swole/.obsidian/x.md" }), false, "hidden"},
		{"task with note", taskNote("create", nil), false, ""},
		{"task with note append", taskNote("append", nil), true, ""},
		{"task note create existing", taskNote("create", nil), true, "already exists"},
		{"task note append missing", taskNote("append", nil), false, "does not exist"},
		{"task note bad root", taskNote("create", func(p *Proposal) { p.Note.Path = "00-System/x.md" }), false, "must be under"},
		{"task note empty body", taskNote("create", func(p *Proposal) { p.Note.Body = "" }), false, "body"},
		{"task note with other related note", taskNote("create", func(p *Proposal) {
			p.Note.Path = "10-Resources/Development/new.md"
			p.RelatedNote = ptr("10-Resources/Development/x.md")
		}), false, ""},
		{"task note same as related note", taskNote("append", func(p *Proposal) { p.Note.Path = "10-Resources/Development/x.md"; p.RelatedNote = ptr(p.Note.Path) }), true, "same note"},
		{"note on someday", Proposal{Action: ActionSomeday, Labels: []string{}, FirstActions: []string{}, Reason: "r", Note: validNote("create").Note}, false, "only valid for action=note or action=task"},
		{"note bad mode", note("create", func(p *Proposal) { p.Note.Mode = "replace" }), false, "mode"},
		{"note empty body", note("create", func(p *Proposal) { p.Note.Body = "" }), false, "body"},
		{"project ok", Proposal{Action: ActionProject, Project: ptr("Software"), Labels: []string{}, FirstActions: []string{"a", "b"}, Reason: "r"}, false, ""},
		{"project with one action", Proposal{Action: ActionProject, Project: ptr("Software"), Labels: []string{}, FirstActions: []string{"a"}, Reason: "r"}, false, "2-10 first_actions"},
		{"project with ten actions", Proposal{Action: ActionProject, Project: ptr("Software"), Labels: []string{}, FirstActions: []string{"a", "b", "c", "d", "e", "f", "g", "h", "i", "j"}, Reason: "r"}, false, ""},
		{"project with eleven actions", Proposal{Action: ActionProject, Project: ptr("Software"), Labels: []string{}, FirstActions: []string{"a", "b", "c", "d", "e", "f", "g", "h", "i", "j", "k"}, Reason: "r"}, false, "2-10 first_actions"},
		{"project to someday", Proposal{Action: ActionProject, Project: ptr("Someday/Maybe"), Labels: []string{}, FirstActions: []string{"a", "b"}, Reason: "r"}, false, "use action=someday"},
		{"project long action", Proposal{Action: ActionProject, Project: ptr("Software"), Labels: []string{}, FirstActions: []string{strings.Repeat("x", 501), "b"}, Reason: "r"}, false, "longer than 500"},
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

func TestCheckNext(t *testing.T) {
	cases := []struct {
		name       string
		project    string
		waitingFor bool
		holders    []TaskRef
		want       string
	}{
		{"holder blocks", "Software", false, []TaskRef{{Content: "ship"}}, "project Software already has next: ship"},
		{"waiting_for holder does not block", "Software", false, []TaskRef{{Content: "ship", WaitingFor: true}}, ""},
		{"someday", "Someday/Maybe", false, nil, "next is never set on Someday/Maybe"},
		{"waiting_for task", "x", true, nil, "next and waiting_for never go together"},
		{"free project", "x", false, nil, ""},
	}
	for _, c := range cases {
		if got := CheckNext(c.project, c.waitingFor, c.holders); got != c.want {
			t.Errorf("%s: CheckNext = %q, want %q", c.name, got, c.want)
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
	if err := Validate(c, vc); err != nil {
		t.Errorf("case drift rejected: %v", err)
	}
	p.Project = ptr("inbox")
	if err := Validate(Canonicalize(p, vc), vc); err == nil {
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

func captureVC(exists bool) ValidationContext {
	vc := testVC(exists)
	vc.Source = SourceCapture
	return vc
}

func TestBuildSchemaCapture(t *testing.T) {
	pc := testPC()
	pc.PlanDirs = []string{"/home/a/proj"}
	s := BuildSchema(pc, SourceCapture)
	props := s["properties"].(map[string]any)
	if len(props) != len(proposalKeys) || len(s["required"].([]any)) != len(proposalKeys) {
		t.Fatalf("capture schema must keep every key: %d properties", len(props))
	}
	enum := props["action"].(map[string]any)["enum"].([]any)
	if want := []any{"note", "unsure"}; !slices.Equal(enum, want) {
		t.Errorf("capture action enum = %v, want %v", enum, want)
	}
	for _, k := range []string{"project", "section", "priority", "due", "related_note", "plan_dir"} {
		if got := props[k].(map[string]any); got["type"] != "null" || got["anyOf"] != nil || got["enum"] != nil {
			t.Errorf("capture %s = %v, want only null", k, got)
		}
	}
	inbox := BuildSchema(pc, SourceInbox)["properties"].(map[string]any)["action"].(map[string]any)["enum"].([]any)
	if len(inbox) != len(Actions) {
		t.Errorf("inbox action enum = %v", inbox)
	}
	if a, b := BuildSchema(pc, ""), BuildSchema(pc, SourceInbox); !reflect.DeepEqual(a, b) {
		t.Error("empty source must mean inbox")
	}
}

func TestValidateCapture(t *testing.T) {
	cap := func(f func(*Proposal)) Proposal { p := validNote("create"); f(&p); return p }
	unsure := Proposal{Action: ActionUnsure, Labels: []string{}, FirstActions: []string{}, Question: ptr("where?"), Reason: "r"}
	cases := []struct {
		name   string
		p      Proposal
		exists bool
		want   string
	}{
		{"note create", validNote("create"), false, ""},
		{"note append", validNote("append"), true, ""},
		{"unsure", unsure, false, ""},
		{"task refused", validTask(), false, "only be note or unsure"},
		{"trash refused", Proposal{Action: ActionTrash, Labels: []string{}, FirstActions: []string{}, Reason: "r"}, false, "only be note or unsure"},
		{"project refused", Proposal{Action: ActionProject, Project: ptr("Software"), Labels: []string{}, FirstActions: []string{"a", "b"}, Reason: "r"}, false, "only be note or unsure"},
		{"project set", cap(func(p *Proposal) { p.Project = ptr("Cars") }), false, "project and section"},
		{"labels set", cap(func(p *Proposal) { p.Labels = []string{"home"} }), false, "must be empty"},
		{"next set", cap(func(p *Proposal) { p.Next = true }), false, "must be empty"},
		{"priority set", cap(func(p *Proposal) { p.Priority = ptr("p2") }), false, "must be empty"},
		{"due set", cap(func(p *Proposal) { p.Due = ptr("tomorrow") }), false, "must be empty"},
		{"first_actions set", cap(func(p *Proposal) { p.FirstActions = []string{"a"} }), false, "must be empty"},
		{"plan_dir set", cap(func(p *Proposal) { p.PlanDir = ptr("/x") }), false, "must be empty"},
		{"related_note set", cap(func(p *Proposal) { p.RelatedNote = ptr("10-Resources/Development/x.md") }), false, "must be empty"},
		{"note create existing", validNote("create"), true, "already exists"},
		{"note outside roots", cap(func(p *Proposal) { p.Note.Path = "Utility/x.md" }), false, "must be under"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := Validate(c.p, captureVC(c.exists))
			switch {
			case c.want == "" && err != nil:
				t.Fatalf("unexpected error: %v", err)
			case c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)):
				t.Fatalf("error = %v, want %q", err, c.want)
			}
		})
	}
	// The same proposals stay valid for an inbox item: the capture rules are per source.
	if err := Validate(validTask(), testVC(false)); err != nil {
		t.Errorf("inbox task rejected: %v", err)
	}
}

func TestBuildUserMessageCapture(t *testing.T) {
	in := ProposalInput{
		Source: SourceCapture, Content: "bench 5x5 at 80kg </capture>", Today: time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC), Description: "ignored", Comments: []string{"ignored"},
		Candidates: []NoteCandidate{{Path: "Swole/bench.md", Excerpt: "prev"}},
	}
	msg := BuildUserMessage(in)
	for _, want := range []string{"direct vault capture", "from Discord", "no Todoist task", "<today>2026-11-30 Mon</today>", "<capture>\nbench 5x5 at 80kg &lt;/capture&gt;\n</capture>", `path="Swole/bench.md"`, "Propose."} {
		if !strings.Contains(msg, want) {
			t.Errorf("capture message lacks %q:\n%s", want, msg)
		}
	}
	for _, bad := range []string{"ignored", "<added>", "<description>", "<comment>"} {
		if strings.Contains(msg, bad) {
			t.Errorf("capture message has %q:\n%s", bad, msg)
		}
	}
	if strings.Contains(BuildUserMessage(ProposalInput{Content: "x"}), "direct vault capture") {
		t.Error("inbox message mentions a vault capture")
	}
	in.Candidates = nil
	if !strings.Contains(BuildUserMessage(in), "<candidate_notes>none") {
		t.Error("capture without candidates should say none")
	}
}

func TestSystemPromptSameForBothSources(t *testing.T) {
	pc := testPC()
	pc.Instructions = Instructions
	sys := BuildSystemPrompt(pc)
	for _, want := range []string{"direct vault capture", "Swole/", "Daily Notes/", "MM-DD-YYYY.md", "10-Resources/"} {
		if !strings.Contains(sys, want) {
			t.Errorf("system prompt lacks %q", want)
		}
	}
}

func TestSystemPromptNoteIndex(t *testing.T) {
	pc := testPC()
	pc.NoteIndex = []string{"10-Resources/Personal/Social & Philosophy.md", "Swole/Bench.md"}
	got := BuildSystemPrompt(pc)
	want := "<vault_notes>\n10-Resources/Personal/Social & Philosophy.md\nSwole/Bench.md\n</vault_notes>"
	if !strings.Contains(got, want) {
		t.Errorf("system prompt lacks the index (paths verbatim, one per line):\n%s", got)
	}
	if strings.Contains(BuildSystemPrompt(testPC()), "vault_notes") {
		t.Error("empty index renders a section")
	}
	msg := BuildUserMessage(ProposalInput{Content: "x", Candidates: []NoteCandidate{{Path: "10-Resources/A & B.md", Excerpt: "e"}}})
	if !strings.Contains(msg, `path="10-Resources/A & B.md"`) {
		t.Errorf("candidate path is escaped: %s", msg)
	}
}

func TestReplyField(t *testing.T) {
	vc := testPC().Validation(nil, func(string) bool { return false }, testResolve)
	p := validTask()
	p.Reply = ptr("Moved it to Cars because the part is for the truck.")
	if err := Validate(p, vc); err != nil {
		t.Errorf("short reply rejected: %v", err)
	}
	p.Reply = ptr(strings.Repeat("é", MaxReply+1))
	if err := Validate(p, vc); err == nil {
		t.Error("over-long reply accepted")
	}
	props := BuildSchema(testPC(), SourceInbox)["properties"].(map[string]any)
	if _, ok := props["reply"]; !ok {
		t.Error("schema has no reply")
	}
	good := `{"action":"unsure","title":null,"project":null,"section":null,"labels":[],"next":false,"priority":null,"due":null,"note":null,"first_actions":[],"question":"q","reason":"r","related_note":null,"plan_dir":null,"reply":"yes","assist":null}`
	got, err := ParseProposal([]byte(good))
	if err != nil || got.Reply == nil || *got.Reply != "yes" {
		t.Errorf("parse: %+v %v", got, err)
	}
}

func TestBuildSchemaActivate(t *testing.T) {
	enum := BuildSchema(testPC(), SourceActivate)["properties"].(map[string]any)["action"].(map[string]any)["enum"].([]any)
	if want := []any{"task", "unsure"}; !slices.Equal(enum, want) {
		t.Errorf("activate action enum = %v, want %v", enum, want)
	}
}

func TestValidateActivate(t *testing.T) {
	vc := testVC(false)
	vc.Source = SourceActivate
	task := func(f func(*Proposal)) Proposal { p := validTask(); p.Next = true; f(&p); return p }
	cases := []struct {
		name string
		p    Proposal
		want string
	}{
		{"ok", task(func(*Proposal) {}), ""},
		{"unsure", Proposal{Action: ActionUnsure, Labels: []string{}, FirstActions: []string{}, Question: ptr("which?"), Reason: "r"}, ""},
		{"trash", Proposal{Action: ActionTrash, Labels: []string{}, FirstActions: []string{}, Reason: "r"}, "only be task or unsure"},
		{"no next", task(func(p *Proposal) { p.Next = false }), "next=true"},
		{"someday", task(func(p *Proposal) { p.Project = ptr("Someday/Maybe") }), "other than Inbox and Someday/Maybe"},
		{"no project", task(func(p *Proposal) { p.Project = nil }), "other than Inbox and Someday/Maybe"},
		{"first actions", task(func(p *Proposal) { p.FirstActions = []string{"a"} }), "must be empty"},
		{"note", task(func(p *Proposal) {
			p.Note = &NoteProposal{Path: "10-Resources/Development/x.md", Mode: NoteCreate, Title: "X", Body: "b"}
		}), "must be empty"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := Validate(c.p, vc)
			switch {
			case c.want == "" && err != nil:
				t.Fatalf("unexpected error: %v", err)
			case c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)):
				t.Fatalf("error = %v, want %q", err, c.want)
			}
		})
	}
}

func TestBuildUserMessageActivate(t *testing.T) {
	msg := BuildUserMessage(ProposalInput{Source: SourceActivate, Content: "learn piano", Today: time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC)})
	if !strings.HasPrefix(msg, "This task is in Someday/Maybe and Alex wants to activate it now.") {
		t.Errorf("message does not start with the activation paragraph:\n%s", msg)
	}
	for _, want := range []string{"<capture>\nlearn piano\n</capture>", "<today>2026-11-30 Mon</today>", "Propose."} {
		if !strings.Contains(msg, want) {
			t.Errorf("message lacks %q:\n%s", want, msg)
		}
	}
	if strings.Contains(BuildUserMessage(ProposalInput{Content: "x"}), "Someday/Maybe") {
		t.Error("inbox message has the activation paragraph")
	}
}

func TestInstructionVariants(t *testing.T) {
	if !strings.Contains(Instructions, "You have a `web_fetch` tool") {
		t.Error("Instructions lacks the web_fetch rule")
	}
	if strings.Contains(LocalInstructions, "web_fetch") || !strings.Contains(LocalInstructions, "You cannot open links") {
		t.Error("LocalInstructions has the wrong web fetch rule")
	}
	const localReply = "never put that answer only in `reason`"
	if strings.Contains(Instructions, localReply) || !strings.Contains(LocalInstructions, localReply) {
		t.Error("the reply rules are not per proposer")
	}
	for name, s := range map[string]string{"Instructions": Instructions, "LocalInstructions": LocalInstructions} {
		if strings.Contains(s, "{{") {
			t.Errorf("%s has an unfilled placeholder", name)
		}
	}
}

func TestBuildLocalSystemPrompt(t *testing.T) {
	pc := testPC()
	base := BuildLocalSystemPrompt(pc)
	if BuildLocalSystemPrompt(pc) != base {
		t.Error("local prompt is not deterministic")
	}
	if base == BuildSystemPrompt(pc) {
		t.Error("local prompt equals the Claude prompt")
	}
	if !strings.Contains(base, "You cannot open links") || strings.Contains(base, "INSTR") {
		t.Error("local prompt does not use LocalInstructions")
	}
	changes := map[string]func(*PromptContext){
		"label rules": func(p *PromptContext) { p.LabelRules = "LABELS v2" },
		"project map": func(p *PromptContext) { p.ProjectMap = "MAP v2" },
		"skill":       func(p *PromptContext) { p.SkillMD = "SKILL v2" },
		"plan dirs":   func(p *PromptContext) { p.PlanDirs = []string{"/x"} },
	}
	for name, f := range changes {
		c := testPC()
		f(&c)
		if BuildLocalSystemPrompt(c) == base {
			t.Errorf("changing %s did not change the local prompt", name)
		}
	}
}

func TestLocalSystemPromptFoldersAndRecentNotes(t *testing.T) {
	pc := testPC()
	pc.NoteIndex = []string{"10-Resources/Personal/Social.md", "10-Resources/Personal/Other.md", "10-Resources/B.md", "Swole/Bench.md", "Top.md"}
	pc.RecentNotes = []string{"Swole/Bench.md", "Top.md"}
	got := BuildLocalSystemPrompt(pc)
	wantFolders := "<vault_folders>\n10-Resources/\n10-Resources/Personal/\nSwole/\n</vault_folders>"
	if !strings.Contains(got, wantFolders) {
		t.Errorf("local prompt lacks the folder list:\n%s", got)
	}
	if !strings.Contains(got, "<vault_notes>\nSwole/Bench.md\nTop.md\n</vault_notes>") {
		t.Errorf("local prompt lacks the recent notes:\n%s", got)
	}
	if strings.Contains(got, "Social.md") {
		t.Error("local prompt lists the full index")
	}
	full := BuildSystemPrompt(pc)
	if !strings.Contains(full, "<vault_notes>\n10-Resources/Personal/Social.md") || strings.Contains(full, "vault_folders") {
		t.Errorf("Claude prompt changed:\n%s", full)
	}
	if strings.Contains(BuildLocalSystemPrompt(testPC()), "\n<vault_notes>\n") {
		t.Error("empty index renders a section")
	}
}

func TestVaultNotesRuleByProposer(t *testing.T) {
	if !strings.Contains(Instructions, "`<vault_notes>` lists every note path") || strings.Contains(Instructions, "vault_folders") {
		t.Error("Claude instructions lost the full-index rule")
	}
	if !strings.Contains(LocalInstructions, "`<vault_folders>` lists every folder") || strings.Contains(LocalInstructions, "lists every note path") {
		t.Error("local instructions lack the recent-notes rule")
	}
	if strings.Contains(Instructions+LocalInstructions, "{{") {
		t.Error("unfilled placeholder")
	}
}

func TestNoteLinkFrom(t *testing.T) {
	hub := "10-Resources/Dev/Ceph.md"
	vc := testVC(false)
	vc.NoteExists = func(p string) bool { return p == hub }
	p := validNote(NoteCreate)
	p.Note.Path = "10-Resources/Development/n.md"
	p.Note.LinkFrom = &hub
	if err := Validate(p, vc); err != nil {
		t.Fatalf("valid link_from: %v", err)
	}
	p.Note.LinkFrom = ptr("10-Resources/Dev/Missing.md")
	if err := Validate(p, vc); err == nil || !strings.Contains(err.Error(), "link_from") {
		t.Errorf("missing hub: %v", err)
	}
	vc.ResolveLink = nil
	p.Note.LinkFrom = &hub
	if err := Validate(p, vc); err == nil || !strings.Contains(err.Error(), "no vault lookup") {
		t.Errorf("no ResolveLink: %v", err)
	}
	// An old stored row without the link_from key still parses.
	old := `{"action":"note","title":null,"project":null,"section":null,"labels":[],"next":false,"priority":null,"due":null,"note":{"path":"10-Resources/a.md","mode":"create","title":"t","body":"b"},"first_actions":[],"question":null,"reason":"r","related_note":null,"plan_dir":null,"reply":null,"assist":null}`
	got, err := ParseProposal([]byte(old))
	if err != nil || got.Note == nil || got.Note.LinkFrom != nil {
		t.Errorf("old row: %+v %v", got, err)
	}
}

func TestBuildUserMessageAddedUsesReviewZone(t *testing.T) {
	chicago, err := time.LoadLocation("America/Chicago")
	if err != nil {
		t.Skip(err)
	}
	msg := BuildUserMessage(ProposalInput{
		TaskID: "1", Content: "c",
		AddedAt: time.Date(2026, 12, 1, 3, 30, 0, 0, time.UTC),
		Today:   time.Date(2026, 12, 1, 9, 0, 0, 0, chicago),
	})
	if !strings.Contains(msg, "<added>2026-11-30 Mon</added>") {
		t.Errorf("message = %q", msg)
	}
}

func TestUsageAdd(t *testing.T) {
	a := Usage{Calls: 1, InputTokens: 2, CacheReadTokens: 3, CacheCreationTokens: 4, OutputTokens: 5, WebFetches: 6}
	b := Usage{Calls: 10, InputTokens: 20, CacheReadTokens: 30, CacheCreationTokens: 40, OutputTokens: 50, WebFetches: 60}
	want := Usage{Calls: 11, InputTokens: 22, CacheReadTokens: 33, CacheCreationTokens: 44, OutputTokens: 55, WebFetches: 66}
	if got := a.Add(b); got != want {
		t.Errorf("Add = %+v, want %+v", got, want)
	}
}

func TestDecodeScanInvalidJSON(t *testing.T) {
	_, err := decodeScan("{", "local")
	if err == nil || !strings.Contains(err.Error(), "local response for notes-scan") {
		t.Errorf("err = %v", err)
	}
}

func TestParseStoredToleratesMissingKeys(t *testing.T) {
	p, err := ParseStored([]byte(`{"action":"task","title":"x","labels":["home"],"next":true,"reason":"r"}`))
	if err != nil {
		t.Fatal(err)
	}
	if p.Action != ActionTask || p.Reply != nil || p.PlanDir != nil || p.Title == nil || *p.Title != "x" {
		t.Errorf("proposal = %+v", p)
	}
	if _, err := ParseStored([]byte(`{}`)); err == nil || !strings.Contains(err.Error(), "stored proposal has no valid action") {
		t.Errorf("{}: err = %v", err)
	}
	if _, err := ParseStored([]byte(`{"action":"task","bonus":1}`)); err == nil {
		t.Error("unknown key accepted")
	}
}

func TestAssistField(t *testing.T) {
	vc := testVC(false)
	act := vc
	act.Source = SourceActivate
	task := func(f func(*Proposal)) Proposal { p := validTask(); f(&p); return p }
	cases := []struct {
		name string
		p    Proposal
		vc   ValidationContext
		want string
	}{
		{"task", task(func(p *Proposal) { p.Assist = ptr("Find three cardiologists") }), vc, ""},
		{"empty", task(func(p *Proposal) { p.Assist = ptr(" ") }), vc, "assist is empty"},
		{"too long", task(func(p *Proposal) { p.Assist = ptr(strings.Repeat("é", MaxAssist+1)) }), vc, "longer than 200"},
		{"max", task(func(p *Proposal) { p.Assist = ptr(strings.Repeat("é", MaxAssist)) }), vc, ""},
		{"trash", Proposal{Action: ActionTrash, Labels: []string{}, FirstActions: []string{}, Reason: "r", Assist: ptr("x")}, vc, "only valid for action=task"},
		{"note", validNote("create"), vc, ""},
		{"activate", task(func(p *Proposal) { p.Next = true; p.Assist = ptr("x") }), act, "assist must be null for an activation"},
		{"capture", func() Proposal { p := validNote("create"); p.Assist = ptr("x"); return p }(), captureVC(false), "assist must be empty"},
	}
	cases[5].p.Assist = ptr("x")
	cases[5].want = "only valid for action=task"
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := Validate(c.p, c.vc)
			switch {
			case c.want == "" && err != nil:
				t.Fatalf("Validate: %v", err)
			case c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)):
				t.Fatalf("Validate = %v, want %q", err, c.want)
			}
		})
	}
}
