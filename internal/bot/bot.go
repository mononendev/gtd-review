// Package bot is the Discord front end of a review: it posts one message per Inbox item, routes taps and replies,
// and shows what internal/apply did. It writes to Todoist and the vault only through apply.Applier.
package bot

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/bwmarrin/discordgo"

	"github.com/mononendev/gtd-review/internal/apply"
	"github.com/mononendev/gtd-review/internal/plansession"
	"github.com/mononendev/gtd-review/internal/proposer"
	"github.com/mononendev/gtd-review/internal/review"
	"github.com/mononendev/gtd-review/internal/store"
	"github.com/mononendev/gtd-review/internal/todoist"
	"github.com/mononendev/gtd-review/internal/vault"
)

// shutdownGrace is how long Run waits for running handlers after the session closes before it cancels them.
const shutdownGrace = 10 * time.Second

// Reviewer is the part of *review.Runner the bot uses.
type Reviewer interface {
	LoadContext(ctx context.Context) (*review.Context, error)
	Inbox(ctx context.Context) ([]review.Item, error)
	Item(ctx context.Context, t todoist.Task) (review.Item, error)
	Capture(ctx context.Context, text string) (review.Item, error)
	ProposeItem(ctx context.Context, c *review.Context, it review.Item, state *proposer.RuleState) (proposer.Proposal, string, error)
	ReviseItem(ctx context.Context, c *review.Context, it review.Item, history []proposer.Turn, userMessage string, state *proposer.RuleState) (proposer.Proposal, string, error)
	// ChatItem answers a reply on a review item with a reply text and proposed actions.
	ChatItem(ctx context.Context, c *review.Context, in proposer.ChatInput, history []proposer.ChatTurn, userMessage string) (proposer.ChatAnswer, error)
	ActivationItem(ctx context.Context, t todoist.Task) (review.Item, error)
	ScanDailyNotes(ctx context.Context) ([]proposer.ScannedAction, []string, error)
	NoteIndex() ([]string, error)
	// CheckLinks scans the vault notes changed in the last 7 days for link fixes.
	CheckLinks(ctx context.Context) (vault.LinkReport, error)
	// Warms reports whether Warm does anything; Warm loads the review prompt into the proposer's cache.
	Warms() bool
	Warm(ctx context.Context, c *review.Context) error
}

var _ Reviewer = (*review.Runner)(nil)

// Todo is the part of the Todoist client the bot reads.
type Todo interface {
	GetTask(ctx context.Context, id string) (todoist.Task, error)
	ListTasks(ctx context.Context, q todoist.TaskQuery) ([]todoist.Task, error)
	ListTasksByFilter(ctx context.Context, query string) ([]todoist.Task, error)
	ListCompletedTasks(ctx context.Context, since, until time.Time) ([]todoist.Task, error)
	ListProjects(ctx context.Context) ([]todoist.Project, error)
	ListComments(ctx context.Context, taskID string) ([]todoist.Comment, error)
	ListSections(ctx context.Context, projectID string) ([]todoist.Section, error)
}

var _ Todo = todoist.API(nil)

// Config holds the bot's settings.
type Config struct {
	UserID    string // the only user the bot listens to
	ChannelID string // the channel that holds the review threads (thread mode)
	// DM runs the reviews in the DM with UserID instead of in threads of ChannelID.
	DM bool
	// MentionUser @mentions UserID on the review header and on reminders (live mode only).
	MentionUser bool
	Location    *time.Location
	Logger      *slog.Logger
	Now         func() time.Time
	// Planner runs plan sessions on the agents VM. Required: Setup fails without it.
	Planner        Planner
	PlanPromptPath string // the prompt template, read on every launch
	// AssistPromptPath is the prompt template of assist sessions, read on every launch.
	AssistPromptPath string
	TernWebURL       string // shown in the launch result
	// Projects are the project rules from the configuration; the zero value applies none.
	Projects ProjectRules
}

