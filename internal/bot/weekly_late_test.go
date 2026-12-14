package bot

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/bwmarrin/discordgo"

	"github.com/mononendev/gtd-review/internal/apply"
	"github.com/mononendev/gtd-review/internal/proposer"
	"github.com/mononendev/gtd-review/internal/store"
	"github.com/mononendev/gtd-review/internal/todoist"
)

// weeklyAt starts a weekly review that is in phase n-1 with one open Inbox item (so phase 1 does not advance by
// itself) and starts phase n. Phase n advances by itself when it posts no item.
func (e *env) weeklyAt(n int) store.Review {
	e.t.Helper()
	e.addItem("t1", "buy milk", taskProp("Buy milk"), "")
	r, err := e.bot.StartReview(context.Background(), store.KindWeekly)
	if err != nil {
		e.t.Fatal(err)
	}
	e.moveTo(r.ID, n)
	r, err = e.st.GetReview(context.Background(), r.ID)
	if err != nil {
		e.t.Fatal(err)
	}
	return r
}

// moveTo starts phase n of a review that is in phase n-1 (earlier phases are set directly).
func (e *env) moveTo(reviewID int64, n int) {
	e.t.Helper()
	ctx := context.Background()
	if err := e.st.SetReviewPhase(ctx, reviewID, n-1); err != nil {
		e.t.Fatal(err)
	}
	if _, err := e.bot.startPhase(ctx, reviewID, n); err != nil {
		e.t.Fatal(err)
	}
	e.bot.Wait()
}

func (e *env) rowsOf(reviewID int64, kind string) []store.Proposal {
	var out []store.Proposal
	for _, p := range e.proposals(reviewID) {
		if p.Kind == kind {
			out = append(out, p)
		}
	}
	return out
}

func (e *env) sentContaining(sub string) (shownMsg, bool) {
	for _, id := range e.dc.sentOrder {
		if m := e.dc.msg(id); strings.Contains(m.Content, sub) {
			return m, true
		}
	}
	return shownMsg{}, false
}

func (e *env) modalFields(user, customID string, fields map[string]string) {
	var comps []discordgo.MessageComponent
	for k, v := range fields {
		comps = append(comps, &discordgo.ActionsRow{Components: []discordgo.MessageComponent{&discordgo.TextInput{CustomID: k, Value: v}}})
	}
	e.bot.HandleInteraction(&discordgo.InteractionCreate{Interaction: &discordgo.Interaction{
		ID: "i-" + customID, Token: "tok", Type: discordgo.InteractionModalSubmit,
		Member: &discordgo.Member{User: &discordgo.User{ID: user}},
		Data:   discordgo.ModalSubmitInteractionData{CustomID: customID, Components: comps},
	}})
}

func (e *env) setupWaiting() {
	e.todo.projects = []todoist.Project{{ID: "sw", Name: "Software"}, {ID: "sd", Name: "Someday/Maybe"}}
	e.todo.open = []todoist.Task{
		{ID: "w2", Content: "reply from vendor", ProjectID: "sw", AddedAt: day(11, 10), Labels: []string{"waiting_for"},
			Description: "sent quote\nasked twice", Due: &todoist.Due{Date: "2026-12-05"}},
		{ID: "w1", Content: "invoice paid", ProjectID: "sw", AddedAt: day(11, 2), Labels: []string{"waiting_for", "en"}},
		{ID: "ws", Content: "someday wait", ProjectID: "sd", AddedAt: day(11, 1), Labels: []string{"waiting_for"}},
		{ID: "n1", Content: "plain", ProjectID: "sw", AddedAt: day(11, 1)},
		{ID: "wc", Content: "done wait", ProjectID: "sw", AddedAt: day(11, 1), Labels: []string{"waiting_for"}, Checked: true},
	}
	for _, t := range e.todo.open {
		e.todo.tasks[t.ID] = t
	}
}

