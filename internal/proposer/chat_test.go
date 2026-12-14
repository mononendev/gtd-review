package proposer

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

func chatIn() ChatInput {
	return ChatInput{
		Kind: "overdue", LogID: "proposal 7", About: "An overdue task.", Item: "Call the bank",
		Tasks: []ChatTask{
			{ID: "t1", Content: "Call the bank", Project: "Cars", Priority: "p4", Due: "2026-12-10", AddedAt: time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)},
			{ID: "t2", Content: "Pay rent", Due: "2026-12-12", Recurring: true, DueString: "every month"},
		},
		Ops:         append(append([]string{}, ChatTaskOps...), ChatOpCloseItem),
		NoteOptions: []string{"Notes/a.md"},
		Today:       time.Date(2026, 12, 14, 9, 0, 0, 0, time.UTC),
	}
}

func act(typ string, f func(a *ChatAction)) ChatAction {
	a := ChatAction{Type: typ, Labels: []string{}}
	if f != nil {
		f(&a)
	}
	return a
}

func withTask(id string) func(*ChatAction) { return func(a *ChatAction) { a.TaskID = ptr(id) } }

func TestValidateChat(t *testing.T) {
	pc := testPC()
	long := strings.Repeat("é", MaxTitle+1)
	longText := strings.Repeat("é", MaxChatText+1)
	vault := chatIn()
	vault.Ops = append(append([]string{}, ChatVaultOps...), ChatOpCloseItem)
	cases := []struct {
		name    string
		in      func() ChatInput
		reply   string
		actions []ChatAction
		want    string // "" = valid
	}{
		{name: "answer only", actions: nil},
		{name: "empty reply", reply: " ", want: "reply is empty"},
		{name: "long reply", reply: strings.Repeat("a", MaxReply+1), want: "reply is longer"},
		{name: "too many actions", actions: func() []ChatAction {
			var as []ChatAction
			for i := 0; i <= MaxChatActions; i++ {
				as = append(as, act(ChatOpComment, func(a *ChatAction) { withTask("t1")(a); a.Text = ptr("x") }))
			}
			return as
		}(), want: "more than"},
		{name: "type not allowed", actions: []ChatAction{act(ChatOpRelink, func(a *ChatAction) { a.NotePath = ptr("Notes/a.md") })}, want: "action 1 (relink): type is not allowed"},
		{name: "task_id missing", actions: []ChatAction{act(ChatOpComplete, nil)}, want: "task_id is required"},
		{name: "unknown task", actions: []ChatAction{act(ChatOpComplete, withTask("zz"))}, want: "unknown task_id"},
		{name: "date missing", actions: []ChatAction{act(ChatOpSetDue, withTask("t1"))}, want: "date is required"},
		{name: "date bad", actions: []ChatAction{act(ChatOpSetDue, func(a *ChatAction) { withTask("t1")(a); a.Date = ptr("next week") })}, want: "not YYYY-MM-DD"},
		{name: "date on wrong type", actions: []ChatAction{act(ChatOpComplete, func(a *ChatAction) { withTask("t1")(a); a.Date = ptr("2026-12-20") })}, want: "date must be null"},
		{name: "recurring set_due", actions: []ChatAction{act(ChatOpSetDue, func(a *ChatAction) { withTask("t2")(a); a.Date = ptr("2026-12-20") })}, want: `task "Pay rent" is recurring: its date must be changed in Todoist`},
		{name: "recurring clear_due", actions: []ChatAction{act(ChatOpClearDue, withTask("t2"))}, want: "is recurring"},
		{name: "rename blank", actions: []ChatAction{act(ChatOpRename, func(a *ChatAction) { withTask("t1")(a); a.Text = ptr(" ") })}, want: "text is required"},
		{name: "rename long", actions: []ChatAction{act(ChatOpRename, func(a *ChatAction) { withTask("t1")(a); a.Text = ptr(long) })}, want: "title is longer"},
		{name: "description long", actions: []ChatAction{act(ChatOpSetDescription, func(a *ChatAction) { withTask("t1")(a); a.Text = ptr(longText) })}, want: "text is longer"},
		{name: "comment ok at title limit+1", actions: []ChatAction{act(ChatOpComment, func(a *ChatAction) { withTask("t1")(a); a.Text = ptr(long) })}},
		{name: "move without project", actions: []ChatAction{act(ChatOpMove, withTask("t1"))}, want: "project is required"},
		{name: "move unknown project", actions: []ChatAction{act(ChatOpMove, func(a *ChatAction) { withTask("t1")(a); a.Project = ptr("Nope") })}, want: "unknown project"},
		{name: "move to Inbox", actions: []ChatAction{act(ChatOpMove, func(a *ChatAction) { withTask("t1")(a); a.Project = ptr("Inbox") })}},
		{name: "move bad section", actions: []ChatAction{act(ChatOpMove, func(a *ChatAction) { withTask("t1")(a); a.Project = ptr("Cars"); a.Section = ptr("Queue") })}, want: "not a section"},
		{name: "move good section", actions: []ChatAction{act(ChatOpMove, func(a *ChatAction) { withTask("t1")(a); a.Project = ptr("3D Printing"); a.Section = ptr("Queue") })}},
		{name: "create_task section without project", actions: []ChatAction{act(ChatOpCreateTask, func(a *ChatAction) { a.Text = ptr("x"); a.Section = ptr("Queue") })}, want: "section needs a project"},
		{name: "create_task with task_id", actions: []ChatAction{act(ChatOpCreateTask, func(a *ChatAction) { a.Text = ptr("x"); withTask("t1")(a) })}, want: "task_id must be null"},
		{name: "create_task bare", actions: []ChatAction{act(ChatOpCreateTask, func(a *ChatAction) { a.Text = ptr("x") })}},
		{name: "priority missing", actions: []ChatAction{act(ChatOpSetPriority, withTask("t1"))}, want: "priority must be one of"},
		{name: "priority bad", actions: []ChatAction{act(ChatOpSetPriority, func(a *ChatAction) { withTask("t1")(a); a.Priority = ptr("p9") })}, want: "priority must be one of"},
		{name: "labels empty", actions: []ChatAction{act(ChatOpAddLabels, withTask("t1"))}, want: "labels is empty"},
		{name: "label unknown", actions: []ChatAction{act(ChatOpAddLabels, func(a *ChatAction) { withTask("t1")(a); a.Labels = []string{"zzz"} })}, want: `unknown label "zzz"`},
		{name: "label next ok", actions: []ChatAction{act(ChatOpAddLabels, func(a *ChatAction) { withTask("t1")(a); a.Labels = []string{"next"} })}},
		{name: "label en not ok", actions: []ChatAction{act(ChatOpAddLabels, func(a *ChatAction) { withTask("t1")(a); a.Labels = []string{"en"} })}, want: `unknown label "en"`},
		{name: "labels on complete", actions: []ChatAction{act(ChatOpComplete, func(a *ChatAction) { withTask("t1")(a); a.Labels = []string{"home"} })}, want: "labels must be null"},
		{name: "close_item with others", actions: []ChatAction{act(ChatOpCloseItem, nil), act(ChatOpComplete, withTask("t1"))}, want: "must be the only action"},
		{name: "close_item alone", actions: []ChatAction{act(ChatOpCloseItem, nil)}},
		{name: "close_item with field", actions: []ChatAction{act(ChatOpCloseItem, withTask("t1"))}, want: "task_id must be null"},
		{name: "vault op with others", in: func() ChatInput { return vault }, actions: []ChatAction{act(ChatOpUnlink, nil), act(ChatOpCloseItem, nil)}, want: "must be the only action"},
		{name: "relink bad path", in: func() ChatInput { return vault }, actions: []ChatAction{act(ChatOpRelink, func(a *ChatAction) { a.NotePath = ptr("Notes/zz.md") })}, want: "note_path must be one of"},
		{name: "relink ok", in: func() ChatInput { return vault }, actions: []ChatAction{act(ChatOpRelink, func(a *ChatAction) { a.NotePath = ptr("Notes/a.md") })}},
		{name: "action after complete", actions: []ChatAction{act(ChatOpComplete, withTask("t1")), act(ChatOpComment, func(a *ChatAction) { withTask("t1")(a); a.Text = ptr("x") })}, want: "action 2"},
		{name: "action after delete other task ok", actions: []ChatAction{act(ChatOpDelete, withTask("t1")), act(ChatOpComment, func(a *ChatAction) { withTask("t2")(a); a.Text = ptr("x") })}},
		{name: "valid multi", actions: []ChatAction{
			act(ChatOpSetDue, func(a *ChatAction) { withTask("t1")(a); a.Date = ptr("2026-12-17") }),
			act(ChatOpAddLabels, func(a *ChatAction) { withTask("t1")(a); a.Labels = []string{"home", "next"} }),
			act(ChatOpCreateSubtask, func(a *ChatAction) { withTask("t1")(a); a.Text = ptr("find number") }),
			act(ChatOpCreateTask, func(a *ChatAction) {
				a.Text = ptr("x")
				a.Project = ptr("3D Printing")
				a.Section = ptr("Designs")
				a.Labels = []string{"home"}
			}),
			act(ChatOpComplete, withTask("t1")),
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			in := chatIn()
			if c.in != nil {
				in = c.in()
			}
			reply := c.reply
			if reply == "" {
				reply = "ok"
			}
			err := ValidateChat(ChatAnswer{Reply: reply, Actions: c.actions}, in, pc)
			switch {
			case c.want == "" && err != nil:
				t.Fatalf("unexpected error: %v", err)
			case c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)):
				t.Fatalf("error = %v, want containing %q", err, c.want)
			}
		})
	}
}

