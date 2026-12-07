package proposer

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/anthropics/anthropic-sdk-go/v2/option"
)

const unsureJSON = `{"action":"unsure","title":null,"project":null,"section":null,"labels":[],"next":false,"priority":null,"due":null,"note":null,"first_actions":[],"question":"which printer?","reason":"cryptic","related_note":null,"plan_dir":null,"reply":null,"assist":null}`

func messageBody(text, stop string) string {
	b, _ := json.Marshal(map[string]any{
		"id": "msg_1", "type": "message", "role": "assistant", "model": "claude-test",
		"content":     []any{map[string]any{"type": "text", "text": text}},
		"stop_reason": stop, "stop_sequence": nil,
		"usage": map[string]any{"input_tokens": 120, "cache_read_input_tokens": 900, "cache_creation_input_tokens": 30, "output_tokens": 45},
	})
	return string(b)
}

// fakeAPI serves handler and records request bodies.
func fakeAPI(t *testing.T, handler func(w http.ResponseWriter, n int)) (*Claude, *[]map[string]any) {
	t.Helper()
	var bodies []map[string]any
	var n atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/messages" || r.Method != http.MethodPost {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer k" {
			t.Errorf("Authorization header = %q, want the SDK's bearer form", got)
		}
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		if err := json.Unmarshal(raw, &body); err != nil {
			t.Errorf("request body: %v", err)
		}
		bodies = append(bodies, body)
		w.Header().Set("Content-Type", "application/json")
		handler(w, int(n.Add(1)))
	}))
	t.Cleanup(srv.Close)
	return NewClaude("k", "claude-test", option.WithBaseURL(srv.URL), option.WithMaxRetries(1)), &bodies
}

func ctxWith(pc PromptContext) context.Context { return WithPromptContext(context.Background(), &pc) }

func TestClaudeProposeRequestAndResponse(t *testing.T) {
	c, bodies := fakeAPI(t, func(w http.ResponseWriter, _ int) { io.WriteString(w, messageBody(unsureJSON, "end_turn")) })
	pc := testPC()
	p, err := c.Propose(ctxWith(pc), ProposalInput{TaskID: "42", Content: "print thing"})
	if err != nil {
		t.Fatal(err)
	}
	if p.Action != ActionUnsure || *p.Question != "which printer?" {
		t.Fatalf("proposal = %+v", p)
	}

	body := (*bodies)[0]
	if body["model"] != "claude-test" {
		t.Errorf("model = %v", body["model"])
	}
	for _, k := range []string{"temperature", "top_p", "top_k"} {
		if _, has := body[k]; has {
			t.Errorf("%s is sent; this API version rejects sampling parameters", k)
		}
	}
	if eff := body["output_config"].(map[string]any)["effort"]; eff != "medium" {
		t.Errorf("effort = %v, want medium", eff)
	}
	if body["max_tokens"].(float64) != 16000 {
		t.Errorf("max_tokens = %v", body["max_tokens"])
	}
	system := body["system"].([]any)
	if len(system) != 1 {
		t.Fatalf("system blocks = %d", len(system))
	}
	sys := system[0].(map[string]any)
	if sys["text"] != BuildSystemPrompt(pc) {
		t.Error("system text is not BuildSystemPrompt(pc)")
	}
	if cc, _ := sys["cache_control"].(map[string]any); cc["type"] != "ephemeral" {
		t.Errorf("cache_control = %v", sys["cache_control"])
	}
	format := body["output_config"].(map[string]any)["format"].(map[string]any)
	if format["type"] != "json_schema" {
		t.Errorf("format type = %v", format["type"])
	}
	schema, _ := json.Marshal(format["schema"])
	want, _ := json.Marshal(BuildSchema(pc, SourceInbox))
	if string(schema) != string(want) {
		t.Errorf("schema differs from BuildSchema:\n got %s\nwant %s", schema, want)
	}
	tools, _ := body["tools"].([]any)
	if len(tools) != 1 {
		t.Fatalf("tools = %v, want only web_fetch", body["tools"])
	}
	wf := tools[0].(map[string]any)
	if wf["type"] != "web_fetch_20260318" || wf["name"] != "web_fetch" || wf["max_uses"] != float64(2) ||
		wf["max_content_tokens"] != float64(8000) {
		t.Errorf("web fetch tool = %v", wf)
	}
	if us, _ := wf["url_sources"].(map[string]any); us["server_tool_results"].(map[string]any)["type"] != "none" {
		t.Errorf("url_sources = %v, want server_tool_results none", wf["url_sources"])
	}
	if c, has := wf["citations"].(map[string]any); has && c["enabled"] == true {
		t.Errorf("citations are on: %v", wf)
	}
	msgs := body["messages"].([]any)
	if len(msgs) != 1 || msgs[0].(map[string]any)["role"] != "user" ||
		!strings.Contains(msgs[0].(map[string]any)["content"].([]any)[0].(map[string]any)["text"].(string), "print thing") {
		t.Errorf("messages = %v", msgs)
	}

	u := c.Totals()
	if u != (Usage{Calls: 1, InputTokens: 120, CacheReadTokens: 900, CacheCreationTokens: 30, OutputTokens: 45}) {
		t.Errorf("totals = %+v", u)
	}
}

