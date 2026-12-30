package bot

import (
	"context"
	"encoding/json"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/mononendev/gtd-review/internal/apply"
	"github.com/mononendev/gtd-review/internal/proposer"
	"github.com/mononendev/gtd-review/internal/store"
	"github.com/mononendev/gtd-review/internal/todoist"
)

func TestSetupReadsGuildAndRegistersCommands(t *testing.T) {
	e := newEnv(t)
	if e.dc.appID != "app-1/"+testGuild {
		t.Fatalf("commands registered for %q", e.dc.appID)
	}
	var names []string
	for _, c := range e.dc.cmds {
		names = append(names, c.Name)
	}
	if !slices.Equal(names, []string{"review", "weekly-review", "brain-dump", "review-status", "note", "plan", "assist"}) {
		t.Fatalf("commands = %v", names)
	}
}

func TestOtherUsersAreIgnored(t *testing.T) {
	e := newEnv(t)
	e.addItem("t1", "buy milk", taskProp("Buy milk"), "")
	r := e.start()
	ps := e.proposals(r.ID)
	sent := len(e.dc.sentOrder)

	e.click("intruder", customID(verbApply, ps[0].ID))
	e.command("intruder", cmdReview)
	e.say("intruder", r.DiscordThreadID, "hello", "")
	e.bot.Wait()

	if len(e.dc.acks) != 0 || len(e.ap.requests()) != 0 || len(e.dc.sentOrder) != sent {
		t.Fatalf("intruder was served: acks=%d reqs=%d sent=%d", len(e.dc.acks), len(e.ap.requests()), len(e.dc.sentOrder)-sent)
	}
}

func TestAckBeforeWork(t *testing.T) {
	e := newEnv(t)
	e.addItem("t1", "buy milk", taskProp("Buy milk"), "")
	r := e.start()
	p := e.proposals(r.ID)[0]
	e.ap.gate = make(chan struct{})
	e.ap.started = make(chan struct{})

	e.click(testUser, customID(verbApply, p.ID))
	// The handler returned: the ack is out while the apply is still blocked.
	if len(e.dc.acks) != 1 || e.dc.acks[0].Type != 6 {
		t.Fatalf("acks = %+v", e.dc.acks)
	}
	<-e.ap.started
	if got := e.dc.msg(p.DiscordMessageID).Content; strings.Contains(got, "applied") {
		t.Fatalf("message edited before the apply finished: %s", got)
	}
	close(e.ap.gate)
	e.bot.Wait()
	contains(t, e.dc.msg(p.DiscordMessageID).Content, "move ✅, update ✅", "✅ applied")
}

