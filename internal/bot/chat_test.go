package bot

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/mononendev/gtd-review/internal/apply"
	"github.com/mononendev/gtd-review/internal/config"
	"github.com/mononendev/gtd-review/internal/proposer"
	"github.com/mononendev/gtd-review/internal/store"
	"github.com/mononendev/gtd-review/internal/todoist"
)

func chatAction(typ string) proposer.ChatAction {
	return proposer.ChatAction{Type: typ, Labels: []string{}}
}

func setDue(taskID, date string) proposer.ChatAction {
	a := chatAction(proposer.ChatOpSetDue)
	a.TaskID, a.Date = &taskID, &date
	return a
}

// chatOverdue starts a review with the overdue item "renew license" (o-a) and returns it with its row.
func chatOverdue(t *testing.T) (*env, store.Review, store.Proposal) {
	t.Helper()
	e := newEnv(t)
	e.setupPhase2Data()
	r := e.startThenFinishInbox()
	e.todo.tasks["o-a"] = e.todo.overdueTasks[2]
	return e, r, e.phase2Item(r.ID, "o-a")
}

func (e *env) chatPlans(proposalID int64) []store.ChatPlan {
	e.t.Helper()
	plans, err := e.st.ChatPlans(context.Background(), proposalID)
	if err != nil {
		e.t.Fatal(err)
	}
	return plans
}

func (e *env) proposal(id int64) store.Proposal {
	e.t.Helper()
	p, err := e.st.GetProposal(context.Background(), id)
	if err != nil {
		e.t.Fatal(err)
	}
	return p
}

// chatReply replies to msgID with text; it returns the message the bot posted in answer.
func (e *env) chatReply(r store.Review, msgID, text string) shownMsg {
	e.t.Helper()
	before := len(e.dc.sentOrder)
	e.say(testUser, r.DiscordThreadID, text, msgID)
	e.bot.Wait()
	if len(e.dc.sentOrder) != before+1 {
		e.t.Fatalf("messages posted = %d, want 1", len(e.dc.sentOrder)-before)
	}
	return e.dc.msg(e.dc.sentOrder[before])
}

func TestChatReplyProposesActions(t *testing.T) {
	e, r, p := chatOverdue(t)
	e.rv.chatAnswers = []proposer.ChatAnswer{{Reply: "Pushing it a week.", Actions: []proposer.ChatAction{setDue("o-a", "2026-12-21")}}}

	msg := e.chatReply(r, p.DiscordMessageID, "push it a week")
	if msg.Ref == nil || msg.Ref.MessageID != "u-push it a week" {
		t.Fatalf("answer reference = %+v", msg.Ref)
	}
	contains(t, msg.Content, "Pushing it a week.", "**If you approve:**", "1. 📅 Due of “renew license”: 2026-11-10 → Mon 2026-12-21")
	plans := e.chatPlans(p.ID)
	if len(plans) != 1 || plans[0].Status != store.ChatPlanPending {
		t.Fatalf("plans = %+v", plans)
	}
	if got := labels(msg.Comps); !slices.Equal(got, []string{"✅ Do it", "❌ Cancel"}) {
		t.Fatalf("buttons = %v", got)
	}
	want := []string{customID(verbChatRun, plans[0].ID), customID(verbChatCancel, plans[0].ID)}
	if got := customIDs(msg.Comps); !slices.Equal(got, want) {
		t.Fatalf("button ids = %v, want %v", got, want)
	}
	if plans[0].TaskFingerprints["o-a"] != todoist.Fingerprint(e.todo.tasks["o-a"]) {
		t.Fatalf("fingerprints = %v", plans[0].TaskFingerprints)
	}
	if plans[0].DiscordMessageID != e.dc.sentOrder[len(e.dc.sentOrder)-1] {
		t.Fatalf("plan message = %q", plans[0].DiscordMessageID)
	}
	calls := e.rv.chats()
	if len(calls) != 1 || calls[0].Message != "push it a week" || calls[0].Input.Kind != store.ProposalOverdue ||
		len(calls[0].Input.Tasks) != 1 || calls[0].Input.Tasks[0].ID != "o-a" || calls[0].Input.Tasks[0].Due != "2026-11-10" ||
		calls[0].Input.Tasks[0].Project != "Garage" {
		t.Fatalf("chat calls = %+v", calls)
	}
	if !slices.Contains(calls[0].Input.Ops, proposer.ChatOpCloseItem) {
		t.Fatalf("ops = %v", calls[0].Input.Ops)
	}
}

