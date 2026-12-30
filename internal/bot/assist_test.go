package bot

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/bwmarrin/discordgo"

	"github.com/mononendev/gtd-review/internal/apply"
	"github.com/mononendev/gtd-review/internal/assist"
	"github.com/mononendev/gtd-review/internal/plansession"
	"github.com/mononendev/gtd-review/internal/proposer"
	"github.com/mononendev/gtd-review/internal/store"
	"github.com/mononendev/gtd-review/internal/todoist"
)

func assistTask(title, offer string) proposer.Proposal {
	p := taskProp(title)
	p.Assist = &offer
	return p
}

func (e *env) assistCommand(command string, opts ...*discordgo.ApplicationCommandInteractionDataOption) {
	e.bot.HandleInteraction(&discordgo.InteractionCreate{Interaction: &discordgo.Interaction{
		ID: "i-assist", Token: "tok", Type: discordgo.InteractionApplicationCommand, ChannelID: testChannel,
		Member: &discordgo.Member{User: &discordgo.User{ID: testUser}},
		Data:   discordgo.ApplicationCommandInteractionData{Name: command, Options: opts},
	}})
	e.bot.Wait()
}

func strOpt(name, v string) *discordgo.ApplicationCommandInteractionDataOption {
	return &discordgo.ApplicationCommandInteractionDataOption{Name: name, Type: discordgo.ApplicationCommandOptionString, Value: v}
}

func TestAssistButtonShowsOnlyWithAnAssistOffer(t *testing.T) {
	e := newPlanEnv(t)
	e.addItem("t1", "find cardiologist", assistTask("Find cardiologist", "Find 3 cardiologists near you"), "")
	e.addItem("t2", "plan garden", taskProp("Plan garden"), "")
	e.addItem("t3", "trash", prop(proposer.ActionTrash), "")
	r := e.start()
	ps := e.proposals(r.ID)

	m := e.dc.msg(ps[0].DiscordMessageID)
	contains(t, m.Content, "🤖 Find 3 cardiologists near you")
	if len(m.Comps) != 2 || !slices.Equal(labels(m.Comps[1:]), []string{"🧭 Plan in omp", "🤖 Assist"}) {
		t.Fatalf("rows = %v", buttonLabels(m.Comps))
	}
	if got := len(m.Comps[0].(discordgo.ActionsRow).Components); got != 5 {
		t.Errorf("first row holds %d buttons", got)
	}
	if got := findButton(m.Comps, verbAssist+":"); got != customID(verbAssist, ps[0].ID) {
		t.Errorf("assist custom id = %q", got)
	}
	for _, p := range ps[1:] {
		if m := e.dc.msg(p.DiscordMessageID); findButton(m.Comps, verbAssist+":") != "" || strings.Contains(m.Content, "🤖") {
			t.Errorf("%s: rows = %v", p.RawContent, buttonLabels(m.Comps))
		}
	}
}

func TestAssistTapFilesLaunchesAndComments(t *testing.T) {
	e := newPlanEnv(t)
	e.todo.projects = nil
	e.addItem("t1", "find cardiologist", assistTask("Find cardiologist", "Find 3 cardiologists near you"), "")
	r := e.start()
	p := e.proposals(r.ID)[0]

	e.click(testUser, customID(verbAssist, p.ID))
	e.bot.Wait()

	if reqs := e.ap.requests(); len(reqs) != 1 || reqs[0].Kind != apply.KindApply || reqs[0].ProposalID != p.ID {
		t.Fatalf("apply requests = %+v", reqs)
	}
	got := e.pl.launched()
	if len(got) != 1 {
		t.Fatalf("launches = %+v", got)
	}
	l, err := e.st.GetLaunch(context.Background(), got[0].LaunchID)
	if err != nil || l.Kind != store.LaunchKindAssist || l.TodoistTaskID != "t1" || l.DiscordChannelID != r.DiscordThreadID || !l.RelayOpen {
		t.Fatalf("launch = %+v, %v", l, err)
	}
	if got[0].Kind != "assist" || got[0].Dir != "" || got[0].Title != "assist: Find 3 cardiologists near you" {
		t.Fatalf("request = %+v", got[0])
	}
	contains(t, got[0].Prompt, "Find 3 cardiologists near you", "https://app.todoist.com/app/task/t1", assist.ProfileNotePath)
	if c := e.ap.comments(); len(c) != 1 || !strings.HasPrefix(c[0], "omp assist session started 2026-11-30 07:30 (tern session gtd-review, tab 3)") {
		t.Fatalf("comments = %q", c)
	}
	m := e.dc.msg(l.DiscordMessageID)
	contains(t, m.Content, "🤖 Assist session started · tern session gtd-review, tab 3 · https://tern.example",
		"reply to a question to answer it", "🛰 The session can message this channel.", "commented")
	contains(t, e.dc.msg(p.DiscordMessageID).Content, "✅ applied")
	if rev, _ := e.st.GetReview(context.Background(), r.ID); rev.Phase != 2 {
		t.Errorf("the review did not move on: phase %d", rev.Phase)
	}
}