func TestStartReviewLayout(t *testing.T) {
	e := newEnv(t)
	e.todo.overdue = 1
	e.addItem("t1", "call dentist", taskProp("Call dentist"), "")
	e.addItem("t2", "what is this", func() proposer.Proposal {
		p := prop(proposer.ActionUnsure)
		p.Question = new("Which dentist?")
		return p
	}(), "")
	e.addItem("t3", "big thing", func() proposer.Proposal {
		p := prop(proposer.ActionProject)
		p.FirstActions = []string{"draft outline", "ask Sam"}
		return p
	}(), "")
	e.addItem("t4", "old junk", prop(proposer.ActionTrash), "")
	e.addItem("t5", "water plants", prop(proposer.ActionDoNow), "")
	e.addItem("t6", "another", taskProp("Another"), "project Software already has next: X")
	e.addItem("t7", "idea", func() proposer.Proposal {
		p := prop(proposer.ActionNote)
		p.Note = &proposer.NoteProposal{Path: "10-Resources/Dev/x.md", Mode: "create", Title: "X", Body: "b"}
		return p
	}(), "")
	r := e.start()

	if len(e.dc.threads) != 1 || e.dc.threads[0].Name != "📥 Review — Mon 30 Nov · Inbox 7 · Overdue 1" {
		t.Fatalf("thread = %+v", e.dc.threads)
	}
	if r.DiscordThreadID == "" || r.HeaderMessageID == "" {
		t.Fatalf("review = %+v", r)
	}
	// header first, then the items in Inbox order
	if e.dc.sentOrder[0] != r.HeaderMessageID || len(e.dc.sentOrder) != 8 {
		t.Fatalf("sent order = %v", e.dc.sentOrder)
	}
	ps := e.proposals(r.ID)
	if len(ps) != 7 {
		t.Fatalf("proposals = %d", len(ps))
	}
	for i, p := range ps {
		if p.DiscordMessageID != e.dc.sentOrder[i+1] || p.Fingerprint == "" || p.TaskAddedAt == nil || p.Kind != "inbox" {
			t.Fatalf("proposal %d = %+v", i, p)
		}
	}
	want := [][]string{
		{"✅ Apply", "✔ Complete", "✏️ Discuss", "💤 Someday", "🗑 Trash"},
		{"✔ Complete", "✏️ Discuss", "💤 Someday", "🗑 Trash"},
		{"✅ Apply", "✔ Complete", "✏️ Discuss", "💤 Someday", "🗑 Trash"},
		{"✅ Apply", "✔ Complete", "✏️ Discuss", "💤 Someday", "🗑 Trash"},
		{"✅ Done it", "✏️ Discuss", "💤 Someday", "🗑 Trash"},
		{"✔ Complete", "✏️ Discuss", "💤 Someday", "🗑 Trash"},
		{"✅ Apply", "✔ Complete", "✏️ Discuss", "💤 Someday", "🗑 Trash"},
	}
	for i, p := range ps {
		if got := labels(e.dc.msg(p.DiscordMessageID).Comps); !slices.Equal(got, want[i]) {
			t.Errorf("item %d buttons = %v, want %v", i, got, want[i])
		}
	}
	if got := customIDs(e.dc.msg(ps[0].DiscordMessageID).Comps); got[0] != customID("apply", ps[0].ID) {
		t.Errorf("custom ids = %v", got)
	}
	contains(t, e.dc.msg(ps[0].DiscordMessageID).Content, "**call dentist**  ·  added 2026-11-20",
		`→ Task · "Call dentist" · Software · @home · p3`, "_because_")
	contains(t, e.dc.msg(ps[1].DiscordMessageID).Content, "❓ Which dentist?")
	contains(t, e.dc.msg(ps[2].DiscordMessageID).Content, "1. draft outline", "2. ask Sam")
	contains(t, e.dc.msg(ps[5].DiscordMessageID).Content, "❓ project Software already has next: X")
	contains(t, e.dc.msg(ps[6].DiscordMessageID).Content, "→ Note · create 10-Resources/Dev/x.md")

	// header: counts, apply-all over task|note|someday without problem (items 1 and 7), Next phase, Done
	h := e.dc.msg(r.HeaderMessageID)
	if got := labels(h.Comps); !slices.Equal(got, []string{"✅ Apply all confident (2)", "Next phase", "Done"}) {
		t.Fatalf("header buttons = %v", got)
	}
	if got := customIDs(h.Comps); got[0] != customID("applyall", r.ID) || got[1] != customID("nextphase", r.ID) || got[2] != customID("done", r.ID) {
		t.Fatalf("header ids = %v", got)
	}
	contains(t, h.Content, "7 items")
}

func TestProposerFailureBecomesQuestionItem(t *testing.T) {
	e := newEnv(t)
	e.addItem("t1", "x", taskProp("X"), "")
	e.rv.proposeErr["t1"] = context.DeadlineExceeded
	r := e.start()
	p := e.proposals(r.ID)[0]
	contains(t, e.dc.msg(p.DiscordMessageID).Content, "❓ proposer error")
	if got := labels(e.dc.msg(p.DiscordMessageID).Comps); len(got) != 4 {
		t.Fatalf("buttons = %v", got)
	}
}