func TestPhase4ListsWaitingTasksOldestFirst(t *testing.T) {
	e := newEnv(t)
	e.setupWaiting()
	r := e.weeklyAt(4)
	if e.phase(r.ID) != 4 {
		t.Fatalf("phase = %d", e.phase(r.ID))
	}
	rows := e.rowsOf(r.ID, store.ProposalWaitingFor)
	if len(rows) != 2 || rows[0].TodoistTaskID != "w1" || rows[1].TodoistTaskID != "w2" {
		t.Fatalf("rows = %+v", rows)
	}
	head, ok := e.sentContaining("Phase 4 · Waiting-for")
	if !ok || !strings.Contains(head.Content, "2 tasks") {
		t.Fatalf("heading = %+v", head)
	}
	m := e.dc.msg(rows[1].DiscordMessageID)
	contains(t, m.Content, "**reply from vendor**", "→ Waiting · Software · due 2026-12-05", "> sent quote\n> asked twice")
	want := []string{closeID(rows[1].ID, "kept"), customID(verbResched, rows[1].ID), customID(verbResolve, rows[1].ID), customID(verbFollowUp, rows[1].ID)}
	if got := customIDs(m.Comps[:1]); !slices.Equal(got, want) {
		t.Fatalf("ids = %v", got)
	}
	if got := labels(m.Comps[:1]); !slices.Equal(got, []string{"⏳ Still blocked", "📅 Follow up…", "✅ Resolved", "➡ Next step…"}) {
		t.Fatalf("labels = %v", got)
	}
	if strings.Contains(e.dc.msg(rows[0].DiscordMessageID).Content, "> ") {
		t.Fatal("empty description shown")
	}
}

func TestPhase4NothingWaiting(t *testing.T) {
	e := newEnv(t)
	r := e.weeklyAt(4)
	if _, ok := e.sentContaining("Phase 4 · Waiting-for** — nothing is waiting."); !ok {
		t.Fatal("no empty heading")
	}
	if len(e.rowsOf(r.ID, store.ProposalWaitingFor)) != 0 {
		t.Fatal("rows posted")
	}
}

func TestPhase4StillBlockedClosesAsKeptAndResolvedApplies(t *testing.T) {
	e := newEnv(t)
	e.setupWaiting()
	r := e.weeklyAt(4)
	rows := e.rowsOf(r.ID, store.ProposalWaitingFor)

	e.click(testUser, closeID(rows[0].ID, "kept"))
	e.bot.Wait()
	e.click(testUser, closeID(rows[0].ID, "kept")) // a second tap changes nothing
	e.bot.Wait()
	got, err := e.st.GetProposal(context.Background(), rows[0].ID)
	if err != nil || got.Status != store.StatusApplied || got.Outcome != store.OutcomeKept {
		t.Fatalf("row = %+v %v", got, err)
	}
	if len(e.ap.requests()) != 0 {
		t.Fatalf("a no-write close applied: %+v", e.ap.requests())
	}

	e.click(testUser, customID(verbResolve, rows[1].ID))
	e.bot.Wait()
	reqs := e.ap.requests()
	if len(reqs) != 1 || reqs[0].Kind != apply.KindResolve || reqs[0].ProposalID != rows[1].ID {
		t.Fatalf("reqs = %+v", reqs)
	}
}

// A phase advances once its own items close, though an item of an earlier phase is still open.
func TestPhaseAdvancesWhileEarlierPhaseItemsStayOpen(t *testing.T) {
	e := newEnv(t)
	e.setupWaiting()
	r := e.weeklyAt(4)
	rows := e.rowsOf(r.ID, store.ProposalWaitingFor)
	e.click(testUser, closeID(rows[0].ID, "kept"))
	e.bot.Wait()
	if e.phase(r.ID) != 4 {
		t.Fatalf("phase = %d with a waiting item open", e.phase(r.ID))
	}
	e.click(testUser, closeID(rows[1].ID, "kept"))
	e.bot.Wait()
	if n, _ := e.st.OpenItemCount(context.Background(), r.ID); n != 1 {
		t.Fatalf("open items = %d, want the Inbox item", n)
	}
	if e.phase(r.ID) != 7 { // the empty phases 5 and 6 advance too
		t.Fatalf("phase = %d", e.phase(r.ID))
	}
	contains(t, strings.Join(e.posted(), "\n"), "Phase 5 · Daily notes** — no daily notes", "Phase 7 · Brain dump")
}