func TestChatSchema(t *testing.T) {
	in := chatIn()
	s := BuildChatSchema(testPC(), in)
	items := s["properties"].(map[string]any)["actions"].(map[string]any)["items"].(map[string]any)
	props := items["properties"].(map[string]any)
	got, _ := json.Marshal(props["type"].(map[string]any)["enum"])
	want, _ := json.Marshal(in.Ops)
	if string(got) != string(want) {
		t.Errorf("type enum = %s, want %s", got, want)
	}
	if len(items["required"].([]any)) != 9 || items["additionalProperties"] != false {
		t.Errorf("action object = %v", items)
	}
	in.Tasks = nil
	in.NoteOptions = nil
	s = BuildChatSchema(testPC(), in)
	props = s["properties"].(map[string]any)["actions"].(map[string]any)["items"].(map[string]any)["properties"].(map[string]any)
	for _, k := range []string{"task_id", "note_path"} {
		if props[k].(map[string]any)["type"] != "null" {
			t.Errorf("%s = %v, want {type: null}", k, props[k])
		}
	}
}

func TestChatLabels(t *testing.T) {
	got := ChatLabels([]string{"home", "next", "en", "calls", "home"})
	if strings.Join(got, ",") != "calls,home,next" {
		t.Errorf("ChatLabels = %v", got)
	}
	if n := len(DefaultLabels); len(ChatLabels(nil)) != n+1 {
		t.Errorf("ChatLabels(nil) = %v", ChatLabels(nil))
	}
}