func TestApplyResultRendering(t *testing.T) {
	cases := []struct {
		name    string
		kind    apply.Kind
		res     apply.Result
		want    []string
		buttons []string // nil: no buttons
		status  string
		retryID string
	}{
		{name: "applied", kind: apply.KindApply, status: store.StatusApplied,
			res:  apply.Result{Status: apply.StatusApplied, Outcome: "filed", Steps: []apply.StepResult{{Step: "move", Status: "ok"}, {Step: "update", Status: "ok"}}},
			want: []string{"move ✅, update ✅", "✅ applied"}},
		{name: "applied via someday button", kind: apply.KindSomeday, status: store.StatusApplied,
			res:  apply.Result{Status: apply.StatusApplied, Outcome: "someday", Steps: []apply.StepResult{{Step: "move", Status: "ok"}}},
			want: []string{"✅ applied · 💤 Someday"}},
		{name: "dry run", kind: apply.KindApply, status: store.StatusApplied,
			res:  apply.Result{Status: apply.StatusApplied, DryRun: true, Outcome: "filed", Steps: []apply.StepResult{{Step: "move", Status: "dry_run"}, {Step: "update", Status: "dry_run"}}},
			want: []string{"🧪 dry-run: would move, update"}},
		{name: "failed", kind: apply.KindApply, status: store.StatusFailed, retryID: "retry:%d",
			res:     apply.Result{Status: apply.StatusFailed, Steps: []apply.StepResult{{Step: "move", Status: "ok"}, {Step: "update", Status: "failed", Error: "HTTP 503"}}},
			want:    []string{"move ✅, update ❌ (HTTP 503)", "tap Retry"},
			buttons: []string{"🔁 Retry", "✔ Complete", "✏️ Discuss", "💤 Someday", "🗑 Trash"}},
		{name: "failed someday keeps its kind", kind: apply.KindSomeday, status: store.StatusFailed, retryID: "retry:%d:someday",
			res:     apply.Result{Status: apply.StatusFailed, Steps: []apply.StepResult{{Step: "move", Status: "failed", Error: "boom"}}},
			want:    []string{"move ❌ (boom)"},
			buttons: []string{"🔁 Retry", "✔ Complete", "✏️ Discuss", "💤 Someday", "🗑 Trash"}},
		{name: "completed", kind: apply.KindComplete, status: store.StatusApplied,
			res:  apply.Result{Status: apply.StatusApplied, Outcome: "done_now", Steps: []apply.StepResult{{Step: "close", Status: "ok"}}},
			want: []string{"close ✅", "✅ applied · ✔ Complete"}},
		{name: "failed complete keeps its kind", kind: apply.KindComplete, status: store.StatusFailed, retryID: "retry:%d:complete",
			res:     apply.Result{Status: apply.StatusFailed, Steps: []apply.StepResult{{Step: "close", Status: "failed", Error: "boom"}}},
			want:    []string{"close ❌ (boom)"},
			buttons: []string{"🔁 Retry", "✔ Complete", "✏️ Discuss", "💤 Someday", "🗑 Trash"}},
		{name: "gone", kind: apply.KindApply, status: store.StatusGone,
			res: apply.Result{Status: apply.StatusGone}, want: []string{"🫥 gone"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := newEnv(t)
			e.addItem("t1", "buy milk", taskProp("Buy milk"), "")
			r := e.start()
			p := e.proposals(r.ID)[0]
			e.ap.results[p.ID] = c.res
			verb := map[apply.Kind]string{apply.KindApply: verbApply, apply.KindSomeday: verbSomeday, apply.KindTrash: verbTrash, apply.KindComplete: verbComplete}[c.kind]
			e.click(testUser, customID(verb, p.ID))
			e.bot.Wait()

			m := e.dc.msg(p.DiscordMessageID)
			contains(t, m.Content, append([]string{"**buy milk**"}, c.want...)...)
			if c.res.DryRun && strings.Contains(m.Content, "move 🧪") {
				t.Errorf("dry run repeats the steps as a status line: %q", m.Content)
			}
			if c.buttons == nil && len(m.Comps) != 0 {
				t.Errorf("buttons left: %v", labels(m.Comps))
			}
			if c.buttons != nil {
				if got := labels(m.Comps); !slices.Equal(got, c.buttons) {
					t.Errorf("buttons = %v", got)
				}
				if c.retryID != "" {
					if got := customIDs(m.Comps)[0]; got != strings.Replace(c.retryID, "%d", itoa(p.ID), 1) {
						t.Errorf("retry id = %s", got)
					}
				}
			}
			got, _ := e.st.GetProposal(context.Background(), p.ID)
			if got.Status != c.status {
				t.Errorf("status = %s, want %s", got.Status, c.status)
			}
			if reqs := e.ap.requests(); len(reqs) != 1 || reqs[0].Kind != c.kind {
				t.Errorf("requests = %+v", reqs)
			}
		})
	}
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }

func TestRetryReplaysKind(t *testing.T) {
	e := newEnv(t)
	e.addItem("t1", "buy milk", taskProp("Buy milk"), "")
	r := e.start()
	p := e.proposals(r.ID)[0]
	e.ap.results[p.ID] = apply.Result{Status: apply.StatusFailed, Steps: []apply.StepResult{{Step: "move", Status: "failed", Error: "x"}}}
	e.click(testUser, customID(verbSomeday, p.ID))
	e.bot.Wait()
	delete(e.ap.results, p.ID)
	e.click(testUser, customIDs(e.dc.msg(p.DiscordMessageID).Comps)[0])
	e.bot.Wait()

	reqs := e.ap.requests()
	if len(reqs) != 2 || reqs[1].Kind != apply.KindSomeday {
		t.Fatalf("requests = %+v", reqs)
	}
	contains(t, e.dc.msg(p.DiscordMessageID).Content, "✅ applied")
}

func TestRefusedShowsProblemWithoutApply(t *testing.T) {
	e := newEnv(t)
	e.addItem("t1", "buy milk", taskProp("Buy milk"), "")
	r := e.start()
	p := e.proposals(r.ID)[0]
	e.ap.results[p.ID] = apply.Result{Status: apply.StatusRefused, Problem: "project Software already has next: X"}
	e.click(testUser, customID(verbApply, p.ID))
	e.bot.Wait()

	m := e.dc.msg(p.DiscordMessageID)
	contains(t, m.Content, "❓ project Software already has next: X")
	if got := labels(m.Comps); !slices.Equal(got, []string{"✔ Complete", "✏️ Discuss", "💤 Someday", "🗑 Trash"}) {
		t.Fatalf("buttons = %v", got)
	}
}

