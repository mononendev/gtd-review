package proposer

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func chatBody(content, finish string) string {
	b, _ := json.Marshal(map[string]any{
		"choices": []any{map[string]any{
			"finish_reason": finish,
			"message":       map[string]any{"role": "assistant", "content": content, "reasoning_content": "ignored"},
		}},
		"usage": map[string]any{
			"prompt_tokens": 1000, "completion_tokens": 45,
			"prompt_tokens_details": map[string]any{"cached_tokens": 700},
		},
		"timings": map[string]any{"cache_n": 800, "prompt_n": 200, "prompt_ms": 123.5, "predicted_ms": 456.5},
	})
	return string(b)
}

type localServer struct {
	bodies  []map[string]any
	auths   []string
	headers []http.Header
	n       atomic.Int32
	url     string
}

// fakeLocal serves handler and records request bodies. cfg.BaseURL is set to the server.
func fakeLocal(t *testing.T, cfg LocalConfig, handler func(w http.ResponseWriter, n int)) (*Local, *localServer) {
	t.Helper()
	s := &localServer{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" || r.Method != http.MethodPost {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		}
		if ct := r.Header.Get("Content-Type"); ct != "application/json" {
			t.Errorf("Content-Type = %q", ct)
		}
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		if err := json.Unmarshal(raw, &body); err != nil {
			t.Errorf("request body: %v", err)
		}
		s.bodies = append(s.bodies, body)
		s.auths = append(s.auths, r.Header.Get("Authorization"))
		s.headers = append(s.headers, r.Header.Clone())
		w.Header().Set("Content-Type", "application/json")
		handler(w, int(s.n.Add(1)))
	}))
	t.Cleanup(srv.Close)
	s.url = srv.URL
	cfg.BaseURL = srv.URL + "/v1"
	if cfg.Model == "" {
		cfg.Model = "local-test"
	}
	if cfg.RetryBackoff == 0 {
		cfg.RetryBackoff = time.Millisecond
	}
	if cfg.Timeout == 0 {
		cfg.Timeout = 5 * time.Second
	}
	return NewLocal(cfg), s
}

func okHandler(content string) func(w http.ResponseWriter, n int) {
	return func(w http.ResponseWriter, _ int) { io.WriteString(w, chatBody(content, "stop")) }
}

func TestLocalProposeRequestAndResponse(t *testing.T) {
	l, s := fakeLocal(t, LocalConfig{APIKey: "sekret"}, okHandler(unsureJSON))
	pc := testPC()
	p, err := l.Propose(ctxWith(pc), ProposalInput{TaskID: "42", Content: "print thing"})
	if err != nil {
		t.Fatal(err)
	}
	if p.Action != ActionUnsure || *p.Question != "which printer?" {
		t.Fatalf("proposal = %+v", p)
	}
	if got := s.auths[0]; got != "Bearer sekret" {
		t.Errorf("Authorization = %q", got)
	}
	body := s.bodies[0]
	if body["model"] != "local-test" {
		t.Errorf("model = %v", body["model"])
	}
	if temp, has := body["temperature"]; !has || temp != float64(0) {
		t.Errorf("temperature = %v (present %v), want an explicit 0", temp, has)
	}
	if body["max_tokens"] != float64(4096) {
		t.Errorf("max_tokens = %v", body["max_tokens"])
	}
	if body["cache_prompt"] != true || body["stream"] != false {
		t.Errorf("cache_prompt = %v, stream = %v", body["cache_prompt"], body["stream"])
	}
	if kw := body["chat_template_kwargs"].(map[string]any); kw["enable_thinking"] != false {
		t.Errorf("chat_template_kwargs = %v", kw)
	}
	rf := body["response_format"].(map[string]any)
	js := rf["json_schema"].(map[string]any)
	if rf["type"] != "json_schema" || js["name"] != "proposal" || js["strict"] != true {
		t.Errorf("response_format = %v", rf)
	}
	schema, _ := json.Marshal(js["schema"])
	want, _ := json.Marshal(BuildSchema(pc, SourceInbox))
	if string(schema) != string(want) {
		t.Errorf("schema differs from BuildSchema:\n got %s\nwant %s", schema, want)
	}
	msgs := body["messages"].([]any)
	if len(msgs) != 2 {
		t.Fatalf("messages = %v", msgs)
	}
	sys, usr := msgs[0].(map[string]any), msgs[1].(map[string]any)
	if sys["role"] != "system" || sys["content"] != BuildLocalSystemPrompt(pc) {
		t.Error("system message is not BuildLocalSystemPrompt(pc)")
	}
	if usr["role"] != "user" || !strings.Contains(usr["content"].(string), "print thing") {
		t.Errorf("user message = %v", usr)
	}
	if got := l.Totals(); got != (Usage{Calls: 1, InputTokens: 200, CacheReadTokens: 800, OutputTokens: 45}) {
		t.Errorf("totals = %+v", got)
	}
}

