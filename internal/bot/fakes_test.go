package bot

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"

	"github.com/mononendev/gtd-review/internal/apply"
	"github.com/mononendev/gtd-review/internal/db/dbtest"
	"github.com/mononendev/gtd-review/internal/proposer"
	"github.com/mononendev/gtd-review/internal/review"
	"github.com/mononendev/gtd-review/internal/store"
	"github.com/mononendev/gtd-review/internal/todoist"
)

const (
	testUser    = "user-1"
	testChannel = "chan-1"
	testGuild   = "guild-1"
)

// ---- fake Discord ----

type shownMsg struct {
	Channel string
	Content string
	Comps   []discordgo.MessageComponent
	Ref     *discordgo.MessageReference
}

type fakeDiscord struct {
	mu        sync.Mutex
	n         int
	events    []string // "ack:<type>", "followup", "send", "edit", "thread"
	msgs      map[string]*shownMsg
	sentOrder []string // message IDs in send order
	threads   []*discordgo.ThreadStart
	acks      []*discordgo.InteractionResponse
	followups []string
	cmds      []*discordgo.ApplicationCommand
	appID     string
	guild     string
}

func newFakeDiscord() *fakeDiscord {
	return &fakeDiscord{msgs: map[string]*shownMsg{}, guild: testGuild}
}

func (d *fakeDiscord) next(prefix string) string { d.n++; return fmt.Sprintf("%s-%d", prefix, d.n) }

func (d *fakeDiscord) ChannelMessageSendComplex(ch string, data *discordgo.MessageSend, _ ...discordgo.RequestOption) (*discordgo.Message, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	id := d.next("msg")
	d.msgs[id] = &shownMsg{Channel: ch, Content: data.Content, Comps: data.Components, Ref: data.Reference}
	d.sentOrder = append(d.sentOrder, id)
	d.events = append(d.events, "send")
	return &discordgo.Message{ID: id, ChannelID: ch}, nil
}

func (d *fakeDiscord) ChannelMessageEditComplex(m *discordgo.MessageEdit, _ ...discordgo.RequestOption) (*discordgo.Message, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	cur, ok := d.msgs[m.ID]
	if !ok {
		return nil, fmt.Errorf("edit of unknown message %s", m.ID)
	}
	if m.Content != nil {
		cur.Content = *m.Content
	}
	if m.Components != nil {
		cur.Comps = *m.Components
	}
	d.events = append(d.events, "edit")
	return &discordgo.Message{ID: m.ID}, nil
}

func (d *fakeDiscord) ThreadStartComplex(ch string, data *discordgo.ThreadStart, _ ...discordgo.RequestOption) (*discordgo.Channel, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.threads = append(d.threads, data)
	d.events = append(d.events, "thread")
	return &discordgo.Channel{ID: d.next("thread"), GuildID: d.guild}, nil
}

func (d *fakeDiscord) InteractionRespond(_ *discordgo.Interaction, resp *discordgo.InteractionResponse, _ ...discordgo.RequestOption) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.acks = append(d.acks, resp)
	d.events = append(d.events, "ack")
	return nil
}

func (d *fakeDiscord) FollowupMessageCreate(_ *discordgo.Interaction, _ bool, data *discordgo.WebhookParams, _ ...discordgo.RequestOption) (*discordgo.Message, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if data.Flags&discordgo.MessageFlagsEphemeral == 0 {
		return nil, fmt.Errorf("follow-up is not ephemeral")
	}
	d.followups = append(d.followups, data.Content)
	d.events = append(d.events, "followup")
	return &discordgo.Message{ID: d.next("fu")}, nil
}

func (d *fakeDiscord) Channel(id string, _ ...discordgo.RequestOption) (*discordgo.Channel, error) {
	return &discordgo.Channel{ID: id, GuildID: d.guild}, nil
}

func (d *fakeDiscord) ApplicationCommandBulkOverwrite(appID, guildID string, cmds []*discordgo.ApplicationCommand, _ ...discordgo.RequestOption) ([]*discordgo.ApplicationCommand, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.appID, d.cmds = appID+"/"+guildID, cmds
	return cmds, nil
}

func (d *fakeDiscord) msg(id string) shownMsg {
	d.mu.Lock()
	defer d.mu.Unlock()
	m, ok := d.msgs[id]
	if !ok {
		return shownMsg{}
	}
	return *m
}

func (d *fakeDiscord) lastFollowup() string {
	d.mu.Lock()
	defer d.mu.Unlock()
	if len(d.followups) == 0 {
		return ""
	}
	return d.followups[len(d.followups)-1]
}

func (d *fakeDiscord) countEvents(name string) int {
	d.mu.Lock()
	defer d.mu.Unlock()
	n := 0
	for _, e := range d.events {
		if e == name {
			n++
		}
	}
	return n
}