func TestDuplicateIsNoOp(t *testing.T) {
	e := newEnv(t)
	e.addItem("t1", "buy milk", taskProp("Buy milk"), "")
	r := e.start()
	p := e.proposals(r.ID)[0]
	e.click(testUser, customID(verbApply, p.ID))
	e.bot.Wait()
	before := e.dc.msg(p.DiscordMessageID)
	edits := e.dc.countEvents("edit")
	e.click(testUser, customID(verbApply, p.ID)) // double tap on a stale button
	e.bot.Wait()
	after := e.dc.msg(p.DiscordMessageID)
	if after.Content != before.Content || e.dc.countEvents("edit") != edits {
		t.Fatalf("duplicate changed the message:\n%s", after.Content)
	}
}

func TestStaleReproposes(t *testing.T) {
	e := newEnv(t)
	e.addItem("t1", "buy milk", taskProp("Buy milk"), "")
	r := e.start()
	old := e.proposals(r.ID)[0]
	fresh := todoist.Task{ID: "t1", Content: "buy oat milk", ProjectID: "inbox"}
	e.todo.tasks["t1"] = fresh
	e.rv.props = map[string]proposer.Proposal{}
	e.rv.reproposal = taskProp("Buy oat milk")
	e.ap.results[old.ID] = apply.Result{Status: apply.StatusStale, Task: &fresh}

	e.click(testUser, customID(verbApply, old.ID))
	e.bot.Wait()

	ps := e.proposals(r.ID)
	if len(ps) != 2 || ps[0].Status != store.StatusStale || ps[1].Status != store.StatusProposed {
		t.Fatalf("proposals = %+v", ps)
	}
	np := ps[1]
	if np.Fingerprint != todoist.Fingerprint(fresh) || np.DiscordMessageID != old.DiscordMessageID {
		t.Fatalf("new row = %+v", np)
	}
	m := e.dc.msg(old.DiscordMessageID)
	contains(t, m.Content, "changed in Todoist, re-proposed", `"Buy oat milk"`, "**buy oat milk**", "captured as “buy milk”")
	if np.TaskContent != "buy oat milk" {
		t.Fatalf("task content = %q", np.TaskContent)
	}
	if got := customIDs(m.Comps)[0]; got != customID(verbApply, np.ID) {
		t.Fatalf("buttons still use the old id: %v", customIDs(m.Comps))
	}
	if e.rv.proposed[len(e.rv.proposed)-1] != "t1" {
		t.Fatal("proposer not asked again")
	}
}

func TestDiscussThenNextMessageRevises(t *testing.T) {
	e := newEnv(t)
	e.addItem("t1", "buy milk", taskProp("Buy milk"), "")
	r := e.start()
	p := e.proposals(r.ID)[0]
	e.rv.revision = taskProp("Buy oat milk")

	e.click(testUser, customID(verbDiscuss, p.ID))
	e.bot.Wait()
	if e.dc.lastFollowup() != "Send your correction as your next message in this thread." {
		t.Fatalf("followup = %q", e.dc.lastFollowup())
	}
	if got, _ := e.st.GetReview(context.Background(), r.ID); got.DiscussProposalID == nil || *got.DiscussProposalID != p.ID {
		t.Fatalf("discuss pointer = %v", got.DiscussProposalID)
	}

	e.say(testUser, r.DiscordThreadID, "make it oat milk", "")
	e.bot.Wait()

	if len(e.rv.reviseCalls) != 1 {
		t.Fatalf("revise calls = %d", len(e.rv.reviseCalls))
	}
	call := e.rv.reviseCalls[0]
	if call.Message != "make it oat milk" || len(call.History) != 1 || call.History[0].Role != "assistant" ||
		!strings.Contains(call.History[0].Content, `"Buy milk"`) {
		t.Fatalf("revise call = %+v", call)
	}
	contains(t, e.dc.msg(p.DiscordMessageID).Content, `"Buy oat milk"`)
	got, _ := e.st.GetProposal(context.Background(), p.ID)
	if !strings.Contains(string(got.Proposal), "Buy oat milk") {
		t.Fatalf("stored proposal = %s", got.Proposal)
	}
	turns, _ := e.st.Turns(context.Background(), p.ID)
	var roles []string
	for _, tr := range turns {
		roles = append(roles, tr.Role)
	}
	if !slices.Equal(roles, []string{"assistant", "user", "assistant"}) || turns[1].Content != "make it oat milk" {
		t.Fatalf("turns = %+v", turns)
	}
	if rv, _ := e.st.GetReview(context.Background(), r.ID); rv.DiscussProposalID != nil {
		t.Fatal("discuss pointer not cleared")
	}

	// the pointer is spent: a plain message is a capture, not a revision
	e.say(testUser, r.DiscordThreadID, "and another thing", "")
	e.bot.Wait()
	if len(e.rv.reviseCalls) != 1 {
		t.Fatal("second plain message was revised")
	}
}

