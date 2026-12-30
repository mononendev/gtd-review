package bot

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/bwmarrin/discordgo"

	"github.com/mononendev/gtd-review/internal/apply"
	"github.com/mononendev/gtd-review/internal/store"
)

// Discord is every discordgo call the bot makes. *discordgo.Session implements it; tests use a fake.
type Discord interface {
	ChannelMessageSendComplex(channelID string, data *discordgo.MessageSend, options ...discordgo.RequestOption) (*discordgo.Message, error)
	ChannelMessageEditComplex(m *discordgo.MessageEdit, options ...discordgo.RequestOption) (*discordgo.Message, error)
	MessageReactionAdd(channelID, messageID, emojiID string, options ...discordgo.RequestOption) error
	MessageReactionRemove(channelID, messageID, emojiID, userID string, options ...discordgo.RequestOption) error
	ThreadStartComplex(channelID string, data *discordgo.ThreadStart, options ...discordgo.RequestOption) (*discordgo.Channel, error)
	InteractionRespond(interaction *discordgo.Interaction, resp *discordgo.InteractionResponse, options ...discordgo.RequestOption) error
	FollowupMessageCreate(interaction *discordgo.Interaction, wait bool, data *discordgo.WebhookParams, options ...discordgo.RequestOption) (*discordgo.Message, error)
	Channel(channelID string, options ...discordgo.RequestOption) (*discordgo.Channel, error)
	ChannelMessage(channelID, messageID string, options ...discordgo.RequestOption) (*discordgo.Message, error)
	UserChannelCreate(recipientID string, options ...discordgo.RequestOption) (*discordgo.Channel, error)
	ApplicationCommandBulkOverwrite(appID string, guildID string, commands []*discordgo.ApplicationCommand, options ...discordgo.RequestOption) ([]*discordgo.ApplicationCommand, error)
}

var _ Discord = (*discordgo.Session)(nil)

// Custom ID verbs. A custom ID is "<verb>:<id>" where id is a proposal ID, or a review ID for the review-level verbs.
const (
	verbApply        = "apply"
	verbDiscuss      = "discuss"
	verbSomeday      = "someday"
	verbTrash        = "trash"
	verbComplete     = "complete"
	verbRetry        = "retry"
	verbApplyAll     = "applyall"
	verbNextPhase    = "nextphase"
	verbDone         = "done"
	verbKeep         = "keep"
	verbResched      = "resched"
	verbReschedModal = "reschedmodal"
	verbNextPick     = "nextpick"
	verbPlan         = "plan"
	verbPlanDir      = "plandir"
	verbPlanLaunch   = "planlaunch"
	verbPlanRetry    = "planretry"
	verbAssist       = "assist"
	verbClose        = "close"
)

// componentHandler handles the taps of one verb. A handler with modal set opens a modal as the first response (no
// acknowledgement, no run); any other is acknowledged first and then run in a goroutine.
type componentHandler struct {
	run   func(b *Bot, ctx context.Context, i *discordgo.Interaction, id int64, extra string)
	modal func(b *Bot, i *discordgo.Interaction, id int64)
}

var components = map[string]componentHandler{}

// registerComponent adds the handler of a verb; a duplicate is a programming error.
func registerComponent(verb string, h componentHandler) {
	if _, dup := components[verb]; dup {
		panic("bot: duplicate component verb " + verb)
	}
	components[verb] = h
}

type modalHandler = func(b *Bot, i *discordgo.Interaction, id int64, data discordgo.ModalSubmitInteractionData)

var modals = map[string]modalHandler{}

// registerModal adds the handler of a modal's submit; a duplicate is a programming error.
func registerModal(verb string, h modalHandler) {
	if _, dup := modals[verb]; dup {
		panic("bot: duplicate modal verb " + verb)
	}
	modals[verb] = h
}

// customID builds "<verb>:<id>" plus optional ":<extra>" segments.
func customID(verb string, id int64, extra ...string) string {
	return strings.Join(append([]string{verb, strconv.FormatInt(id, 10)}, extra...), ":")
}

// parseID splits a custom ID. extra is everything after the second colon.
func parseID(s string) (verb string, id int64, extra string, err error) {
	parts := strings.SplitN(s, ":", 3)
	if len(parts) < 2 {
		return "", 0, "", fmt.Errorf("malformed custom id %q", s)
	}
	id, err = strconv.ParseInt(parts[1], 10, 64)
	if err != nil {
		return "", 0, "", fmt.Errorf("malformed custom id %q", s)
	}
	if len(parts) == 3 {
		extra = parts[2]
	}
	return parts[0], id, extra, nil
}

// retryID encodes the kind of the failed apply so a Retry repeats it (a failed 💤 retries as 💤, not as the
// proposal's own action). KindApply is the default and is left out. A reschedule carries its date.
func retryID(proposalID int64, kind apply.Kind, date string) string {
	switch {
	case kind == apply.KindApply || kind == "":
		return customID(verbRetry, proposalID)
	case kind == apply.KindReschedule && date != "":
		return customID(verbRetry, proposalID, string(kind)+":"+date)
	}
	return customID(verbRetry, proposalID, string(kind))
}

