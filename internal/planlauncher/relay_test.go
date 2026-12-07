package planlauncher

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func jsonOf(v any) *bytes.Reader { b, _ := json.Marshal(v); return bytes.NewReader(b) }

func assistLauncher(t *testing.T) (*Launcher, *fakeTern) {
	t.Helper()
	tern := &fakeTern{sessions: lsOne, newOut: `{"session":1,"tab":9,"block":10}`}
	l := newLauncher(t, tern)
	l.Rand = &countReader{}
	return l, tern
}

func launchAssist(t *testing.T, l *Launcher, id int64) {
	t.Helper()
	if _, err := l.Launch(context.Background(), jsonOf(Request{Kind: KindAssist, LaunchID: id, Prompt: "find x"})); err != nil {
		t.Fatal(err)
	}
}

func newRelay(l *Launcher, vault string) *Relay {
	n := int64(1700000000)
	return &Relay{
		StateDir: l.StateDir, VaultDir: vault,
		Now:  func() time.Time { n++; return time.Unix(0, n*1e9) },
		Rand: &countReader{},
	}
}

type countReader struct{ n byte }

func (c *countReader) Read(p []byte) (int, error) {
	for i := range p {
		c.n++
		p[i] = c.n
	}
	return len(p), nil
}

func TestAssistLaunch(t *testing.T) {
	l, tern := assistLauncher(t)
	launchAssist(t, l, 7)
	args := tern.calls[1]
	wantCwd := filepath.Join(l.StateDir, "assist-work")
	ov := filepath.Join(l.StateDir, "omp-assist.yml")
	if args[3] != "--cwd" || args[4] != wantCwd || args[len(args)-3] != "--config" || args[len(args)-2] != ov {
		t.Fatalf("args %v", args)
	}
	if b, _ := os.ReadFile(ov); !strings.Contains(string(b), "defaultOnStartup: false") {
		t.Fatalf("overlay %q", b)
	}
	if fi, err := os.Stat(wantCwd); err != nil || fi.Mode().Perm() != 0o700 {
		t.Fatalf("cwd %v %v", fi, err)
	}
	pf := strings.TrimPrefix(args[len(args)-1], "@")
	b, _ := os.ReadFile(pf)
	exe, _ := os.Executable()
	for _, s := range []string{"find x\n\n## Reaching Alex (relay for launch 7)", "relay result --launch 7", exe + " relay ask --launch 7"} {
		if !strings.Contains(string(b), s) {
			t.Fatalf("prompt lacks %q: %s", s, b)
		}
	}
	if strings.Contains(string(b), "{{") {
		t.Fatalf("unreplaced placeholder: %s", b)
	}
	for _, d := range []string{"outbox", "answers", "waiting"} {
		if fi, err := os.Stat(filepath.Join(l.StateDir, "relay", "7", d)); err != nil || fi.Mode().Perm() != 0o700 {
			t.Fatalf("%s: %v %v", d, fi, err)
		}
	}
	mb, err := os.ReadFile(filepath.Join(l.StateDir, "relay", "7", "meta.json"))
	if err != nil || !strings.Contains(string(mb), `"kind":"assist"`) {
		t.Fatalf("meta %s %v", mb, err)
	}
}

func TestLaunchKindValidation(t *testing.T) {
	root := realTemp(t)
	mkdirs(t, root, "proj")
	proj := filepath.Join(root, "proj")
	cases := map[string]struct {
		req  Request
		want string
	}{
		"unknown kind":     {Request{Kind: "x", LaunchID: 1, Dir: proj, Prompt: "p"}, `unknown kind "x"`},
		"empty kind":       {Request{LaunchID: 1, Dir: proj, Prompt: "p"}, "unknown kind"},
		"no launch id":     {Request{Kind: KindPlan, Dir: proj, Prompt: "p"}, "launch_id must be positive"},
		"assist with dir":  {Request{Kind: KindAssist, LaunchID: 1, Dir: proj, Prompt: "p"}, "assist launches take no dir"},
		"plan unknown dir": {Request{Kind: KindPlan, LaunchID: 1, Dir: root, Prompt: "p"}, "not an allowed directory"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			tern := &fakeTern{}
			l := newLauncher(t, tern, root)
			_, err := l.Launch(context.Background(), jsonOf(c.req))
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("err %v want %q", err, c.want)
			}
			if len(tern.calls) != 0 {
				t.Fatal("tern called")
			}
		})
	}
}

