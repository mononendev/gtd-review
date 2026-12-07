package bot

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/bwmarrin/discordgo"

	"github.com/mononendev/gtd-review/internal/apply"
	"github.com/mononendev/gtd-review/internal/proposer"
	"github.com/mononendev/gtd-review/internal/store"
)

func noteProp(mode, path, title, body string) proposer.Proposal {
	p := prop(proposer.ActionNote)
	p.Note = &proposer.NoteProposal{Path: path, Mode: mode, Title: title, Body: body}
	p.Reason = "fits the book list"
	return p
}

// noteCommand runs /note in the given channel; user is carried as Member (thread mode) or User (DM).
func (e *env) noteCommand(channel, text string, dm bool) {
	i := &discordgo.Interaction{
		ID: "i-note", Token: "tok", Type: discordgo.InteractionApplicationCommand, ChannelID: channel,
		Data: discordgo.ApplicationCommandInteractionData{Name: cmdNote, Options: []*discordgo.ApplicationCommandInteractionDataOption{
			{Name: optText, Type: discordgo.ApplicationCommandOptionString, Value: text},
		}},
	}
	if dm {
		i.User = &discordgo.User{ID: testUser}
	} else {
		i.Member = &discordgo.Member{User: &discordgo.User{ID: testUser}}
	}
	e.bot.HandleInteraction(&discordgo.InteractionCreate{Interaction: i})
	e.bot.Wait()
}

func (e *env) openCaptures() []store.Proposal {
	e.t.Helper()
	ps, err := e.st.OpenCaptures(context.Background())
	if err != nil {
		e.t.Fatal(err)
	}
	return ps
}

// lastMsg is the last message the bot sent or the last public response.
func (e *env) lastMsg() shownMsg {
	e.t.Helper()
	if len(e.dc.public) > 0 && (len(e.dc.sentOrder) == 0 || e.dc.events[len(e.dc.events)-1] == "public") {
		return e.dc.msg(e.dc.public[len(e.dc.public)-1])
	}
	return e.dc.msg(e.dc.sentOrder[len(e.dc.sentOrder)-1])
}

func TestNoteCommandPostsCaptureWithButtons(t *testing.T) {
	for _, dm := range []bool{false, true} {
		e := newEnv(t)
		ch := testChannel
		if dm {
			e = newDMEnv(t)
			ch = testDM
		}
		e.rv.capProp = noteProp("create", "10-Resources/Books.md", "Books", "- Dune\n- Hyperion")
		e.noteCommand(ch, "read Dune", dm)

		if got := e.rv.captured; !slices.Equal(got, []string{"read Dune"}) {
			t.Fatalf("dm=%v captured = %v", dm, got)
		}
		caps := e.openCaptures()
		if len(caps) != 1 || caps[0].ReviewID != 0 || caps[0].Kind != store.ProposalCapture || caps[0].RawContent != "read Dune" {
			t.Fatalf("dm=%v captures = %+v", dm, caps)
		}
		if len(e.dc.acks) != 1 || e.dc.acks[0].Type != discordgo.InteractionResponseDeferredChannelMessageWithSource {
			t.Fatalf("dm=%v acks = %+v", dm, e.dc.acks)
		}
		m := e.dc.msg(e.dc.public[0])
		if caps[0].DiscordMessageID != e.dc.public[0] {
			t.Fatalf("dm=%v message id %q, want %q", dm, caps[0].DiscordMessageID, e.dc.public[0])
		}
		contains(t, m.Content, "📝 **read Dune**\n", "→ Note · create 10-Resources/Books.md · \"Books\"\n", "_fits the book list_\n", "> - Dune\n> - Hyperion")
		if got := labels(m.Comps); !slices.Equal(got, []string{"✅ Write", "✏️ Discuss", "🗑 Discard"}) {
			t.Fatalf("dm=%v buttons = %v", dm, got)
		}
	}
}

