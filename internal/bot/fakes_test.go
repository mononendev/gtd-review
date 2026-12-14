package bot

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"

	"github.com/mononendev/gtd-review/internal/apply"
	"github.com/mononendev/gtd-review/internal/db/dbtest"
	"github.com/mononendev/gtd-review/internal/plansession"
	"github.com/mononendev/gtd-review/internal/proposer"
	"github.com/mononendev/gtd-review/internal/review"
	"github.com/mononendev/gtd-review/internal/store"
	"github.com/mononendev/gtd-review/internal/todoist"
	"github.com/mononendev/gtd-review/internal/vault"
)

const (
	testUser    = "user-1"
	testChannel = "chan-1"
	testGuild   = "guild-1"
	testDM      = "dm-1"
)

// ---- fake Discord ----

type shownMsg struct {
	Channel string
	Content string
	Comps   []discordgo.MessageComponent
	Ref     *discordgo.MessageReference
	// AllowedMentions is what the message was sent with; nil for an edit.
	AllowedMentions *discordgo.MessageAllowedMentions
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
	public    []string          // IDs of the public interaction responses
	dmFor     []string          // recipients of UserChannelCreate
	posted    map[string]string // the text each message had when it was sent
	// editMentions is the allowed mentions of the last edit of each message; followupMentions that of every follow-up.
	editMentions     map[string]*discordgo.MessageAllowedMentions
	followupMentions []*discordgo.MessageAllowedMentions
	// channelCalls counts GET channel calls: guild discovery runs in thread mode only.
	channelCalls int
	overwrites   []string          // the scope ("app/guild", guild empty = global) of every bulk overwrite, in order
	cleared      []string          // the scopes overwritten with no commands
	parent       map[string]string // channel ID -> parent channel ID, for threads
	channelErr   error
	messageErr   error // fails GET message
	reactErr     error
	reactions    map[string][]string // message ID -> the bot's reactions now
	reactLog     []string            // "+emoji" and "-emoji" in call order
	sendErr      error               // when set, every send fails with it
	sendCalls    int                 // every send attempt so far
	failSendAt   int                 // when > 0, the send attempt with that number (1-based) fails
	appID        string
	guild        string
}

func newFakeDiscord() *fakeDiscord {
	return &fakeDiscord{msgs: map[string]*shownMsg{}, guild: testGuild, reactions: map[string][]string{}}
}

func (d *fakeDiscord) next(prefix string) string { d.n++; return fmt.Sprintf("%s-%d", prefix, d.n) }

func (d *fakeDiscord) ChannelMessageSendComplex(ch string, data *discordgo.MessageSend, _ ...discordgo.RequestOption) (*discordgo.Message, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.sendCalls++
	if d.sendErr != nil {
		return nil, d.sendErr
	}
	if d.failSendAt > 0 && d.sendCalls == d.failSendAt {
		return nil, errors.New("discord send failed")
	}
	id := d.next("msg")
	d.msgs[id] = &shownMsg{Channel: ch, Content: data.Content, Comps: data.Components, Ref: data.Reference,
		AllowedMentions: data.AllowedMentions}
	d.sentOrder = append(d.sentOrder, id)
	if d.posted == nil {
		d.posted = map[string]string{}
	}
	d.posted[id] = data.Content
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
	if d.editMentions == nil {
		d.editMentions = map[string]*discordgo.MessageAllowedMentions{}
	}
	d.editMentions[m.ID] = m.AllowedMentions
	return &discordgo.Message{ID: m.ID}, nil
}

func (d *fakeDiscord) MessageReactionAdd(ch, msgID, emoji string, _ ...discordgo.RequestOption) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.reactErr != nil {
		return d.reactErr
	}
	d.reactions[msgID] = append(d.reactions[msgID], emoji)
	d.reactLog = append(d.reactLog, "+"+emoji)
	return nil
}

func (d *fakeDiscord) MessageReactionRemove(ch, msgID, emoji, user string, _ ...discordgo.RequestOption) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.reactErr != nil {
		return d.reactErr
	}
	if user != "@me" {
		return fmt.Errorf("removing another user's reaction")
	}
	d.reactions[msgID] = slices.DeleteFunc(d.reactions[msgID], func(e string) bool { return e == emoji })
	d.reactLog = append(d.reactLog, "-"+emoji)
	return nil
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