// Slash commands registered in the guild.
const (
	cmdReview       = "review"
	cmdReviewStatus = "review-status"
	cmdWeeklyReview = "weekly-review"
	cmdBrainDump    = "brain-dump"
	cmdPlan         = "plan"
	cmdNote         = "note"
	cmdAssist       = "assist"

	optPrompt  = "prompt"
	optDir     = "dir"
	optText    = "text"
	optTask    = "task"
	optRequest = "request"
)

// commands returns the slash commands. In DM mode they are global commands that work in the DM with the bot, for a
// guild-installed or user-installed app.
func (b *Bot) commands() []*discordgo.ApplicationCommand {
	cmds := b.baseCommands()
	if b.cfg.DM {
		for _, c := range cmds {
			c.Contexts = &[]discordgo.InteractionContextType{discordgo.InteractionContextBotDM}
			c.IntegrationTypes = &[]discordgo.ApplicationIntegrationType{
				discordgo.ApplicationIntegrationGuildInstall, discordgo.ApplicationIntegrationUserInstall}
		}
	}
	return cmds
}

func (b *Bot) baseCommands() []*discordgo.ApplicationCommand {
	return []*discordgo.ApplicationCommand{
		{Name: cmdReview, Description: "Start a review of the Todoist Inbox"},
		{Name: cmdWeeklyReview, Description: "Start a weekly GTD review"},
		{Name: cmdBrainDump, Description: "Start a brain dump: each line you send becomes an Inbox task"},
		{Name: cmdReviewStatus, Description: "Show the open review"},
		{Name: cmdNote, Description: "Capture a note for the vault", Options: []*discordgo.ApplicationCommandOption{
			{Type: discordgo.ApplicationCommandOptionString, Name: optText, Description: "What to note", Required: true, MaxLength: 4000},
		}},
		{
			Name: cmdPlan, Description: "Start an omp plan session on the agents VM",
			Options: []*discordgo.ApplicationCommandOption{
				{Type: discordgo.ApplicationCommandOptionString, Name: optPrompt, Description: "What to plan", Required: true, MaxLength: 4000},
				{Type: discordgo.ApplicationCommandOptionString, Name: optDir, Description: "Project directory", Required: true, Autocomplete: true},
				fileOption,
			},
		},
		{Name: cmdAssist, Description: "Start an omp assist session for a Todoist task", Options: []*discordgo.ApplicationCommandOption{
			{Type: discordgo.ApplicationCommandOptionString, Name: optTask, Description: "Task (type to search)", Required: true, Autocomplete: true},
			{Type: discordgo.ApplicationCommandOptionString, Name: optRequest, Description: "What the agent should do (default: the task)", MaxLength: 1000},
			fileOption,
		}},
	}
}

// fileOption is the optional attachment of /plan and /assist.
var fileOption = &discordgo.ApplicationCommandOption{
	Type: discordgo.ApplicationCommandOptionAttachment, Name: optFile, Description: "A file for the session (kept about a day)",
}

// reviewLink points to a review: its thread, or in DM mode its header message in the DM.
func (b *Bot) reviewLink(r store.Review) string {
	if b.cfg.DM {
		return fmt.Sprintf("https://discord.com/channels/@me/%s/%s", r.DiscordThreadID, r.HeaderMessageID)
	}
	return fmt.Sprintf("https://discord.com/channels/%s/%s", b.guildID, r.DiscordThreadID)
}

// discordCode returns the Discord JSON error code of err, if it is a REST error that carries one.
func discordCode(err error) (int, bool) {
	var rerr *discordgo.RESTError
	if !errors.As(err, &rerr) || rerr.Message == nil {
		return 0, false
	}
	return rerr.Message.Code, true
}

// deletedInDiscord reports Discord's "Unknown Channel" (10003) and "Unknown Message" (10008) errors.
func deletedInDiscord(err error) bool {
	code, ok := discordCode(err)
	return ok && (code == discordgo.ErrCodeUnknownChannel || code == discordgo.ErrCodeUnknownMessage)
}

// refusedByDiscord reports a request error that a resend will not fix: a 4xx answer other than 401 (the bot's token,
// which breaks every request) and 429 (rate limit), for example missing permissions or an invalid form body.
func refusedByDiscord(err error) bool {
	var rerr *discordgo.RESTError
	if !errors.As(err, &rerr) || rerr.Response == nil {
		return false
	}
	s := rerr.Response.StatusCode
	return s >= 400 && s < 500 && s != http.StatusUnauthorized && s != http.StatusTooManyRequests
}

// cannotDM reports Discord's "cannot send messages to this user" (50007) and "missing access" (50001) errors.
func cannotDM(err error) bool {
	code, ok := discordCode(err)
	return ok && (code == discordgo.ErrCodeCannotSendMessagesToThisUser || code == discordgo.ErrCodeMissingAccess)
}