func TestCaptureWithQuestionOrProblemHasNoWrite(t *testing.T) {
	e := newEnv(t)
	q := prop(proposer.ActionUnsure)
	q.Question = new("Which list?")
	e.rv.capProp = q
	e.say(testUser, testChannel, "something vague", "")
	e.bot.Wait()
	m := e.lastMsg()
	contains(t, m.Content, "📝 **something vague**\n❓ Which list?")
	if got := labels(m.Comps); !slices.Equal(got, []string{"✏️ Discuss", "🗑 Discard"}) {
		t.Fatalf("unsure buttons = %v", got)
	}

	e.rv.capProp, e.rv.capProblem = noteProp("append", "Daily Notes/11-30-2026.md", "", "x"), "path is not in the vault"
	e.say(testUser, testChannel, "another one", "")
	e.bot.Wait()
	m = e.lastMsg()
	contains(t, m.Content, "❓ path is not in the vault\n→ Note · append Daily Notes/11-30-2026.md")
	if strings.Contains(m.Content, "\"\"") {
		t.Fatalf("empty title shown: %s", m.Content)
	}
	if got := labels(m.Comps); !slices.Equal(got, []string{"✏️ Discuss", "🗑 Discard"}) {
		t.Fatalf("problem buttons = %v", got)
	}
}

func TestFreeTextBecomesCaptureInChannelThreadAndDM(t *testing.T) {
	e := newEnv(t)
	e.addItem("t1", "buy milk", taskProp("Buy milk"), "")
	r := e.start()
	e.rv.capProp = noteProp("create", "10-Resources/A.md", "A", "body")

	e.say(testUser, testChannel, "channel text", "")
	e.bot.Wait()
	e.say(testUser, r.DiscordThreadID, "thread text", "")
	e.bot.Wait()
	// a closed review's thread (parent = the channel) also takes captures
	e.dc.parent = map[string]string{"old-thread": testChannel}
	e.say(testUser, "old-thread", "old thread text", "")
	e.bot.Wait()
	if got := e.rv.captured; !slices.Equal(got, []string{"channel text", "thread text", "old thread text"}) {
		t.Fatalf("captured = %v", got)
	}
	caps := e.openCaptures()
	if len(caps) != 3 {
		t.Fatalf("captures = %d", len(caps))
	}
	// the capture is a reply to the user's message, in the channel the text arrived in
	for i, want := range []struct{ ch, to string }{
		{testChannel, "u-channel text"}, {r.DiscordThreadID, "u-thread text"}, {"old-thread", "u-old thread text"},
	} {
		m := e.dc.msg(caps[i].DiscordMessageID)
		if m.Channel != want.ch || m.Ref == nil || m.Ref.MessageID != want.to {
			t.Fatalf("capture %d: channel %q ref %+v, want %+v", i, m.Channel, m.Ref, want)
		}
	}
	// captures leave the review alone
	if n, _ := e.st.OpenItemCount(context.Background(), r.ID); n != 1 {
		t.Fatalf("open items = %d", n)
	}
	if got := e.proposals(r.ID); len(got) != 1 {
		t.Fatalf("review proposals = %d", len(got))
	}
	// somewhere else: not ours
	n := len(e.dc.sentOrder)
	e.say(testUser, "elsewhere", "nope", "")
	e.bot.Wait()
	if len(e.dc.sentOrder) != n || len(e.rv.captured) != 3 {
		t.Fatal("captured outside the channel and its threads")
	}

	d := newDMEnv(t)
	d.rv.capProp = noteProp("create", "10-Resources/A.md", "A", "body")
	d.say(testUser, testDM, "dm text", "")
	d.bot.Wait()
	if caps := d.openCaptures(); len(caps) != 1 || caps[0].RawContent != "dm text" || d.dc.msg(caps[0].DiscordMessageID).Channel != testDM {
		t.Fatalf("dm captures = %+v", caps)
	}
	d.say(testUser, "elsewhere", "nope", "")
	d.bot.Wait()
	if len(d.rv.captured) != 1 {
		t.Fatal("DM mode captured outside the DM")
	}
}

func TestEscapeHatchAndOtherUsersAreIgnored(t *testing.T) {
	e := newEnv(t)
	e.say(testUser, testChannel, "// just chatting", "")
	e.say(testUser, testChannel, "  //also", "")
	e.say("someone-else", testChannel, "note this", "")
	e.say(testUser, testChannel, "   ", "")
	e.bot.Wait()
	if len(e.rv.captured) != 0 || len(e.dc.sentOrder) != 0 || len(e.openCaptures()) != 0 {
		t.Fatalf("captured %v, sent %d", e.rv.captured, len(e.dc.sentOrder))
	}
}