// ProjectRules names the projects the review treats specially. Matching: coverage exclusions are exact and
// case-insensitive; sweep prefixes are case-sensitive prefixes; subtask and overview projects are exact names.
type ProjectRules struct {
	CoverageExcluded      []string // projects the next-action coverage never reports (Inbox and Someday are always left out)
	SweepExcludedPrefixes []string // projects with one of these name prefixes are left out of the weekly sweep
	SubtaskProjects       []string // projects whose subtasks never hold next
	OverviewProjects      []string // projects that must have an overview note under OverviewDir
	OverviewDir           string   // vault directory of the overview notes, without a trailing slash
}

func (r ProjectRules) coverageExcluded(name string) bool {
	return strings.EqualFold(name, proposer.InboxProject) || strings.EqualFold(name, proposer.SomedayProject) ||
		slices.ContainsFunc(r.CoverageExcluded, func(e string) bool { return strings.EqualFold(e, name) })
}

func (r ProjectRules) sweepExcluded(name string) bool {
	return slices.ContainsFunc(r.SweepExcludedPrefixes, func(p string) bool { return strings.HasPrefix(name, p) })
}

func (r ProjectRules) subtaskProject(name string) bool {
	return slices.Contains(r.SubtaskProjects, name)
}

func (r ProjectRules) overviewProject(name string) bool {
	return slices.Contains(r.OverviewProjects, name)
}

// Bot handles Discord events for one guild and one user.
type Bot struct {
	cfg   Config
	dc    Discord
	st    *store.Store
	rv    Reviewer
	todo  Todo
	ap    apply.Applier
	log   *slog.Logger
	ctx   context.Context
	wg    sync.WaitGroup
	mu    sync.Mutex
	locks map[int64]*sync.Mutex
	// propLocks serialize the work on one capture (guarded by mu).
	propLocks map[int64]*sync.Mutex
	// parents caches the parent channel of every channel a message came from (guarded by mu).
	parents map[string]string
	// posting marks reviews whose phase 2 is still posting.
	posting map[int64]bool
	// activating marks Someday activations that are being proposed ("<review>:<task>"), so a double tap proposes once.
	actMu      sync.Mutex
	activating map[string]bool
	// dirs are the allowed plan directories, read from the agents VM at each review start (guarded by mu).
	dirs []string
	// relayAcks are the relay messages delivered since the last poll; relayDown is whether the last poll failed.
	// Only the relay loop touches them.
	relayAcks []plansession.RelayAck
	relayDown bool
	// http downloads Discord attachments; nil means http.DefaultClient.
	http *http.Client

	guildID string
	appID   string
	dmID    string // the DM channel with UserID (DM mode)
}

// New returns a Bot. Call Setup before events arrive.
func New(cfg Config, dc Discord, st *store.Store, rv Reviewer, todo Todo, ap apply.Applier) *Bot {
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Location == nil {
		cfg.Location = time.UTC
	}
	return &Bot{cfg: cfg, dc: dc, st: st, rv: rv, todo: todo, ap: ap, log: cfg.Logger,
		ctx: context.Background(), locks: map[int64]*sync.Mutex{}, propLocks: map[int64]*sync.Mutex{}, parents: map[string]string{}, posting: map[int64]bool{}, activating: map[string]bool{}}
}

// Setup reads the guild from the review channel and registers the guild commands (thread mode), or opens the DM and
// registers global DM commands (DM mode), then reads the plan directories.
func (b *Bot) Setup(ctx context.Context, appID string) error {
	if b.cfg.Planner == nil {
		return errors.New("bot: Config.Planner is required")
	}
	b.appID = appID
	if b.cfg.DM {
		dm, err := b.dc.UserChannelCreate(b.cfg.UserID)
		if err != nil {
			return fmt.Errorf("bot: open DM with user %s: %w", b.cfg.UserID, err)
		}
		b.dmID = dm.ID // global commands: no guild
	} else {
		ch, err := b.dc.Channel(b.cfg.ChannelID)
		if err != nil {
			return fmt.Errorf("bot: get channel %s: %w", b.cfg.ChannelID, err)
		}
		if ch.GuildID == "" {
			return fmt.Errorf("bot: channel %s is not in a guild", b.cfg.ChannelID)
		}
		b.guildID = ch.GuildID
	}
	if _, err := b.dc.ApplicationCommandBulkOverwrite(appID, b.guildID, b.commands()); err != nil {
		return fmt.Errorf("bot: register commands: %w", err)
	}
	b.clearOtherScope(ctx)
	if caps, err := b.st.OpenCaptures(ctx); err != nil {
		b.log.Warn("bot: count open captures", "err", err)
	} else if len(caps) > 0 {
		b.log.Info("bot: open captures", "count", len(caps))
	}
	b.refreshPlanDirs(ctx)
	return nil
}