func TestAssistDoubleTapIsRefused(t *testing.T) {
	e := newPlanEnv(t)
	e.addItem("t1", "big thing", func() proposer.Proposal {
		p := projectProp("Big thing")
		p.Assist = new("Compare three options")
		return p
	}(), "")
	r := e.start()
	p := e.proposals(r.ID)[0]
	e.click(testUser, customID(verbAssist, p.ID))
	e.bot.Wait()
	e.click(testUser, customID(verbAssist, p.ID))
	e.bot.Wait()
	if len(e.pl.launched()) != 1 {
		t.Fatalf("launches = %d", len(e.pl.launched()))
	}
	contains(t, e.dc.lastFollowup(), "An assist session for this task is already running.")
}

func TestAssistTapRefusedWithoutAnOffer(t *testing.T) {
	e := newPlanEnv(t)
	e.addItem("t1", "plan garden", taskProp("Plan garden"), "")
	r := e.start()
	p := e.proposals(r.ID)[0]
	e.click(testUser, customID(verbAssist, p.ID))
	e.bot.Wait()
	if len(e.pl.launched()) != 0 {
		t.Fatal("launched without an offer")
	}
	contains(t, e.dc.lastFollowup(), "Assist is for task and project items with an assist suggestion.")
}

func TestAssistCommand(t *testing.T) {
	e := newPlanEnv(t)
	e.todo.tasks["t9"] = todoist.Task{ID: "t9", Content: "find cardiologist", Description: "for mom", ProjectID: "inbox"}

	e.assistCommand(cmdAssist, strOpt(optTask, "nope"))
	contains(t, e.dc.msg(e.dc.public[0]).Content, "🤖 No open task with that ID: pick one from the list.")
	if last := e.dc.acks[len(e.dc.acks)-1]; last.Data != nil && last.Data.Flags != 0 {
		t.Fatalf("/assist must defer publicly: %+v", last)
	}
	if len(e.pl.launched()) != 0 {
		t.Fatal("launched for an unknown task")
	}

	e.assistCommand(cmdAssist, strOpt(optTask, "t9"))
	got := e.pl.launched()
	if len(got) != 1 || got[0].Kind != "assist" || got[0].Dir != "" {
		t.Fatalf("launches = %+v", got)
	}
	contains(t, got[0].Prompt, "find cardiologist", "for mom", "https://app.todoist.com/app/task/t9")
	l, err := e.st.GetLaunch(context.Background(), got[0].LaunchID)
	if err != nil || l.Request != "find cardiologist" || l.DiscordChannelID != testChannel || l.ProposalID != nil || l.DiscordMessageID != e.dc.public[1] {
		t.Fatalf("launch = %+v, %v", l, err)
	}
	contains(t, e.dc.msg(e.dc.public[1]).Content, "🤖 Assist session started · tern session gtd-review, tab 3")

	e.assistCommand(cmdAssist, strOpt(optTask, "t9"), strOpt(optRequest, "in-network"))
	contains(t, e.dc.msg(e.dc.public[2]).Content, "🤖 An assist session for this task is already running.")
	if len(e.pl.launched()) != 1 {
		t.Fatal("a second session started for the same task")
	}

	e.todo.tasks["t10"] = todoist.Task{ID: "t10", Content: "buy milk"}
	e.assistCommand(cmdAssist, strOpt(optTask, "t10"), strOpt(optRequest, "find the cheapest dairy"))
	if got := e.pl.launched(); len(got) != 2 || !strings.Contains(got[1].Prompt, "find the cheapest dairy") {
		t.Fatalf("launches = %+v", got)
	}
}