func TestLocalNoAuthorizationWithoutKey(t *testing.T) {
	l, s := fakeLocal(t, LocalConfig{}, okHandler(unsureJSON))
	if _, err := l.Propose(ctxWith(testPC()), ProposalInput{TaskID: "1", Content: "x"}); err != nil {
		t.Fatal(err)
	}
	if _, has := s.headers[0]["Authorization"]; has {
		t.Errorf("Authorization sent without a key: %v", s.headers[0])
	}
}

func TestLocalThinkingRequest(t *testing.T) {
	l, s := fakeLocal(t, LocalConfig{EnableThinking: true}, okHandler(unsureJSON))
	if _, err := l.Propose(ctxWith(testPC()), ProposalInput{TaskID: "1", Content: "x"}); err != nil {
		t.Fatal(err)
	}
	body := s.bodies[0]
	if body["max_tokens"] != float64(16000) || body["chat_template_kwargs"].(map[string]any)["enable_thinking"] != true {
		t.Errorf("thinking request = %v", body)
	}
}

func TestLocalReviseShape(t *testing.T) {
	l, s := fakeLocal(t, LocalConfig{}, okHandler(unsureJSON))
	prev, err := AssistantTurn(validTask())
	if err != nil {
		t.Fatal(err)
	}
	history := []Turn{prev, {Role: RoleRejected, Content: "bad project"}}
	if _, err := l.Revise(ctxWith(testPC()), ProposalInput{TaskID: "7", Content: "x"}, history, "other project"); err != nil {
		t.Fatal(err)
	}
	msgs := s.bodies[0]["messages"].([]any)
	if len(msgs) != 2 {
		t.Fatalf("messages = %v, want system plus one user message", msgs)
	}
	user := msgs[1].(map[string]any)["content"].(string)
	for _, want := range []string{"<previous_proposal>", "<correction>", "Your proposal was rejected: bad project", "other project"} {
		if !strings.Contains(user, want) {
			t.Errorf("user message lacks %q:\n%s", want, user)
		}
	}
	_, err = l.Revise(ctxWith(testPC()), ProposalInput{TaskID: "7", Content: "x"}, []Turn{{Role: "bogus", Content: "x"}}, "")
	if err == nil || !strings.Contains(err.Error(), `unknown turn role "bogus"`) {
		t.Errorf("err = %v", err)
	}
	if len(s.bodies) != 1 {
		t.Errorf("requests = %d, an unknown role must not call the server", len(s.bodies))
	}
}

func TestLocalRetriesUnavailableThenSucceeds(t *testing.T) {
	l, s := fakeLocal(t, LocalConfig{}, func(w http.ResponseWriter, n int) {
		if n == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			io.WriteString(w, `{"error":{"message":"Loading model"}}`)
			return
		}
		io.WriteString(w, chatBody(unsureJSON, "stop"))
	})
	if _, err := l.Propose(ctxWith(testPC()), ProposalInput{TaskID: "1", Content: "x"}); err != nil {
		t.Fatal(err)
	}
	if len(s.bodies) != 2 {
		t.Errorf("requests = %d, want 2", len(s.bodies))
	}
}