// clearOtherScope removes the commands the other mode registered earlier, so a switch does not leave them behind.
// Thread mode clears the global commands. DM mode clears the commands of the guild of GTD_REVIEW_DISCORD_CHANNEL_ID
// when it is still set; without it, see "Discord mode" in docs/DEPLOY.md. Failures are logged: the commands of the
// current mode are already registered.
func (b *Bot) clearOtherScope(ctx context.Context) {
	guild := ""
	if b.cfg.DM {
		if b.cfg.ChannelID == "" {
			return
		}
		ch, err := b.dc.Channel(b.cfg.ChannelID)
		if err != nil || ch.GuildID == "" {
			b.log.Warn("bot: find the old thread-mode guild; its commands stay", "channel_id", b.cfg.ChannelID, "err", err)
			return
		}
		guild = ch.GuildID
	}
	if _, err := b.dc.ApplicationCommandBulkOverwrite(b.appID, guild, []*discordgo.ApplicationCommand{}); err != nil {
		b.log.Warn("bot: clear the other mode's commands", "guild_id", guild, "err", err)
	}
}

// Wait blocks until every goroutine started by an event handler has finished.
func (b *Bot) Wait() { b.wg.Wait() }

// spawn runs fn after the handler has acknowledged the event.
func (b *Bot) spawn(fn func(ctx context.Context)) {
	b.wg.Add(1)
	go func() {
		defer b.wg.Done()
		defer func() {
			if r := recover(); r != nil {
				b.log.Error("bot: handler panic", "panic", fmt.Sprint(r))
			}
		}()
		fn(b.ctx)
	}()
}

// lockReview serializes the work on one review's items.
func (b *Bot) lockReview(id int64) (unlock func()) {
	b.mu.Lock()
	l := b.locks[id]
	if l == nil {
		l = &sync.Mutex{}
		b.locks[id] = l
	}
	b.mu.Unlock()
	l.Lock()
	return l.Unlock
}

// edit replaces a message's text and buttons. A nil comps removes the buttons. Failures are logged: the store is
// already right, and the next edit fixes the message.
func (b *Bot) edit(channelID, messageID, content string, comps []discordgo.MessageComponent) {
	b.editAllowing(channelID, messageID, content, comps, &discordgo.MessageAllowedMentions{})
}

// editAllowing is edit with the mentions that may resolve in the text. Only a header edit that keeps the mention
// line passes a non-empty set (see withMention); Discord does not notify on edits.
func (b *Bot) editAllowing(channelID, messageID, content string, comps []discordgo.MessageComponent, allowed *discordgo.MessageAllowedMentions) {
	if channelID == "" || messageID == "" {
		return
	}
	if comps == nil {
		comps = []discordgo.MessageComponent{}
	}
	content = truncate(content, maxMessage)
	if _, err := b.dc.ChannelMessageEditComplex(&discordgo.MessageEdit{
		ID: messageID, Channel: channelID, Content: &content, Components: &comps, AllowedMentions: allowed,
	}); err != nil {
		b.log.Warn("bot: edit message", "message_id", messageID, "err", err)
	}
}

// post sends a message and returns its ID.
func (b *Bot) post(channelID, content string, comps []discordgo.MessageComponent, ref *discordgo.MessageReference) (string, error) {
	m, err := b.dc.ChannelMessageSendComplex(channelID, &discordgo.MessageSend{
		Content: truncate(content, maxMessage), Components: comps, Reference: ref,
		AllowedMentions: &discordgo.MessageAllowedMentions{},
	})
	if err != nil {
		return "", err
	}
	return m.ID, nil
}