func TestFollowUpModalValidatesStoresAndRetryRepeats(t *testing.T) {
	e := newEnv(t)
	e.setupWaiting()
	r := e.weeklyAt(4)
	p := e.rowsOf(r.ID, store.ProposalWaitingFor)[0]

	e.click(testUser, customID(verbFollowUp, p.ID))
	e.bot.Wait()
	ack := e.dc.acks[len(e.dc.acks)-1]
	if ack.Type != discordgo.InteractionResponseModal || ack.Data.CustomID != customID(verbFollowUpModal, p.ID) || ack.Data.Title != "Next step" {
		t.Fatalf("ack = %+v %+v", ack, ack.Data)
	}
	step := ack.Data.Components[0].(discordgo.ActionsRow).Components[0].(discordgo.TextInput)
	lab := ack.Data.Components[1].(discordgo.ActionsRow).Components[0].(discordgo.TextInput)
	if step.CustomID != "next_step" || !step.Required || step.MaxLength != 500 || step.Style != discordgo.TextInputParagraph ||
		lab.CustomID != "labels" || lab.Required || lab.MaxLength != 100 {
		t.Fatalf("inputs = %+v %+v", step, lab)
	}

	e.modalFields(testUser, customID(verbFollowUpModal, p.ID), map[string]string{"next_step": "  ", "labels": "next"})
	e.bot.Wait()
	ack = e.dc.acks[len(e.dc.acks)-1]
	if ack.Data == nil || ack.Data.Content != "The next step is empty." || ack.Data.Flags&discordgo.MessageFlagsEphemeral == 0 {
		t.Fatalf("ack = %+v", ack)
	}
	if len(e.ap.requests()) != 0 {
		t.Fatal("empty step applied")
	}

	e.ap.mu.Lock()
	e.ap.results[p.ID] = apply.Result{Status: apply.StatusFailed}
	e.ap.mu.Unlock()
	e.modalFields(testUser, customID(verbFollowUpModal, p.ID), map[string]string{"next_step": " call the vendor ", "labels": "@Calls, next"})
	e.bot.Wait()
	reqs := e.ap.requests()
	if len(reqs) != 1 || reqs[0].Kind != apply.KindFollowUp || reqs[0].Text != "call the vendor" || !slices.Equal(reqs[0].Labels, []string{"calls", "next"}) {
		t.Fatalf("reqs = %+v", reqs)
	}
	row, _ := e.st.GetProposal(context.Background(), p.ID)
	w, _ := parseWaiting(row)
	if w.FollowUp == nil || w.FollowUp.Text != "call the vendor" || w.Project != "Software" {
		t.Fatalf("stored = %+v", w)
	}
	retry := customID(verbRetry, p.ID, "follow_up")
	if got := customIDs(e.dc.msg(p.DiscordMessageID).Comps); got[0] != retry {
		t.Fatalf("buttons after failure = %v", got)
	}

	e.ap.mu.Lock()
	e.ap.results[p.ID] = apply.Result{Status: apply.StatusApplied, Outcome: store.OutcomeFollowedUp}
	e.ap.mu.Unlock()
	e.click(testUser, retry)
	e.bot.Wait()
	reqs = e.ap.requests()
	if len(reqs) != 2 || reqs[1].Kind != apply.KindFollowUp || reqs[1].Text != "call the vendor" ||
		!slices.Equal(reqs[1].Labels, []string{"calls", "next"}) {
		t.Fatalf("retry reqs = %+v", reqs)
	}
}