func TestEscapeBeatsReplyAndDiscuss(t *testing.T) {
	e := newEnv(t)
	e.addItem("t1", "buy milk", taskProp("Buy milk"), "")
	e.rv.revision = taskProp("Buy oat milk")
	r := e.start()
	p := e.proposals(r.ID)[0]
	e.say(testUser, r.DiscordThreadID, "// oat", p.DiscordMessageID)
	e.click(testUser, customID(verbDiscuss, p.ID))
	e.bot.Wait()
	e.say(testUser, r.DiscordThreadID, "// aside", "")
	e.bot.Wait()
	if len(e.rv.reviseCalls) != 0 || len(e.rv.captured) != 0 {
		t.Fatalf("revise %d, captured %v", len(e.rv.reviseCalls), e.rv.captured)
	}
	if rv, _ := e.st.GetReview(context.Background(), r.ID); rv.DiscussProposalID == nil {
		t.Fatal("// consumed the Discuss pointer")
	}
	e.say(testUser, r.DiscordThreadID, "make it oat", "")
	e.bot.Wait()
	if len(e.rv.reviseCalls) != 1 {
		t.Fatal("Discuss did not survive the // message")
	}
}

func TestChannelLookupCachedAndFailureAnswered(t *testing.T) {
	e := newEnv(t)
	e.dc.parent = map[string]string{"th": testChannel}
	base := e.dc.channelCalls
	e.say(testUser, "th", "one", "")
	e.bot.Wait()
	e.say(testUser, "th", "two", "")
	e.bot.Wait()
	if e.dc.channelCalls != base+1 || len(e.rv.captured) != 2 {
		t.Fatalf("lookups %d, captured %v", e.dc.channelCalls-base, e.rv.captured)
	}
	e.dc.channelErr = errors.New("boom")
	e.say(testUser, "other", "three", "")
	e.bot.Wait()
	m := e.dc.msg(e.dc.sentOrder[len(e.dc.sentOrder)-1])
	if m.Content != "Could not read this channel; capture not made." || m.Ref == nil || len(e.rv.captured) != 2 {
		t.Fatalf("answer = %+v", m)
	}
}

func TestReplyToItemStillRevisesItNotCapture(t *testing.T) {
	e := newEnv(t)
	e.addItem("t1", "buy milk", taskProp("Buy milk"), "")
	e.rv.revision = taskProp("Buy oat milk")
	r := e.start()
	p := e.proposals(r.ID)[0]
	e.say(testUser, r.DiscordThreadID, "oat", p.DiscordMessageID)
	e.bot.Wait()
	if len(e.rv.reviseCalls) != 1 || len(e.rv.captured) != 0 || len(e.openCaptures()) != 0 {
		t.Fatalf("revise %d, captured %v", len(e.rv.reviseCalls), e.rv.captured)
	}
}

func TestPendingDiscussBeatsCapture(t *testing.T) {
	for _, dm := range []bool{false, true} {
		e := newEnv(t)
		if dm {
			e = newDMEnv(t)
		}
		e.addItem("t1", "buy milk", taskProp("Buy milk"), "")
		e.rv.revision = taskProp("Buy oat milk")
		r := e.start()
		p := e.proposals(r.ID)[0]
		e.click(testUser, customID(verbDiscuss, p.ID))
		e.bot.Wait()
		e.say(testUser, r.DiscordThreadID, "make it oat", "")
		e.bot.Wait()
		if len(e.rv.reviseCalls) != 1 || len(e.rv.captured) != 0 {
			t.Fatalf("dm=%v revise %d, captured %v", dm, len(e.rv.reviseCalls), e.rv.captured)
		}
		// the pointer is spent: the next plain message is a capture
		e.say(testUser, r.DiscordThreadID, "and a thought", "")
		e.bot.Wait()
		if len(e.rv.reviseCalls) != 1 || !slices.Equal(e.rv.captured, []string{"and a thought"}) {
			t.Fatalf("dm=%v revise %d, captured %v", dm, len(e.rv.reviseCalls), e.rv.captured)
		}
	}
}