func TestReplyRoutesToItsItemAndBeatsDiscuss(t *testing.T) {
	e := newEnv(t)
	e.addItem("t1", "buy milk", taskProp("Buy milk"), "")
	e.addItem("t2", "call bob", taskProp("Call Bob"), "")
	r := e.start()
	ps := e.proposals(r.ID)
	e.rv.revision = taskProp("Call Robert")

	e.click(testUser, customID(verbDiscuss, ps[0].ID))
	e.bot.Wait()
	e.say(testUser, r.DiscordThreadID, "Robert, not Bob", ps[1].DiscordMessageID)
	e.bot.Wait()

	if len(e.rv.reviseCalls) != 1 || e.rv.reviseCalls[0].Task != "t2" {
		t.Fatalf("revise calls = %+v", e.rv.reviseCalls)
	}
	contains(t, e.dc.msg(ps[1].DiscordMessageID).Content, `"Call Robert"`)
	if rv, _ := e.st.GetReview(context.Background(), r.ID); rv.DiscussProposalID == nil {
		t.Fatal("a reply must not spend the Discuss pointer")
	}
}

func TestSecondRevisionKeepsConversation(t *testing.T) {
	e := newEnv(t)
	e.addItem("t1", "buy milk", taskProp("Buy milk"), "")
	r := e.start()
	p := e.proposals(r.ID)[0]
	e.rv.revision = taskProp("Buy oat milk")
	e.say(testUser, r.DiscordThreadID, "oat", p.DiscordMessageID)
	e.bot.Wait()
	e.rv.revision = taskProp("Buy oat milk 1L")
	e.say(testUser, r.DiscordThreadID, "one litre", p.DiscordMessageID)
	e.bot.Wait()

	h := e.rv.reviseCalls[1].History
	if len(h) != 3 || h[0].Role != "assistant" || h[1].Role != "user" || h[1].Content != "oat" || h[2].Role != "assistant" ||
		!strings.Contains(h[2].Content, "Buy oat milk") {
		t.Fatalf("history = %+v", h)
	}
}

func TestApplyAllConfidentContinuesAfterFailure(t *testing.T) {
	e := newEnv(t)
	e.addItem("t1", "a", taskProp("A"), "")                // eligible, fails
	e.addItem("t2", "b", prop(proposer.ActionSomeday), "") // eligible
	e.addItem("t3", "c", prop(proposer.ActionTrash), "")   // trash: single tap only
	e.addItem("t4", "d", taskProp("D"), "rule problem")    // problem
	e.addItem("t5", "e", prop(proposer.ActionDoNow), "")   // do_now: single tap only
	e.addItem("t6", "f", prop(proposer.ActionUnsure), "")  // unsure
	e.addItem("t7", "g", taskProp("G"), "")                // eligible
	// project: single tap only
	e.addItem("t8", "h", func() proposer.Proposal {
		p := prop(proposer.ActionProject)
		p.Project = new("Software")
		p.FirstActions = []string{"buy shelves", "install shelves"}
		return p
	}(), "")
	r := e.start()
	ps := e.proposals(r.ID)
	e.ap.results[ps[0].ID] = apply.Result{Status: apply.StatusFailed, Steps: []apply.StepResult{{Step: "move", Status: "failed", Error: "HTTP 503"}}}

	e.click(testUser, customID(verbApplyAll, r.ID))
	e.bot.Wait()

	var applied []int64
	for _, q := range e.ap.requests() {
		applied = append(applied, q.ProposalID)
		if q.Kind != apply.KindApply {
			t.Errorf("kind = %s", q.Kind)
		}
	}
	if !slices.Equal(applied, []int64{ps[0].ID, ps[1].ID, ps[6].ID}) {
		t.Fatalf("applied %v, want %v", applied, []int64{ps[0].ID, ps[1].ID, ps[6].ID})
	}
	contains(t, e.dc.msg(ps[0].DiscordMessageID).Content, "move ❌ (HTTP 503)")
	contains(t, e.dc.msg(ps[6].DiscordMessageID).Content, "✅ applied")
	contains(t, e.dc.lastFollowup(), "2 applied", "1 failed")
	// header count is live: nothing proposed is eligible any more
	if got := labels(e.dc.msg(r.HeaderMessageID).Comps); !slices.Equal(got, []string{"Next phase", "Done"}) {
		t.Fatalf("header buttons = %v", got)
	}
	contains(t, e.dc.msg(r.HeaderMessageID).Content, "2 applied")
}

