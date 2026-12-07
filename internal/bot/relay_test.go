package bot

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"

	"github.com/mononendev/gtd-review/internal/plansession"
	"github.com/mononendev/gtd-review/internal/store"
	"github.com/mononendev/gtd-review/internal/todoist"
)

const relayChannel = "thread-x"

// openRelay stores an assist launch for a task that was launched with a relay in relayChannel, and the message the
// launch result is shown on.
func (e *env) openRelay(taskID, request string) store.Launch {
	e.t.Helper()
	ctx := context.Background()
	if _, ok := e.todo.tasks[taskID]; !ok {
		e.todo.tasks[taskID] = todoist.Task{ID: taskID, Content: request, ProjectID: "inbox"}
	}
	ins, err := e.st.InsertLaunch(ctx, store.Launch{Kind: store.LaunchKindAssist, Request: request, TodoistTaskID: taskID, DiscordChannelID: relayChannel})
	if err != nil {
		e.t.Fatal(err)
	}
	l, ok, err := e.st.ClaimLaunch(ctx, ins.ID)
	if err != nil || !ok {
		e.t.Fatalf("claim = %v, %v", ok, err)
	}
	if err := e.st.FinishLaunch(ctx, l.ID, store.LaunchLaunched, "", "gtd-review", 1); err != nil {
		e.t.Fatal(err)
	}
	msgID, err := e.bot.post(relayChannel, "🤖 Assist session started", nil, nil)
	if err != nil {
		e.t.Fatal(err)
	}
	if err := e.st.SetLaunchMessage(ctx, l.ID, msgID); err != nil {
		e.t.Fatal(err)
	}
	if l, err = e.st.GetLaunch(ctx, l.ID); err != nil {
		e.t.Fatal(err)
	}
	return l
}

func relayMsg(launchID int64, id, kind, text string) plansession.RelayMessage {
	return plansession.RelayMessage{LaunchID: launchID, ID: "0000000000000000" + id + "-00000001", Kind: kind, Text: text}
}

// poll runs one relay poll.
func (e *env) poll() { e.bot.pollRelay(context.Background()) }

// postedIn returns the contents of the messages sent in channel, in order.
func (e *env) postedIn(channel string) []string {
	e.dc.mu.Lock()
	defer e.dc.mu.Unlock()
	var out []string
	for _, id := range e.dc.sentOrder {
		if m := e.dc.msgs[id]; m.Channel == channel {
			out = append(out, e.dc.posted[id])
		}
	}
	return out
}

func (e *env) lastSentID() string {
	e.dc.mu.Lock()
	defer e.dc.mu.Unlock()
	return e.dc.sentOrder[len(e.dc.sentOrder)-1]
}

func TestRelayPostAndAskArePostedAndAckedOnTheNextPoll(t *testing.T) {
	e := newPlanEnv(t)
	l := e.openRelay("t1", "find cardiologist")
	e.pl.pollMsgs = [][]plansession.RelayMessage{{relayMsg(l.ID, "01", "post", "searching"), relayMsg(l.ID, "02", "ask", "Which ZIP?")}}
	e.poll()

	got := e.postedIn(relayChannel)
	if len(got) != 3 {
		t.Fatalf("posts = %q", got)
	}
	contains(t, got[1], "🛰 **find cardiologist**", "searching")
	contains(t, got[2], "❓ **find cardiologist** asks:", "Which ZIP?", "Reply to this message to answer.")
	if ref := e.dc.msg(e.dc.sentOrder[len(e.dc.sentOrder)-2]).Ref; ref == nil || ref.MessageID != l.DiscordMessageID ||
		ref.FailIfNotExists == nil || *ref.FailIfNotExists {
		t.Errorf("a post does not reply to the launch message, or fails when it is deleted: %+v", ref)
	}

	e.poll()
	if len(e.pl.polls) != 2 || len(e.pl.polls[0]) != 0 || len(e.pl.polls[1]) != 2 {
		t.Fatalf("polls = %+v", e.pl.polls)
	}
	if e.pl.polls[1][0] != (plansession.RelayAck{LaunchID: l.ID, ID: relayMsg(l.ID, "01", "post", "").ID}) {
		t.Errorf("ack = %+v", e.pl.polls[1][0])
	}
	e.poll()
	if last := e.pl.polls[2]; len(last) != 0 {
		t.Errorf("acks were sent twice: %+v", last)
	}
	if len(e.postedIn(relayChannel)) != 3 {
		t.Error("an ack made the bot post again")
	}
}

func TestRelayRedeliveredMessageIsNotPostedTwice(t *testing.T) {
	e := newPlanEnv(t)
	l := e.openRelay("t1", "find cardiologist")
	m := relayMsg(l.ID, "01", "post", "searching")
	e.pl.pollMsgs = [][]plansession.RelayMessage{{m}, {m}}
	e.poll()
	e.poll()
	if got := e.postedIn(relayChannel); len(got) != 2 {
		t.Fatalf("posts = %q", got)
	}
	if e.pl.polls[1][0].ID != m.ID {
		t.Errorf("the redelivery was not acked: %+v", e.pl.polls)
	}
}