func TestReplyToCaptureRevisesIt(t *testing.T) {
	e := newEnv(t)
	e.rv.capProp = noteProp("create", "10-Resources/Books.md", "Books", "- Dune")
	e.say(testUser, testChannel, "read Dune", "")
	e.bot.Wait()
	c := e.openCaptures()[0]
	e.rv.revision = noteProp("append", "10-Resources/Reading.md", "", "- Dune (Herbert)")

	e.say(testUser, testChannel, "append it to Reading", c.DiscordMessageID)
	e.bot.Wait()
	if len(e.rv.reviseCalls) != 1 {
		t.Fatalf("revise calls = %+v", e.rv.reviseCalls)
	}
	call := e.rv.reviseCalls[0]
	if call.Message != "append it to Reading" || len(call.History) != 1 || call.History[0].Role != "assistant" ||
		!strings.Contains(call.History[0].Content, "10-Resources/Books.md") {
		t.Fatalf("revise call = %+v", call)
	}
	if !slices.Equal(e.rv.captured, []string{"read Dune", "read Dune"}) {
		t.Fatalf("captured = %v (the original text seeds the revision)", e.rv.captured)
	}
	m := e.dc.msg(c.DiscordMessageID)
	contains(t, m.Content, "📝 **read Dune**", "→ Note · append 10-Resources/Reading.md", "> - Dune (Herbert)")
	if got := labels(m.Comps); !slices.Equal(got, []string{"✅ Write", "✏️ Discuss", "🗑 Discard"}) {
		t.Fatalf("buttons = %v", got)
	}
	turns, _ := e.st.Turns(context.Background(), c.ID)
	var roles []string
	for _, tr := range turns {
		roles = append(roles, tr.Role)
	}
	if !slices.Equal(roles, []string{"assistant", "user", "assistant"}) {
		t.Fatalf("turns = %v", roles)
	}
	if len(e.openCaptures()) != 1 || len(e.dc.sentOrder) != 1 {
		t.Fatal("a reply to a capture made a new capture")
	}

	// ✏️ Discuss on a capture says to reply
	e.clickIn(testChannel, c.DiscordMessageID, customID(verbDiscuss, c.ID))
	e.bot.Wait()
	if got := e.dc.lastFollowup(); got != captureDiscussPrompt {
		t.Fatalf("discuss answer = %q", got)
	}
}

func TestCaptureWriteDryRunAndDiscard(t *testing.T) {
	for _, dm := range []bool{false, true} {
		e := newEnv(t)
		ch := testChannel
		if dm {
			e, ch = newDMEnv(t), testDM
		}
		e.addItem("t1", "buy milk", taskProp("Buy milk"), "")
		r := e.start()
		e.rv.capProp = noteProp("create", "10-Resources/Books.md", "Books", "- Dune")
		for _, text := range []string{"live", "dry", "drop"} {
			e.say(testUser, ch, text, "")
			e.bot.Wait()
		}
		caps := e.openCaptures()
		live, dry, drop := caps[0], caps[1], caps[2]
		write := []apply.StepResult{{Step: "write_note", Status: store.StepOK}}
		e.ap.results[live.ID] = apply.Result{Status: apply.StatusApplied, Outcome: "noted", Steps: write}
		e.ap.results[dry.ID] = apply.Result{Status: apply.StatusApplied, Outcome: "noted", DryRun: true,
			Steps: []apply.StepResult{{Step: "write_note", Status: store.StepDryRun}}}
		e.ap.results[drop.ID] = apply.Result{Status: apply.StatusApplied, Outcome: store.OutcomeDiscarded}

		e.clickIn(ch, live.DiscordMessageID, customID(verbApply, live.ID))
		e.clickIn(ch, dry.DiscordMessageID, customID(verbApply, dry.ID))
		e.clickIn(ch, drop.DiscordMessageID, customID(verbTrash, drop.ID))
		e.bot.Wait()

		m := e.dc.msg(live.DiscordMessageID)
		contains(t, m.Content, "📝 **live**", "✅ written 10-Resources/Books.md")
		if len(m.Comps) != 0 {
			t.Fatalf("buttons left after write: %v", labels(m.Comps))
		}
		contains(t, e.dc.msg(dry.DiscordMessageID).Content, "🧪 dry-run: would write 10-Resources/Books.md")
		m = e.dc.msg(drop.DiscordMessageID)
		contains(t, m.Content, "🗑 discarded")
		if len(m.Comps) != 0 {
			t.Fatalf("buttons left after discard: %v", labels(m.Comps))
		}
		kinds := map[int64]apply.Kind{}
		for _, rq := range e.ap.requests() {
			kinds[rq.ProposalID] = rq.Kind
		}
		if len(kinds) != 3 || kinds[live.ID] != apply.KindApply || kinds[dry.ID] != apply.KindApply || kinds[drop.ID] != apply.KindTrash {
			t.Fatalf("requests = %+v", kinds)
		}
		if len(e.openCaptures()) != 0 {
			t.Fatal("captures still open")
		}
		// the review's header and counts never moved
		if n, _ := e.st.OpenItemCount(context.Background(), r.ID); n != 1 {
			t.Fatalf("open items = %d", n)
		}
		if oc, _ := e.st.OutcomeCounts(context.Background(), r.ID); len(oc) != 0 {
			t.Fatalf("outcome counts = %v", oc)
		}
		if h := e.dc.msg(r.HeaderMessageID); !strings.Contains(h.Content, "1 open") && strings.Contains(h.Content, "0 open") {
			t.Fatalf("header = %s", h.Content)
		}
	}
}

