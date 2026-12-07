package bot

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"

	"github.com/mononendev/gtd-review/internal/apply"
	"github.com/mononendev/gtd-review/internal/proposer"
	"github.com/mononendev/gtd-review/internal/store"
	"github.com/mononendev/gtd-review/internal/vault"
)

func TestApplyAllCountsAppliedWhenRenderLookupFails(t *testing.T) {
	e := newEnv(t)
	e.addItem("t1", "buy milk", taskProp("Buy milk"), "")
	r := e.start()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// The apply succeeds, then the lookups that render its result fail.
	e.ap.afterApply = cancel
	e.bot.applyAll(ctx, &discordgo.Interaction{ID: "i-all", Token: "tok"}, r.ID)
	got := e.dc.lastFollowup()
	contains(t, got, "Apply all: 1 applied")
	if strings.Contains(got, "internal errors") {
		t.Fatalf("followup = %q", got)
	}
}

func TestFailedPostLeavesNoOpenItem(t *testing.T) {
	e := newEnv(t)
	e.addItem("t1", "one", taskProp("One"), "")
	e.addItem("t2", "two", taskProp("Two"), "")
	e.addItem("t3", "three", taskProp("Three"), "")
	e.dc.failSendAt = 3 // 1 header, 2 first item, 3 second item
	r, err := e.bot.StartReview(context.Background(), store.KindManual)
	if err == nil {
		t.Fatal("StartReview succeeded though a post failed")
	}
	ps := e.proposals(r.ID)
	if len(ps) != 1 || ps[0].TodoistTaskID != "t1" {
		t.Fatalf("rows = %+v, want only the posted t1", ps)
	}
	n, err := e.st.OpenItemCount(context.Background(), r.ID)
	if err != nil || n != 1 {
		t.Fatalf("open items = %d, %v", n, err)
	}
	rev, _ := e.st.GetReview(context.Background(), r.ID)
	if got := labels(e.dc.msg(rev.HeaderMessageID).Comps); !slices.Contains(got, "✅ Apply all confident (1)") {
		t.Fatalf("header buttons = %v", got)
	}
}

func TestNextPhaseTapWhilePostingIsRefused(t *testing.T) {
	e := newEnv(t)
	r := e.weeklyAt(2)
	e.bot.setPosting(r.ID, true)
	e.click(testUser, customID(verbNextPhase, r.ID))
	e.bot.Wait()
	if got := e.dc.lastFollowup(); got != "Phase 2 is still posting." {
		t.Fatalf("followup = %q", got)
	}
	if e.phase(r.ID) != 2 {
		t.Fatalf("phase = %d", e.phase(r.ID))
	}
}

func TestPhaseStoppedRefreshesHeader(t *testing.T) {
	e := newEnv(t)
	e.rv.links = vault.LinkReport{
		Scanned: []string{"10-Resources/Car/Belt.md"},
		Dead: []vault.DeadLink{{Path: "10-Resources/Car/Belt.md", Old: "[[Clients]]",
			Link: vault.WikiLink{Start: 3, End: 17, Target: "Clients"}}},
	}
	e.rv.scan = []proposer.ScannedAction{{Text: "Call dentist", NotePath: "Daily Notes/11-29-2026.md", Quote: "- [ ] dentist"}}
	e.rv.scanPaths = []string{"Daily Notes/11-29-2026.md"} // phase 5 stays open on its candidate
	r := e.weeklyAt(5)
	if got := e.dc.msg(r.HeaderMessageID).Content; !strings.Contains(got, "Phase 5 of 7") {
		t.Fatalf("header = %q", got)
	}
	e.dc.failSendAt = e.dc.sendCalls + 2 // the phase heading posts, the dead-link row does not
	e.click(testUser, customID(verbNextPhase, r.ID))
	e.bot.Wait()
	if got := e.dc.msg(r.HeaderMessageID).Content; !strings.Contains(got, "Phase 6 of 7") {
		t.Fatalf("header = %q", got)
	}
	m, ok := e.sentContaining("⚠️ Phase 6 stopped: ")
	if !ok {
		t.Fatalf("no stopped line in %q", e.posted())
	}
	contains(t, m.Content, ". Tap Next phase to continue; the rest of phase 6 was not posted.")
}

func TestBrainDumpFailedLineGetsRetry(t *testing.T) {
	e := newEnv(t)
	r := e.weeklyAt(7)
	e.ap.failKind = apply.KindToInbox
	e.say(testUser, r.DiscordThreadID, "buy coffee", "")
	e.bot.Wait()

	rows := e.rowsOf(r.ID, store.ProposalBrainDump)
	if len(rows) != 1 || rows[0].Status != store.StatusFailed || rows[0].DiscordMessageID == "" {
		t.Fatalf("rows = %+v", rows)
	}
	m := e.dc.msg(rows[0].DiscordMessageID)
	contains(t, m.Content, "📥 buy coffee", "❌ failed — tap Retry")
	if got := labels(m.Comps); !slices.Equal(got, []string{"🔁 Retry", "Skip"}) {
		t.Fatalf("buttons = %v", got)
	}

	e.ap.mu.Lock()
	e.ap.failKind = ""
	e.ap.mu.Unlock()
	e.click(testUser, retryID(rows[0].ID, apply.KindToInbox, ""))
	e.bot.Wait()
	got, err := e.st.GetProposal(context.Background(), rows[0].ID)
	if err != nil || got.Status != store.StatusApplied {
		t.Fatalf("after retry: %+v, %v", got, err)
	}
	contains(t, e.dc.msg(rows[0].DiscordMessageID).Content, "✅ applied")
}