func TestClaudeRetriesOverload(t *testing.T) {
	c, bodies := fakeAPI(t, func(w http.ResponseWriter, n int) {
		if n == 1 {
			w.WriteHeader(529)
			io.WriteString(w, `{"type":"error","error":{"type":"overloaded_error","message":"busy"}}`)
			return
		}
		io.WriteString(w, messageBody(unsureJSON, "end_turn"))
	})
	if _, err := c.Propose(ctxWith(testPC()), ProposalInput{TaskID: "1", Content: "x"}); err != nil {
		t.Fatal(err)
	}
	if len(*bodies) != 2 {
		t.Errorf("requests = %d, want 2", len(*bodies))
	}
}

func TestClaudeRejectsBadResponses(t *testing.T) {
	cases := map[string]struct{ text, stop string }{
		"invalid json": {"I think this is a task", "end_turn"},
		"truncated":    {unsureJSON[:60], "max_tokens"},
		"refusal":      {"", "refusal"},
		"missing key":  {strings.Replace(unsureJSON, `"reply":null`, `"x":null`, 1), "end_turn"},
		"extra key":    {strings.Replace(unsureJSON, `"reason":"cryptic"`, `"reason":"cryptic","bonus":1`, 1), "end_turn"},
		"wrong type":   {strings.Replace(unsureJSON, `"next":false`, `"next":"false"`, 1), "end_turn"},
		"fenced json":  {"```json\n" + unsureJSON + "\n```", "end_turn"},
		"empty text":   {"", "end_turn"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			c, _ := fakeAPI(t, func(w http.ResponseWriter, _ int) { io.WriteString(w, messageBody(tc.text, tc.stop)) })
			if p, err := c.Propose(ctxWith(testPC()), ProposalInput{TaskID: "1", Content: "x"}); err == nil {
				t.Errorf("want error, got %+v", p)
			}
		})
	}
}

func TestClaudeRequiresPromptContext(t *testing.T) {
	c, bodies := fakeAPI(t, func(w http.ResponseWriter, _ int) { io.WriteString(w, messageBody(unsureJSON, "end_turn")) })
	if _, err := c.Propose(context.Background(), ProposalInput{}); err == nil {
		t.Error("want error without prompt context")
	}
	if len(*bodies) != 0 {
		t.Error("no request expected")
	}
}