const chatAnswerJSON = `{"reply":"Pushed.","actions":[{"type":"set_due","task_id":"t1","date":"2026-12-17","text":null,"project":null,"section":null,"priority":null,"labels":[],"note_path":null}]}`

func TestParseChatAnswer(t *testing.T) {
	a, err := ParseChatAnswer([]byte(chatAnswerJSON))
	if err != nil || len(a.Actions) != 1 || *a.Actions[0].Date != "2026-12-17" {
		t.Fatalf("answer = %+v, err = %v", a, err)
	}
	for name, raw := range map[string]string{
		"missing note_path": strings.Replace(chatAnswerJSON, `,"note_path":null`, "", 1),
		"missing actions":   `{"reply":"x"}`,
		"null actions":      `{"reply":"x","actions":null}`,
		"null labels":       strings.Replace(chatAnswerJSON, `"labels":[]`, `"labels":null`, 1),
		"unknown key":       strings.Replace(chatAnswerJSON, `"reply"`, `"extra":1,"reply"`, 1),
		"trailing":          chatAnswerJSON + "{}",
	} {
		if _, err := ParseChatAnswer([]byte(raw)); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}

func TestChatUserMessage(t *testing.T) {
	in := chatIn()
	in.Tasks = in.Tasks[:1]
	in.Tasks[0].Comments = []string{"c <1>"}
	in.Tasks[0].Subtasks = []string{"sub"}
	in.Rejected = &ChatRejection{Answer: `{"x":1}`, Problem: "bad"}
	hist := []ChatTurn{{Message: "hi", Answer: ChatAnswer{Reply: "r", AnsweredBy: "claude"}, Status: "done"}}
	got := BuildChatUserMessage(in, hist, "push it out a week")
	for _, w := range []string{
		`<review_item kind="overdue">`, "<today>2026-12-14 (Monday)</today>", `<task id="t1" role="item">`,
		"due: 2026-12-10", "added: 2026-11-01", "comment: c &lt;1&gt;", "subtask: sub",
		"<allowed_actions>\nset_due, clear_due,", "<note_options>\nNotes/a.md", `<earlier_exchange status="done">`,
		"<message>\npush it out a week\n</message>", "<validation_error>\nbad\n</validation_error>",
		"Answer again with that error fixed.",
	} {
		if !strings.Contains(got, w) {
			t.Errorf("message lacks %q:\n%s", w, got)
		}
	}
	if strings.Contains(got, "answered_by") {
		t.Error("answered_by reached the prompt")
	}
	in.Tasks = chatIn().Tasks
	if got := BuildChatUserMessage(in, nil, "x"); !strings.Contains(got, "(recurring: every month)") || !strings.Contains(got, `role="scope"`) {
		t.Errorf("recurring/scope missing:\n%s", got)
	}
}

func TestChatSystemPrompt(t *testing.T) {
	pc := testPC()
	for _, local := range []bool{false, true} {
		got := BuildChatSystemPrompt(pc, local)
		for _, w := range []string{"<instructions>", "<label_rules>", "<project_map>", "<projects>", "<labels>", "calls, email, home, next, waiting_for"} {
			if !strings.Contains(got, w) {
				t.Errorf("local=%v lacks %q", local, w)
			}
		}
		if strings.Contains(got, "SKILL") || strings.Contains(got, "{{") {
			t.Errorf("local=%v has a skill or placeholder", local)
		}
	}
	if !strings.Contains(BuildChatSystemPrompt(pc, false), "web_fetch") || strings.Contains(BuildChatSystemPrompt(pc, true), "`web_fetch` tool") {
		t.Error("web fetch rule does not follow the provider")
	}
}

func TestClaudeChat(t *testing.T) {
	c, bodies := fakeAPI(t, func(w http.ResponseWriter, _ int) { io.WriteString(w, messageBody(chatAnswerJSON, "end_turn")) })
	pc := testPC()
	in := chatIn()
	a, err := c.Chat(ctxWith(pc), in, nil, "push it out a week")
	if err != nil || a.Reply != "Pushed." {
		t.Fatalf("answer = %+v, err = %v", a, err)
	}
	body := (*bodies)[0]
	sys := body["system"].([]any)[0].(map[string]any)
	if sys["text"] != BuildChatSystemPrompt(pc, false) {
		t.Error("system text is not BuildChatSystemPrompt")
	}
	format := body["output_config"].(map[string]any)["format"].(map[string]any)
	schema, _ := json.Marshal(format["schema"])
	want, _ := json.Marshal(BuildChatSchema(pc, in))
	if string(schema) != string(want) {
		t.Errorf("schema differs:\n got %s\nwant %s", schema, want)
	}
	text := body["messages"].([]any)[0].(map[string]any)["content"].([]any)[0].(map[string]any)["text"]
	if text != BuildChatUserMessage(in, nil, "push it out a week") {
		t.Error("user message differs")
	}
}

func TestClaudeChatBadAnswerAndNoContext(t *testing.T) {
	c, _ := fakeAPI(t, func(w http.ResponseWriter, _ int) { io.WriteString(w, messageBody(unsureJSON, "end_turn")) })
	if _, err := c.Chat(ctxWith(testPC()), chatIn(), nil, "x"); err == nil || !strings.Contains(err.Error(), "claude chat answer for proposal 7") {
		t.Errorf("err = %v", err)
	}
	if _, err := c.Chat(t.Context(), chatIn(), nil, "x"); err == nil {
		t.Error("no error without a prompt context")
	}
}

func TestLocalChat(t *testing.T) {
	l, s := fakeLocal(t, LocalConfig{}, okHandler(chatAnswerJSON))
	pc := testPC()
	in := chatIn()
	a, err := l.Chat(ctxWith(pc), in, nil, "push it out a week")
	if err != nil || len(a.Actions) != 1 {
		t.Fatalf("answer = %+v, err = %v", a, err)
	}
	body := s.bodies[0]
	js := body["response_format"].(map[string]any)["json_schema"].(map[string]any)
	if js["name"] != "chat" || js["strict"] != true {
		t.Errorf("json_schema = %v", js)
	}
	schema, _ := json.Marshal(js["schema"])
	want, _ := json.Marshal(BuildChatSchema(pc, in))
	if string(schema) != string(want) {
		t.Error("schema differs from BuildChatSchema")
	}
	msgs := body["messages"].([]any)
	if msgs[0].(map[string]any)["content"] != BuildChatSystemPrompt(pc, true) ||
		msgs[1].(map[string]any)["content"] != BuildChatUserMessage(in, nil, "push it out a week") {
		t.Error("messages differ from the builders")
	}
	if _, err := l.Chat(t.Context(), in, nil, "x"); err == nil {
		t.Error("no error without a prompt context")
	}
}

func TestFallbackChatMarksClaude(t *testing.T) {
	f, ls, cb := fallbackPair(t, down, func(w http.ResponseWriter, _ int) { io.WriteString(w, messageBody(chatAnswerJSON, "end_turn")) })
	a, err := f.Chat(ctxWith(testPC()), chatIn(), nil, "x")
	if err != nil {
		t.Fatal(err)
	}
	if a.AnsweredBy != AnsweredByClaude || len(ls.bodies) != 3 || len(*cb) != 1 {
		t.Errorf("answeredBy = %q, local %d, claude %d", a.AnsweredBy, len(ls.bodies), len(*cb))
	}
	// A non-availability error is not retried on Claude.
	f, _, cb = fallbackPair(t, okHandler(unsureJSON), claudeOK)
	if _, err := f.Chat(ctxWith(testPC()), chatIn(), nil, "x"); err == nil || len(*cb) != 0 {
		t.Errorf("err = %v, claude calls %d", err, len(*cb))
	}
}