func TestAssistAutocomplete(t *testing.T) {
	e := newPlanEnv(t)
	e.todo.tasks["t1"] = todoist.Task{ID: "t1", Content: "find cardiologist", ParentID: "p"}
	e.todo.tasks["t2"] = todoist.Task{ID: "t2", Content: "buy milk"}
	e.todo.open = []todoist.Task{{ID: "p", Content: "health"}, e.todo.tasks["t1"]}
	ac := func(typed string) []*discordgo.ApplicationCommandOptionChoice {
		e.bot.HandleInteraction(&discordgo.InteractionCreate{Interaction: &discordgo.Interaction{
			ID: "i-ac", Token: "tok", Type: discordgo.InteractionApplicationCommandAutocomplete, ChannelID: testChannel,
			Member: &discordgo.Member{User: &discordgo.User{ID: testUser}},
			Data: discordgo.ApplicationCommandInteractionData{Name: cmdAssist, Options: []*discordgo.ApplicationCommandInteractionDataOption{
				{Name: optTask, Type: discordgo.ApplicationCommandOptionString, Value: typed, Focused: true},
			}},
		}})
		a := e.dc.acks[len(e.dc.acks)-1]
		if a.Type != discordgo.InteractionApplicationCommandAutocompleteResult {
			t.Fatalf("response type = %v", a.Type)
		}
		return a.Data.Choices
	}
	if got := ac("ca"); len(got) != 0 || len(e.todo.searches) != 0 {
		t.Fatalf("short input searched: %v %v", got, e.todo.searches)
	}
	got := ac("cardio")
	if len(got) != 1 || got[0].Name != "health"+treePathSep+"find cardiologist" || got[0].Value != "t1" {
		t.Fatalf("choices = %+v", got)
	}
	ac("card&io|(l)")
	if want := "card io  l"; e.todo.searches[len(e.todo.searches)-1] != want {
		t.Errorf("search = %q, want %q", e.todo.searches[len(e.todo.searches)-1], want)
	}
}

// ---- assist results ----

const fullResult = `{"summary":"Dr. Lee is in network.","note":{"path":"10-Resources/Health/Cardiologists.md","mode":"create","title":"Cardiologists","body":"- Dr. Lee","link_from":null},"comment":"see the note","subtasks":["Call Dr. Lee"],"profile_facts":["ZIP: 78701"]}`

func resultMsg(launchID int64, id, result string) plansession.RelayMessage {
	m := relayMsg(launchID, id, "result", "Dr. Lee is in network.")
	m.Result = []byte(result)
	return m
}

func TestAssistResultIsPostedWithApplyAndDiscard(t *testing.T) {
	e := newPlanEnv(t)
	l := e.openRelay("t1", "find cardiologist")
	e.pl.pollMsgs = [][]plansession.RelayMessage{{resultMsg(l.ID, "01", fullResult)}}
	e.poll()

	msgID := e.lastSentID()
	m := e.dc.msg(msgID)
	if m.Channel != relayChannel || m.Ref == nil || m.Ref.MessageID != l.DiscordMessageID {
		t.Fatalf("message = %+v", m)
	}
	contains(t, m.Content, "🤖 **find cardiologist**", "Dr. Lee is in network.", "→ note: create 10-Resources/Health/Cardiologists.md",
		"→ Todoist comment", "→ subtasks: Call Dr. Lee", "→ profile: 1 facts → "+assist.ProfileNotePath)
	if got := buttonLabels(m.Comps); !slices.Equal(got, []string{"✅ Apply", "🗑 Discard"}) {
		t.Fatalf("buttons = %v", got)
	}
	p, err := e.st.ProposalByMessage(context.Background(), msgID)
	if err != nil || p.Kind != store.ProposalAssistResult || p.ReviewID != 0 || p.TodoistTaskID != "t1" || !strings.Contains(string(p.Proposal), "Dr. Lee is in network.") {
		t.Fatalf("proposal = %+v, %v", p, err)
	}
	if cur, _ := e.st.GetLaunch(context.Background(), l.ID); cur.RelayOpen {
		t.Fatal("the relay is still open after the result")
	}

	e.clickIn(relayChannel, msgID, customID(verbApply, p.ID))
	e.bot.Wait()
	if reqs := e.ap.requests(); len(reqs) != 1 || reqs[0].Kind != apply.KindApply || reqs[0].ProposalID != p.ID {
		t.Fatalf("apply requests = %+v", reqs)
	}
	if m := e.dc.msg(msgID); !strings.Contains(m.Content, "✅ applied") || len(m.Comps) != 0 {
		t.Fatalf("after apply: %+v", m)
	}
}