// labels returns the button labels of a message, in order.
func labels(comps []discordgo.MessageComponent) []string {
	var out []string
	for _, c := range comps {
		for _, b := range c.(discordgo.ActionsRow).Components {
			out = append(out, b.(discordgo.Button).Label)
		}
	}
	return out
}

func customIDs(comps []discordgo.MessageComponent) []string {
	var out []string
	for _, c := range comps {
		for _, b := range c.(discordgo.ActionsRow).Components {
			out = append(out, b.(discordgo.Button).CustomID)
		}
	}
	return out
}

// ---- fake reviewer ----

type reviseCall struct {
	Task    string
	History []proposer.Turn
	Message string
}

type fakeReviewer struct {
	mu          sync.Mutex
	items       []review.Item
	props       map[string]proposer.Proposal // by task ID
	problems    map[string]string
	proposeErr  map[string]error
	reproposal  proposer.Proposal
	revision    proposer.Proposal
	revProblem  string
	reviseCalls []reviseCall
	proposed    []string
	onPropose   func()
}

func (r *fakeReviewer) LoadContext(context.Context) (*review.Context, error) {
	return &review.Context{}, nil
}

func (r *fakeReviewer) Inbox(context.Context) ([]review.Item, error) { return r.items, nil }

func (r *fakeReviewer) Item(_ context.Context, t todoist.Task) (review.Item, error) {
	return review.Item{Task: t, Capture: t.Content, Fingerprint: todoist.Fingerprint(t)}, nil
}

func (r *fakeReviewer) ProposeItem(_ context.Context, _ *review.Context, it review.Item, _ *proposer.RuleState) (proposer.Proposal, string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.proposed = append(r.proposed, it.Task.ID)
	if r.onPropose != nil {
		r.onPropose()
	}
	if err := r.proposeErr[it.Task.ID]; err != nil {
		return proposer.Proposal{}, "", err
	}
	if p, ok := r.props[it.Task.ID]; ok {
		return p, r.problems[it.Task.ID], nil
	}
	return r.reproposal, "", nil
}

func (r *fakeReviewer) ReviseItem(_ context.Context, _ *review.Context, it review.Item, history []proposer.Turn, msg string, _ *proposer.RuleState) (proposer.Proposal, string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.reviseCalls = append(r.reviseCalls, reviseCall{Task: it.Task.ID, History: history, Message: msg})
	return r.revision, r.revProblem, nil
}

// ---- fake Todoist ----

type fakeTodo struct {
	tasks   map[string]todoist.Task
	overdue int // count of blank overdue tasks, when overdueTasks is nil
	// overdueTasks is what the overdue filter returns; projects and open feed phase 2.
	overdueTasks []todoist.Task
	projects     []todoist.Project
	open         []todoist.Task
}

func (f *fakeTodo) GetTask(_ context.Context, id string) (todoist.Task, error) {
	t, ok := f.tasks[id]
	if !ok {
		return todoist.Task{}, fmt.Errorf("task %s not found", id)
	}
	return t, nil
}

func (f *fakeTodo) ListTasksByFilter(_ context.Context, q string) ([]todoist.Task, error) {
	if q != "overdue" {
		return nil, fmt.Errorf("unexpected filter %q", q)
	}
	if f.overdueTasks != nil {
		return f.overdueTasks, nil
	}
	return make([]todoist.Task, f.overdue), nil
}

func (f *fakeTodo) ListProjects(context.Context) ([]todoist.Project, error) { return f.projects, nil }

func (f *fakeTodo) ListTasks(_ context.Context, q todoist.TaskQuery) ([]todoist.Task, error) {
	if q != (todoist.TaskQuery{}) {
		return nil, fmt.Errorf("unexpected task query %+v", q)
	}
	return f.open, nil
}

// ---- fake applier ----

// fakeApplier answers like internal/apply does for the store: it claims the row, then records the end state of
// each result kind (applied, failed, gone); stale and refused leave the row applying.
type fakeApplier struct {
	st      *store.Store
	mu      sync.Mutex
	results map[int64]apply.Result
	reqs    []apply.Request
	gate    chan struct{} // when set, Apply blocks until it is closed
	started chan struct{} // closed on the first Apply call
	once    sync.Once
}

func (a *fakeApplier) Apply(ctx context.Context, req apply.Request) (apply.Result, error) {
	a.mu.Lock()
	a.reqs = append(a.reqs, req)
	res, ok := a.results[req.ProposalID]
	a.mu.Unlock()
	if a.started != nil {
		a.once.Do(func() { close(a.started) })
	}
	if a.gate != nil {
		<-a.gate
	}
	if !ok {
		res = apply.Result{Status: apply.StatusApplied, Outcome: "filed",
			Steps: []apply.StepResult{{Step: "move", Status: "ok"}, {Step: "update", Status: "ok"}}}
	}
	_, claimed, err := a.st.ClaimForApply(ctx, req.ProposalID)
	if err != nil {
		return apply.Result{}, err
	}
	if !claimed {
		return apply.Result{Status: apply.StatusDuplicate}, nil
	}
	switch res.Status {
	case apply.StatusApplied:
		err = a.st.FinishApply(ctx, req.ProposalID, store.StatusApplied, res.Outcome)
	case apply.StatusFailed:
		err = a.st.FinishApply(ctx, req.ProposalID, store.StatusFailed, "")
	case apply.StatusGone:
		err = a.st.MarkGone(ctx, req.ProposalID)
	}
	return res, err
}