func (d *fakeDiscord) FollowupMessageCreate(i *discordgo.Interaction, _ bool, data *discordgo.WebhookParams, _ ...discordgo.RequestOption) (*discordgo.Message, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.followupMentions = append(d.followupMentions, data.AllowedMentions)
	if data.Flags&discordgo.MessageFlagsEphemeral == 0 {
		// Only the /plan result is public: it is the response of a non-ephemeral deferral.
		if c, ok := i.Data.(discordgo.ApplicationCommandInteractionData); !ok || (c.Name != cmdPlan && c.Name != cmdNote && c.Name != cmdAssist) {
			return nil, fmt.Errorf("follow-up is not ephemeral")
		}
		id := d.next("pub")
		d.msgs[id] = &shownMsg{Channel: i.ChannelID, Content: data.Content, Comps: data.Components}
		d.public = append(d.public, id)
		d.events = append(d.events, "public")
		return &discordgo.Message{ID: id, ChannelID: i.ChannelID}, nil
	}
	d.followups = append(d.followups, data.Content)
	d.events = append(d.events, "followup")
	return &discordgo.Message{ID: d.next("fu")}, nil
}

func (d *fakeDiscord) UserChannelCreate(userID string, _ ...discordgo.RequestOption) (*discordgo.Channel, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.dmFor = append(d.dmFor, userID)
	return &discordgo.Channel{ID: testDM, Type: discordgo.ChannelTypeDM}, nil
}

func (d *fakeDiscord) Channel(id string, _ ...discordgo.RequestOption) (*discordgo.Channel, error) {
	d.mu.Lock()
	d.channelCalls++
	d.mu.Unlock()
	if d.channelErr != nil {
		return nil, d.channelErr
	}
	return &discordgo.Channel{ID: id, GuildID: d.guild, ParentID: d.parent[id]}, nil
}

func (d *fakeDiscord) ChannelMessage(ch, id string, _ ...discordgo.RequestOption) (*discordgo.Message, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.messageErr != nil {
		return nil, d.messageErr
	}
	return &discordgo.Message{ID: id, ChannelID: ch}, nil
}

