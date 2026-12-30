package bot

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"

	"github.com/mononendev/gtd-review/internal/proposer"
	"github.com/mononendev/gtd-review/internal/review"
	"github.com/mononendev/gtd-review/internal/store"
	"github.com/mononendev/gtd-review/internal/todoist"
)

// sourceReviewer records the source of every item that is proposed.
type sourceReviewer struct {
	*fakeReviewer
	mu      sync.Mutex
	sources []string
}

func (r *sourceReviewer) ProposeItem(ctx context.Context, c *review.Context, it review.Item, s *proposer.RuleState) (proposer.Proposal, string, error) {
	r.mu.Lock()
	r.sources = append(r.sources, it.Task.ID+":"+it.Input.Source)
	r.mu.Unlock()
	return r.fakeReviewer.ProposeItem(ctx, c, it, s)
}

// setupSomedayData: 30 Someday tasks (the first two are 90+ days old) and nothing else, so phase 2 has no rows.
func (e *env) setupSomedayData() {
	e.todo.projects = []todoist.Project{{ID: "inbox", Name: "Inbox", InboxProject: true}, {ID: "sd", Name: "Someday/Maybe"}}
	for i := range 30 {
		added := day(11, 1).Add(time.Duration(i) * time.Hour)
		switch i {
		case 0:
			added = day(6, 1)
		case 1:
			added = day(7, 1)
		}
		t := todoist.Task{ID: fmt.Sprintf("sd%02d", i), Content: fmt.Sprintf("maybe %02d", i), ProjectID: "sd", AddedAt: added}
		e.todo.open = append(e.todo.open, t)
		e.todo.tasks[t.ID] = t
	}
}

func TestSomedayPhaseListsInChunksOf25AndStaleItems(t *testing.T) {
	e := newEnv(t)
	e.setupSomedayData()
	r := e.startWeekly()
	if e.phase(r.ID) != 3 {
		t.Fatalf("phase = %d", e.phase(r.ID))
	}
	contains(t, strings.Join(e.posted(), "\n"),
		"**Phase 3 · Someday/Maybe** — 30 items. Pick any to activate; tap Done with list when finished.",
		"**Phase 3 · Someday 90+ days** — 2 items: still relevant?")

	lists := e.kindRows(r.ID, store.ProposalSomedayList)
	if len(lists) != 2 || lists[0].RawContent != "Someday/Maybe 1–25 of 30" || lists[1].RawContent != "Someday/Maybe 26–30 of 30" {
		t.Fatalf("list rows = %+v", lists)
	}
	m := e.dc.msg(lists[0].DiscordMessageID)
	contains(t, m.Content, "**Someday/Maybe 1–25 of 30**", "• maybe 00 · since 2026-06-01", "• maybe 02 · since 2026-11-01")
	if selectID(m.Comps) != customID("activate", lists[0].ID) || len(selectOptions(m.Comps)) != 25 {
		t.Fatalf("select = %q with %d options", selectID(m.Comps), len(selectOptions(m.Comps)))
	}
	if got := customIDs(m.Comps[1:]); !slices.Equal(got, []string{"close:" + fmt.Sprint(lists[0].ID) + ":"}) {
		t.Fatalf("row 2 ids = %v", got)
	}
	if got := labels(m.Comps[1:]); !slices.Equal(got, []string{"Done with list"}) {
		t.Fatalf("row 2 labels = %v", got)
	}
	sel := m.Comps[0].(discordgo.ActionsRow).Components[0].(discordgo.SelectMenu)
	if sel.Placeholder != "Activate…" || sel.MinValues == nil || *sel.MinValues != 1 || sel.MaxValues != 25 {
		t.Fatalf("select = %+v", sel)
	}
	if n := len(selectOptions(e.dc.msg(lists[1].DiscordMessageID).Comps)); n != 5 {
		t.Fatalf("second chunk options = %d", n)
	}

	stale := e.kindRows(r.ID, store.ProposalSomedayStale)
	if len(stale) != 2 || stale[0].TodoistTaskID != "sd00" || stale[1].TodoistTaskID != "sd01" {
		t.Fatalf("stale rows = %+v", stale)
	}
	s := e.dc.msg(stale[0].DiscordMessageID)
	contains(t, s.Content, "**maybe 00**", "→ In Someday/Maybe since 2026-06-01 (182 days)")
	if got := labels(s.Comps[:1]); !slices.Equal(got, []string{"Keep", "✔ Complete", "🗑 Delete"}) {
		t.Fatalf("stale buttons = %v", got)
	}
}