func TestBrainDumpSessionAddsLinesUntilDone(t *testing.T) {
	e := newEnv(t)
	e.command(testUser, cmdBrainDump)
	e.bot.Wait()
	r, ok, err := e.st.OpenReview(context.Background())
	if err != nil || !ok || r.Kind != store.KindBrainDump || r.Phase != 1 {
		t.Fatalf("review = %+v, %v, %v", r, ok, err)
	}
	if len(e.dc.threads) != 1 || e.dc.threads[0].Name != "🧠 Brain dump — Mon 30 Nov" {
		t.Fatalf("threads = %+v", e.dc.threads)
	}
	contains(t, e.dc.lastFollowup(), "Review started:")
	if _, ok := e.sentContaining("**Brain dump** — What's on your mind? Each line you send here becomes an Inbox task (no tap)."); !ok {
		t.Fatalf("no prompt in %q", e.posted())
	}
	header := e.dc.msg(r.HeaderMessageID)
	if !strings.Contains(header.Content, "**Brain dump**") || !slices.Equal(labels(header.Comps), []string{"Done"}) {
		t.Fatalf("header = %+v", header)
	}

	e.scriptCaptured(2, false)
	e.say(testUser, r.DiscordThreadID, "- buy coffee\ncall mom", "")
	e.bot.Wait()
	rows := e.rowsOf(r.ID, store.ProposalBrainDump)
	if len(rows) != 2 || rows[0].RawContent != "buy coffee" || rows[1].RawContent != "call mom" {
		t.Fatalf("rows = %+v", rows)
	}
	if _, ok := e.sentContaining("📥 2 tasks added to the Inbox"); !ok {
		t.Fatal("no reply")
	}
	if len(e.rv.captured) != 0 {
		t.Fatalf("captured = %v", e.rv.captured)
	}

	e.click(testUser, customID(verbDone, r.ID))
	e.bot.Wait()
	if _, ok := e.sentContaining("2 to Inbox"); !ok {
		t.Fatal("no wrap-up with 2 to Inbox")
	}
	header = e.dc.msg(r.HeaderMessageID)
	if !strings.Contains(header.Content, "Brain dump done.") || len(header.Comps) != 0 {
		t.Fatalf("closed header = %+v", header)
	}
}

func TestTapDuringRevisionIsNotBlocked(t *testing.T) {
	e := newEnv(t)
	e.addItem("t1", "one", taskProp("One"), "")
	e.addItem("t2", "two", taskProp("Two"), "")
	e.rv.revision = taskProp("One revised")
	e.rv.reviseStarted, e.rv.reviseGate = make(chan struct{}), make(chan struct{})
	r := e.start()
	ps := e.proposals(r.ID)
	e.say(testUser, r.DiscordThreadID, "make it better", ps[0].DiscordMessageID)
	select {
	case <-e.rv.reviseStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("revision never started")
	}
	released := false
	release := func() {
		if !released {
			released = true
			close(e.rv.reviseGate)
		}
	}
	defer release()

	e.click(testUser, customID(verbApply, ps[1].ID))
	deadline := time.Now().Add(3 * time.Second)
	for {
		cur, err := e.st.GetProposal(context.Background(), ps[1].ID)
		if err != nil {
			t.Fatal(err)
		}
		if cur.Status == store.StatusApplied {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("a tap on another item waited for the revision")
		}
		time.Sleep(10 * time.Millisecond)
	}
	release()
	e.bot.Wait()
	contains(t, e.dc.msg(ps[0].DiscordMessageID).Content, "One revised")
}

func TestRefreshPlanDirsKeepsCacheOnError(t *testing.T) {
	e := newPlanEnv(t)
	ctx := context.Background()
	want := []string{"/home/u/homelab", "/home/u/projects/gtd-review"}
	if got := e.bot.refreshPlanDirs(ctx); !slices.Equal(got, want) {
		t.Fatalf("first refresh = %v", got)
	}
	e.pl.mu.Lock()
	e.pl.listErr = errors.New("vm down")
	e.pl.mu.Unlock()
	if got := e.bot.refreshPlanDirs(ctx); !slices.Equal(got, want) {
		t.Fatalf("refresh after a failure = %v, want the cached list", got)
	}
	if got := e.bot.planDirs(ctx); !slices.Equal(got, want) {
		t.Fatalf("planDirs = %v", got)
	}
}