func (d *fakeDiscord) ApplicationCommandBulkOverwrite(appID, guildID string, cmds []*discordgo.ApplicationCommand, _ ...discordgo.RequestOption) ([]*discordgo.ApplicationCommand, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.overwrites = append(d.overwrites, appID+"/"+guildID)
	if len(cmds) == 0 {
		d.cleared = append(d.cleared, appID+"/"+guildID)
		return cmds, nil
	}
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

// chatCall is one ChatItem call.
type chatCall struct {
	Input   proposer.ChatInput
	History []proposer.ChatTurn
	Message string
}

type fakeReviewer struct {
	mu sync.Mutex
	// chatAnswers are the scripted ChatItem answers, one per call; chatErr fails every call; chatCalls records them.
	chatAnswers []proposer.ChatAnswer
	chatErr     error
	chatCalls   []chatCall
	items       []review.Item
	props       map[string]proposer.Proposal // by task ID
	problems    map[string]string
	proposeErr  map[string]error
	reproposal  proposer.Proposal
	revision    proposer.Proposal
	revProblem  string
	reviseCalls []reviseCall
	proposed    []string
	planDirs    [][]string // the plan dirs of each ProposeItem call's context
	onPropose   func()
	// captures: the proposal and problem every capture gets, and the texts Capture was asked about.
	capProp     proposer.Proposal
	capProblem  string
	capErr      error
	revisePanic bool
	// reviseStarted is closed on the first ReviseItem call; reviseGate, when set, blocks every call until closed.
	reviseStarted chan struct{}
	reviseGate    chan struct{}
	reviseOnce    sync.Once
	captured      []string
	// weekly review: the daily-notes scan result and the vault note index.
	scan      []proposer.ScannedAction
	scanPaths []string
	scanErr   error
	noteIndex []string
	// weekly vault links: the report CheckLinks returns.
	links    vault.LinkReport
	linksErr error
}

func (r *fakeReviewer) Capture(_ context.Context, text string) (review.Item, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.capErr != nil {
		return review.Item{}, r.capErr
	}
	r.captured = append(r.captured, text)
	return review.Item{Capture: text, Input: proposer.ProposalInput{Source: proposer.SourceCapture, Content: text}}, nil
}

func (r *fakeReviewer) LoadContext(context.Context) (*review.Context, error) {
	return &review.Context{}, nil
}

func (r *fakeReviewer) Inbox(context.Context) ([]review.Item, error) { return r.items, nil }

func (r *fakeReviewer) Item(_ context.Context, t todoist.Task) (review.Item, error) {
	return review.Item{Task: t, Capture: t.Content, Fingerprint: todoist.Fingerprint(t)}, nil
}

func (r *fakeReviewer) ActivationItem(ctx context.Context, t todoist.Task) (review.Item, error) {
	it, err := r.Item(ctx, t)
	it.Input.Source = proposer.SourceActivate
	return it, err
}

func (r *fakeReviewer) ScanDailyNotes(context.Context) ([]proposer.ScannedAction, []string, error) {
	return r.scan, r.scanPaths, r.scanErr
}

func (r *fakeReviewer) NoteIndex() ([]string, error) { return r.noteIndex, nil }

func (r *fakeReviewer) CheckLinks(context.Context) (vault.LinkReport, error) {
	return r.links, r.linksErr
}

func (r *fakeReviewer) Warms() bool { return false }

func (r *fakeReviewer) Warm(ctx context.Context, c *review.Context) error { return nil }

func (r *fakeReviewer) ProposeItem(_ context.Context, c *review.Context, it review.Item, _ *proposer.RuleState) (proposer.Proposal, string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.planDirs = append(r.planDirs, c.Prompt.PlanDirs)
	if it.IsCapture() {
		return r.capProp, r.capProblem, nil
	}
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
	r.reviseCalls = append(r.reviseCalls, reviseCall{Task: it.Task.ID, History: history, Message: msg})
	panics, rev, problem := r.revisePanic, r.revision, r.revProblem
	r.mu.Unlock()
	if panics {
		panic("revise exploded")
	}
	if r.reviseStarted != nil {
		r.reviseOnce.Do(func() { close(r.reviseStarted) })
	}
	if r.reviseGate != nil {
		<-r.reviseGate
	}
	return rev, problem, nil
}

func (r *fakeReviewer) ChatItem(_ context.Context, _ *review.Context, in proposer.ChatInput, history []proposer.ChatTurn, msg string) (proposer.ChatAnswer, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.chatCalls = append(r.chatCalls, chatCall{Input: in, History: history, Message: msg})
	if r.chatErr != nil {
		return proposer.ChatAnswer{}, r.chatErr
	}
	if len(r.chatAnswers) == 0 {
		return proposer.ChatAnswer{}, errors.New("no scripted chat answer")
	}
	a := r.chatAnswers[0]
	r.chatAnswers = r.chatAnswers[1:]
	return a, nil
}

func (r *fakeReviewer) chats() []chatCall {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]chatCall(nil), r.chatCalls...)
}

// ---- fake Todoist ----

type fakeTodo struct {
	tasks   map[string]todoist.Task
	overdue int // count of blank overdue tasks, when overdueTasks is nil
	// overdueTasks is what the overdue filter returns; projects and open feed phase 2.
	overdueTasks []todoist.Task
	projects     []todoist.Project
	open         []todoist.Task
	completed    []todoist.Task // what ListCompletedTasks returns, whatever the window
	comments     map[string][]todoist.Comment
	sections     map[string][]todoist.Section // by project ID
	taskErr      error                        // GetTask fails with it for every task
	searches     []string                     // the typed text of every "search:" filter
}

func (f *fakeTodo) GetTask(_ context.Context, id string) (todoist.Task, error) {
	t, ok := f.tasks[id]
	if !ok {
		return todoist.Task{}, fmt.Errorf("task %s: %w", id, todoist.ErrNotFound)
	}
	if f.taskErr != nil {
		return todoist.Task{}, f.taskErr
	}
	return t, nil
}