func TestDoneClosesAndStripsButtons(t *testing.T) {
	e := newEnv(t)
	e.addItem("t1", "a", taskProp("A"), "")
	e.addItem("t2", "b", prop(proposer.ActionUnsure), "")
	r := e.start()
	ps := e.proposals(r.ID)
	e.click(testUser, customID(verbApply, ps[0].ID))
	e.bot.Wait()

	e.click(testUser, customID(verbDone, r.ID))
	e.bot.Wait()

	got, _ := e.st.GetReview(context.Background(), r.ID)
	if got.EndedAt == nil || got.EndReason != store.EndDone {
		t.Fatalf("review = %+v", got)
	}
	m := e.dc.msg(ps[1].DiscordMessageID)
	contains(t, m.Content, "left in Inbox")
	if len(m.Comps) != 0 || len(e.dc.msg(r.HeaderMessageID).Comps) != 0 {
		t.Fatal("buttons remain")
	}
	contains(t, e.dc.msg(r.HeaderMessageID).Content, "1 applied", "1 left in Inbox")
	contains(t, e.dc.msg(ps[0].DiscordMessageID).Content, "✅ applied") // applied item untouched

	e.click(testUser, customID(verbDone, r.ID))
	e.bot.Wait()
	contains(t, e.dc.lastFollowup(), "already closed")
}

func TestSecondReviewRepliesWithLink(t *testing.T) {
	e := newEnv(t)
	e.addItem("t1", "a", taskProp("A"), "")
	e.command(testUser, cmdReview)
	e.bot.Wait()
	open, ok, _ := e.st.OpenReview(context.Background())
	if !ok {
		t.Fatal("no review opened")
	}
	link := "https://discord.com/channels/" + testGuild + "/" + open.DiscordThreadID
	contains(t, e.dc.followups[0], "Review started: "+link)
	if e.dc.acks[0].Type != 5 {
		t.Fatalf("command ack = %+v", e.dc.acks[0])
	}

	e.command(testUser, cmdReview)
	e.bot.Wait()
	contains(t, e.dc.lastFollowup(), "already open", link)
	if len(e.dc.threads) != 1 {
		t.Fatalf("threads = %d", len(e.dc.threads))
	}

	e.command(testUser, cmdReviewStatus)
	e.bot.Wait()
	contains(t, e.dc.lastFollowup(), link, "1 open")
}

func TestReviewStatusWithoutReview(t *testing.T) {
	e := newEnv(t)
	e.command(testUser, cmdReviewStatus)
	e.bot.Wait()
	if e.dc.lastFollowup() != "No open review. No review yet." {
		t.Fatalf("followup = %q", e.dc.lastFollowup())
	}
}

func TestStartReviewWhileOpenPostsNothing(t *testing.T) {
	e := newEnv(t)
	e.addItem("t1", "a", taskProp("A"), "")
	first := e.start()
	n := len(e.dc.sentOrder)
	got, err := e.bot.StartReview(context.Background(), store.KindDaily)
	if err != store.ErrReviewOpen || got.ID != first.ID || len(e.dc.sentOrder) != n {
		t.Fatalf("got %+v err %v", got, err)
	}
}

func TestParseID(t *testing.T) {
	for in, want := range map[string]struct {
		verb  string
		id    int64
		extra string
	}{"apply:12": {"apply", 12, ""}, "retry:3:someday": {"retry", 3, "someday"}} {
		v, id, x, err := parseID(in)
		if err != nil || v != want.verb || id != want.id || x != want.extra {
			t.Errorf("parseID(%q) = %s %d %s %v", in, v, id, x, err)
		}
	}
	for _, bad := range []string{"apply", "apply:x", ""} {
		if _, _, _, err := parseID(bad); err == nil {
			t.Errorf("parseID(%q) accepted", bad)
		}
	}
}

func TestDailyReviewTitle(t *testing.T) {
	e := newEnv(t)
	e.todo.overdue = 1
	e.addItem("t1", "a", taskProp("A"), "")
	if _, err := e.bot.StartReview(context.Background(), store.KindDaily); err != nil {
		t.Fatal(err)
	}
	if got := e.dc.threads[0].Name; got != "📥 Daily review — Mon 30 Nov · Inbox 1 · Overdue 1" {
		t.Fatalf("thread = %q", got)
	}
}