func TestCaptureWriteFailedRetriesAndRefusedLosesWrite(t *testing.T) {
	e := newEnv(t)
	e.rv.capProp = noteProp("create", "10-Resources/Books.md", "Books", "- Dune")
	e.say(testUser, testChannel, "read Dune", "")
	e.bot.Wait()
	c := e.openCaptures()[0]
	e.ap.results[c.ID] = apply.Result{Status: apply.StatusFailed, Steps: []apply.StepResult{{Step: "write_note", Status: store.StepFailed, Error: "disk full"}}}
	e.clickIn(testChannel, c.DiscordMessageID, customID(verbApply, c.ID))
	e.bot.Wait()
	m := e.dc.msg(c.DiscordMessageID)
	contains(t, m.Content, "write_note ❌ (disk full)", "❌ failed — tap Retry")
	if got := customIDs(m.Comps); got[0] != customID(verbRetry, c.ID) {
		t.Fatalf("buttons = %v", got)
	}
	if len(e.openCaptures()) != 1 {
		t.Fatal("a failed capture must stay open")
	}

	e.ap.results[c.ID] = apply.Result{Status: apply.StatusApplied, Outcome: "noted"}
	e.clickIn(testChannel, c.DiscordMessageID, customID(verbRetry, c.ID))
	e.bot.Wait()
	contains(t, e.dc.msg(c.DiscordMessageID).Content, "✅ written 10-Resources/Books.md")

	// refused: no Write button, Discuss and Discard stay
	e.say(testUser, testChannel, "second", "")
	e.bot.Wait()
	c2 := e.openCaptures()[0]
	e.ap.results[c2.ID] = apply.Result{Status: apply.StatusRefused, Problem: "path escapes the vault"}
	e.clickIn(testChannel, c2.DiscordMessageID, customID(verbApply, c2.ID))
	e.bot.Wait()
	m = e.dc.msg(c2.DiscordMessageID)
	contains(t, m.Content, "❓ path escapes the vault")
	if got := labels(m.Comps); !slices.Equal(got, []string{"✏️ Discuss", "🗑 Discard"}) {
		t.Fatalf("buttons after refusal = %v", got)
	}
}

func TestCaptureProposerErrorPostsErrorAndStoresNothing(t *testing.T) {
	e := newEnv(t)
	e.rv.capErr = errors.New("anthropic down")
	e.say(testUser, testChannel, "read Dune", "")
	e.bot.Wait()
	m := e.dc.msg(e.dc.sentOrder[0])
	contains(t, m.Content, "Could not propose a note", "anthropic down")
	if m.Ref == nil || len(e.openCaptures()) != 0 {
		t.Fatalf("ref %+v captures %d", m.Ref, len(e.openCaptures()))
	}
}