func TestSomedayListShowsSubtaskTrees(t *testing.T) {
	e := newEnv(t)
	e.todo.projects = []todoist.Project{{ID: "inbox", Name: "Inbox", InboxProject: true}, {ID: "sd", Name: "Someday/Maybe"}}
	for _, task := range []todoist.Task{
		{ID: "tq", Content: "Taqueria", ProjectID: "sd", AddedAt: day(11, 3)},
		{ID: "pt", Content: "take practice test", ProjectID: "sd", ParentID: "c2", AddedAt: day(11, 2)},
		{ID: "c2", Content: "complete 2 sections", ProjectID: "sd", ParentID: "ck", AddedAt: day(11, 1)},
		{ID: "ck", Content: "Complete CKA", ProjectID: "sd", AddedAt: day(6, 1)},
	} {
		e.todo.open = append(e.todo.open, task)
		e.todo.tasks[task.ID] = task
	}
	r := e.startWeekly()
	lists := e.kindRows(r.ID, store.ProposalSomedayList)
	if len(lists) != 1 {
		t.Fatalf("list rows = %+v", lists)
	}
	m := e.dc.msg(lists[0].DiscordMessageID)
	contains(t, m.Content, strings.Join([]string{
		"• Complete CKA · since 2026-06-01",
		treeListIndent + treeLast + "complete 2 sections · since 2026-11-01",
		treeListIndent + treeGap + treeLast + "take practice test · since 2026-11-02",
		"• Taqueria · since 2026-11-03",
	}, "\n"))
	opts := selectOptions(m.Comps)
	var values []string
	for _, o := range opts {
		values = append(values, o.Value)
	}
	if want := []string{"ck", "c2", "pt", "tq"}; !slices.Equal(values, want) {
		t.Fatalf("option order = %v, want %v", values, want)
	}
	if o := opts[2]; o.Label != "↳ take practice test · since 2026-11-02" || o.Description != "Complete CKA"+treePathSep+"complete 2 sections" {
		t.Fatalf("subtask option = %+v", o)
	}

	stale := e.kindRows(r.ID, store.ProposalSomedayStale)
	if len(stale) != 1 || stale[0].TodoistTaskID != "ck" {
		t.Fatalf("stale rows = %+v", stale)
	}
	contains(t, e.dc.msg(stale[0].DiscordMessageID).Content,
		"**Complete CKA**", "\n"+treeLast+"complete 2 sections\n"+treeGap+treeLast+"take practice test")
}

func TestSomedayMissingProjectCouldNotStart(t *testing.T) {
	e := newEnv(t)
	e.todo.projects = []todoist.Project{{ID: "inbox", Name: "Inbox", InboxProject: true}}
	r := e.startWeekly()
	if e.phase(r.ID) != 2 {
		t.Fatalf("phase = %d", e.phase(r.ID))
	}
	contains(t, strings.Join(e.posted(), "\n"), "⚠️ Phase 3 could not start: project Someday/Maybe not found")
}

func TestActivateProposesOncePerTask(t *testing.T) {
	e := newEnv(t)
	sr := &sourceReviewer{fakeReviewer: e.rv}
	e.bot.rv = sr
	e.setupSomedayData()
	e.rv.props["sd03"] = taskProp("Do the three thing")
	e.rv.props["sd04"] = taskProp("Do the four thing")
	r := e.startWeekly()
	list := e.kindRows(r.ID, store.ProposalSomedayList)[0]

	e.pick(testUser, customID("activate", list.ID), "sd03", "sd04")
	e.bot.Wait()
	contains(t, e.dc.followups[len(e.dc.followups)-1], "Proposing 2 activations…")
	rows := e.kindRows(r.ID, store.ProposalSomedayActivate)
	if len(rows) != 2 || rows[0].TodoistTaskID != "sd03" || rows[1].TodoistTaskID != "sd04" {
		t.Fatalf("activation rows = %+v", rows)
	}
	if want := []string{"sd03:activate", "sd04:activate"}; !slices.Equal(sr.sources, want) {
		t.Fatalf("sources = %v", sr.sources)
	}
	m := e.dc.msg(rows[0].DiscordMessageID)
	contains(t, m.Content, "**maybe 03**", "Do the three thing")
	if got := labels(m.Comps); !slices.Equal(got, []string{"✅ Apply", "✔ Complete", "✏️ Discuss", "🗑 Trash"}) {
		t.Fatalf("activation buttons = %v", got)
	}

	posts := len(e.dc.sentOrder)
	e.pick(testUser, customID("activate", list.ID), "sd03")
	e.bot.Wait()
	if len(e.dc.sentOrder) != posts || len(e.kindRows(r.ID, store.ProposalSomedayActivate)) != 2 || len(sr.sources) != 2 {
		t.Fatal("a second pick of the same task proposed again")
	}

	e.pick(testUser, customID("activate", list.ID), "not-in-list")
	e.bot.Wait()
	contains(t, e.dc.lastFollowup(), "not one of the options")
}