func TestClaudeReviseSendsHistory(t *testing.T) {
	c, bodies := fakeAPI(t, func(w http.ResponseWriter, _ int) { io.WriteString(w, messageBody(unsureJSON, "end_turn")) })
	first, err := AssistantTurn(Proposal{Action: ActionTrash, Labels: []string{}, FirstActions: []string{}, Reason: "r"})
	if err != nil {
		t.Fatal(err)
	}
	history := []Turn{first, {Role: "user", Content: "no, keep it"}, {Role: "assistant", Content: unsureJSON}}
	if _, err := c.Revise(ctxWith(testPC()), ProposalInput{TaskID: "1", Content: "x"}, history, "put it in Cars"); err != nil {
		t.Fatal(err)
	}
	msgs := (*bodies)[0]["messages"].([]any)
	if len(msgs) != 1 || msgs[0].(map[string]any)["role"] != "user" {
		t.Fatalf("messages = %v, want one user message holding the whole conversation", msgs)
	}
	texts := blockTexts(msgs[0])
	if len(texts) != 5 || !strings.Contains(texts[0], "<capture>") ||
		!strings.Contains(texts[1], "<previous_proposal>") || !strings.Contains(texts[1], "action: \"trash\"") ||
		strings.Contains(texts[1], "title:") || strings.Contains(texts[1], "labels:") ||
		!strings.Contains(texts[2], "no, keep it") ||
		!strings.Contains(texts[3], "which printer?") ||
		!strings.Contains(texts[4], "put it in Cars") {
		t.Errorf("blocks = %q", texts)
	}
	if _, err := c.Revise(ctxWith(testPC()), ProposalInput{}, []Turn{{Role: "system", Content: "x"}}, "y"); err == nil {
		t.Error("want error for unknown role")
	}
}