func run(t *testing.T, l *Launcher, cmd string, in any, out any) error {
	t.Helper()
	var buf bytes.Buffer
	if err := l.Run(context.Background(), cmd, jsonOf(in), &buf); err != nil {
		return err
	}
	if out != nil {
		if err := json.Unmarshal(buf.Bytes(), out); err != nil {
			t.Fatalf("%s output %q: %v", cmd, buf.String(), err)
		}
	}
	return nil
}

func TestRelayPostPollAck(t *testing.T) {
	l, _ := assistLauncher(t)
	launchAssist(t, l, 7)
	r := newRelay(l, "")
	id1, err := r.Post(7, " hello ")
	if err != nil {
		t.Fatal(err)
	}
	id2, _ := r.Post(7, "second")
	if !relayIDPattern.MatchString(id1) || id1 >= id2 {
		t.Fatalf("ids %q %q", id1, id2)
	}
	var res RelayPollResult
	if err := run(t, l, "relay-poll", RelayPollRequest{}, &res); err != nil {
		t.Fatal(err)
	}
	if len(res.Messages) != 2 || res.Messages[0].Text != "hello" || res.Messages[0].Kind != "post" ||
		res.Messages[0].LaunchID != 7 || res.Messages[0].ID != id1 || res.Messages[1].ID != id2 {
		t.Fatalf("poll %+v", res)
	}
	// unacked messages come back
	if err := run(t, l, "relay-poll", RelayPollRequest{Ack: []RelayAck{}}, &res); err != nil || len(res.Messages) != 2 {
		t.Fatalf("repeat poll %+v %v", res, err)
	}
	if err := run(t, l, "relay-poll", RelayPollRequest{Ack: []RelayAck{{7, id1}, {7, id1}, {7, id2}}}, &res); err != nil {
		t.Fatal(err)
	}
	if len(res.Messages) != 0 {
		t.Fatalf("after ack %+v", res)
	}
	if err := run(t, l, "relay-poll", RelayPollRequest{Ack: []RelayAck{{7, "../x"}}}, nil); err == nil {
		t.Fatal("bad ack id accepted")
	}
}