func TestPhase5Headings(t *testing.T) {
	tests := []struct {
		name    string
		actions []proposer.ScannedAction
		paths   []string
		want    string
	}{
		{"no notes", nil, nil, "**Phase 5 · Daily notes** — no daily notes in the last 7 days."},
		{"no actions", nil, []string{"a.md", "b.md"}, "**Phase 5 · Daily notes** — nothing untracked in 2 notes."},
		{"actions", []proposer.ScannedAction{{Text: "x", NotePath: "a.md", Quote: "q"}, {Text: "y", NotePath: "a.md", Quote: "q"}},
			[]string{"a.md"}, "**Phase 5 · Daily notes** — 2 candidates from 1 note. The notes are not changed."},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			e.rv.scan, e.rv.scanPaths = tc.actions, tc.paths
			r := e.weeklyAt(5)
			if _, ok := e.sentContaining(tc.want); !ok {
				t.Fatalf("no heading %q", tc.want)
			}
			if got := len(e.rowsOf(r.ID, store.ProposalNotesCandidate)); got != len(tc.actions) {
				t.Fatalf("rows = %d", got)
			}
		})
	}
}

func TestPhase5ScanErrorBlocksThePhaseAndNextPhaseRetries(t *testing.T) {
	e := newEnv(t)
	e.rv.scanErr = fmt.Errorf("boom")
	r := e.weeklyAt(4)
	if err := e.st.SetReviewPhase(context.Background(), r.ID, 4); err != nil {
		t.Fatal(err)
	}
	if _, err := e.bot.startPhase(context.Background(), r.ID, 5); err == nil {
		t.Fatal("scan error not reported")
	}
	if e.phase(r.ID) != 4 {
		t.Fatalf("phase = %d", e.phase(r.ID))
	}
	if _, ok := e.sentContaining("Phase 5 could not start"); !ok {
		t.Fatal("no could-not-start message")
	}
	e.rv.scanErr = nil
	if _, err := e.bot.startPhase(context.Background(), r.ID, 5); err != nil || e.phase(r.ID) != 7 {
		t.Fatalf("retry: %v, phase %d", err, e.phase(r.ID)) // the empty phases 5 and 6 advance by themselves
	}
}

func TestPhase5CandidateButtons(t *testing.T) {
	e := newEnv(t)
	e.rv.scan = []proposer.ScannedAction{
		{Text: "Call dentist", NotePath: "Daily Notes/11-29-2026.md", Quote: "- [ ] dentist"},
		{Text: "Fix gutter", NotePath: "Daily Notes/11-28-2026.md", Quote: "gutter leaks"},
	}
	e.rv.scanPaths = []string{"Daily Notes/11-29-2026.md", "Daily Notes/11-28-2026.md"}
	r := e.weeklyAt(5)
	rows := e.rowsOf(r.ID, store.ProposalNotesCandidate)
	m := e.dc.msg(rows[0].DiscordMessageID)
	if m.Content != "📓 **Call dentist**\n→ from Daily Notes/11-29-2026.md\n> - [ ] dentist" {
		t.Fatalf("text = %q", m.Content)
	}
	if got := customIDs(m.Comps); !slices.Equal(got, []string{customID(verbToInbox, rows[0].ID), closeID(rows[0].ID, "skipped")}) {
		t.Fatalf("ids = %v", got)
	}
	if got := labels(m.Comps); !slices.Equal(got, []string{"📥 Inbox", "Skip"}) {
		t.Fatalf("labels = %v", got)
	}

	e.click(testUser, customID(verbToInbox, rows[0].ID))
	e.bot.Wait()
	reqs := e.ap.requests()
	if len(reqs) != 1 || reqs[0].Kind != apply.KindToInbox || reqs[0].ProposalID != rows[0].ID {
		t.Fatalf("reqs = %+v", reqs)
	}
	e.click(testUser, closeID(rows[1].ID, "skipped"))
	e.bot.Wait()
	got, _ := e.st.GetProposal(context.Background(), rows[1].ID)
	if got.Outcome != store.OutcomeSkipped || len(e.ap.requests()) != 1 {
		t.Fatalf("skip: %+v", got)
	}
	contains(t, e.dc.msg(rows[1].DiscordMessageID).Content, "⏭ skipped")
}