func TestChatApproveRunsThePlan(t *testing.T) {
	e, r, p := chatOverdue(t)
	e.rv.chatAnswers = []proposer.ChatAnswer{{Reply: "ok", Actions: []proposer.ChatAction{setDue("o-a", "2026-12-21")}}}
	msg := e.chatReply(r, p.DiscordMessageID, "push it")
	plan := e.chatPlans(p.ID)[0]

	e.clickIn(r.DiscordThreadID, plan.DiscordMessageID, customID(verbChatRun, plan.ID))
	e.bot.Wait()

	reqs := e.p2reqs()
	if len(reqs) != 1 || reqs[0].Kind != apply.KindActions || reqs[0].ChatPlanID != plan.ID || reqs[0].ProposalID != p.ID {
		t.Fatalf("requests = %+v", reqs)
	}
	if got := e.proposal(p.ID); got.Status != store.StatusApplied || got.Outcome != store.OutcomeActioned {
		t.Fatalf("item = %s/%s", got.Status, got.Outcome)
	}
	if got := e.chatPlans(p.ID)[0].Status; got != store.ChatPlanDone {
		t.Fatalf("plan status = %s", got)
	}
	shown := e.dc.msg(plan.DiscordMessageID)
	if len(shown.Comps) != 0 {
		t.Fatalf("plan message keeps buttons: %v", labels(shown.Comps))
	}
	contains(t, shown.Content, msg.Content, "✅ done")
	// A duplicate tap does nothing.
	e.clickIn(r.DiscordThreadID, plan.DiscordMessageID, customID(verbChatRun, plan.ID))
	e.bot.Wait()
	if len(e.p2reqs()) != 1 {
		t.Fatal("a second tap applied again")
	}
}

func TestChatCancelWritesNothing(t *testing.T) {
	e, r, p := chatOverdue(t)
	e.rv.chatAnswers = []proposer.ChatAnswer{{Reply: "ok", Actions: []proposer.ChatAction{setDue("o-a", "2026-12-21")}}}
	e.chatReply(r, p.DiscordMessageID, "push it")
	plan := e.chatPlans(p.ID)[0]

	e.clickIn(r.DiscordThreadID, plan.DiscordMessageID, customID(verbChatCancel, plan.ID))
	e.bot.Wait()

	if got := e.chatPlans(p.ID)[0].Status; got != store.ChatPlanCancelled {
		t.Fatalf("plan status = %s", got)
	}
	if len(e.p2reqs()) != 0 {
		t.Fatalf("requests = %+v", e.p2reqs())
	}
	shown := e.dc.msg(plan.DiscordMessageID)
	contains(t, shown.Content, "✖ cancelled")
	if len(shown.Comps) != 0 {
		t.Fatal("cancelled plan keeps buttons")
	}
	if got := e.proposal(p.ID).Status; got != store.StatusProposed {
		t.Fatalf("item status = %s", got)
	}
	// ✅ on a cancelled plan is a duplicate tap.
	e.clickIn(r.DiscordThreadID, plan.DiscordMessageID, customID(verbChatRun, plan.ID))
	e.bot.Wait()
	if len(e.p2reqs()) != 0 {
		t.Fatal("a cancelled plan ran")
	}
}

func TestChatSecondReplySupersedesThePendingPlan(t *testing.T) {
	e, r, p := chatOverdue(t)
	e.rv.chatAnswers = []proposer.ChatAnswer{
		{Reply: "first", Actions: []proposer.ChatAction{setDue("o-a", "2026-12-21")}},
		{Reply: "second", Actions: []proposer.ChatAction{setDue("o-a", "2026-12-28")}},
	}
	e.chatReply(r, p.DiscordMessageID, "push it a week")
	first := e.chatPlans(p.ID)[0]
	e.chatReply(r, p.DiscordMessageID, "make that two weeks")

	plans := e.chatPlans(p.ID)
	if len(plans) != 2 || plans[0].Status != store.ChatPlanSuperseded || plans[1].Status != store.ChatPlanPending {
		t.Fatalf("plans = %+v", plans)
	}
	old := e.dc.msg(first.DiscordMessageID)
	contains(t, old.Content, "first", "_superseded by a newer reply_")
	if len(old.Comps) != 0 {
		t.Fatal("superseded plan keeps buttons")
	}
	calls := e.rv.chats()
	if len(calls) != 2 || len(calls[0].History) != 0 || len(calls[1].History) != 1 {
		t.Fatalf("chat calls = %+v", calls)
	}
	h := calls[1].History[0]
	if h.Message != "push it a week" || h.Answer.Reply != "first" || h.Status != store.ChatPlanPending ||
		len(h.Answer.Actions) != 1 || h.Answer.Actions[0].Type != proposer.ChatOpSetDue {
		t.Fatalf("history = %+v", h)
	}
}