func TestStatusReactions(t *testing.T) {
	e := newEnv(t)
	e.addItem("t1", "buy milk", taskProp("Buy milk"), "")
	e.rv.revision = taskProp("Buy oat milk")
	e.rv.capProp = noteProp("create", "10-Resources/Books.md", "Books", "- Dune")
	r := e.start()
	p := e.proposals(r.ID)[0]
	want := []string{"+👀", "-👀", "+✅"}

	// item reply
	e.say(testUser, r.DiscordThreadID, "oat", p.DiscordMessageID)
	e.bot.Wait()
	if !slices.Equal(e.dc.reactLog, want) || !slices.Equal(e.dc.reactions["u-oat"], []string{"✅"}) {
		t.Fatalf("item reply reactions = %v / %v", e.dc.reactLog, e.dc.reactions)
	}
	// Discuss revise
	e.dc.reactLog = nil
	e.click(testUser, customID(verbDiscuss, p.ID))
	e.bot.Wait()
	e.say(testUser, r.DiscordThreadID, "more oat", "")
	e.bot.Wait()
	if !slices.Equal(e.dc.reactLog, want) {
		t.Fatalf("discuss reactions = %v", e.dc.reactLog)
	}
	// capture create, capture revise
	e.dc.reactLog = nil
	e.say(testUser, testChannel, "read Dune", "")
	e.bot.Wait()
	if !slices.Equal(e.dc.reactLog, want) {
		t.Fatalf("capture reactions = %v", e.dc.reactLog)
	}
	c := e.openCaptures()[0]
	e.dc.reactLog = nil
	e.rv.revision = noteProp("append", "10-Resources/Reading.md", "", "- Dune")
	e.say(testUser, testChannel, "to Reading", c.DiscordMessageID)
	e.bot.Wait()
	if !slices.Equal(e.dc.reactLog, want) || !slices.Equal(e.dc.reactions["u-to Reading"], []string{"✅"}) {
		t.Fatalf("capture revise reactions = %v / %v", e.dc.reactLog, e.dc.reactions)
	}
	// messages the bot does not act on get no reaction
	e.dc.reactLog = nil
	e.say(testUser, testChannel, "// aside", "")
	e.say(testUser, "elsewhere-1", "stray", "")
	e.bot.Wait()
	if len(e.dc.reactLog) != 0 {
		t.Fatalf("reactions on ignored messages = %v", e.dc.reactLog)
	}
}

func TestStatusReactionFailureShowsCrossAndShortError(t *testing.T) {
	e := newEnv(t)
	e.addItem("t1", "buy milk", taskProp("Buy milk"), "")
	r := e.start()
	p := e.proposals(r.ID)[0]
	e.todo.taskErr = errors.New(strings.Repeat("x", 800))
	e.say(testUser, r.DiscordThreadID, "oat", p.DiscordMessageID)
	e.bot.Wait()
	if !slices.Equal(e.dc.reactions["u-oat"], []string{"❌"}) || !slices.Equal(e.dc.reactLog, []string{"+👀", "-👀", "+❌"}) {
		t.Fatalf("reactions = %v / %v", e.dc.reactLog, e.dc.reactions)
	}
	m := e.dc.msg(e.dc.sentOrder[len(e.dc.sentOrder)-1])
	if m.Ref == nil || m.Ref.MessageID != "u-oat" || len([]rune(m.Content)) > len("Could not revise that item: ")+maxErrReply {
		t.Fatalf("error reply = %q (%d)", m.Content, len([]rune(m.Content)))
	}

	e.rv.capErr = errors.New("anthropic down")
	e.dc.reactLog = nil
	e.say(testUser, testChannel, "read Dune", "")
	e.bot.Wait()
	if !slices.Equal(e.dc.reactLog, []string{"+👀", "-👀", "+❌"}) {
		t.Fatalf("capture failure reactions = %v", e.dc.reactLog)
	}
}