// scriptCaptured makes the next n applies report the to-Inbox outcome.
func (e *env) scriptCaptured(n int, dry bool) {
	var maxID int64
	for _, p := range e.proposals(e.openReviewID()) {
		maxID = max(maxID, p.ID)
	}
	e.ap.mu.Lock()
	defer e.ap.mu.Unlock()
	for i := range int64(n) {
		e.ap.results[maxID+1+i] = apply.Result{Status: apply.StatusApplied, Outcome: store.OutcomeCaptured, DryRun: dry}
	}
}

func (e *env) openReviewID() int64 {
	r, ok, err := e.st.OpenReview(context.Background())
	if err != nil || !ok {
		e.t.Fatalf("open review: %v %v", ok, err)
	}
	return r.ID
}

func TestBrainDumpAddsEachLineToTheInbox(t *testing.T) {
	e := newEnv(t)
	r := e.weeklyAt(7)
	head, ok := e.sentContaining("Phase 7 · Brain dump")
	if !ok || !strings.Contains(head.Content, "Each line you send here becomes an Inbox task (no tap)") {
		t.Fatalf("heading = %+v", head)
	}
	if got := e.dc.msg(r.HeaderMessageID).Content; !strings.Contains(got, "Phase 7 of 7 · Brain dump") {
		t.Fatalf("header = %q", got)
	}
	e.scriptCaptured(3, false)
	e.say(testUser, r.DiscordThreadID, "- [ ] buy coffee\n\n* call mom\n  • fix tap  ", "")
	e.bot.Wait()

	rows := e.rowsOf(r.ID, store.ProposalBrainDump)
	if len(rows) != 3 || rows[0].RawContent != "buy coffee" || rows[1].RawContent != "call mom" || rows[2].RawContent != "fix tap" {
		t.Fatalf("rows = %+v", rows)
	}
	reqs := e.ap.requests()
	if len(reqs) != 3 || reqs[0].Kind != apply.KindToInbox {
		t.Fatalf("reqs = %+v", reqs)
	}
	if rl := e.dc.reactLog; !slices.Equal(rl, []string{"+👀", "-👀", "+✅"}) {
		t.Fatalf("reactions = %v", rl)
	}
	if _, ok := e.sentContaining("📥 3 tasks added to the Inbox"); !ok {
		t.Fatal("no reply")
	}
	if e.phase(r.ID) != 7 {
		t.Fatal("phase moved")
	}

	e.click(testUser, customID(verbDone, r.ID))
	e.bot.Wait()
	if _, ok := e.sentContaining("3 to Inbox"); !ok {
		t.Fatal("no wrap-up with 3 to Inbox")
	}
}

func TestBrainDumpDryRunFailureAndLineCap(t *testing.T) {
	e := newEnv(t)
	r := e.weeklyAt(7)
	e.scriptCaptured(1, true)
	e.say(testUser, r.DiscordThreadID, "one", "")
	e.bot.Wait()
	if _, ok := e.sentContaining("🧪 dry-run: would add 1 task to the Inbox"); !ok {
		t.Fatal("no dry-run reply")
	}

	// 22 lines: the first 20 are added; the 3rd fails.
	var lines []string
	for i := range 22 {
		lines = append(lines, fmt.Sprintf("line %d", i))
	}
	var maxID int64
	for _, p := range e.proposals(r.ID) {
		maxID = max(maxID, p.ID)
	}
	e.ap.mu.Lock()
	e.ap.results[maxID+3] = apply.Result{Status: apply.StatusFailed, Steps: []apply.StepResult{{Step: "create", Status: "failed", Error: "todoist 500"}}}
	e.ap.mu.Unlock()
	e.say(testUser, r.DiscordThreadID, strings.Join(lines, "\n"), "")
	e.bot.Wait()
	_, ok := e.sentContaining("19 tasks added to the Inbox (only the first 20 lines) · ❌ 1 failed: todoist 500")
	if !ok {
		t.Fatalf("no capped reply; last = %+v", e.dc.msg(e.dc.sentOrder[len(e.dc.sentOrder)-1]))
	}
	if got := len(e.rowsOf(r.ID, store.ProposalBrainDump)); got != 21 {
		t.Fatalf("rows = %d", got)
	}
	if rl := e.dc.reactLog; rl[len(rl)-1] != "+❌" {
		t.Fatalf("reactions = %v", rl)
	}
}

