package bot

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/bwmarrin/discordgo"

	"github.com/mononendev/gtd-review/internal/proposer"
)

func newDMEnv(t *testing.T) *env {
	return newEnvWith(t, func(c *Config) { c.DM, c.ChannelID = true, "" })
}

// dmCommand is a slash command typed in the DM: the interaction carries User, not Member.
func (e *env) dmCommand(name string) {
	e.bot.HandleInteraction(&discordgo.InteractionCreate{Interaction: &discordgo.Interaction{
		ID: "i-" + name, Token: "tok", Type: discordgo.InteractionApplicationCommand, ChannelID: testDM,
		User: &discordgo.User{ID: testUser},
		Data: discordgo.ApplicationCommandInteractionData{Name: name},
	}})
	e.bot.Wait()
}

func TestDMSetupOpensDMAndRegistersGlobalDMCommands(t *testing.T) {
	e := newDMEnv(t)
	if !slices.Equal(e.dc.dmFor, []string{testUser}) {
		t.Fatalf("DM opened for %v", e.dc.dmFor)
	}
	if e.dc.channelCalls != 0 {
		t.Fatal("guild discovery ran in DM mode")
	}
	if e.dc.appID != "app-1/" {
		t.Fatalf("commands registered for %q, want the global scope", e.dc.appID)
	}
	if len(e.dc.cmds) != 2 {
		t.Fatalf("commands = %+v", e.dc.cmds)
	}
	for _, c := range e.dc.cmds {
		if c.Contexts == nil || !slices.Equal(*c.Contexts, []discordgo.InteractionContextType{discordgo.InteractionContextBotDM}) {
			t.Errorf("%s contexts = %v", c.Name, c.Contexts)
		}
		if c.IntegrationTypes == nil || !slices.Equal(*c.IntegrationTypes, []discordgo.ApplicationIntegrationType{
			discordgo.ApplicationIntegrationGuildInstall, discordgo.ApplicationIntegrationUserInstall}) {
			t.Errorf("%s integration types = %v", c.Name, c.IntegrationTypes)
		}
	}
}

func TestThreadSetupKeepsGuildCommands(t *testing.T) {
	e := newEnv(t)
	if e.dc.channelCalls != 1 || len(e.dc.dmFor) != 0 || e.dc.appID != "app-1/"+testGuild {
		t.Fatalf("channel calls %d, DMs %v, scope %q", e.dc.channelCalls, e.dc.dmFor, e.dc.appID)
	}
	for _, c := range e.dc.cmds {
		if c.Contexts != nil || c.IntegrationTypes != nil {
			t.Errorf("%s has DM scoping in thread mode", c.Name)
		}
	}
}

func TestDMPlanCommandIsScopedToo(t *testing.T) {
	pl := &fakePlanner{dirs: []string{"/d"}}
	e := newEnvWith(t, func(c *Config) { c.DM, c.ChannelID, c.Planner = true, "", pl })
	var plan *discordgo.ApplicationCommand
	for _, c := range e.dc.cmds {
		if c.Name == cmdPlan {
			plan = c
		}
	}
	if plan == nil || plan.Contexts == nil {
		t.Fatalf("commands = %+v", e.dc.cmds)
	}
}

func TestIntentsPerMode(t *testing.T) {
	thread, dm := intents(false), intents(true)
	if thread&discordgo.IntentsGuildMessages == 0 || thread&discordgo.IntentsDirectMessages != 0 {
		t.Errorf("thread intents = %b", thread)
	}
	if dm&discordgo.IntentsDirectMessages == 0 {
		t.Errorf("dm intents lack DirectMessages: %b", dm)
	}
	if thread&discordgo.IntentMessageContent == 0 {
		t.Error("thread mode needs the message content intent")
	}
	if dm&discordgo.IntentMessageContent != 0 {
		t.Error("DM content arrives without the privileged intent")
	}
}

func TestDMReviewPostsHeaderAndItemsInTheDM(t *testing.T) {
	e := newDMEnv(t)
	e.todo.overdue = 2
	e.addItem("t1", "call dentist", taskProp("Call dentist"), "")
	e.addItem("t2", "water plants", prop(proposer.ActionDoNow), "")
	r := e.start()

	if len(e.dc.threads) != 0 || e.dc.countEvents("thread") != 0 {
		t.Fatalf("DM mode started a thread: %+v", e.dc.threads)
	}
	if r.DiscordThreadID != testDM || r.HeaderMessageID == "" || e.dc.sentOrder[0] != r.HeaderMessageID || len(e.dc.sentOrder) != 3 {
		t.Fatalf("review = %+v, sent = %v", r, e.dc.sentOrder)
	}
	for _, id := range e.dc.sentOrder {
		if e.dc.msg(id).Channel != testDM {
			t.Errorf("message %s went to %s", id, e.dc.msg(id).Channel)
		}
	}
	// the first line of the header is what thread mode uses as the thread name
	first, rest, _ := strings.Cut(e.dc.posted[r.HeaderMessageID], "\n")
	if first != "📥 Review — Mon 30 Nov · Inbox 2 · Overdue 2" || rest != "Proposing 2 items…" {
		t.Fatalf("header when posted = %q", e.dc.posted[r.HeaderMessageID])
	}
	ps := e.proposals(r.ID)
	for i, p := range ps {
		if p.DiscordMessageID != e.dc.sentOrder[i+1] {
			t.Errorf("item %d message = %s", i, p.DiscordMessageID)
		}
	}
	// the header keeps a title line when it is refreshed with live counts
	h := e.dc.msg(r.HeaderMessageID)
	contains(t, h.Content, "📥 Review — Mon 30 Nov\n", "**Inbox review** · 2 items")
	if got := labels(h.Comps); !slices.Equal(got, []string{"✅ Apply all confident (1)", "Next phase", "Done"}) {
		t.Fatalf("header buttons = %v", got)
	}
}