func TestChatAnswerOnlyKeepsTheItemOpen(t *testing.T) {
	e, r, p := chatOverdue(t)
	e.rv.chatAnswers = []proposer.ChatAnswer{{Reply: "It was due on the 10th.", Actions: []proposer.ChatAction{}, AnsweredBy: proposer.AnsweredByClaude}}

	msg := e.chatReply(r, p.DiscordMessageID, "when was it due?")
	contains(t, msg.Content, "It was due on the 10th.", "_answered by Claude: the local model was unavailable_")
	if len(msg.Comps) != 0 {
		t.Fatalf("answer-only reply has buttons: %v", labels(msg.Comps))
	}
	if msg.Ref == nil || msg.Ref.MessageID != "u-when was it due?" {
		t.Fatalf("reference = %+v", msg.Ref)
	}
	plans := e.chatPlans(p.ID)
	if len(plans) != 1 || plans[0].Status != store.ChatPlanAnswered {
		t.Fatalf("plans = %+v", plans)
	}
	if got := e.proposal(p.ID).Status; got != store.StatusProposed {
		t.Fatalf("item status = %s", got)
	}
}

func TestChatReplyToThePlanMessageRoutesToTheSameItem(t *testing.T) {
	e, r, p := chatOverdue(t)
	e.rv.chatAnswers = []proposer.ChatAnswer{
		{Reply: "first", Actions: []proposer.ChatAction{setDue("o-a", "2026-12-21")}},
		{Reply: "second", Actions: []proposer.ChatAction{}},
	}
	e.chatReply(r, p.DiscordMessageID, "push it a week")
	plan := e.chatPlans(p.ID)[0]
	e.chatReply(r, plan.DiscordMessageID, "actually, what is it about?")

	plans := e.chatPlans(p.ID)
	if len(plans) != 2 || plans[1].Reply != "second" || plans[0].Status != store.ChatPlanSuperseded {
		t.Fatalf("plans = %+v", plans)
	}
	if calls := e.rv.chats(); len(calls) != 2 || calls[1].Input.Kind != store.ProposalOverdue || len(calls[1].History) != 1 {
		t.Fatalf("chat calls = %+v", calls)
	}
}

func TestChatDiscussSendsTheNextMessageToChat(t *testing.T) {
	e, r, p := chatOverdue(t)
	e.rv.chatAnswers = []proposer.ChatAnswer{{Reply: "sure", Actions: []proposer.ChatAction{}}}
	e.click(testUser, customID(verbDiscuss, p.ID))
	e.bot.Wait()
	e.chatReply(r, "", "what is this?")
	if len(e.chatPlans(p.ID)) != 1 {
		t.Fatal("the discuss message made no chat plan")
	}
	if rev, _ := e.st.GetReview(context.Background(), r.ID); rev.DiscussProposalID != nil {
		t.Fatal("discuss stays armed")
	}
}

