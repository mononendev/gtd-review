package bot

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/bwmarrin/discordgo"

	"github.com/mononendev/gtd-review/internal/planlauncher"
	"github.com/mononendev/gtd-review/internal/plansession"
	"github.com/mononendev/gtd-review/internal/todoist"
)

// fileServer serves body at every path and counts the requests.
func fileServer(t *testing.T, e *env, body string) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.URL.Path == "/missing" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	e.bot.http = srv.Client()
	return srv, &hits
}

// sayFiles is say with attachments.
func (e *env) sayFiles(content, replyTo string, atts ...*discordgo.MessageAttachment) {
	m := &discordgo.Message{ID: "u-files-" + content, ChannelID: relayChannel, GuildID: testGuild, Content: content,
		Author: &discordgo.User{ID: testUser}, Type: discordgo.MessageTypeReply, Attachments: atts,
		MessageReference: &discordgo.MessageReference{MessageID: replyTo, ChannelID: relayChannel}}
	e.bot.HandleMessage(&discordgo.MessageCreate{Message: m})
	e.bot.Wait()
}

func (e *env) openAsk() (askMsg string) {
	e.pl.answerWaiting = true
	l := e.openRelay("t1", "find cardiologist")
	e.pl.pollMsgs = [][]plansession.RelayMessage{{relayMsg(l.ID, "02", "ask", "Which ZIP?")}}
	e.poll()
	return e.lastSentID()
}

func TestRelayReplyWithAttachmentUploadsAndListsThePath(t *testing.T) {
	e := newPlanEnv(t)
	srv, _ := fileServer(t, e, "card-bytes")
	askMsg := e.openAsk()

	e.sayFiles("my card", askMsg, &discordgo.MessageAttachment{Filename: "card.jpg", URL: srv.URL + "/a", Size: 10})
	if len(e.pl.puts) != 1 || e.pl.puts[0].Name != "card.jpg" || string(e.pl.puts[0].Data) != "card-bytes" {
		t.Fatalf("puts = %+v", e.pl.puts)
	}
	if len(e.pl.answers) != 1 || e.pl.answers[0].Text != "my card\n\nFiles from Alex:\n- /tmp/gtd-review-files-test-1/card.jpg" {
		t.Fatalf("answers = %+v", e.pl.answers)
	}
}

func TestRelayReplyWithOnlyAnAttachmentAnswers(t *testing.T) {
	e := newPlanEnv(t)
	srv, _ := fileServer(t, e, "x")
	askMsg := e.openAsk()

	e.sayFiles("", askMsg,
		&discordgo.MessageAttachment{Filename: "a.txt", URL: srv.URL + "/a", Size: 1},
		&discordgo.MessageAttachment{Filename: "b.txt", URL: srv.URL + "/b", Size: 1})
	want := "Files from Alex:\n- /tmp/gtd-review-files-test-1/a.txt\n- /tmp/gtd-review-files-test-2/b.txt"
	if len(e.pl.answers) != 1 || e.pl.answers[0].Text != want {
		t.Fatalf("answers = %+v", e.pl.answers)
	}
}

func TestRelayReplyWithAnUnusableAttachmentSendsNoAnswer(t *testing.T) {
	cases := map[string]struct {
		att  *discordgo.MessageAttachment
		want string
		hits int32
	}{
		"oversize":  {&discordgo.MessageAttachment{Filename: "big.bin", Size: planlauncher.MaxFileBytes + 1}, "big.bin is larger than 25 MB", 0},
		"not found": {&discordgo.MessageAttachment{Filename: "gone.bin", Size: 5, URL: "/missing"}, "HTTP 404", 1},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			e := newPlanEnv(t)
			srv, hits := fileServer(t, e, "x")
			c.att.URL = srv.URL + strings.TrimPrefix(c.att.URL, "")
			if c.att.URL == srv.URL {
				c.att.URL += "/big"
			}
			askMsg := e.openAsk()
			e.sayFiles("here", askMsg, c.att)
			if hits.Load() != c.hits || len(e.pl.puts) != 0 || len(e.pl.answers) != 0 {
				t.Fatalf("hits %d puts %v answers %v", hits.Load(), e.pl.puts, e.pl.answers)
			}
			got := e.postedIn(relayChannel)
			contains(t, got[len(got)-1], "Could not send the files: ", c.want)
			if rm, _ := e.st.RelayMessageByDiscord(context.Background(), askMsg); rm.AnsweredAt != nil {
				t.Error("a failed upload marked the ask answered")
			}
		})
	}
}