func TestStoppedRunStaysClosable(t *testing.T) {
	e := newEnv(t)
	e.addItem("t1", "a", taskProp("A"), "")
	e.addItem("t2", "b", taskProp("B"), "")
	ctx, cancel := context.WithCancel(context.Background())
	e.rv.onPropose = cancel
	r, err := e.bot.StartReview(ctx, store.KindManual)
	if err == nil {
		t.Fatal("run did not stop")
	}
	r, _ = e.st.GetReview(context.Background(), r.ID)
	if r.EndedAt != nil {
		t.Fatal("review with a thread was closed")
	}
	if got := labels(e.dc.msg(r.HeaderMessageID).Comps); !slices.Equal(got, []string{"Next phase", "Done"}) {
		t.Fatalf("header buttons = %v", got)
	}
	last := e.dc.msg(e.dc.sentOrder[len(e.dc.sentOrder)-1])
	contains(t, last.Content, "stopped early")
	e.click(testUser, customID(verbDone, r.ID))
	e.bot.Wait()
	if got, _ := e.st.GetReview(context.Background(), r.ID); got.EndedAt == nil {
		t.Fatal("Done did not close the stopped review")
	}
}

func TestApplyClearsPendingDiscuss(t *testing.T) {
	e := newEnv(t)
	e.addItem("t1", "a", taskProp("A"), "")
	r := e.start()
	p := e.proposals(r.ID)[0]
	e.click(testUser, customID(verbDiscuss, p.ID))
	e.bot.Wait()
	e.click(testUser, customID(verbTrash, p.ID))
	e.bot.Wait()
	if got, _ := e.st.GetReview(context.Background(), r.ID); got.DiscussProposalID != nil {
		t.Fatal("discuss pointer survived the item being finished")
	}
	e.say(testUser, r.DiscordThreadID, "hmm", "")
	e.bot.Wait()
	if len(e.rv.reviseCalls) != 0 {
		t.Fatal("a message revised a finished item")
	}
}

func TestStaleAfterRevisionEndsHistoryWithShownProposal(t *testing.T) {
	e := newEnv(t)
	e.addItem("t1", "buy milk", taskProp("Buy milk"), "")
	r := e.start()
	old := e.proposals(r.ID)[0]
	e.rv.revision = taskProp("Buy oat milk")
	e.say(testUser, r.DiscordThreadID, "oat", old.DiscordMessageID)
	e.bot.Wait()

	fresh := todoist.Task{ID: "t1", Content: "buy soy milk", ProjectID: "inbox"}
	e.todo.tasks["t1"] = fresh
	e.rv.props = map[string]proposer.Proposal{}
	e.rv.reproposal = taskProp("Buy soy milk")
	e.ap.results[old.ID] = apply.Result{Status: apply.StatusStale, Task: &fresh}
	e.click(testUser, customID(verbApply, old.ID))
	e.bot.Wait()

	ps := e.proposals(r.ID)
	np := ps[len(ps)-1]
	turns, _ := e.st.Turns(context.Background(), np.ID)
	last := turns[len(turns)-1]
	if last.Role != "assistant" || !strings.Contains(last.Content, "Buy soy milk") {
		t.Fatalf("turns = %+v", turns)
	}
}

func TestLongTextStaysUnderDiscordLimit(t *testing.T) {
	e := newEnv(t)
	long := strings.Repeat("x", 5000)
	p := taskProp(long)
	p.Reason = long
	p.FirstActions = []string{long}
	e.addItem("t1", long, p, long)
	r := e.start()
	it := e.proposals(r.ID)[0]
	e.ap.results[it.ID] = apply.Result{Status: apply.StatusFailed, Steps: []apply.StepResult{{Step: "update", Status: "failed", Error: long}}}
	e.click(testUser, customID(verbApply, it.ID))
	e.bot.Wait()
	m := e.dc.msg(it.DiscordMessageID)
	if n := len([]rune(m.Content)); n > 2000 {
		t.Fatalf("message has %d chars", n)
	}
	contains(t, m.Content, "tap Retry")
	for _, s := range e.dc.sentOrder {
		if n := len([]rune(e.dc.msg(s).Content)); n > 2000 {
			t.Fatalf("sent message has %d chars", n)
		}
	}
}

func TestAddedDateUsesConfiguredZone(t *testing.T) {
	e := newEnv(t)
	e.addItem("t1", "a", taskProp("A"), "")
	// 03:00 UTC on the 21st is still the 20th in New York.
	e.rv.items[0].Task.AddedAt = time.Date(2026, 11, 21, 3, 0, 0, 0, time.UTC)
	r := e.start()
	contains(t, e.dc.msg(e.proposals(r.ID)[0].DiscordMessageID).Content, "added 2026-11-20")
}