func TestReactionFailureIsNotFatal(t *testing.T) {
	e := newEnv(t)
	e.dc.reactErr = errors.New("Missing Permissions")
	e.rv.capProp = noteProp("create", "10-Resources/Books.md", "Books", "- Dune")
	e.say(testUser, testChannel, "read Dune", "")
	e.bot.Wait()
	if len(e.openCaptures()) != 1 || len(e.dc.sentOrder) != 1 {
		t.Fatal("capture not made when reactions fail")
	}
}

func TestProposerReplyPostedAsReplyToAlexsMessage(t *testing.T) {
	e := newEnv(t)
	e.addItem("t1", "buy milk", taskProp("Buy milk"), "")
	r := e.start()
	p := e.proposals(r.ID)[0]
	lastIs := func(content, to string) {
		t.Helper()
		m := e.dc.msg(e.dc.sentOrder[len(e.dc.sentOrder)-1])
		if m.Content != content || m.Ref == nil || m.Ref.MessageID != to {
			t.Fatalf("last message = %+v, want %q replying to %q", m, content, to)
		}
	}

	// capture create: the reply follows the capture message
	cp := noteProp("create", "10-Resources/Books.md", "Books", "- Dune")
	cp.Reply = new("Dune is not in the list yet.")
	e.rv.capProp = cp
	e.say(testUser, testChannel, "read Dune", "")
	e.bot.Wait()
	lastIs("Dune is not in the list yet.", "u-read Dune")
	c := e.openCaptures()[0]
	if got := len(e.dc.sentOrder); got != 4 { // header, item, capture, reply
		t.Fatalf("messages = %d", got)
	}

	// capture revise
	rv := noteProp("append", "10-Resources/Reading.md", "", "- Dune")
	rv.Reply = new("Moved it to Reading.")
	e.rv.revision = rv
	e.say(testUser, testChannel, "to Reading", c.DiscordMessageID)
	e.bot.Wait()
	lastIs("Moved it to Reading.", "u-to Reading")
	turns, _ := e.st.Turns(context.Background(), c.ID)
	if last := turns[len(turns)-1]; last.Role != "assistant" || !strings.Contains(last.Content, "Moved it to Reading.") {
		t.Fatalf("assistant turn = %+v", last)
	}

	// item revise, a reply as long as Validate allows
	ip := taskProp("Buy oat milk")
	ip.Reply = new(strings.Repeat("y", 1000))
	e.rv.revision = ip
	e.say(testUser, r.DiscordThreadID, "why oat?", p.DiscordMessageID)
	e.bot.Wait()
	m := e.dc.msg(e.dc.sentOrder[len(e.dc.sentOrder)-1])
	if len([]rune(m.Content)) != 1000 || m.Ref == nil || m.Ref.MessageID != "u-why oat?" {
		t.Fatalf("long reply = %d runes, ref %+v", len([]rune(m.Content)), m.Ref)
	}

	// no reply field: nothing extra is posted
	n := len(e.dc.sentOrder)
	e.rv.revision = taskProp("Buy oat milk 1L")
	e.say(testUser, r.DiscordThreadID, "one litre", p.DiscordMessageID)
	e.bot.Wait()
	if len(e.dc.sentOrder) != n {
		t.Fatal("a reply was posted without a reply field")
	}
}

func TestNoteCommandPostsProposerReply(t *testing.T) {
	e := newEnv(t)
	cp := noteProp("create", "10-Resources/Books.md", "Books", "- Dune")
	cp.Reply = new("Created under Books.")
	e.rv.capProp = cp
	e.noteCommand(testChannel, "read Dune", false)
	if len(e.dc.public) != 2 || e.dc.msg(e.dc.public[1]).Content != "Created under Books." {
		t.Fatalf("public = %v", e.dc.public)
	}
}