func TestActivateProposerErrorBecomesProblem(t *testing.T) {
	e := newEnv(t)
	e.setupSomedayData()
	e.rv.proposeErr["sd05"] = fmt.Errorf("claude down")
	r := e.startWeekly()
	list := e.kindRows(r.ID, store.ProposalSomedayList)[0]
	e.pick(testUser, customID("activate", list.ID), "sd05")
	e.bot.Wait()
	rows := e.kindRows(r.ID, store.ProposalSomedayActivate)
	if len(rows) != 1 || rows[0].Problem != "proposer error: claude down" {
		t.Fatalf("rows = %+v", rows)
	}
	contains(t, e.dc.msg(rows[0].DiscordMessageID).Content, "❓ proposer error: claude down")
}

func TestDoneWithListAndKeepOnStaleRowsFinishPhase(t *testing.T) {
	e := newEnv(t)
	e.setupSomedayData()
	r := e.startWeekly()
	lists := e.kindRows(r.ID, store.ProposalSomedayList)
	stale := e.kindRows(r.ID, store.ProposalSomedayStale)
	if n, _ := e.st.OpenItemCount(t.Context(), r.ID); n != 4 {
		t.Fatalf("open items = %d", n)
	}
	for _, l := range lists {
		e.click(testUser, closeID(l.ID, ""))
	}
	for _, s := range stale {
		e.click(testUser, closeID(s.ID, store.OutcomeKept))
	}
	e.bot.Wait()
	if n, _ := e.st.OpenItemCount(t.Context(), r.ID); n != 0 {
		t.Fatalf("open items = %d", n)
	}
	if e.phase(r.ID) != 7 {
		t.Fatalf("phase = %d", e.phase(r.ID))
	}
	contains(t, e.dc.msg(lists[0].DiscordMessageID).Content, "✔ done")
	got, _ := e.st.GetProposal(t.Context(), stale[0].ID)
	if got.Outcome != store.OutcomeKept {
		t.Fatalf("stale outcome = %q", got.Outcome)
	}
}

func TestConcurrentActivateOfTheSameTaskProposesOnce(t *testing.T) {
	e := newEnv(t)
	sr := &sourceReviewer{fakeReviewer: e.rv}
	e.bot.rv = sr
	e.setupSomedayData()
	e.rv.props["sd03"] = taskProp("Do the three thing")
	r := e.startWeekly()
	list := e.kindRows(r.ID, store.ProposalSomedayList)[0]
	release := make(chan struct{})
	entered := make(chan struct{}, 2)
	e.rv.onPropose = func() { entered <- struct{}{}; <-release }

	i := &discordgo.Interaction{ID: "i", Token: "tok", Type: discordgo.InteractionMessageComponent,
		Member: &discordgo.Member{User: &discordgo.User{ID: testUser}},
		Data:   discordgo.MessageComponentInteractionData{CustomID: customID("activate", list.ID), Values: []string{"sd03"}}}
	var wg sync.WaitGroup
	wg.Add(1)
	go func() { defer wg.Done(); e.bot.onActivate(t.Context(), i, list.ID) }()
	<-entered // the first call is inside ProposeItem, holding its reservation
	e.bot.onActivate(t.Context(), i, list.ID)
	close(release)
	wg.Wait()
	if len(sr.sources) != 1 || len(e.kindRows(r.ID, store.ProposalSomedayActivate)) != 1 {
		t.Fatalf("proposed %v, rows %d", sr.sources, len(e.kindRows(r.ID, store.ProposalSomedayActivate)))
	}
}