func TestChatFailureIsShownAndRetryable(t *testing.T) {
	e, r, p := chatOverdue(t)
	e.rv.chatAnswers = []proposer.ChatAnswer{{Reply: "ok", Actions: []proposer.ChatAction{setDue("o-a", "2026-12-21")}}}
	e.chatReply(r, p.DiscordMessageID, "push it")
	plan := e.chatPlans(p.ID)[0]
	e.ap.results[p.ID] = apply.Result{Status: apply.StatusFailed}

	e.clickIn(r.DiscordThreadID, plan.DiscordMessageID, customID(verbChatRun, plan.ID))
	e.bot.Wait()

	if got := e.chatPlans(p.ID)[0].Status; got != store.ChatPlanFailed {
		t.Fatalf("plan status = %s", got)
	}
	shown := e.dc.msg(plan.DiscordMessageID)
	contains(t, shown.Content, "❌ not done")
	if got := labels(shown.Comps); !slices.Equal(got, []string{"🔁 Retry", "❌ Cancel"}) {
		t.Fatalf("buttons = %v", got)
	}
	// The item keeps its own buttons, not the plan's Retry.
	if got := e.dc.msg(p.DiscordMessageID); slices.Contains(labels(got.Comps), "🔁 Retry") {
		t.Fatalf("item buttons = %v", labels(got.Comps))
	}

	// Retry runs the same plan again.
	delete(e.ap.results, p.ID)
	e.clickIn(r.DiscordThreadID, plan.DiscordMessageID, customID(verbChatRun, plan.ID))
	e.bot.Wait()
	if got := e.chatPlans(p.ID)[0].Status; got != store.ChatPlanDone {
		t.Fatalf("plan status after retry = %s", got)
	}
	if got := e.proposal(p.ID); got.Status != store.StatusApplied || got.Outcome != store.OutcomeActioned {
		t.Fatalf("item = %s/%s", got.Status, got.Outcome)
	}
}

func TestChatRetryOfAnOlderPlanDoesNotRunIt(t *testing.T) {
	e, r, p := chatOverdue(t)
	e.rv.chatAnswers = []proposer.ChatAnswer{
		{Reply: "ok", Actions: []proposer.ChatAction{setDue("o-a", "2026-12-21")}},
		{Reply: "Not sure what you mean."},
	}
	e.chatReply(r, p.DiscordMessageID, "push it")
	old := e.chatPlans(p.ID)[0]
	e.ap.results[p.ID] = apply.Result{Status: apply.StatusFailed}
	e.clickIn(r.DiscordThreadID, old.DiscordMessageID, customID(verbChatRun, old.ID))
	e.bot.Wait()
	before := len(e.p2reqs())

	// A newer reply after the failure, then Retry on the old plan.
	e.chatReply(r, p.DiscordMessageID, "hmm")
	delete(e.ap.results, p.ID)
	e.clickIn(r.DiscordThreadID, old.DiscordMessageID, customID(verbChatRun, old.ID))
	e.bot.Wait()

	if got := len(e.p2reqs()); got != before {
		t.Fatalf("retry of a superseded plan applied: %d requests, want %d", got, before)
	}
	if got := e.chatPlans(p.ID)[0].Status; got != store.ChatPlanSuperseded {
		t.Fatalf("old plan status = %s", got)
	}
}

func TestChatBodyShowsEveryActionOfAFullPlan(t *testing.T) {
	long := strings.Repeat("x", 300)
	task := proposer.ChatTask{ID: "t1", Content: long}
	actions := make([]proposer.ChatAction, proposer.MaxChatActions)
	for n := range actions {
		actions[n] = proposer.ChatAction{Type: proposer.ChatOpComment, TaskID: &task.ID, Text: &long}
	}
	body := chatBody(proposer.ChatAnswer{Reply: strings.Repeat("r", proposer.MaxReply), Actions: actions},
		map[string]proposer.ChatTask{"t1": task})
	if n := utf8.RuneCountInString(body); n > maxChatBody {
		t.Fatalf("body has %d runes, want at most %d", n, maxChatBody)
	}
	for n := range actions {
		contains(t, body, fmt.Sprintf("\n%d. 💬 Comment on “", n+1))
	}
}

func TestChatCloseItemClosesWithoutWriting(t *testing.T) {
	e, r, p := chatOverdue(t)
	e.rv.chatAnswers = []proposer.ChatAnswer{{Reply: "Leaving it.", Actions: []proposer.ChatAction{chatAction(proposer.ChatOpCloseItem)}}}
	msg := e.chatReply(r, p.DiscordMessageID, "leave it")
	contains(t, msg.Content, "1. ✔ Leave it as it is and close this item")
	plan := e.chatPlans(p.ID)[0]

	e.clickIn(r.DiscordThreadID, plan.DiscordMessageID, customID(verbChatRun, plan.ID))
	e.bot.Wait()

	if got := e.proposal(p.ID); got.Status != store.StatusApplied || got.Outcome != store.OutcomeKept {
		t.Fatalf("item = %s/%s", got.Status, got.Outcome)
	}
	if got := e.chatPlans(p.ID)[0].Status; got != store.ChatPlanDone {
		t.Fatalf("plan status = %s", got)
	}
	if len(e.p2reqs()) != 0 {
		t.Fatalf("requests = %+v", e.p2reqs())
	}
}

