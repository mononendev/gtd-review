package bot

import (
	"github.com/bwmarrin/discordgo"
	"slices"
	"strings"
	"testing"

	"github.com/mononendev/gtd-review/internal/store"
)

func TestHeaderMentionsOnlyInLiveMode(t *testing.T) {
	for _, live := range []bool{true, false} {
		e := newEnvWith(t, func(c *Config) { c.MentionUser = live })
		e.addItem("t1", "call dentist", taskProp("Call dentist"), "")
		r := e.start()
		posted := e.dc.posted[r.HeaderMessageID]
		allowed := e.dc.msg(r.HeaderMessageID).AllowedMentions
		if allowed == nil {
			t.Fatalf("live=%v: header sent without an allowed-mentions object", live)
		}
		edited := e.dc.msg(r.HeaderMessageID).Content
		if live {
			if !strings.HasSuffix(posted, "\n<@"+testUser+">") || !strings.HasSuffix(edited, "\n<@"+testUser+">") {
				t.Errorf("live header: posted %q, after refresh %q", posted, edited)
			}
			if !slices.Equal(allowed.Users, []string{testUser}) {
				t.Errorf("live allowed users = %v", allowed.Users)
			}
			continue
		}
		if strings.Contains(posted, "<@") || strings.Contains(edited, "<@") {
			t.Errorf("dry-run header mentions: posted %q, after refresh %q", posted, edited)
		}
		if len(allowed.Users) != 0 || len(allowed.Roles) != 0 || allowed.Parse != nil {
			t.Errorf("dry-run allowed mentions = %+v", allowed)
		}
	}
}

func TestRemindMentionsInLiveMode(t *testing.T) {
	for _, live := range []bool{true, false} {
		e := newEnvWith(t, func(c *Config) { c.MentionUser = live })
		if err := e.bot.Remind("thread-1", "⏰ still open"); err != nil {
			t.Fatal(err)
		}
		m := e.lastMsg()
		if live != strings.HasSuffix(m.Content, "\n<@"+testUser+">") || !strings.HasPrefix(m.Content, "⏰ still open") {
			t.Errorf("live=%v: reminder = %q", live, m.Content)
		}
		if live != (len(m.AllowedMentions.Users) == 1) {
			t.Errorf("live=%v: allowed users = %v", live, m.AllowedMentions.Users)
		}
	}
}

func TestCloseTapClosesOnce(t *testing.T) {
	e := newEnv(t)
	e.addItem("t1", "call dentist", taskProp("Call dentist"), "")
	e.addItem("t2", "buy milk", taskProp("Buy milk"), "")
	r := e.start()
	p := e.proposals(r.ID)[0]

	e.click(testUser, closeID(p.ID, store.OutcomeKept))
	e.bot.Wait()
	got, err := e.st.GetProposal(t.Context(), p.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != store.StatusApplied || got.Outcome != store.OutcomeKept {
		t.Fatalf("after close: status %q outcome %q", got.Status, got.Outcome)
	}
	m := e.dc.msg(p.DiscordMessageID)
	contains(t, m.Content, "✔ kept")
	if len(m.Comps) != 0 {
		t.Fatalf("closed item kept its buttons: %v", labels(m.Comps))
	}
	events := len(e.dc.events)

	e.click(testUser, closeID(p.ID, store.OutcomeKept))
	e.bot.Wait()
	if n := len(e.dc.events); n != events+1 { // only the acknowledgement
		t.Fatalf("second tap changed messages: %v", e.dc.events[events:])
	}
	if counts, _ := e.st.OutcomeCounts(t.Context(), r.ID); counts[store.OutcomeKept] != 1 {
		t.Fatalf("outcome counts = %v", counts)
	}
}

func TestCloseTapUnknownOutcomeRefused(t *testing.T) {
	e := newEnv(t)
	e.addItem("t1", "call dentist", taskProp("Call dentist"), "")
	r := e.start()
	p := e.proposals(r.ID)[0]
	e.click(testUser, customID(verbClose, p.ID, "bogus"))
	e.bot.Wait()
	contains(t, e.dc.lastFollowup(), "Unknown close action.")
	if got, _ := e.st.GetProposal(t.Context(), p.ID); got.Status != store.StatusProposed {
		t.Fatalf("status = %q", got.Status)
	}
}

func TestPhasesOfPanicsOnGap(t *testing.T) {
	const kind = "gap-test"
	registerPhase(kind, 1, phase{name: "one"})
	registerPhase(kind, 3, phase{name: "three"})
	defer delete(reviewPhases, kind)
	defer func() {
		if recover() == nil {
			t.Fatal("phasesOf did not panic on a gap")
		}
	}()
	phasesOf(kind)
}

func noMentions(a *discordgo.MessageAllowedMentions) bool {
	return a != nil && len(a.Users) == 0 && len(a.Roles) == 0 && len(a.Parse) == 0 && !a.RepliedUser
}

func TestEditsAndFollowupsNeverParseMentions(t *testing.T) {
	e := newEnvWith(t, func(c *Config) { c.MentionUser = true })
	e.addItem("t1", "@everyone <@999>", taskProp("@everyone <@999>"), "")
	e.addItem("t2", "buy milk", taskProp("Buy milk"), "")
	r := e.start()
	p := e.proposals(r.ID)[0]

	e.click(testUser, closeID(p.ID, store.OutcomeKept))
	e.bot.Wait()
	e.click(testUser, closeID(99999, store.OutcomeKept)) // an unknown item: the bot answers with a follow-up
	e.bot.Wait()

	if a := e.dc.editMentions[p.DiscordMessageID]; !noMentions(a) {
		t.Errorf("item edit allowed mentions = %+v", a)
	}
	if a := e.dc.editMentions[r.HeaderMessageID]; a == nil || !slices.Equal(a.Users, []string{testUser}) || len(a.Parse) != 0 {
		t.Errorf("header edit allowed mentions = %+v, want only the user", a)
	}
	if len(e.dc.followupMentions) == 0 {
		t.Fatal("no follow-up was sent")
	}
	for _, a := range e.dc.followupMentions {
		if !noMentions(a) {
			t.Errorf("follow-up allowed mentions = %+v", a)
		}
	}
}