func TestLocalGivesUpAfterThreeFailures(t *testing.T) {
	for _, status := range []int{500, 429} {
		l, s := fakeLocal(t, LocalConfig{}, func(w http.ResponseWriter, _ int) {
			w.WriteHeader(status)
			io.WriteString(w, "overloaded")
		})
		_, err := l.Propose(ctxWith(testPC()), ProposalInput{TaskID: "1", Content: "x"})
		if !errors.Is(err, ErrLocalUnavailable) {
			t.Errorf("status %d: err = %v, want ErrLocalUnavailable", status, err)
		}
		if len(s.bodies) != 3 {
			t.Errorf("status %d: requests = %d, want 3", status, len(s.bodies))
		}
		if err != nil && !strings.Contains(err.Error(), "overloaded") {
			t.Errorf("status %d: error lacks the body: %v", status, err)
		}
	}
}

func TestLocalClientErrorIsNotRetried(t *testing.T) {
	l, s := fakeLocal(t, LocalConfig{}, func(w http.ResponseWriter, _ int) {
		w.WriteHeader(400)
		io.WriteString(w, `{"error":"bad grammar"}`)
	})
	_, err := l.Propose(ctxWith(testPC()), ProposalInput{TaskID: "1", Content: "x"})
	if err == nil || errors.Is(err, ErrLocalUnavailable) || !strings.Contains(err.Error(), "400") || !strings.Contains(err.Error(), "bad grammar") {
		t.Errorf("err = %v", err)
	}
	if len(s.bodies) != 1 {
		t.Errorf("requests = %d, want 1", len(s.bodies))
	}
}

func TestLocalTimeoutIsUnavailableWithoutRetry(t *testing.T) {
	l, s := fakeLocal(t, LocalConfig{Timeout: 50 * time.Millisecond}, func(w http.ResponseWriter, _ int) {
		time.Sleep(300 * time.Millisecond)
	})
	_, err := l.Propose(ctxWith(testPC()), ProposalInput{TaskID: "1", Content: "x"})
	if !errors.Is(err, ErrLocalUnavailable) || !strings.Contains(err.Error(), "timed out") {
		t.Errorf("err = %v", err)
	}
	if got := s.n.Load(); got != 1 {
		t.Errorf("requests = %d, want 1", got)
	}
}

func TestLocalParentCancelIsNotUnavailable(t *testing.T) {
	l, _ := fakeLocal(t, LocalConfig{}, func(w http.ResponseWriter, _ int) { time.Sleep(300 * time.Millisecond) })
	ctx, cancel := context.WithTimeout(ctxWith(testPC()), 50*time.Millisecond)
	defer cancel()
	_, err := l.Propose(ctx, ProposalInput{TaskID: "1", Content: "x"})
	if !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, ErrLocalUnavailable) {
		t.Errorf("err = %v, want the parent's deadline and not ErrLocalUnavailable", err)
	}
}

func TestLocalClosedServerIsUnavailable(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	url := srv.URL
	srv.Close()
	l := NewLocal(LocalConfig{BaseURL: url + "/v1", Model: "m", Timeout: time.Second, RetryBackoff: time.Millisecond})
	_, err := l.Propose(ctxWith(testPC()), ProposalInput{TaskID: "1", Content: "x"})
	if !errors.Is(err, ErrLocalUnavailable) {
		t.Errorf("err = %v, want ErrLocalUnavailable", err)
	}
}

// dialTimeout is a transport error that, like net's dial timeout, matches context.DeadlineExceeded.
type dialTimeout struct{}