func TestAssistResultDiscardDryRunFailureAndRetry(t *testing.T) {
	e := newPlanEnv(t)
	ctx := context.Background()
	l := e.openRelay("t1", "find cardiologist")
	e.pl.pollMsgs = [][]plansession.RelayMessage{{resultMsg(l.ID, "01", fullResult)}}
	e.poll()
	msgID := e.lastSentID()
	p, _ := e.st.ProposalByMessage(ctx, msgID)

	e.clickIn(relayChannel, msgID, customID(verbTrash, p.ID))
	e.bot.Wait()
	if reqs := e.ap.requests(); len(reqs) != 1 || reqs[0].Kind != apply.KindTrash {
		t.Fatalf("apply requests = %+v", reqs)
	}
	if m := e.dc.msg(msgID); !strings.Contains(m.Content, "🗑 discarded") || len(m.Comps) != 0 {
		t.Fatalf("after discard: %+v", m)
	}

	e = newPlanEnv(t)
	l = e.openRelay("t1", "find cardiologist")
	e.pl.pollMsgs = [][]plansession.RelayMessage{{resultMsg(l.ID, "01", fullResult)}}
	e.poll()
	msgID = e.lastSentID()
	p, _ = e.st.ProposalByMessage(ctx, msgID)
	e.ap.results[p.ID] = apply.Result{Status: apply.StatusApplied, DryRun: true, Steps: []apply.StepResult{{Step: "write_note", Status: store.StepDryRun}}}
	e.clickIn(relayChannel, msgID, customID(verbApply, p.ID))
	e.bot.Wait()
	contains(t, e.dc.msg(msgID).Content, "🧪 dry-run: would apply", "write_note 🧪")

	e = newPlanEnv(t)
	l = e.openRelay("t1", "find cardiologist")
	e.pl.pollMsgs = [][]plansession.RelayMessage{{resultMsg(l.ID, "01", fullResult)}}
	e.poll()
	msgID = e.lastSentID()
	p, _ = e.st.ProposalByMessage(ctx, msgID)
	e.ap.results[p.ID] = apply.Result{Status: apply.StatusFailed, Steps: []apply.StepResult{{Step: "comment", Status: store.StepFailed, Error: "boom"}}}
	e.clickIn(relayChannel, msgID, customID(verbApply, p.ID))
	e.bot.Wait()
	m := e.dc.msg(msgID)
	contains(t, m.Content, "comment ❌", "❌ failed — tap Retry")
	if got := buttonLabels(m.Comps); !slices.Equal(got, []string{"🔁 Retry", "🗑 Discard"}) {
		t.Fatalf("buttons after a failure = %v", got)
	}
}