func TestChatDryRunSaysNothingChanged(t *testing.T) {
	e, r, p := chatOverdue(t)
	e.ap.dry = true
	e.rv.chatAnswers = []proposer.ChatAnswer{{Reply: "ok", Actions: []proposer.ChatAction{setDue("o-a", "2026-12-21")}}}
	e.chatReply(r, p.DiscordMessageID, "push it")
	plan := e.chatPlans(p.ID)[0]

	e.clickIn(r.DiscordThreadID, plan.DiscordMessageID, customID(verbChatRun, plan.ID))
	e.bot.Wait()

	contains(t, e.dc.msg(plan.DiscordMessageID).Content, "🧪 dry-run: nothing was changed")
}

func TestChatPlanIsDroppedWhenTheItemClosed(t *testing.T) {
	e, r, p := chatOverdue(t)
	e.rv.chatAnswers = []proposer.ChatAnswer{{Reply: "ok", Actions: []proposer.ChatAction{setDue("o-a", "2026-12-21")}}}
	e.chatReply(r, p.DiscordMessageID, "push it")
	plan := e.chatPlans(p.ID)[0]
	e.click(testUser, closeID(p.ID, store.OutcomeKept))
	e.bot.Wait()

	e.clickIn(r.DiscordThreadID, plan.DiscordMessageID, customID(verbChatRun, plan.ID))
	e.bot.Wait()

	if len(e.p2reqs()) != 0 {
		t.Fatalf("requests = %+v", e.p2reqs())
	}
	if got := e.chatPlans(p.ID)[0].Status; got != store.ChatPlanSuperseded {
		t.Fatalf("plan status = %s", got)
	}
	contains(t, e.dc.msg(plan.DiscordMessageID).Content, "_the item is closed; nothing done_")
}

func TestChatErrorIsReported(t *testing.T) {
	e, r, p := chatOverdue(t)
	e.rv.chatErr = context.DeadlineExceeded
	msg := e.chatReply(r, p.DiscordMessageID, "push it")
	contains(t, msg.Content, "Could not answer: context deadline exceeded")
	if len(e.chatPlans(p.ID)) != 0 {
		t.Fatal("a failed answer left a plan")
	}
	if got := e.dc.reactions["u-push it"]; !slices.Equal(got, []string{reactFailed}) {
		t.Fatalf("reactions = %v", got)
	}
}

func TestChatDeadLinkRelinkRunsTheChosenPath(t *testing.T) {
	e := newEnv(t)
	e.rv.links = e.linksReport()
	r := e.emptyInboxWeekly()
	dead := e.kindRows(r.ID, store.ProposalDeadLink)[0]
	note := "Projects/Clients Notes.md"
	a := chatAction(proposer.ChatOpRelink)
	a.NotePath = &note
	e.rv.chatAnswers = []proposer.ChatAnswer{{Reply: "That one.", Actions: []proposer.ChatAction{a}}}

	msg := e.chatReply(r, dead.DiscordMessageID, "use the notes one")
	contains(t, msg.Content, "1. 🔗 Point the link at "+note)
	calls := e.rv.chats()
	if len(calls) != 1 || !slices.Equal(calls[0].Input.NoteOptions, []string{"Projects/Clients Overview.md", note}) ||
		len(calls[0].Input.Tasks) != 0 {
		t.Fatalf("chat input = %+v", calls)
	}
	plan := e.chatPlans(dead.ID)[0]
	before := len(e.ap.requests())

	e.clickIn(r.DiscordThreadID, plan.DiscordMessageID, customID(verbChatRun, plan.ID))
	e.bot.Wait()

	reqs := e.ap.requests()
	last := reqs[len(reqs)-1]
	if len(reqs) != before+1 || last.Kind != apply.KindRelink || last.NotePath != note || last.ProposalID != dead.ID {
		t.Fatalf("requests = %+v", reqs)
	}
	if got := e.chatPlans(dead.ID)[0].Status; got != store.ChatPlanDone {
		t.Fatalf("plan status = %s", got)
	}
}