func (f *fakeTodo) ListTasksByFilter(_ context.Context, q string) ([]todoist.Task, error) {
	if typed, ok := strings.CutPrefix(q, "search: "); ok {
		f.searches = append(f.searches, typed)
		var out []todoist.Task
		for _, t := range f.tasks {
			if strings.Contains(strings.ToLower(t.Content), strings.ToLower(typed)) {
				out = append(out, t)
			}
		}
		return out, nil
	}
	if q != "overdue" {
		return nil, fmt.Errorf("unexpected filter %q", q)
	}
	if f.overdueTasks != nil {
		return f.overdueTasks, nil
	}
	return make([]todoist.Task, f.overdue), nil
}

func (f *fakeTodo) ListProjects(context.Context) ([]todoist.Project, error) { return f.projects, nil }

func (f *fakeTodo) ListSections(_ context.Context, projectID string) ([]todoist.Section, error) {
	return f.sections[projectID], nil
}

func (f *fakeTodo) ListTasks(_ context.Context, q todoist.TaskQuery) ([]todoist.Task, error) {
	if q.ParentID != "" && q == (todoist.TaskQuery{ParentID: q.ParentID}) { // the subtasks of a task
		var out []todoist.Task
		for _, t := range f.open {
			if t.ParentID == q.ParentID {
				out = append(out, t)
			}
		}
		return out, nil
	}
	if q.ProjectID != "" && q == (todoist.TaskQuery{ProjectID: q.ProjectID}) { // the tasks of a project
		var out []todoist.Task
		for _, t := range f.open {
			if t.ProjectID == q.ProjectID {
				out = append(out, t)
			}
		}
		return out, nil
	}
	if q != (todoist.TaskQuery{}) {
		return nil, fmt.Errorf("unexpected task query %+v", q)
	}
	return f.open, nil
}

func (f *fakeTodo) ListCompletedTasks(context.Context, time.Time, time.Time) ([]todoist.Task, error) {
	return f.completed, nil
}

func (f *fakeTodo) ListComments(_ context.Context, id string) ([]todoist.Comment, error) {
	return f.comments[id], nil
}

// ---- fake planner ----

type fakePlanner struct {
	mu         sync.Mutex
	dirs       []string
	listErr    error
	launchErr  error
	result     plansession.LaunchResult
	launches   []plansession.LaunchRequest
	lists      int
	gate       chan struct{} // when set, Launch blocks until it is closed
	started    chan struct{}
	startedOne sync.Once
	// Relay: pollMsgs holds one batch per RelayPoll call (then empty); polls, answers and closes record the calls.
	pollMsgs      [][]plansession.RelayMessage
	pollErr       error
	polls         [][]plansession.RelayAck
	answerWaiting bool
	answerErr     error
	answers       []plansession.RelayAnswerRequest
	closes        []int64
	// Files: puts records the uploads; putErr fails them.
	puts   []putFile
	putErr error
}

type putFile struct {
	Name string
	Data []byte
}

func (p *fakePlanner) PutFile(_ context.Context, name string, data []byte) (string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.putErr != nil {
		return "", p.putErr
	}
	p.puts = append(p.puts, putFile{name, slices.Clone(data)})
	return fmt.Sprintf("/tmp/gtd-review-files-test-%d/%s", len(p.puts), name), nil
}

func (p *fakePlanner) RelayPoll(_ context.Context, acks []plansession.RelayAck) ([]plansession.RelayMessage, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.polls = append(p.polls, slices.Clone(acks))
	if p.pollErr != nil {
		return nil, p.pollErr
	}
	if len(p.pollMsgs) == 0 {
		return nil, nil
	}
	batch := p.pollMsgs[0]
	p.pollMsgs = p.pollMsgs[1:]
	return batch, nil
}

func (p *fakePlanner) RelayAnswer(_ context.Context, req plansession.RelayAnswerRequest) (bool, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.answerErr != nil {
		return false, p.answerErr
	}
	p.answers = append(p.answers, req)
	return p.answerWaiting, nil
}

func (p *fakePlanner) RelayClose(_ context.Context, launchID int64) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.closes = append(p.closes, launchID)
	return nil
}

func (p *fakePlanner) ListDirs(context.Context) ([]string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.lists++
	return p.dirs, p.listErr
}