func TestClaudeCaptureRequest(t *testing.T) {
	c, bodies := fakeAPI(t, func(w http.ResponseWriter, _ int) { io.WriteString(w, messageBody(unsureJSON, "end_turn")) })
	pc := testPC()
	pc.Instructions = Instructions
	ctx := ctxWith(pc)
	if _, err := c.Propose(ctx, ProposalInput{TaskID: "42", Content: "print thing"}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Propose(ctx, ProposalInput{Source: SourceCapture, Content: "squat 100kg"}); err != nil {
		t.Fatal(err)
	}
	a, b := (*bodies)[0], (*bodies)[1]
	sysText := func(body map[string]any) any { return body["system"].([]any)[0].(map[string]any)["text"] }
	if sysText(a) != sysText(b) {
		t.Error("system prompt differs between inbox and capture")
	}
	schema := func(body map[string]any) string {
		raw, _ := json.Marshal(body["output_config"].(map[string]any)["format"].(map[string]any)["schema"])
		return string(raw)
	}
	wantCapture, _ := json.Marshal(BuildSchema(pc, SourceCapture))
	if schema(b) != string(wantCapture) || schema(a) == schema(b) {
		t.Errorf("capture request schema = %s", schema(b))
	}
	text := b["messages"].([]any)[0].(map[string]any)["content"].([]any)[0].(map[string]any)["text"].(string)
	if !strings.Contains(text, "direct vault capture") || !strings.Contains(text, "squat 100kg") {
		t.Errorf("capture user message = %q", text)
	}
}

func fetchMessage(blocks []any, stop string, fetches int) string {
	b, _ := json.Marshal(map[string]any{
		"id": "msg_1", "type": "message", "role": "assistant", "model": "claude-test",
		"content": blocks, "stop_reason": stop, "stop_sequence": nil,
		"usage": map[string]any{
			"input_tokens": 100, "cache_read_input_tokens": 900, "cache_creation_input_tokens": 0, "output_tokens": 50,
			"server_tool_use": map[string]any{"web_fetch_requests": fetches},
		},
	})
	return string(b)
}

func fetchBlocks(result map[string]any, final string) []any {
	return []any{
		map[string]any{"type": "text", "text": "Let me read the link."},
		map[string]any{"type": "server_tool_use", "id": "srvtoolu_1", "name": "web_fetch", "input": map[string]any{"url": "https://example.com/a"}},
		map[string]any{"type": "web_fetch_tool_result", "tool_use_id": "srvtoolu_1", "content": result},
		map[string]any{"type": "text", "text": final},
	}
}

func TestClaudeWebFetchMultiBlockResponse(t *testing.T) {
	page := map[string]any{
		"type": "web_fetch_result", "url": "https://example.com/a", "retrieved_at": "2026-12-01T00:00:00Z",
		"content": map[string]any{"type": "document", "title": "A", "source": map[string]any{"type": "text", "media_type": "text/plain", "data": "page text"}},
	}
	c, _ := fakeAPI(t, func(w http.ResponseWriter, _ int) {
		io.WriteString(w, fetchMessage(fetchBlocks(page, unsureJSON), "end_turn", 1))
	})
	p, err := c.Propose(ctxWith(testPC()), ProposalInput{TaskID: "1", Content: "https://example.com/a"})
	if err != nil {
		t.Fatal(err)
	}
	if p.Action != ActionUnsure {
		t.Fatalf("proposal = %+v (the final text block is the answer, not the first)", p)
	}
	if u := c.Totals(); u.Calls != 1 || u.WebFetches != 1 || u.InputTokens != 100 || u.CacheReadTokens != 900 {
		t.Errorf("totals = %+v", u)
	}
}

func TestClaudeWebFetchErrorDoesNotFailProposal(t *testing.T) {
	failed := map[string]any{"type": "web_fetch_tool_result_error", "error_code": "url_not_accessible"}
	c, _ := fakeAPI(t, func(w http.ResponseWriter, _ int) {
		io.WriteString(w, fetchMessage(fetchBlocks(failed, unsureJSON), "end_turn", 1))
	})
	if _, err := c.Propose(ctxWith(testPC()), ProposalInput{TaskID: "1", Content: "https://example.com/a"}); err != nil {
		t.Fatalf("fetch error failed the proposal: %v", err)
	}
	if u := c.Totals(); u.WebFetches != 1 {
		t.Errorf("totals = %+v", u)
	}
}

func TestClaudeWebFetchToolConstantAcrossCalls(t *testing.T) {
	c, bodies := fakeAPI(t, func(w http.ResponseWriter, _ int) { io.WriteString(w, messageBody(unsureJSON, "end_turn")) })
	pc := testPC()
	ctx := ctxWith(pc)
	c.Propose(ctx, ProposalInput{TaskID: "1", Content: "a"})
	c.Propose(ctx, ProposalInput{Source: SourceCapture, Content: "b"})
	c.Revise(ctx, ProposalInput{TaskID: "2", Content: "c"}, []Turn{{Role: RoleAssistant, Content: unsureJSON}}, "fix")
	var tools []string
	for _, b := range *bodies {
		raw, _ := json.Marshal(b["tools"])
		tools = append(tools, string(raw))
	}
	if len(tools) != 3 || tools[0] == "" || tools[0] == "null" || tools[0] != tools[1] || tools[1] != tools[2] {
		t.Errorf("tools differ between calls: %v", tools)
	}
}

func TestClaudeContinuesAfterPauseTurn(t *testing.T) {
	c, bodies := fakeAPI(t, func(w http.ResponseWriter, n int) {
		if n == 1 {
			io.WriteString(w, fetchMessage([]any{
				map[string]any{"type": "server_tool_use", "id": "srvtoolu_1", "name": "web_fetch", "input": map[string]any{"url": "https://example.com/a"}},
			}, "pause_turn", 1))
			return
		}
		io.WriteString(w, messageBody(unsureJSON, "end_turn"))
	})
	if _, err := c.Propose(ctxWith(testPC()), ProposalInput{TaskID: "1", Content: "x"}); err != nil {
		t.Fatal(err)
	}
	if len(*bodies) != 2 {
		t.Fatalf("requests = %d, want 2", len(*bodies))
	}
	msgs := (*bodies)[1]["messages"].([]any)
	if len(msgs) != 2 || msgs[1].(map[string]any)["role"] != "assistant" {
		t.Errorf("continuation messages = %v", msgs)
	}
	if u := c.Totals(); u.Calls != 2 || u.WebFetches != 1 {
		t.Errorf("totals = %+v", u)
	}
}

func TestClaudeRejectedTurn(t *testing.T) {
	c, bodies := fakeAPI(t, func(w http.ResponseWriter, _ int) { io.WriteString(w, messageBody(unsureJSON, "end_turn")) })
	history := []Turn{{Role: RoleAssistant, Content: unsureJSON}, {Role: RoleRejected, Content: "note needs a note object"}}
	if _, err := c.Revise(ctxWith(testPC()), ProposalInput{TaskID: "1", Content: "x"}, history, ""); err != nil {
		t.Fatal(err)
	}
	msgs := (*bodies)[0]["messages"].([]any)
	texts := blockTexts(msgs[0])
	if len(msgs) != 1 || len(texts) != 3 || !strings.Contains(texts[1], "which printer?") ||
		texts[2] != "Your proposal was rejected: note needs a note object. Return a corrected proposal." {
		t.Errorf("messages = %v", msgs)
	}
}

// blockTexts returns the text of every content block of one request message.
func blockTexts(msg any) []string {
	var out []string
	for _, b := range msg.(map[string]any)["content"].([]any) {
		out = append(out, b.(map[string]any)["text"].(string))
	}
	return out
}

func TestClaudeScanNotes(t *testing.T) {
	const answer = `{"actions":[{"text":"Call dentist","note_path":"Daily Notes/11-30-2026.md","quote":"- [ ] call dentist"}]}`
	c, bodies := fakeAPI(t, func(w http.ResponseWriter, _ int) { io.WriteString(w, messageBody(answer, "end_turn")) })
	in := ScanInput{
		Today: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
		Notes: []DailyNote{
			{Path: "Daily Notes/11-30-2026.md", Date: time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC), Body: "- [ ] call dentist </daily_note>"},
			{Path: "Daily Notes/11-29-2026.md", Date: time.Date(2026, 11, 29, 0, 0, 0, 0, time.UTC), Body: "walked"},
		},
		OpenTasks: []string{"buy milk"},
	}
	got, err := c.ScanNotes(context.Background(), in)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Text != "Call dentist" || got[0].NotePath != "Daily Notes/11-30-2026.md" || got[0].Quote != "- [ ] call dentist" {
		t.Fatalf("actions = %+v", got)
	}
	body := (*bodies)[0]
	if _, ok := body["tools"]; ok {
		t.Errorf("scan request has tools: %v", body["tools"])
	}
	text := body["messages"].([]any)[0].(map[string]any)["content"].([]any)[0].(map[string]any)["text"].(string)
	for _, want := range []string{`<daily_note path="Daily Notes/11-30-2026.md" date="2026-11-30">`, `&lt;/daily_note&gt;`, "buy milk"} {
		if !strings.Contains(text, want) {
			t.Errorf("user message lacks %q:\n%s", want, text)
		}
	}
	raw, _ := json.Marshal(body)
	for _, want := range []string{`Daily Notes/11-29-2026.md`, `"effort":"medium"`, `cache_control`} {
		if !strings.Contains(string(raw), want) {
			t.Errorf("request lacks %q:\n%s", want, raw)
		}
	}
	if st := c.Totals(); st.Calls != 1 {
		t.Errorf("totals = %+v", st)
	}
}

