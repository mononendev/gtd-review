package proposer

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"testing"
)

func down(w http.ResponseWriter, _ int) {
	w.WriteHeader(http.StatusServiceUnavailable)
	io.WriteString(w, "down")
}

func fallbackPair(t *testing.T, local func(http.ResponseWriter, int), claude func(http.ResponseWriter, int)) (*Fallback, *localServer, *[]map[string]any) {
	t.Helper()
	l, ls := fakeLocal(t, LocalConfig{}, local)
	c, cb := fakeAPI(t, claude)
	return NewFallback(l, c), ls, cb
}

func claudeOK(w http.ResponseWriter, _ int) { io.WriteString(w, messageBody(unsureJSON, "end_turn")) }

func TestFallbackAsksClaudeWhenLocalUnavailable(t *testing.T) {
	f, ls, cb := fallbackPair(t, down, claudeOK)
	in := ProposalInput{TaskID: "1", Content: "x"}
	p, err := f.Propose(ctxWith(testPC()), in)
	if err != nil {
		t.Fatal(err)
	}
	if p.AnsweredBy != AnsweredByClaude || p.Action != ActionUnsure {
		t.Errorf("proposal = %+v", p)
	}
	if len(ls.bodies) != 3 || len(*cb) != 1 {
		t.Errorf("requests: local %d, claude %d; want 3 and 1", len(ls.bodies), len(*cb))
	}
	hist := []Turn{{Role: RoleAssistant, Content: unsureJSON}}
	p, err = f.Revise(ctxWith(testPC()), in, hist, "why?")
	if err != nil || p.AnsweredBy != AnsweredByClaude {
		t.Errorf("revise = %+v, %v", p, err)
	}
	if u := f.Totals(); u.Calls != 2 {
		t.Errorf("totals = %+v, want the two Claude calls", u)
	}
}

func TestFallbackDoesNotMarkLocalAnswers(t *testing.T) {
	f, _, cb := fallbackPair(t, okHandler(unsureJSON), claudeOK)
	p, err := f.Propose(ctxWith(testPC()), ProposalInput{TaskID: "1", Content: "x"})
	if err != nil || p.AnsweredBy != "" || len(*cb) != 0 {
		t.Errorf("proposal = %+v, err %v, claude requests %d", p, err, len(*cb))
	}
	if u := f.Totals(); u.Calls != 1 || u.CacheReadTokens != 800 {
		t.Errorf("totals = %+v, want the local call", u)
	}
}

func TestFallbackKeepsOtherLocalErrors(t *testing.T) {
	cases := map[string]func(http.ResponseWriter, int){
		"400":          func(w http.ResponseWriter, _ int) { w.WriteHeader(400); io.WriteString(w, "bad") },
		"invalid JSON": okHandler("not json"),
	}
	scanIn := ScanInput{Notes: []DailyNote{{Path: "Daily Notes/a.md", Body: "x"}}}
	for name, h := range cases {
		f, _, cb := fallbackPair(t, h, claudeOK)
		in := ProposalInput{TaskID: "1", Content: "x"}
		hist := []Turn{{Role: RoleAssistant, Content: unsureJSON}}
		calls := map[string]func() error{
			"Propose": func() error { _, err := f.Propose(ctxWith(testPC()), in); return err },
			"Revise":  func() error { _, err := f.Revise(ctxWith(testPC()), in, hist, "why?"); return err },
			"ScanNotes": func() error {
				_, err := f.ScanNotes(context.Background(), scanIn)
				return err
			},
		}
		for method, call := range calls {
			if err := call(); err == nil || errors.Is(err, ErrLocalUnavailable) {
				t.Errorf("%s %s: err = %v", name, method, err)
			}
		}
		if len(*cb) != 0 {
			t.Errorf("%s: claude got %d requests, want 0", name, len(*cb))
		}
	}
}

func TestFallbackCancelledContextDoesNotFallBack(t *testing.T) {
	f, _, _ := fallbackPair(t, down, claudeOK)
	var logs bytes.Buffer
	f.log = slog.New(slog.NewTextHandler(&logs, nil))
	ctx, cancel := context.WithCancel(ctxWith(testPC()))
	cancel()
	_, err := f.Propose(ctx, ProposalInput{TaskID: "1", Content: "x"})
	if !errors.Is(err, context.Canceled) || errors.Is(err, ErrLocalUnavailable) {
		t.Errorf("err = %v, want the primary's context.Canceled", err)
	}
	if logs.Len() != 0 {
		t.Errorf("fallback was attempted: %s", logs.String())
	}
}

func TestFallbackScanNotes(t *testing.T) {
	const answer = `{"actions":[]}`
	f, ls, cb := fallbackPair(t, down, func(w http.ResponseWriter, _ int) { io.WriteString(w, messageBody(answer, "end_turn")) })
	in := ScanInput{Notes: []DailyNote{{Path: "Daily Notes/a.md", Body: "x"}}}
	if _, err := f.ScanNotes(context.Background(), in); err != nil {
		t.Fatal(err)
	}
	if len(ls.bodies) != 3 || len(*cb) != 1 {
		t.Errorf("requests: local %d, claude %d", len(ls.bodies), len(*cb))
	}
}

func TestAnsweredByStaysOutOfPromptsAndParses(t *testing.T) {
	p, err := ParseProposal([]byte(unsureJSON))
	if err != nil {
		t.Fatal(err)
	}
	p.AnsweredBy = AnsweredByClaude
	turn, err := AssistantTurn(p)
	if err != nil {
		t.Fatal(err)
	}
	if got := previousProposalMessage(turn.Content); contains(got, "answered_by") || contains(got, "claude") {
		t.Errorf("answered_by reached the prompt:\n%s", got)
	}
	// A stored proposal that carries the key still parses.
	raw, _ := jsonMarshal(p)
	if _, err := ParseProposal(raw); err != nil {
		t.Errorf("stored proposal with answered_by: %v", err)
	}
}

func contains(s, sub string) bool { return strings.Contains(s, sub) }

func jsonMarshal(v any) ([]byte, error) { return json.Marshal(v) }

func TestFallbackWarmsOnlyTheLocalPrimary(t *testing.T) {
	f, ls, cb := fallbackPair(t, func(w http.ResponseWriter, _ int) { io.WriteString(w, chatBody("O", "length")) }, claudeOK)
	if err := f.Warm(context.Background(), testPC()); err != nil {
		t.Fatal(err)
	}
	if len(ls.bodies) != 1 || len(*cb) != 0 {
		t.Errorf("requests: local %d, claude %d; want 1 and 0", len(ls.bodies), len(*cb))
	}
}