func TestChatBodyDescribesEveryOp(t *testing.T) {
	task := proposer.ChatTask{ID: "t1", Content: "pay\ninvoice", Due: "2026-12-10"}
	str := func(s string) *string { return &s }
	cases := []struct {
		a    proposer.ChatAction
		want string
	}{
		{setDue("t1", "2026-12-17"), "📅 Due of “pay invoice”: 2026-12-10 → Thu 2026-12-17"},
		{proposer.ChatAction{Type: proposer.ChatOpClearDue, TaskID: str("t1")}, "📅 Remove the due date of “pay invoice”"},
		{proposer.ChatAction{Type: proposer.ChatOpComplete, TaskID: str("t1")}, "✔ Complete “pay invoice”"},
		{proposer.ChatAction{Type: proposer.ChatOpDelete, TaskID: str("t1")}, "🗑 Delete “pay invoice”"},
		{proposer.ChatAction{Type: proposer.ChatOpSetPriority, TaskID: str("t1"), Priority: str("p2")}, "⚑ Priority of “pay invoice” → p2"},
		{proposer.ChatAction{Type: proposer.ChatOpAddLabels, TaskID: str("t1"), Labels: []string{"a", "b"}}, "🏷 Add a, b to “pay invoice”"},
		{proposer.ChatAction{Type: proposer.ChatOpRemoveLabels, TaskID: str("t1"), Labels: []string{"a"}}, "🏷 Remove a from “pay invoice”"},
		{proposer.ChatAction{Type: proposer.ChatOpMove, TaskID: str("t1"), Project: str("Software"), Section: str("Now")}, "📁 Move “pay invoice” to Software / Now"},
		{proposer.ChatAction{Type: proposer.ChatOpRename, TaskID: str("t1"), Text: str("Pay it")}, "✏ Rename “pay invoice” to “Pay it”"},
		{proposer.ChatAction{Type: proposer.ChatOpSetDescription, TaskID: str("t1"), Text: str("see mail")}, "📝 Description of “pay invoice”: see mail"},
		{proposer.ChatAction{Type: proposer.ChatOpComment, TaskID: str("t1"), Text: str("called")}, "💬 Comment on “pay invoice”: called"},
		{proposer.ChatAction{Type: proposer.ChatOpCreateSubtask, TaskID: str("t1"), Text: str("find it")}, "➕ Subtask of “pay invoice”: find it"},
		{proposer.ChatAction{Type: proposer.ChatOpCreateTask, Text: str("call bank"), Labels: []string{"phone"}}, "➕ New task in Inbox: call bank · phone"},
		{proposer.ChatAction{Type: proposer.ChatOpCreateTask, Text: str("call bank"), Project: str("Software"), Section: str("Now"), Labels: []string{}}, "➕ New task in Software / Now: call bank"},
		{proposer.ChatAction{Type: proposer.ChatOpUnlink}, "🔗 Unlink (keep the text)"},
		{proposer.ChatAction{Type: proposer.ChatOpLinkFrom, NotePath: str("Hub.md")}, "🔗 Link from Hub.md"},
		{proposer.ChatAction{Type: proposer.ChatOpApplyLinkEdit}, "🔗 Apply the link fixes"},
	}
	for _, c := range cases {
		if got := describeChatAction(c.a, map[string]proposer.ChatTask{"t1": task}); got != c.want {
			t.Errorf("%s: got %q, want %q", c.a.Type, got, c.want)
		}
	}
}

// TestModelRouteKindsCoverRegisteredKinds keeps the kinds a model route may name equal to the kinds the bot registers.
func TestModelRouteKindsCoverRegisteredKinds(t *testing.T) {
	var got []string
	for k := range kinds {
		got = append(got, k)
	}
	slices.Sort(got)
	want := slices.Clone(config.ModelRouteKinds)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("registered kinds = %v\nconfig.ModelRouteKinds = %v", got, want)
	}
}

func TestRegisterKindRefusesAKindThatTakesNoReplies(t *testing.T) {
	defer func() {
		if r := recover(); r == nil {
			t.Fatal("registerKind accepted a kind with neither item nor chat")
		}
	}()
	registerKind("test_no_replies", kindView{})
}
