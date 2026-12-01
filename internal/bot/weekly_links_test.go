package bot

import (
	"strings"
	"testing"

	"github.com/bwmarrin/discordgo"

	"github.com/mononendev/gtd-review/internal/apply"
	"github.com/mononendev/gtd-review/internal/store"
	"github.com/mononendev/gtd-review/internal/todoist"
	"github.com/mononendev/gtd-review/internal/vault"
)

func (e *env) linksReport() vault.LinkReport {
	return vault.LinkReport{
		Scanned: []string{"10-Resources/Dev/New Thing.md", "10-Resources/Car/Belt.md", "10-Resources/Dev/Lone.md"},
		Edits: []vault.NoteEdits{{Path: "10-Resources/Dev/New Thing.md", Edits: []vault.LinkEdit{
			{Start: 5, End: 9, Old: "Ceph", New: "[[Ceph]]", Why: "mention"},
			{Start: 20, End: 30, Old: "Photosort", New: "[[Photosort]]", Why: "mention"},
			{Start: 40, End: 50, Old: "[[Belt]]", New: "[[Serpentine Belt Repair|Belt]]", Why: "dead"},
		}}},
		Orphans: []vault.Orphan{
			{Path: "10-Resources/Dev/New Thing.md", Name: "New Thing", Auto: true,
				Hubs: []vault.LinkOption{{Path: "10-Resources/Dev/Dev Overview.md", Name: "Dev Overview"}}},
			{Path: "10-Resources/Dev/Lone.md", Name: "Lone", Hubs: []vault.LinkOption{
				{Path: "10-Resources/Dev/A Index.md", Name: "A Index"}, {Path: "10-Resources/Dev/B Index.md", Name: "B Index"}}},
		},
		Dead: []vault.DeadLink{{Path: "10-Resources/Car/Belt.md", Old: "[[Clients]]",
			Link: vault.WikiLink{Start: 3, End: 17, Target: "Clients"}, Options: []vault.LinkOption{
				{Path: "Projects/Clients Overview.md", Name: "Clients Overview"},
				{Path: "Projects/Clients Notes.md", Name: "Clients Notes"}}}},
	}
}

func (e *env) emptyInboxWeekly() store.Review {
	e.todo.projects = []todoist.Project{{ID: "inbox", Name: "Inbox", InboxProject: true}, {ID: "sd", Name: "Someday/Maybe"}}
	return e.startWeekly()
}

func TestVaultLinksAppliesUnambiguousFixesAndAsksTheRest(t *testing.T) {
	e := newEnv(t)
	e.rv.links = e.linksReport()
	r := e.emptyInboxWeekly()

	// No tap: the link edit and the hub link were applied.
	reqs := e.ap.requests()
	if len(reqs) != 2 || reqs[0].Kind != apply.KindLinkEdit || reqs[1].Kind != apply.KindLinkFrom ||
		reqs[1].NotePath != "10-Resources/Dev/Dev Overview.md" {
		t.Fatalf("auto requests = %+v", reqs)
	}
	var summaries int
	for _, p := range e.posted() {
		if strings.Contains(p, "🔗 linked") {
			summaries++
			contains(t, p, "linked 2 mentions, fixed 1 dead link, linked 1 new note from their hub",
				"• 10-Resources/Dev/New Thing.md: [[Ceph]], [[Photosort]], [[Serpentine Belt Repair|Belt]]")
		}
	}
	if summaries != 1 {
		t.Fatalf("summary lines = %d", summaries)
	}
	contains(t, strings.Join(e.posted(), "\n"), "**Phase 6 · Vault links** — checked 3 notes changed in the last 7 days.")

	dead := e.kindRows(r.ID, store.ProposalDeadLink)
	orph := e.kindRows(r.ID, store.ProposalOrphanNote)
	if len(dead) != 1 || len(orph) != 2 { // the auto orphan has a closed row without a message
		t.Fatalf("rows: dead %d orphan %d", len(dead), len(orph))
	}
	if orph[0].DiscordMessageID != "" || orph[0].Status != store.StatusApplied {
		t.Fatalf("auto orphan row = %+v", orph[0])
	}
	if got := selectID(e.dc.msg(dead[0].DiscordMessageID).Comps); got != customID(verbRelink, dead[0].ID) {
		t.Fatalf("dead link select = %q", got)
	}
	if got := selectID(e.dc.msg(orph[1].DiscordMessageID).Comps); got != customID(verbLinkFrom, orph[1].ID) {
		t.Fatalf("orphan select = %q", got)
	}
	if e.phase(r.ID) != 6 {
		t.Fatalf("phase = %d, want 6 while rows are open", e.phase(r.ID))
	}

	// A value that is no option index is refused.
	e.pick(testUser, customID(verbRelink, dead[0].ID), "2")
	e.bot.Wait()
	contains(t, e.dc.lastFollowup(), "not one of the options")
	if len(e.ap.requests()) != 2 {
		t.Fatal("a foreign option was applied")
	}

	e.pick(testUser, customID(verbRelink, dead[0].ID), "1")
	e.bot.Wait()
	reqs = e.ap.requests()
	last := reqs[len(reqs)-1]
	if len(reqs) != 3 || last.Kind != apply.KindRelink || last.NotePath != "Projects/Clients Notes.md" || last.ProposalID != dead[0].ID {
		t.Fatalf("relink request = %+v", reqs)
	}
	if e.phase(r.ID) != 6 {
		t.Fatal("phase moved with an orphan row open")
	}

	e.click(testUser, closeID(orph[1].ID, store.OutcomeSkipped))
	e.bot.Wait()
	if e.phase(r.ID) != 7 {
		t.Fatalf("phase = %d, want 7", e.phase(r.ID))
	}
	if _, ok := e.sentContaining("Phase 7 · Brain dump"); !ok {
		t.Fatal("no brain dump heading")
	}
}