func TestAssistResultStaleAndGone(t *testing.T) {
	e := newPlanEnv(t)
	ctx := context.Background()
	l := e.openRelay("t1", "find cardiologist")
	e.pl.pollMsgs = [][]plansession.RelayMessage{{resultMsg(l.ID, "01", fullResult)}}
	e.poll()
	msgID := e.lastSentID()
	p, _ := e.st.ProposalByMessage(ctx, msgID)

	fresh := todoist.Task{ID: "t1", Content: "find a cardiologist near home"}
	e.ap.results[p.ID] = apply.Result{Status: apply.StatusStale, Task: &fresh}
	e.clickIn(relayChannel, msgID, customID(verbApply, p.ID))
	e.bot.Wait()
	m := e.dc.msg(msgID)
	contains(t, m.Content, "↻ The task changed in Todoist since the result. Tap Apply again.", "Dr. Lee is in network.")
	np, err := e.st.ProposalByMessage(ctx, msgID)
	if err != nil || np.ID == p.ID || np.Status != store.StatusProposed || np.Fingerprint != todoist.Fingerprint(fresh) {
		t.Fatalf("new row = %+v, %v", np, err)
	}
	if got := buttonLabels(m.Comps); !slices.Equal(got, []string{"✅ Apply", "🗑 Discard"}) {
		t.Fatalf("buttons = %v", got)
	}

	e.ap.results[np.ID] = apply.Result{Status: apply.StatusGone}
	e.clickIn(relayChannel, msgID, customID(verbApply, np.ID))
	e.bot.Wait()
	if m := e.dc.msg(msgID); !strings.Contains(m.Content, "🗑 task is gone") || len(m.Comps) != 0 {
		t.Fatalf("after gone: %+v", m)
	}
}

func TestAssistResultWithAProblemOffersOnlyDiscard(t *testing.T) {
	e := newPlanEnv(t)
	l := e.openRelay("t1", "find cardiologist")
	e.pl.pollMsgs = [][]plansession.RelayMessage{{resultMsg(l.ID, "01", `{"summary":""}`)}}
	e.poll()
	m := e.dc.msg(e.lastSentID())
	contains(t, m.Content, "❓ summary is empty")
	if got := buttonLabels(m.Comps); !slices.Equal(got, []string{"🗑 Discard"}) {
		t.Fatalf("buttons = %v", got)
	}
}

func TestAssistResultForAGoneTaskIsAPlainMessage(t *testing.T) {
	e := newPlanEnv(t)
	l := e.openRelay("t1", "find cardiologist")
	delete(e.todo.tasks, "t1")
	e.pl.pollMsgs = [][]plansession.RelayMessage{{resultMsg(l.ID, "01", fullResult)}}
	e.poll()
	m := e.dc.msg(e.lastSentID())
	contains(t, m.Content, "result arrived, but the task is gone.", "Dr. Lee is in network.")
	if len(m.Comps) != 0 {
		t.Errorf("buttons = %v", buttonLabels(m.Comps))
	}
	if len(e.pl.polls) != 1 || len(e.bot.relayAcks) != 1 {
		t.Errorf("acks = %v", e.bot.relayAcks)
	}
}

func TestAssistResultRetryReusesTheProposal(t *testing.T) {
	e := newPlanEnv(t)
	l := e.openRelay("t1", "find cardiologist")
	m := resultMsg(l.ID, "01", fullResult)
	e.pl.pollMsgs = [][]plansession.RelayMessage{{m}, {m}}
	e.dc.mu.Lock()
	e.dc.sendErr = context.DeadlineExceeded
	e.dc.mu.Unlock()
	e.poll()
	if len(e.bot.relayAcks) != 0 {
		t.Fatal("a failed post was acked")
	}
	e.dc.mu.Lock()
	e.dc.sendErr = nil
	e.dc.mu.Unlock()
	e.poll()
	msgID := e.lastSentID()
	p, err := e.st.ProposalByMessage(context.Background(), msgID)
	if err != nil || p.ID != 1 {
		t.Fatalf("proposal = %+v, %v (a second row was inserted)", p, err)
	}
	if rm, err := e.st.RelayMessageByDiscord(context.Background(), msgID); err != nil || rm.ProposalID == nil || *rm.ProposalID != p.ID {
		t.Fatalf("relay row = %+v, %v", rm, err)
	}
}

func TestAssistResultRepliesAreNotAnswers(t *testing.T) {
	e := newPlanEnv(t)
	l := e.openRelay("t1", "find cardiologist")
	e.pl.pollMsgs = [][]plansession.RelayMessage{{resultMsg(l.ID, "01", fullResult)}}
	e.poll()
	msgID := e.lastSentID()
	e.say(testUser, relayChannel, "make it shorter", msgID)
	e.bot.Wait()
	got := e.postedIn(relayChannel)
	contains(t, got[len(got)-1], "Only questions from a session take answers.")
}