func (a *fakeApplier) requests() []apply.Request {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]apply.Request(nil), a.reqs...)
}

// ---- environment ----

type env struct {
	t    *testing.T
	bot  *Bot
	dc   *fakeDiscord
	st   *store.Store
	rv   *fakeReviewer
	todo *fakeTodo
	ap   *fakeApplier
}

func newEnv(t *testing.T) *env {
	t.Helper()
	st := store.New(dbtest.New(t))
	dc := newFakeDiscord()
	rv := &fakeReviewer{props: map[string]proposer.Proposal{}, problems: map[string]string{}, proposeErr: map[string]error{}}
	todo := &fakeTodo{tasks: map[string]todoist.Task{}}
	ap := &fakeApplier{st: st, results: map[int64]apply.Result{}}
	loc, _ := time.LoadLocation("America/New_York")
	b := New(Config{
		UserID: testUser, ChannelID: testChannel, Location: loc,
		Now: func() time.Time { return time.Date(2026, 11, 30, 7, 30, 0, 0, loc) },
	}, dc, st, rv, todo, ap)
	if err := b.Setup(context.Background(), "app-1"); err != nil {
		t.Fatal(err)
	}
	return &env{t: t, bot: b, dc: dc, st: st, rv: rv, todo: todo, ap: ap}
}

func taskProp(title string) proposer.Proposal {
	return proposer.Proposal{Action: proposer.ActionTask, Title: new(title), Project: new("Software"),
		Labels: []string{"home"}, Priority: new("p3"), Reason: "because", FirstActions: []string{}}
}

func prop(action string) proposer.Proposal {
	return proposer.Proposal{Action: action, Labels: []string{}, FirstActions: []string{}, Reason: "because"}
}

// addItem registers an Inbox task and its scripted proposal.
func (e *env) addItem(id, content string, p proposer.Proposal, problem string) {
	t := todoist.Task{ID: id, Content: content, ProjectID: "inbox", AddedAt: time.Date(2026, 11, 20, 9, 0, 0, 0, time.UTC)}
	e.todo.tasks[id] = t
	e.rv.items = append(e.rv.items, review.Item{Task: t, Capture: content, Fingerprint: todoist.Fingerprint(t)})
	e.rv.props[id] = p
	if problem != "" {
		e.rv.problems[id] = problem
	}
}

// start runs a manual review and returns it.
func (e *env) start() store.Review {
	e.t.Helper()
	r, err := e.bot.StartReview(context.Background(), store.KindManual)
	if err != nil {
		e.t.Fatal(err)
	}
	r, err = e.st.GetReview(context.Background(), r.ID)
	if err != nil {
		e.t.Fatal(err)
	}
	return r
}

func (e *env) proposals(reviewID int64) []store.Proposal {
	e.t.Helper()
	ps, err := e.st.ProposalsByReview(context.Background(), reviewID)
	if err != nil {
		e.t.Fatal(err)
	}
	return ps
}

func (e *env) click(user, customID string) {
	e.bot.HandleInteraction(&discordgo.InteractionCreate{Interaction: &discordgo.Interaction{
		ID: "i-" + customID, Token: "tok", Type: discordgo.InteractionMessageComponent,
		Member: &discordgo.Member{User: &discordgo.User{ID: user}},
		Data:   discordgo.MessageComponentInteractionData{CustomID: customID},
	}})
}

func (e *env) command(user, name string) {
	e.bot.HandleInteraction(&discordgo.InteractionCreate{Interaction: &discordgo.Interaction{
		ID: "i-" + name, Token: "tok", Type: discordgo.InteractionApplicationCommand,
		Member: &discordgo.Member{User: &discordgo.User{ID: user}},
		Data:   discordgo.ApplicationCommandInteractionData{Name: name},
	}})
}

func (e *env) say(user, channel, content, replyTo string) {
	m := &discordgo.Message{ID: "u-" + content, ChannelID: channel, GuildID: testGuild, Content: content,
		Author: &discordgo.User{ID: user}, Type: discordgo.MessageTypeDefault}
	if replyTo != "" {
		m.Type = discordgo.MessageTypeReply
		m.MessageReference = &discordgo.MessageReference{MessageID: replyTo, ChannelID: channel}
	}
	e.bot.HandleMessage(&discordgo.MessageCreate{Message: m})
}

func contains(t *testing.T, got string, want ...string) {
	t.Helper()
	for _, w := range want {
		if !strings.Contains(got, w) {
			t.Errorf("missing %q in:\n%s", w, got)
		}
	}
}