func TestFreeTextIsStillACaptureBeforePhase7AndInDailyReviews(t *testing.T) {
	e := newEnv(t)
	e.rv.scan = []proposer.ScannedAction{{Text: "Call dentist", NotePath: "Daily Notes/11-29-2026.md", Quote: "- [ ] dentist"}}
	e.rv.scanPaths = []string{"Daily Notes/11-29-2026.md"}
	r := e.weeklyAt(5)
	if e.phase(r.ID) != 5 {
		t.Fatalf("phase = %d", e.phase(r.ID))
	}
	e.say(testUser, r.DiscordThreadID, "remember the milk", "")
	e.bot.Wait()
	if len(e.rv.captured) != 1 || e.rv.captured[0] != "remember the milk" {
		t.Fatalf("captured = %v", e.rv.captured)
	}
	if len(e.rowsOf(r.ID, store.ProposalBrainDump)) != 0 {
		t.Fatal("brain dump row in phase 5")
	}

	d := newEnv(t)
	d.addItem("t1", "buy milk", taskProp("Buy milk"), "")
	dr := d.start()
	d.say(testUser, dr.DiscordThreadID, "daily free text", "")
	d.bot.Wait()
	if len(d.rv.captured) != 1 || d.rv.captured[0] != "daily free text" {
		t.Fatalf("daily captured = %v", d.rv.captured)
	}
}

func (e *env) script(id int64, res apply.Result) {
	e.ap.mu.Lock()
	defer e.ap.mu.Unlock()
	e.ap.results[id] = res
}