func TestDMRepliesRouteAndFreeTextGetsTheHint(t *testing.T) {
	e := newDMEnv(t)
	e.addItem("t1", "call dentist", taskProp("Call dentist"), "")
	e.rv.revision = taskProp("Call the dentist")
	r := e.start()
	p := e.proposals(r.ID)[0]

	e.say(testUser, testDM, "make it Call the dentist", p.DiscordMessageID)
	e.bot.Wait()
	if len(e.rv.reviseCalls) != 1 || e.rv.reviseCalls[0].Message != "make it Call the dentist" {
		t.Fatalf("revise calls = %+v", e.rv.reviseCalls)
	}

	before := len(e.dc.sentOrder)
	e.say(testUser, testDM, "hello", "")
	e.bot.Wait()
	if len(e.dc.sentOrder) != before+1 {
		t.Fatalf("no hint for free text in the DM")
	}
	hint := e.dc.msg(e.dc.sentOrder[before])
	if hint.Channel != testDM || hint.Content != freeTextHint {
		t.Fatalf("hint = %+v", hint)
	}

	// Discuss arms the next free message
	e.click(testUser, customID(verbDiscuss, p.ID))
	e.bot.Wait()
	e.say(testUser, testDM, "another change", "")
	e.bot.Wait()
	if len(e.rv.reviseCalls) != 2 {
		t.Fatalf("revise calls after Discuss = %d", len(e.rv.reviseCalls))
	}
	// a message in some other channel is not a review message
	n := len(e.dc.sentOrder)
	e.say(testUser, "elsewhere", "hello", "")
	e.bot.Wait()
	if len(e.dc.sentOrder) != n {
		t.Fatal("answered in a channel that is not the DM")
	}
}

func TestReviewLinkFormatPerMode(t *testing.T) {
	e := newDMEnv(t)
	e.addItem("t1", "call dentist", taskProp("Call dentist"), "")
	e.dmCommand(cmdReview)
	r, ok, err := e.st.OpenReview(context.Background())
	if err != nil || !ok {
		t.Fatalf("open review: %v %v", ok, err)
	}
	want := "https://discord.com/channels/@me/" + testDM + "/" + r.HeaderMessageID
	contains(t, e.dc.lastFollowup(), "Review started: "+want)
	e.dmCommand(cmdReview)
	contains(t, e.dc.lastFollowup(), "A review is already open: "+want)
	e.dmCommand(cmdReviewStatus)
	contains(t, e.dc.lastFollowup(), "Open review: "+want+" · 1 open items")

	e = newEnv(t)
	e.addItem("t1", "call dentist", taskProp("Call dentist"), "")
	e.command(testUser, cmdReview)
	e.bot.Wait()
	r, _, _ = e.st.OpenReview(context.Background())
	contains(t, e.dc.lastFollowup(), "Review started: https://discord.com/channels/"+testGuild+"/"+r.DiscordThreadID)
}

func TestSetupClearsTheOtherModesCommands(t *testing.T) {
	// thread mode: the global commands go
	e := newEnv(t)
	if !slices.Equal(e.dc.overwrites, []string{"app-1/" + testGuild, "app-1/"}) || !slices.Equal(e.dc.cleared, []string{"app-1/"}) {
		t.Fatalf("thread mode overwrites = %v cleared = %v", e.dc.overwrites, e.dc.cleared)
	}
	// dm mode with the old channel still configured: that guild's commands go
	e = newEnvWith(t, func(c *Config) { c.DM = true })
	if !slices.Equal(e.dc.overwrites, []string{"app-1/", "app-1/" + testGuild}) || !slices.Equal(e.dc.cleared, []string{"app-1/" + testGuild}) {
		t.Fatalf("dm mode overwrites = %v cleared = %v", e.dc.overwrites, e.dc.cleared)
	}
	// dm mode without a channel: nothing to find, nothing cleared
	e = newDMEnv(t)
	if !slices.Equal(e.dc.overwrites, []string{"app-1/"}) || len(e.dc.cleared) != 0 {
		t.Fatalf("dm mode without channel overwrites = %v cleared = %v", e.dc.overwrites, e.dc.cleared)
	}
}

func TestDMHeaderFailureClosesTheReviewAndNamesTheCause(t *testing.T) {
	cases := []struct {
		name string
		err  error
		hint bool
	}{
		{"cannot DM", &discordgo.RESTError{Message: &discordgo.APIErrorMessage{Code: discordgo.ErrCodeCannotSendMessagesToThisUser}}, true},
		{"missing access", &discordgo.RESTError{Message: &discordgo.APIErrorMessage{Code: discordgo.ErrCodeMissingAccess}}, true},
		{"other", &discordgo.RESTError{Message: &discordgo.APIErrorMessage{Code: 50035}}, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := newDMEnv(t)
			e.addItem("t1", "call dentist", taskProp("Call dentist"), "")
			e.dc.sendErr = c.err
			_, err := e.bot.StartReview(context.Background(), "manual")
			if err == nil || strings.Contains(err.Error(), "bot cannot DM user "+testUser+": share a server with the bot") != c.hint {
				t.Fatalf("error = %v", err)
			}
			if _, ok, oerr := e.st.OpenReview(context.Background()); oerr != nil || ok {
				t.Fatalf("a review stayed open: %v %v", ok, oerr)
			}
			if len(e.dc.sentOrder) != 0 {
				t.Fatalf("messages sent: %v", e.dc.sentOrder)
			}
			// the next review can start
			e.dc.sendErr = nil
			if _, err := e.bot.StartReview(context.Background(), "manual"); err != nil {
				t.Fatalf("second review: %v", err)
			}
		})
	}
}
