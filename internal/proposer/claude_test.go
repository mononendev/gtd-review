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

	"github.com/anthropics/anthropic-sdk-go/v2/option"
)

const unsureJSON = `{"action":"unsure","title":null,"project":null,"section":null,"labels":[],"next":false,"priority":null,"due":null,"note":null,"first_actions":[],"question":"which printer?","reason":"cryptic","related_note":null,"plan_dir":null}`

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
	if eff := body["output_config"].(map[string]any)["effort"]; eff != "low" {
		t.Errorf("effort = %v, want low", eff)
	}
	if body["max_tokens"].(float64) != 8192 {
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
	if _, has := body["tools"]; has {
		t.Error("structured output must not also send tools")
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
		"missing key":  {strings.Replace(unsureJSON, `"plan_dir":null`, `"x":null`, 1), "end_turn"},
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
	var roles []string
	for _, m := range msgs {
		roles = append(roles, m.(map[string]any)["role"].(string))
	}
	if got := strings.Join(roles, ","); got != "user,assistant,user,assistant,user" {
		t.Errorf("roles = %s", got)
	}
	last := msgs[len(msgs)-1].(map[string]any)["content"].([]any)[0].(map[string]any)["text"].(string)
	if !strings.Contains(last, "put it in Cars") {
		t.Errorf("last message = %q", last)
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