func TestRelayPollBadFileAndLimits(t *testing.T) {
	l, _ := assistLauncher(t)
	launchAssist(t, l, 7)
	r := newRelay(l, "")
	for i := 0; i < 25; i++ {
		if _, err := r.Post(7, "m"); err != nil {
			t.Fatal(err)
		}
	}
	bad := filepath.Join(l.StateDir, "relay", "7", "outbox", "0000000000000000001-00000001.json")
	if err := os.WriteFile(bad, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	var res RelayPollResult
	if err := run(t, l, "relay-poll", RelayPollRequest{}, &res); err != nil {
		t.Fatal(err)
	}
	if len(res.Messages) != 20 {
		t.Fatalf("got %d messages", len(res.Messages))
	}
	if _, err := os.Stat(bad + ".bad"); err != nil {
		t.Fatalf("bad file not renamed: %v", err)
	}
}

func TestRelayAsk(t *testing.T) {
	l, _ := assistLauncher(t)
	launchAssist(t, l, 7)
	old := askPollInterval
	askPollInterval = 20 * time.Millisecond
	defer func() { askPollInterval = old }()
	r := newRelay(l, "")

	var got atomic.Value
	done := make(chan error, 1)
	go func() {
		a, err := r.Ask(context.Background(), 7, "ZIP?", 5*time.Second)
		got.Store(a)
		done <- err
	}()
	var ask RelayMessage
	for i := 0; ask.ID == ""; i++ {
		var res RelayPollResult
		if err := run(t, l, "relay-poll", RelayPollRequest{}, &res); err != nil {
			t.Fatal(err)
		}
		if len(res.Messages) > 0 {
			ask = res.Messages[0]
		} else if i > 200 {
			t.Fatal("no ask")
		} else {
			time.Sleep(10 * time.Millisecond)
		}
	}
	if ask.Kind != "ask" || ask.Text != "ZIP?" {
		t.Fatalf("ask %+v", ask)
	}
	var ans RelayAnswerResult
	// the waiting marker is written right after the outbox file; wait for it
	for i := 0; i < 200; i++ {
		if _, err := os.Stat(filepath.Join(l.StateDir, "relay", "7", "waiting", ask.ID)); err == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := run(t, l, "relay-answer", RelayAnswerRequest{LaunchID: 7, AskID: ask.ID, Text: "78701"}, &ans); err != nil || !ans.Waiting {
		t.Fatalf("answer %+v %v", ans, err)
	}
	if err := <-done; err != nil || got.Load() != "78701" {
		t.Fatalf("ask returned %v %v", got.Load(), err)
	}
	if _, err := os.Stat(filepath.Join(l.StateDir, "relay", "7", "waiting", ask.ID)); err == nil {
		t.Fatal("waiting marker left")
	}
	err := run(t, l, "relay-answer", RelayAnswerRequest{LaunchID: 7, AskID: ask.ID, Text: "again"}, nil)
	if err == nil || !strings.Contains(err.Error(), "already has an answer") {
		t.Fatalf("second answer: %v", err)
	}
	for name, req := range map[string]RelayAnswerRequest{
		"unknown launch": {LaunchID: 9, AskID: ask.ID, Text: "x"},
		"bad id":         {LaunchID: 7, AskID: "x", Text: "x"},
		"empty":          {LaunchID: 7, AskID: "0000000000000000002-00000002", Text: " "},
	} {
		if err := run(t, l, "relay-answer", req, nil); err == nil {
			t.Fatalf("%s accepted", name)
		}
	}
	// an answer with no waiting ask reports waiting=false
	if err := run(t, l, "relay-answer", RelayAnswerRequest{LaunchID: 7, AskID: "0000000000000000002-00000002", Text: "late"}, &ans); err != nil || ans.Waiting {
		t.Fatalf("late answer %+v %v", ans, err)
	}
}

func TestRelayAskTimeout(t *testing.T) {
	l, _ := assistLauncher(t)
	launchAssist(t, l, 7)
	old := askPollInterval
	askPollInterval = 10 * time.Millisecond
	defer func() { askPollInterval = old }()
	_, err := newRelay(l, "").Ask(context.Background(), 7, "q", 50*time.Millisecond)
	if err == nil || !strings.Contains(err.Error(), "no answer within 50ms; the question stays open in Discord") {
		t.Fatalf("err %v", err)
	}
}

func TestRelayClosed(t *testing.T) {
	l, _ := assistLauncher(t)
	launchAssist(t, l, 7)
	r := newRelay(l, "")
	if err := l.Run(context.Background(), "relay-close", jsonOf(RelayCloseRequest{LaunchID: 7}), &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Post(7, "x"); err == nil || err.Error() != "relay for launch 7 is closed" {
		t.Fatalf("post: %v", err)
	}
	if err := l.Run(context.Background(), "relay-close", jsonOf(RelayCloseRequest{LaunchID: 99}), &bytes.Buffer{}); err != nil {
		t.Fatalf("close of missing relay: %v", err)
	}
	if _, err := r.Post(99, "x"); err == nil || err.Error() != "unknown launch 99" {
		t.Fatalf("unknown: %v", err)
	}
}

func TestRelayText(t *testing.T) {
	l, _ := assistLauncher(t)
	launchAssist(t, l, 7)
	r := newRelay(l, "")
	if _, err := r.Post(7, "  "); err == nil || err.Error() != "text is empty" {
		t.Fatalf("empty: %v", err)
	}
	if _, err := r.Post(7, strings.Repeat("é", MaxRelayText+1)); err == nil || !strings.Contains(err.Error(), "longer than 1800 characters; shorten it") {
		t.Fatalf("long: %v", err)
	}
	if _, err := r.Post(7, strings.Repeat("é", MaxRelayText)); err != nil {
		t.Fatal(err)
	}
	if err := r.Done(7, ""); err != nil {
		t.Fatalf("done with empty text: %v", err)
	}
	if _, err := r.Post(7, "x"); err == nil {
		t.Fatal("post after done")
	}
}

func TestRelayResult(t *testing.T) {
	l, _ := assistLauncher(t)
	launchAssist(t, l, 7)
	root := realTemp(t)
	vault := filepath.Join(root, "vault")
	mkdirs(t, vault, "10-Resources/Health")
	if err := os.WriteFile(filepath.Join(vault, "10-Resources/Health/Old.md"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	r := newRelay(l, vault)
	check := func(raw, want string) {
		t.Helper()
		err := r.Result(7, []byte(raw))
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("%s: err %v want %q", raw, err, want)
		}
	}
	check(`{"summary":""}`, "result rejected: summary is empty")
	check(`{"summary":"x","bogus":1}`, "result rejected")
	check(`{"summary":"x","note":{"path":"10-Resources/Health/Old.md","mode":"create","title":"Old","body":"b","link_from":null}}`,
		"note 10-Resources/Health/Old.md already exists; use mode append or another path")
	check(`{"summary":"x","note":{"path":"10-Resources/Health/New.md","mode":"append","title":"N","body":"b","link_from":null}}`,
		"note 10-Resources/Health/New.md does not exist; use mode create")
	if _, err := r.Post(7, "still open"); err != nil {
		t.Fatalf("rejected results must not close the relay: %v", err)
	}
	if err := r.Result(7, []byte(`{"summary":"ok","profile_facts":["ZIP: 78701"]}`)); err != nil {
		t.Fatal(err)
	}
	var res RelayPollResult
	if err := run(t, l, "relay-poll", RelayPollRequest{}, &res); err != nil {
		t.Fatal(err)
	}
	last := res.Messages[len(res.Messages)-1]
	if last.Kind != "result" || last.Text != "ok" || !strings.Contains(string(last.Result), "78701") {
		t.Fatalf("result message %+v", last)
	}
	if _, err := r.Post(7, "x"); err == nil {
		t.Fatal("relay open after result")
	}

	// plan launches take no result
	tern := &fakeTern{sessions: lsOne, newOut: `{"tab":9,"block":10}`}
	pl := newLauncher(t, tern, root)
	mkdirs(t, root, "proj")
	if _, err := pl.Launch(context.Background(), jsonOf(Request{Kind: KindPlan, LaunchID: 3, Dir: filepath.Join(root, "proj"), Prompt: "p"})); err != nil {
		t.Fatal(err)
	}
	if err := newRelay(pl, vault).Result(3, []byte(`{"summary":"x"}`)); err == nil || err.Error() != "relay result is only for assist sessions" {
		t.Fatalf("plan result: %v", err)
	}
	// missing vault
	launchAssist(t, l, 8)
	if err := newRelay(l, filepath.Join(root, "nope")).Result(8, []byte(`{"summary":"x"}`)); err == nil || !strings.Contains(err.Error(), "vault not found at") {
		t.Fatalf("vault: %v", err)
	}
}

func TestUnknownCommand(t *testing.T) {
	l, _ := assistLauncher(t)
	if err := l.Run(context.Background(), "relay-nope", strings.NewReader(""), &bytes.Buffer{}); err != ErrUnknownCommand {
		t.Fatalf("err %v", err)
	}
}