func TestTaskWithNoteShowsNoteAndNeedsOwnTap(t *testing.T) {
	e := newEnv(t)
	withNote := taskProp("A")
	withNote.Note = &proposer.NoteProposal{Path: "Swole/bench.md", Mode: proposer.NoteCreate, Title: "Lifts", Body: "5x5"}
	e.addItem("t1", "a", withNote, "")
	e.addItem("t2", "b", taskProp("B"), "")
	r := e.start()
	ps := e.proposals(r.ID)

	contains(t, e.dc.msg(ps[0].DiscordMessageID).Content, "+ note create Swole/bench.md")
	if got := e.dc.msg(ps[1].DiscordMessageID).Content; strings.Contains(got, "+ note") {
		t.Errorf("plain task shows a note: %s", got)
	}
	if !slices.Contains(labels(e.dc.msg(ps[0].DiscordMessageID).Comps), "✅ Apply") {
		t.Errorf("task with note lacks its own Apply: %v", labels(e.dc.msg(ps[0].DiscordMessageID).Comps))
	}

	e.click(testUser, customID(verbApplyAll, r.ID))
	e.bot.Wait()
	var applied []int64
	for _, q := range e.ap.requests() {
		applied = append(applied, q.ProposalID)
	}
	if !slices.Equal(applied, []int64{ps[1].ID}) {
		t.Fatalf("apply all applied %v, want only the plain task %v", applied, ps[1].ID)
	}
}

func TestApplyAllLeavesWeeklyPhaseRowsAlone(t *testing.T) {
	e := newEnv(t)
	e.addItem("t1", "a", taskProp("A"), "")
	r := e.start()
	raw, err := json.Marshal(taskProp("Activate me"))
	if err != nil {
		t.Fatal(err)
	}
	act, err := e.st.InsertProposal(t.Context(), store.Proposal{
		ReviewID: r.ID, Kind: store.ProposalSomedayActivate, TodoistTaskID: "sd1", TodoistProjectID: "sd",
		RawContent: "maybe", Proposal: raw,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !oneTap(act, parseProposal(act)) {
		t.Fatal("fixture row is not a confident one-tap row")
	}
	inbox := e.proposals(r.ID)[0]

	e.click(testUser, customID(verbApplyAll, r.ID))
	e.bot.Wait()
	var applied []int64
	for _, q := range e.ap.requests() {
		applied = append(applied, q.ProposalID)
	}
	if !slices.Equal(applied, []int64{inbox.ID}) {
		t.Fatalf("apply all applied %v, want only the inbox row %v", applied, inbox.ID)
	}
}

func TestItemLineOneShowsCurrentTitleAndCapture(t *testing.T) {
	e := newEnv(t)
	added := time.Date(2026, 11, 20, 9, 0, 0, 0, time.UTC)
	long := strings.Repeat("x", 200)
	cases := []struct {
		name string
		p    store.Proposal
		want string
	}{
		{"same", store.Proposal{Kind: store.ProposalInbox, RawContent: "gtd test", TaskContent: " gtd test "}, "**gtd test**  ·  added 2026-11-20"},
		{"old row", store.Proposal{Kind: store.ProposalInbox, RawContent: "gtd test"}, "**gtd test**  ·  added 2026-11-20"},
		{"changed", store.Proposal{Kind: store.ProposalInbox, RawContent: "gtd test stale", TaskContent: "gtd test stale 3"},
			"**gtd test stale 3**  ·  captured as “gtd test stale”  ·  added 2026-11-20"},
		{"long capture", store.Proposal{Kind: store.ProposalInbox, RawContent: long, TaskContent: "short"},
			"**short**  ·  captured as “" + strings.Repeat("x", 119) + "…”  ·  added 2026-11-20"},
		{"overdue", store.Proposal{Kind: store.ProposalOverdue, RawContent: "old", TaskContent: "new"},
			"**new**  ·  captured as “old”  ·  added 2026-11-20"},
	}
	for _, c := range cases {
		c.p.TaskAddedAt = &added
		if got := strings.SplitN(e.bot.itemText(c.p), "\n", 2)[0]; got != c.want {
			t.Errorf("%s: line 1 = %q, want %q", c.name, got, c.want)
		}
	}
}

func TestAnsweredByLineOnItemAndCapture(t *testing.T) {
	e := newEnv(t)
	const base = `{"action":"unsure","title":null,"project":null,"section":null,"labels":[],"next":false,"priority":null,"due":null,"note":null,"first_actions":[],"question":"which?","reason":"cryptic","related_note":null,"plan_dir":null,"reply":null`
	const line = "answered by Claude: the local model was unavailable"
	for _, kind := range []string{store.ProposalInbox, store.ProposalCapture} {
		p := store.Proposal{Kind: kind, RawContent: "x", Proposal: json.RawMessage(base + `}`)}
		if got := e.bot.itemText(p); strings.Contains(got, line) {
			t.Errorf("%s without answered_by shows the line:\n%s", kind, got)
		}
		p.Proposal = json.RawMessage(base + `,"answered_by":"claude"}`)
		got := e.bot.itemText(p)
		if !strings.Contains(got, line) {
			t.Errorf("%s with answered_by lacks the line:\n%s", kind, got)
		}
		if strings.Index(got, "cryptic") > strings.Index(got, line) {
			t.Errorf("%s: line must follow the reason:\n%s", kind, got)
		}
	}
}