func (dialTimeout) Error() string        { return "dial tcp: i/o timeout" }
func (dialTimeout) Is(target error) bool { return target == context.DeadlineExceeded }

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestLocalDialTimeoutIsRetried(t *testing.T) {
	var calls atomic.Int32
	client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		calls.Add(1)
		return nil, dialTimeout{}
	})}
	l := NewLocal(LocalConfig{BaseURL: "http://local.invalid/v1", Model: "m", Timeout: time.Minute, HTTPClient: client, RetryBackoff: time.Millisecond})
	_, err := l.Propose(ctxWith(testPC()), ProposalInput{TaskID: "1", Content: "x"})
	if !errors.Is(err, ErrLocalUnavailable) || strings.Contains(err.Error(), "timed out after") {
		t.Errorf("err = %v, want ErrLocalUnavailable after retries", err)
	}
	if got := calls.Load(); got != 3 {
		t.Errorf("attempts = %d, want 3", got)
	}
}

func TestLocalRejectsBadResponses(t *testing.T) {
	for name, body := range map[string]string{
		"invalid JSON":  chatBody("{not json", "stop"),
		"length":        chatBody(unsureJSON, "length"),
		"other finish":  chatBody(unsureJSON, "content_filter"),
		"empty content": chatBody("", "stop"),
		"no choices":    `{"choices":[]}`,
		"missing key":   chatBody(`{"action":"unsure"}`, "stop"),
	} {
		l, s := fakeLocal(t, LocalConfig{}, func(w http.ResponseWriter, _ int) { io.WriteString(w, body) })
		_, err := l.Propose(ctxWith(testPC()), ProposalInput{TaskID: "9", Content: "x"})
		if err == nil || errors.Is(err, ErrLocalUnavailable) {
			t.Errorf("%s: err = %v, want a plain error", name, err)
		}
		if err != nil && !strings.Contains(err.Error(), "9") {
			t.Errorf("%s: error does not name the task: %v", name, err)
		}
		if len(s.bodies) != 1 {
			t.Errorf("%s: requests = %d, want 1", name, len(s.bodies))
		}
	}
	l, _ := fakeLocal(t, LocalConfig{}, func(w http.ResponseWriter, _ int) { io.WriteString(w, chatBody(unsureJSON, "length")) })
	_, err := l.Propose(ctxWith(testPC()), ProposalInput{TaskID: "9", Content: "x"})
	if err == nil || !strings.Contains(err.Error(), "hit max_tokens") {
		t.Errorf("length err = %v", err)
	}
}

func TestLocalUsageWithoutTimings(t *testing.T) {
	l, _ := fakeLocal(t, LocalConfig{}, func(w http.ResponseWriter, _ int) {
		io.WriteString(w, `{"choices":[{"finish_reason":"stop","message":{"content":`+mustJSON(unsureJSON)+`}}],`+
			`"usage":{"prompt_tokens":1000,"completion_tokens":10,"prompt_tokens_details":{"cached_tokens":600}}}`)
	})
	if _, err := l.Propose(ctxWith(testPC()), ProposalInput{TaskID: "1", Content: "x"}); err != nil {
		t.Fatal(err)
	}
	if got := l.Totals(); got != (Usage{Calls: 1, InputTokens: 400, CacheReadTokens: 600, OutputTokens: 10}) {
		t.Errorf("totals = %+v", got)
	}
}