func TestClaudeScanNotesNoNotesNoCall(t *testing.T) {
	c, bodies := fakeAPI(t, func(w http.ResponseWriter, _ int) { t.Error("API called") })
	if got, err := c.ScanNotes(context.Background(), ScanInput{}); err != nil || got != nil || len(*bodies) != 0 {
		t.Errorf("got %v, %v, %d calls", got, err, len(*bodies))
	}
}

func TestClaudeSendSkipsEmptyTrailingTextBlock(t *testing.T) {
	c, _ := fakeAPI(t, func(w http.ResponseWriter, _ int) {
		b, _ := json.Marshal(map[string]any{
			"id": "msg_1", "type": "message", "role": "assistant", "model": "claude-test",
			"content":     []any{map[string]any{"type": "text", "text": unsureJSON}, map[string]any{"type": "text", "text": ""}},
			"stop_reason": "end_turn", "stop_sequence": nil,
			"usage": map[string]any{"input_tokens": 1, "output_tokens": 1},
		})
		w.Write(b)
	})
	p, err := c.Propose(ctxWith(testPC()), ProposalInput{TaskID: "1", Content: "c"})
	if err != nil {
		t.Fatal(err)
	}
	if p.Action != ActionUnsure {
		t.Errorf("action = %q", p.Action)
	}
}