// mentionSuffix is the last line of a starter message: the mention of the user, or nothing when mentions are off.
func (b *Bot) mentionSuffix() string {
	if !b.cfg.MentionUser {
		return ""
	}
	return "\n<@" + b.cfg.UserID + ">"
}

// withMention appends the mention of the user on the last line and returns the allowed mentions that go with the text.
// With mentions off the text stays as it is and no one is mentioned.
func (b *Bot) withMention(text string) (string, *discordgo.MessageAllowedMentions) {
	if !b.cfg.MentionUser {
		return text, &discordgo.MessageAllowedMentions{}
	}
	return text + b.mentionSuffix(), &discordgo.MessageAllowedMentions{Users: []string{b.cfg.UserID}}
}

// postMention is post for a starter message: it ends with the mention of the user when mentions are on.
func (b *Bot) postMention(channelID, content string, comps []discordgo.MessageComponent) (string, error) {
	content, allowed := b.withMention(truncate(content, maxMessage-len(b.mentionSuffix())))
	m, err := b.dc.ChannelMessageSendComplex(channelID, &discordgo.MessageSend{
		Content: content, Components: comps, AllowedMentions: allowed,
	})
	if err != nil {
		return "", err
	}
	return m.ID, nil
}

// intents are the gateway intents: guild messages in thread mode, DMs in DM mode. Thread mode needs the privileged
// message content intent (enable it in the developer portal); a DM message carries its content without it.
func intents(dm bool) discordgo.Intent {
	if dm {
		return discordgo.IntentsGuilds | discordgo.IntentsDirectMessages
	}
	return discordgo.IntentsGuilds | discordgo.IntentsGuildMessages | discordgo.IntentMessageContent
}

// Deps is what Run needs.
type Deps struct {
	Config   Config
	Token    string
	Store    *store.Store
	Reviewer Reviewer
	Todo     Todo
	Applier  apply.Applier
	// Ready, when set, is called with the bot once the gateway session is open and the commands are registered.
	Ready func(*Bot)
}

// Run connects to Discord and serves until ctx is cancelled, then closes the session.
func Run(ctx context.Context, d Deps) error {
	s, err := discordgo.New("Bot " + d.Token)
	if err != nil {
		return err
	}
	s.Identify.Intents = intents(d.Config.DM)
	b := New(d.Config, s, d.Store, d.Reviewer, d.Todo, d.Applier)
	// Handlers outlive ctx: on shutdown the gateway closes first, running handlers get time to finish, then they are cancelled.
	hctx, cancelHandlers := context.WithCancel(context.WithoutCancel(ctx))
	defer cancelHandlers()
	b.ctx = hctx
	s.AddHandler(func(_ *discordgo.Session, e *discordgo.InteractionCreate) { b.HandleInteraction(e) })
	s.AddHandler(func(_ *discordgo.Session, e *discordgo.MessageCreate) { b.HandleMessage(e) })
	if err := s.Open(); err != nil {
		return fmt.Errorf("bot: open gateway: %w", err)
	}
	closed := false
	closeSession := func() error {
		if closed {
			return nil
		}
		closed = true
		return s.Close()
	}
	defer closeSession() //nolint:errcheck
	if s.State == nil || s.State.User == nil {
		return errors.New("bot: gateway did not report the bot user")
	}
	if err := b.Setup(ctx, s.State.User.ID); err != nil {
		return err
	}
	b.wg.Add(1)
	go func() { defer b.wg.Done(); b.relayLoop(ctx) }()
	b.log.Info("bot: ready", "guild_id", b.guildID, "dm", b.cfg.DM)
	if d.Ready != nil {
		d.Ready(b)
	}
	<-ctx.Done()
	closeErr := closeSession() // no new events after this, so Wait cannot race an Add
	done := make(chan struct{})
	go func() { b.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(shutdownGrace):
		b.log.Warn("bot: handlers still running at shutdown")
		cancelHandlers()
		<-done
	}
	return closeErr
}