func (p *fakePlanner) Launch(_ context.Context, req plansession.LaunchRequest) (plansession.LaunchResult, error) {
	p.mu.Lock()
	p.launches = append(p.launches, req)
	err, res := p.launchErr, p.result
	p.mu.Unlock()
	if p.started != nil {
		p.startedOne.Do(func() { close(p.started) })
	}
	if p.gate != nil {
		<-p.gate
	}
	return res, err
}

func (p *fakePlanner) launched() []plansession.LaunchRequest {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]plansession.LaunchRequest(nil), p.launches...)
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
	// Comment: texts holds what the bot asked to comment; dry makes the step dry_run; gone and failure script the
	// answer. Like internal/apply, a comment records its step.
	texts   []string
	dry     bool
	gone    bool
	failure string
	// Apply: failKind makes applies of that kind fail; dry makes the default result a dry run.
	failKind apply.Kind
	// afterApply runs at the end of every Apply, after the row was updated.
	afterApply func()
}

func (a *fakeApplier) Comment(ctx context.Context, proposalID int64, text string) (apply.StepResult, bool, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.texts = append(a.texts, text)
	if a.gone {
		return apply.StepResult{}, true, nil
	}
	res := apply.StepResult{Step: "comment", Status: store.StepOK}
	switch {
	case a.failure != "":
		res.Status, res.Error = store.StepFailed, a.failure
	case a.dry:
		res.Status = store.StepDryRun
	}
	_, err := a.st.RecordApplyStep(ctx, store.ApplyStep{ProposalID: proposalID, Step: res.Step, Status: res.Status, Error: res.Error})
	return res, false, err
}

func (a *fakeApplier) comments() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]string(nil), a.texts...)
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
		res = apply.Result{Status: apply.StatusApplied, Outcome: "filed", DryRun: a.dry,
			Steps: []apply.StepResult{{Step: "move", Status: "ok"}, {Step: "update", Status: "ok"}}}
		if req.Kind == apply.KindActions {
			res.Outcome = store.OutcomeActioned
			res.Steps = []apply.StepResult{{Step: "update", Status: store.StepOK}}
			if a.dry {
				res.Steps[0].Status = store.StepDryRun
			}
			if err := a.recordChatSteps(ctx, req); err != nil {
				return apply.Result{}, err
			}
		}
		if a.failKind != "" && a.failKind == req.Kind {
			res = apply.Result{Status: apply.StatusFailed, Steps: []apply.StepResult{{Step: "write_note", Status: store.StepFailed, Error: "note changed since the review read it"}}}
		}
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
	if a.afterApply != nil {
		a.afterApply()
	}
	return res, err
}

// recordChatSteps records one step per action of the chat plan, like internal/apply does.
func (a *fakeApplier) recordChatSteps(ctx context.Context, req apply.Request) error {
	plan, err := a.st.GetChatPlan(ctx, req.ChatPlanID)
	if err != nil {
		return err
	}
	var actions []proposer.ChatAction
	if err := json.Unmarshal(plan.Actions, &actions); err != nil {
		return err
	}
	status := store.StepOK
	if a.dry {
		status = store.StepDryRun
	}
	for n := range actions {
		_, err := a.st.RecordApplyStep(ctx, store.ApplyStep{ProposalID: req.ProposalID, Step: "update", Status: status,
			Detail: fmt.Sprintf("chat %d action %d", plan.ID, n+1)})
		if err != nil {
			return err
		}
	}
	return nil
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
	pl   *fakePlanner
}

func newEnv(t *testing.T) *env { return newEnvWith(t, nil) }

// newPlanEnv is newEnv with plan sessions on: two allowed dirs and the chart's default prompt template.
func newPlanEnv(t *testing.T) *env {
	pl := &fakePlanner{dirs: []string{"/home/u/homelab", "/home/u/projects/gtd-review"},
		result: plansession.LaunchResult{Session: "gtd-review", TabID: 7, TabNumber: 3}}
	return newEnvWith(t, func(c *Config) {
		c.Planner, c.PlanPromptPath, c.TernWebURL = pl, "../plansession/testdata/plan-prompt.md", "https://tern.example"
		c.AssistPromptPath = "../plansession/testdata/assist-prompt.md"
	})
}