func TestRelayReplyWithAFailedPutSendsNoAnswer(t *testing.T) {
	e := newPlanEnv(t)
	srv, _ := fileServer(t, e, "x")
	askMsg := e.openAsk()
	e.pl.putErr = context.DeadlineExceeded
	e.sayFiles("here", askMsg, &discordgo.MessageAttachment{Filename: "a.txt", URL: srv.URL, Size: 1})
	if len(e.pl.answers) != 0 {
		t.Fatalf("answers = %+v", e.pl.answers)
	}
	got := e.postedIn(relayChannel)
	contains(t, got[len(got)-1], "Could not send the files: ", "a.txt")
}

func TestFileOnlyReplyToAnotherMessageIsIgnored(t *testing.T) {
	e := newPlanEnv(t)
	srv, hits := fileServer(t, e, "x")
	e.sayFiles("", "no-such-message", &discordgo.MessageAttachment{Filename: "a.txt", URL: srv.URL, Size: 1})
	if hits.Load() != 0 || len(e.pl.puts) != 0 || len(e.pl.answers) != 0 {
		t.Fatalf("hits %d puts %v answers %v", hits.Load(), e.pl.puts, e.pl.answers)
	}
}

// fileCommand runs a command with a file option whose attachment is att.
func (e *env) fileCommand(name string, att *discordgo.MessageAttachment, opts ...*discordgo.ApplicationCommandInteractionDataOption) {
	opts = append(opts, &discordgo.ApplicationCommandInteractionDataOption{Name: optFile, Type: discordgo.ApplicationCommandOptionAttachment, Value: "att-1"})
	e.bot.HandleInteraction(&discordgo.InteractionCreate{Interaction: &discordgo.Interaction{
		ID: "i-file", Token: "tok", Type: discordgo.InteractionApplicationCommand, ChannelID: testChannel,
		Member: &discordgo.Member{User: &discordgo.User{ID: testUser}},
		Data: discordgo.ApplicationCommandInteractionData{Name: name, Options: opts,
			Resolved: &discordgo.ApplicationCommandInteractionDataResolved{Attachments: map[string]*discordgo.MessageAttachment{"att-1": att}}},
	}})
	e.bot.Wait()
}

func TestAssistCommandWithAFileCarriesThePath(t *testing.T) {
	e := newPlanEnv(t)
	srv, _ := fileServer(t, e, "pdf-bytes")
	e.todo.tasks["t9"] = todoist.Task{ID: "t9", Content: "find cardiologist", ProjectID: "inbox"}
	e.fileCommand(cmdAssist, &discordgo.MessageAttachment{Filename: "insurance.pdf", URL: srv.URL, Size: 9}, strOpt(optTask, "t9"))

	want := "/tmp/gtd-review-files-test-1/insurance.pdf"
	got := e.pl.launched()
	if len(got) != 1 || len(got[0].Files) != 1 || got[0].Files[0] != want {
		t.Fatalf("launches = %+v", got)
	}
	if string(e.pl.puts[0].Data) != "pdf-bytes" {
		t.Fatalf("puts = %+v", e.pl.puts)
	}
	l, err := e.st.GetLaunch(context.Background(), got[0].LaunchID)
	if err != nil || len(l.Files) != 1 || l.Files[0] != want {
		t.Fatalf("launch = %+v, %v", l, err)
	}
}

func TestPlanCommandWithAFileCarriesThePath(t *testing.T) {
	e := newPlanEnv(t)
	srv, _ := fileServer(t, e, "log-bytes")
	e.fileCommand(cmdPlan, &discordgo.MessageAttachment{Filename: "err.log", URL: srv.URL, Size: 9},
		strOpt(optPrompt, "fix it"), strOpt(optDir, "/home/u/homelab"))
	got := e.pl.launched()
	if len(got) != 1 || got[0].Kind != "plan" || len(got[0].Files) != 1 || got[0].Files[0] != "/tmp/gtd-review-files-test-1/err.log" {
		t.Fatalf("launches = %+v", got)
	}
}

func TestCommandFileFailureStopsTheLaunch(t *testing.T) {
	e := newPlanEnv(t)
	e.todo.tasks["t9"] = todoist.Task{ID: "t9", Content: "find cardiologist", ProjectID: "inbox"}
	e.fileCommand(cmdAssist, &discordgo.MessageAttachment{Filename: "big.bin", Size: planlauncher.MaxFileBytes + 1}, strOpt(optTask, "t9"))
	if len(e.pl.launched()) != 0 {
		t.Fatal("launched despite the failed upload")
	}
	contains(t, e.dc.msg(e.dc.public[0]).Content, "🤖 launch failed: could not send the file: big.bin is larger than 25 MB")
	if _, err := e.st.GetLaunch(context.Background(), 1); err == nil {
		t.Error("a launch row exists after a failed upload")
	}
}