func TestReplyOfAnInvalidProposalIsNotPosted(t *testing.T) {
	e := newEnv(t)
	e.addItem("t1", "buy milk", taskProp("Buy milk"), "")
	r := e.start()
	p := e.proposals(r.ID)[0]

	// item revise
	ip := taskProp("Buy oat milk")
	ip.Reply = new("trust me")
	e.rv.revision, e.rv.revProblem = ip, "rule problem"
	n := len(e.dc.sentOrder)
	e.say(testUser, r.DiscordThreadID, "oat", p.DiscordMessageID)
	e.bot.Wait()
	if len(e.dc.sentOrder) != n {
		t.Fatalf("reply posted for an item with a problem: %q", e.dc.msg(e.dc.sentOrder[len(e.dc.sentOrder)-1]).Content)
	}

	// capture create and revise
	cp := noteProp("create", "10-Resources/Books.md", "Books", "- Dune")
	cp.Reply = new("trust me")
	e.rv.capProp, e.rv.capProblem = cp, "path is not in the vault"
	e.say(testUser, testChannel, "read Dune", "")
	e.bot.Wait()
	n = len(e.dc.sentOrder)
	c := e.openCaptures()[0]
	e.rv.revision, e.rv.revProblem = cp, "still bad"
	e.say(testUser, testChannel, "again", c.DiscordMessageID)
	e.bot.Wait()
	if len(e.dc.sentOrder) != n {
		t.Fatal("reply posted for a capture revision with a problem")
	}

	// /note
	pub := len(e.dc.public)
	e.noteCommand(testChannel, "read Hyperion", false)
	if len(e.dc.public)-pub != 1 {
		t.Fatalf("/note posted %d messages, want only the capture", len(e.dc.public)-pub)
	}
	for _, m := range e.dc.msgs {
		if m.Content == "trust me" {
			t.Fatal("an invalid proposal's reply was posted")
		}
	}
}

func TestPanicInReviseStillEndsWithCross(t *testing.T) {
	e := newEnv(t)
	e.addItem("t1", "buy milk", taskProp("Buy milk"), "")
	r := e.start()
	p := e.proposals(r.ID)[0]
	e.rv.revisePanic = true
	e.say(testUser, r.DiscordThreadID, "oat", p.DiscordMessageID)
	e.bot.Wait()
	if !slices.Equal(e.dc.reactions["u-oat"], []string{"❌"}) {
		t.Fatalf("reactions after panic = %v (log %v)", e.dc.reactions["u-oat"], e.dc.reactLog)
	}

	e.rv.revisePanic = false
	e.rv.capProp = noteProp("create", "10-Resources/Books.md", "Books", "- Dune")
	e.say(testUser, testChannel, "read Dune", "")
	e.bot.Wait()
	c := e.openCaptures()[0]
	e.rv.revisePanic = true
	e.say(testUser, testChannel, "again", c.DiscordMessageID)
	e.bot.Wait()
	if !slices.Equal(e.dc.reactions["u-again"], []string{"❌"}) {
		t.Fatalf("capture reactions after panic = %v", e.dc.reactions["u-again"])
	}
	// the review lock was released: the next reply is served
	e.rv.revisePanic = false
	e.rv.revision = taskProp("Buy oat milk")
	e.say(testUser, r.DiscordThreadID, "oat again", p.DiscordMessageID)
	e.bot.Wait()
	if !slices.Equal(e.dc.reactions["u-oat again"], []string{"✅"}) {
		t.Fatalf("reactions after recovery = %v", e.dc.reactions["u-oat again"])
	}
}

func TestFailingCaptureReviseShowsCrossAndCappedError(t *testing.T) {
	e := newEnv(t)
	e.rv.capProp = noteProp("create", "10-Resources/Books.md", "Books", "- Dune")
	e.say(testUser, testChannel, "read Dune", "")
	e.bot.Wait()
	c := e.openCaptures()[0]
	e.rv.capErr = errors.New(strings.Repeat("z", 800))
	e.dc.reactLog = nil
	e.say(testUser, testChannel, "again", c.DiscordMessageID)
	e.bot.Wait()
	if !slices.Equal(e.dc.reactLog, []string{"+👀", "-👀", "+❌"}) {
		t.Fatalf("reactions = %v", e.dc.reactLog)
	}
	m := e.dc.msg(e.dc.sentOrder[len(e.dc.sentOrder)-1])
	if m.Ref == nil || m.Ref.MessageID != "u-again" || !strings.HasPrefix(m.Content, "Could not revise that capture: ") ||
		len([]rune(m.Content)) > len("Could not revise that capture: ")+maxErrReply {
		t.Fatalf("error reply = %q", m.Content)
	}
}