// testProjectRules are the project rules of production.
var testProjectRules = ProjectRules{
	CoverageExcluded:      []string{"Clients", "One-off tasks", "Focus - Personal", "Focus - Professional"},
	SweepExcludedPrefixes: []string{"Focus - "},
	SubtaskProjects:       []string{"Clients"},
	OverviewProjects:      []string{"Clients", "Side Project"},
	OverviewDir:           "10-Resources/Work",
}

func newEnvWith(t *testing.T, tune func(*Config)) *env {
	t.Helper()
	st := store.New(dbtest.New(t))
	dc := newFakeDiscord()
	rv := &fakeReviewer{props: map[string]proposer.Proposal{}, problems: map[string]string{}, proposeErr: map[string]error{}}
	todo := &fakeTodo{tasks: map[string]todoist.Task{}}
	ap := &fakeApplier{st: st, results: map[int64]apply.Result{}}
	loc, _ := time.LoadLocation("America/New_York")
	cfg := Config{
		UserID: testUser, ChannelID: testChannel, Location: loc, Planner: &fakePlanner{}, Projects: testProjectRules,
		Now: func() time.Time { return time.Date(2026, 11, 30, 7, 30, 0, 0, loc) },
	}
	if tune != nil {
		tune(&cfg)
	}
	b := New(cfg, dc, st, rv, todo, ap)
	if err := b.Setup(context.Background(), "app-1"); err != nil {
		t.Fatal(err)
	}
	pl, _ := cfg.Planner.(*fakePlanner)
	return &env{t: t, bot: b, dc: dc, st: st, rv: rv, todo: todo, ap: ap, pl: pl}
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
	if channel == testDM {
		m.GuildID = "" // a DM has no guild
	}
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

// clickIn is click for a message component in a channel; values are the picks of a select menu.
func (e *env) clickIn(channel, msgID, customID string, values ...string) {
	e.bot.HandleInteraction(&discordgo.InteractionCreate{Interaction: &discordgo.Interaction{
		ID: "i-" + customID, Token: "tok", Type: discordgo.InteractionMessageComponent, ChannelID: channel,
		Member:  &discordgo.Member{User: &discordgo.User{ID: testUser}},
		Message: &discordgo.Message{ID: msgID, ChannelID: channel},
		Data:    discordgo.MessageComponentInteractionData{CustomID: customID, Values: values},
	}})
}

func (e *env) planCommand(prompt, dir string) {
	e.bot.HandleInteraction(&discordgo.InteractionCreate{Interaction: &discordgo.Interaction{
		ID: "i-plan", Token: "tok", Type: discordgo.InteractionApplicationCommand, ChannelID: testChannel,
		Member: &discordgo.Member{User: &discordgo.User{ID: testUser}},
		Data: discordgo.ApplicationCommandInteractionData{Name: cmdPlan, Options: []*discordgo.ApplicationCommandInteractionDataOption{
			{Name: optPrompt, Type: discordgo.ApplicationCommandOptionString, Value: prompt},
			{Name: optDir, Type: discordgo.ApplicationCommandOptionString, Value: dir},
		}},
	}})
}

func (e *env) autocomplete(typed string) []*discordgo.ApplicationCommandOptionChoice {
	e.bot.HandleInteraction(&discordgo.InteractionCreate{Interaction: &discordgo.Interaction{
		ID: "i-ac", Token: "tok", Type: discordgo.InteractionApplicationCommandAutocomplete, ChannelID: testChannel,
		Member: &discordgo.Member{User: &discordgo.User{ID: testUser}},
		Data: discordgo.ApplicationCommandInteractionData{Name: cmdPlan, Options: []*discordgo.ApplicationCommandInteractionDataOption{
			{Name: optDir, Type: discordgo.ApplicationCommandOptionString, Value: typed, Focused: true},
		}},
	}})
	a := e.dc.acks[len(e.dc.acks)-1]
	if a.Type != discordgo.InteractionApplicationCommandAutocompleteResult {
		e.t.Fatalf("response type = %v", a.Type)
	}
	return a.Data.Choices
}