func TestWeeklyReviewEndToEnd(t *testing.T) {
	for _, live := range []bool{true, false} {
		t.Run(fmt.Sprintf("live=%v", live), func(t *testing.T) {
			e := newEnvWith(t, func(c *Config) { c.MentionUser = live })
			ctx := context.Background()
			e.todo.projects = []todoist.Project{
				{ID: "inbox", Name: "Inbox", InboxProject: true}, {ID: "sd", Name: "Someday/Maybe"}, {ID: "gar", Name: "Garage"},
			}
			e.todo.open = []todoist.Task{
				{ID: "g0", Content: "sort screws", ProjectID: "gar", AddedAt: day(11, 25), Labels: []string{"next"}},
				{ID: "z1", Content: "tidy shelf", ProjectID: "gar", AddedAt: day(11, 1)}, // a zombie
				{ID: "sd1", Content: "maybe", ProjectID: "sd", AddedAt: day(11, 20)},
				{ID: "w1", Content: "invoice paid", ProjectID: "gar", AddedAt: day(11, 20), Labels: []string{"waiting_for"}},
			}
			e.rv.scan = []proposer.ScannedAction{{Text: "Call dentist", NotePath: "Daily Notes/11-29-2026.md", Quote: "- [ ] dentist"}}
			e.rv.scanPaths = []string{"Daily Notes/11-29-2026.md"}
			e.addItem("t1", "buy milk", taskProp("Buy milk"), "")

			// 1: the Inbox item is applied; with nothing open, phase 2 starts by itself.
			r := e.startWeekly()
			if e.phase(r.ID) != 1 {
				t.Fatalf("phase = %d", e.phase(r.ID))
			}
			e.click(testUser, customID(verbApply, e.kindRows(r.ID, store.ProposalInbox)[0].ID))
			e.bot.Wait()

			// 2: one zombie, kept.
			if e.phase(r.ID) != 2 {
				t.Fatalf("phase = %d", e.phase(r.ID))
			}
			z := e.kindRows(r.ID, store.ProposalZombie)
			if len(z) != 1 {
				t.Fatalf("zombies = %d", len(z))
			}
			e.click(testUser, closeID(z[0].ID, store.OutcomeKept))
			e.bot.Wait()

			// 3: one list row, Done with list.
			if e.phase(r.ID) != 3 {
				t.Fatalf("phase = %d", e.phase(r.ID))
			}
			lists := e.kindRows(r.ID, store.ProposalSomedayList)
			if len(lists) != 1 {
				t.Fatalf("lists = %d", len(lists))
			}
			e.click(testUser, closeID(lists[0].ID, ""))
			e.bot.Wait()

			// 4: one waiting task, resolved.
			if e.phase(r.ID) != 4 {
				t.Fatalf("phase = %d", e.phase(r.ID))
			}
			w := e.kindRows(r.ID, store.ProposalWaitingFor)
			if len(w) != 1 {
				t.Fatalf("waiting = %d", len(w))
			}
			e.script(w[0].ID, apply.Result{Status: apply.StatusApplied, Outcome: store.OutcomeResolved})
			e.click(testUser, customID(verbResolve, w[0].ID))
			e.bot.Wait()

			// 5: one candidate, to the Inbox.
			if e.phase(r.ID) != 5 {
				t.Fatalf("phase = %d", e.phase(r.ID))
			}
			c := e.kindRows(r.ID, store.ProposalNotesCandidate)
			if len(c) != 1 {
				t.Fatalf("candidates = %d", len(c))
			}
			e.script(c[0].ID, apply.Result{Status: apply.StatusApplied, Outcome: store.OutcomeCaptured})
			e.click(testUser, customID(verbToInbox, c[0].ID))
			e.bot.Wait()

			// 6: two lines, then Done.
			if e.phase(r.ID) != 7 {
				t.Fatalf("phase = %d", e.phase(r.ID))
			}
			header := e.dc.msg(r.HeaderMessageID)
			contains(t, header.Content, "Phase 7 of 7 · Brain dump")
			var maxID int64
			for _, p := range e.proposals(r.ID) {
				maxID = max(maxID, p.ID)
			}
			for i := range int64(2) {
				e.script(maxID+1+i, apply.Result{Status: apply.StatusApplied, Outcome: store.OutcomeCaptured})
			}
			e.say(testUser, r.DiscordThreadID, "buy coffee filters\ncall mom", "")
			e.bot.Wait()
			e.click(testUser, customID(verbDone, r.ID))
			e.bot.Wait()

			wrap, ok := e.sentContaining("Wrap-up")
			if !ok {
				t.Fatal("no wrap-up")
			}
			contains(t, wrap.Content, "1 kept", "1 resolved", "3 to Inbox")
			var kinds []apply.Kind
			for _, rq := range e.ap.requests() {
				kinds = append(kinds, rq.Kind)
			}
			want := []apply.Kind{apply.KindApply, apply.KindResolve, apply.KindToInbox, apply.KindToInbox, apply.KindToInbox}
			if !slices.Equal(kinds, want) {
				t.Fatalf("applied kinds = %v", kinds)
			}
			if rev, err := e.st.GetReview(ctx, r.ID); err != nil || rev.Phase != 7 {
				t.Fatalf("review = %+v %v", rev, err)
			}

			header = e.dc.msg(r.HeaderMessageID)
			posted := e.dc.posted[r.HeaderMessageID]
			if live {
				if !strings.HasSuffix(header.Content, "<@"+testUser+">") || !slices.Equal(header.AllowedMentions.Users, []string{testUser}) {
					t.Fatalf("live header = %q %+v", header.Content, header.AllowedMentions)
				}
			} else if strings.Contains(header.Content, "<@") || strings.Contains(posted, "<@") {
				t.Fatalf("dry-run header mentions: %q", header.Content)
			}
		})
	}
}