func mustJSON(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

func TestLocalRequiresPromptContext(t *testing.T) {
	l, s := fakeLocal(t, LocalConfig{}, okHandler(unsureJSON))
	_, err := l.Propose(context.Background(), ProposalInput{TaskID: "1", Content: "x"})
	if err == nil || !strings.Contains(err.Error(), "no prompt context") {
		t.Errorf("err = %v", err)
	}
	if len(s.bodies) != 0 {
		t.Error("server was called")
	}
}

func TestLocalScanNotes(t *testing.T) {
	const answer = `{"actions":[{"text":"Call dentist","note_path":"Daily Notes/11-30-2026.md","quote":"- [ ] call dentist"}]}`
	l, s := fakeLocal(t, LocalConfig{}, okHandler(answer))
	in := ScanInput{
		Today: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
		Notes: []DailyNote{
			{Path: "Daily Notes/11-30-2026.md", Date: time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC), Body: "- [ ] call dentist"},
			{Path: "Daily Notes/11-29-2026.md", Date: time.Date(2026, 11, 29, 0, 0, 0, 0, time.UTC), Body: "walked"},
		},
		OpenTasks: []string{"buy milk"},
	}
	got, err := l.ScanNotes(context.Background(), in)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Text != "Call dentist" || got[0].NotePath != "Daily Notes/11-30-2026.md" {
		t.Fatalf("actions = %+v", got)
	}
	body := s.bodies[0]
	msgs := body["messages"].([]any)
	if msgs[0].(map[string]any)["content"] != scanSystemPrompt || msgs[1].(map[string]any)["content"] != scanUserMessage(in) {
		t.Errorf("messages = %v", msgs)
	}
	js := body["response_format"].(map[string]any)["json_schema"].(map[string]any)
	if js["name"] != "notes_scan" {
		t.Errorf("schema name = %v", js["name"])
	}
	schema, _ := json.Marshal(js["schema"])
	want, _ := json.Marshal(scanSchema([]string{"Daily Notes/11-30-2026.md", "Daily Notes/11-29-2026.md"}))
	if string(schema) != string(want) {
		t.Errorf("schema differs:\n got %s\nwant %s", schema, want)
	}
}

func TestLocalScanNotesNoNotesNoCall(t *testing.T) {
	l, s := fakeLocal(t, LocalConfig{}, okHandler(`{"actions":[]}`))
	if got, err := l.ScanNotes(context.Background(), ScanInput{}); err != nil || got != nil || len(s.bodies) != 0 {
		t.Errorf("got %v, %v, %d calls", got, err, len(s.bodies))
	}
}

func TestLocalWarmRequest(t *testing.T) {
	l, s := fakeLocal(t, LocalConfig{}, func(w http.ResponseWriter, _ int) { io.WriteString(w, chatBody("O", "length")) })
	pc := testPC()
	pc.NoteIndex = []string{"Swole/Bench.md"}
	pc.RecentNotes = []string{"Swole/Bench.md"}
	if err := l.Warm(context.Background(), pc); err != nil {
		t.Fatal(err)
	}
	if len(s.bodies) != 1 {
		t.Fatalf("requests = %d", len(s.bodies))
	}
	body := s.bodies[0]
	if _, has := body["response_format"]; has {
		t.Error("warm-up sends a response_format")
	}
	if body["max_tokens"] != float64(1) || body["cache_prompt"] != true || body["temperature"] != float64(0) {
		t.Errorf("max_tokens %v, cache_prompt %v, temperature %v", body["max_tokens"], body["cache_prompt"], body["temperature"])
	}
	if kw := body["chat_template_kwargs"].(map[string]any); kw["enable_thinking"] != false {
		t.Errorf("chat_template_kwargs = %v", kw)
	}
	msgs := body["messages"].([]any)
	sys, usr := msgs[0].(map[string]any), msgs[1].(map[string]any)
	if len(msgs) != 2 || sys["content"] != BuildLocalSystemPrompt(pc) || usr["content"] != "Reply with OK." {
		t.Errorf("messages = %v", msgs)
	}
	if got := l.Totals(); got.Calls != 1 {
		t.Errorf("totals = %+v", got)
	}
}

func TestLocalOversizeBodyIsUnavailable(t *testing.T) {
	big := strings.Repeat(" ", 5<<20)
	l, s := fakeLocal(t, LocalConfig{}, func(w http.ResponseWriter, _ int) { io.WriteString(w, big) })
	_, err := l.Propose(ctxWith(testPC()), ProposalInput{TaskID: "1", Content: "c"})
	if !errors.Is(err, ErrLocalUnavailable) {
		t.Fatalf("err = %v, want ErrLocalUnavailable", err)
	}
	if n := s.n.Load(); n != 3 {
		t.Errorf("requests = %d, want 3", n)
	}
}