func TestRelayFailedPostIsNotAckedAndIsPostedAgain(t *testing.T) {
	e := newPlanEnv(t)
	l := e.openRelay("t1", "find cardiologist")
	m := relayMsg(l.ID, "01", "post", "searching")
	e.pl.pollMsgs = [][]plansession.RelayMessage{{m}, {m}}
	e.dc.mu.Lock()
	e.dc.failSendAt = e.dc.sendCalls + 1
	e.dc.mu.Unlock()
	e.poll()
	e.poll()
	if got := e.postedIn(relayChannel); len(got) != 2 {
		t.Fatalf("posts = %q", got)
	}
	e.poll()
	if got := e.pl.polls[2]; len(got) != 1 || got[0].ID != m.ID {
		t.Fatalf("acks after the retry = %+v", got)
	}
	if len(e.pl.polls[1]) != 0 {
		t.Errorf("the failed post was acked: %+v", e.pl.polls[1])
	}
}

func TestRelayUnknownKindIsAckedWithoutAPost(t *testing.T) {
	e := newPlanEnv(t)
	l := e.openRelay("t1", "find cardiologist")
	m := relayMsg(l.ID, "01", "progress", "50%")
	e.pl.pollMsgs = [][]plansession.RelayMessage{{m}}
	e.poll()
	e.poll()
	if got := e.postedIn(relayChannel); len(got) != 1 {
		t.Fatalf("posts = %q", got)
	}
	if acks := e.pl.polls[1]; len(acks) != 1 || acks[0].ID != m.ID {
		t.Fatalf("the unknown kind was not acked: %+v", e.pl.polls)
	}
}

func TestRelayRefusedPostClosesTheRelay(t *testing.T) {
	e := newPlanEnv(t)
	l := e.openRelay("t1", "find cardiologist")
	m := relayMsg(l.ID, "01", "post", "searching")
	e.pl.pollMsgs = [][]plansession.RelayMessage{{m}}
	e.dc.mu.Lock()
	e.dc.sendErr = &discordgo.RESTError{Response: &http.Response{StatusCode: http.StatusForbidden}}
	e.dc.mu.Unlock()
	e.poll()
	e.poll()
	if acks := e.pl.polls[1]; len(acks) != 1 || acks[0].ID != m.ID {
		t.Fatalf("the refused message was not acked: %+v", e.pl.polls)
	}
	if cur, _ := e.st.GetLaunch(context.Background(), l.ID); cur.RelayOpen {
		t.Error("the relay is still open")
	}
	if !slices.Contains(e.pl.closes, l.ID) {
		t.Errorf("RelayClose not called: %v", e.pl.closes)
	}
}

func TestRelayPollsOnlyWhileARelayIsOpen(t *testing.T) {
	e := newPlanEnv(t)
	e.poll()
	if len(e.pl.polls) != 0 {
		t.Fatalf("polled with no relay open: %+v", e.pl.polls)
	}
	l := e.openRelay("t1", "find cardiologist")
	e.pl.pollMsgs = [][]plansession.RelayMessage{{relayMsg(l.ID, "01", "done", "")}}
	e.poll() // delivers done and closes the relay
	e.poll() // the ack still goes out
	e.poll() // nothing left to do
	if len(e.pl.polls) != 2 {
		t.Fatalf("polls = %d, want 2", len(e.pl.polls))
	}
}

func TestRelayDoneClosesTheRelay(t *testing.T) {
	e := newPlanEnv(t)
	l := e.openRelay("t1", "find cardiologist")
	e.pl.pollMsgs = [][]plansession.RelayMessage{{relayMsg(l.ID, "01", "done", "booked nothing")}}
	e.poll()
	got := e.postedIn(relayChannel)
	contains(t, got[len(got)-1], "✅ **find cardiologist** finished.", "booked nothing")
	if cur, _ := e.st.GetLaunch(context.Background(), l.ID); cur.RelayOpen {
		t.Fatal("the relay is still open after done")
	}
}

func TestRelayPollFailureKeepsAcksAndRecovers(t *testing.T) {
	e := newPlanEnv(t)
	l := e.openRelay("t1", "find cardiologist")
	m := relayMsg(l.ID, "01", "post", "searching")
	e.pl.pollMsgs = [][]plansession.RelayMessage{{m}}
	e.poll()
	e.pl.mu.Lock()
	e.pl.pollErr = context.DeadlineExceeded
	e.pl.mu.Unlock()
	e.poll()
	if !e.bot.relayDown || len(e.bot.relayAcks) != 1 {
		t.Fatalf("down=%v acks=%v", e.bot.relayDown, e.bot.relayAcks)
	}
	e.pl.mu.Lock()
	e.pl.pollErr = nil
	e.pl.mu.Unlock()
	e.poll()
	if e.bot.relayDown || len(e.pl.polls[2]) != 1 {
		t.Fatalf("down=%v acks sent=%v", e.bot.relayDown, e.pl.polls[2])
	}
}