func TestVaultLinksFailedAutoFixStaysOpenWithRetry(t *testing.T) {
	e := newEnv(t)
	e.rv.links = vault.LinkReport{
		Scanned: []string{"a.md"},
		Edits:   []vault.NoteEdits{{Path: "10-Resources/a.md", Edits: []vault.LinkEdit{{Old: "x", New: "[[x]]", Why: "mention"}}}},
	}
	e.ap.failKind = apply.KindLinkEdit
	r := e.emptyInboxWeekly()

	rows := e.kindRows(r.ID, store.ProposalLinkEdit)
	if len(rows) != 1 || rows[0].Status != store.StatusFailed || rows[0].DiscordMessageID == "" {
		t.Fatalf("rows = %+v", rows)
	}
	m := e.dc.msg(rows[0].DiscordMessageID)
	var retry bool
	for _, c := range m.Comps {
		for _, x := range c.(discordgo.ActionsRow).Components {
			if b, ok := x.(discordgo.Button); ok && b.CustomID == retryID(rows[0].ID, apply.KindLinkEdit, "") {
				retry = true
			}
		}
	}
	if !retry {
		t.Fatalf("no Retry button: %+v", m.Comps)
	}
	if _, ok := e.sentContaining("· ❌ 1 failed"); !ok {
		t.Fatal("summary does not count the failure")
	}
	if e.phase(r.ID) != 6 {
		t.Fatalf("phase = %d, want 6 while the failed row is open", e.phase(r.ID))
	}
}

func TestVaultLinksNothingToFixAdvancesAndDryRunSaysSo(t *testing.T) {
	e := newEnv(t)
	e.rv.links = vault.LinkReport{Scanned: []string{"a.md"}, More: 3}
	r := e.emptyInboxWeekly()
	contains(t, strings.Join(e.posted(), "\n"), "**Phase 6 · Vault links** — 1 note changed in the last 7 days; no link fixes (3 more not checked).")
	if e.phase(r.ID) != 7 {
		t.Fatalf("phase = %d", e.phase(r.ID))
	}

	e2 := newEnv(t)
	e2.ap.dry = true
	e2.rv.links = vault.LinkReport{Edits: []vault.NoteEdits{{Path: "10-Resources/a.md", Edits: []vault.LinkEdit{{Old: "x", New: "[[x]]", Why: "mention"}}}}}
	e2.emptyInboxWeekly()
	if _, ok := e2.sentContaining("🧪 dry-run: would link 1 mention, fix 0 dead links, link 0 new notes from their hub"); !ok {
		t.Fatalf("no dry-run summary in %q", e2.posted())
	}
}