func TestRelayReplyToAskAnswersTheSession(t *testing.T) {
	e := newPlanEnv(t)
	e.pl.answerWaiting = true
	l := e.openRelay("t1", "find cardiologist")
	e.pl.pollMsgs = [][]plansession.RelayMessage{{relayMsg(l.ID, "02", "ask", "Which ZIP?")}}
	e.poll()
	askMsg := e.lastSentID()

	e.say(testUser, relayChannel, "78701", askMsg)
	e.bot.Wait()
	if len(e.pl.answers) != 1 || e.pl.answers[0].LaunchID != l.ID || e.pl.answers[0].AskID != relayMsg(l.ID, "02", "", "").ID || e.pl.answers[0].Text != "78701" {
		t.Fatalf("answers = %+v", e.pl.answers)
	}
	rm, err := e.st.RelayMessageByDiscord(context.Background(), askMsg)
	if err != nil || rm.AnsweredAt == nil || rm.Answer != "78701" {
		t.Fatalf("relay row = %+v, %v", rm, err)
	}
	contains(t, e.dc.msg(askMsg).Content, "Which ZIP?", "↩️ answered")
	if slices.Contains(e.dc.reactions["u-78701"], reactFailed) || !slices.Contains(e.dc.reactions["u-78701"], reactDone) {
		t.Errorf("reactions = %v", e.dc.reactions["u-78701"])
	}

	e.say(testUser, relayChannel, "78702", askMsg)
	e.bot.Wait()
	if len(e.pl.answers) != 1 {
		t.Fatalf("a second answer was delivered: %+v", e.pl.answers)
	}
	got := e.postedIn(relayChannel)
	contains(t, got[len(got)-1], "That question already has an answer.")
}

func TestRelayAnswerAfterTheSessionStoppedWaiting(t *testing.T) {
	e := newPlanEnv(t)
	e.pl.answerWaiting = false
	l := e.openRelay("t1", "find cardiologist")
	e.pl.pollMsgs = [][]plansession.RelayMessage{{relayMsg(l.ID, "02", "ask", "Which ZIP?")}}
	e.poll()
	e.say(testUser, relayChannel, "78701", e.lastSentID())
	e.bot.Wait()
	got := e.postedIn(relayChannel)
	contains(t, got[len(got)-1], "Delivered, but the session stopped waiting for an answer (timeout). Continue in Tern.")
}

func TestRelayAnswerErrorsAreShown(t *testing.T) {
	e := newPlanEnv(t)
	l := e.openRelay("t1", "find cardiologist")
	e.pl.pollMsgs = [][]plansession.RelayMessage{{relayMsg(l.ID, "01", "post", "note"), relayMsg(l.ID, "02", "ask", "Which ZIP?")}}
	e.poll()
	askMsg := e.lastSentID()
	postMsg := e.dc.sentOrder[len(e.dc.sentOrder)-2]

	e.say(testUser, relayChannel, "hello", postMsg)
	e.bot.Wait()
	got := e.postedIn(relayChannel)
	contains(t, got[len(got)-1], "Only questions from a session take answers.")

	e.pl.mu.Lock()
	e.pl.answerErr = context.DeadlineExceeded
	e.pl.mu.Unlock()
	e.say(testUser, relayChannel, "78701", askMsg)
	e.bot.Wait()
	got = e.postedIn(relayChannel)
	contains(t, got[len(got)-1], "Could not deliver the answer:")
	if rm, _ := e.st.RelayMessageByDiscord(context.Background(), askMsg); rm.AnsweredAt != nil {
		t.Error("a failed delivery marked the ask answered")
	}

	if err := e.st.CloseRelay(context.Background(), l.ID); err != nil {
		t.Fatal(err)
	}
	e.say(testUser, relayChannel, "78701 again", askMsg)
	e.bot.Wait()
	got = e.postedIn(relayChannel)
	contains(t, got[len(got)-1], "That session's relay is closed; continue in Tern.")
}

func TestRelayIdleRelayIsClosedOnTheVMAndInDiscord(t *testing.T) {
	e := newEnvWith(t, func(c *Config) {
		c.Planner = &fakePlanner{}
		c.AssistPromptPath = "../plansession/testdata/assist-prompt.md"
		c.Now = func() time.Time { return time.Now().Add(relayIdleLimit + time.Hour) }
	})
	l := e.openRelay("t1", "find cardiologist")
	e.poll()
	if !slices.Equal(e.pl.closes, []int64{l.ID}) {
		t.Fatalf("closes = %v", e.pl.closes)
	}
	if cur, _ := e.st.GetLaunch(context.Background(), l.ID); cur.RelayOpen {
		t.Fatal("the idle relay is still open")
	}
	got := e.postedIn(relayChannel)
	if last := got[len(got)-1]; !strings.HasPrefix(last, "🔕 Relay closed: no message for 24 h.") {
		t.Fatalf("posts = %q", got)
	}
}
