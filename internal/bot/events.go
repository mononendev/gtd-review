package bot

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/bwmarrin/discordgo"

	"github.com/mononendev/gtd-review/internal/store"
)

const discussPrompt = "Send your correction as your next message in this thread."

func interactionUser(i *discordgo.Interaction) string {
	switch {
	case i.Member != nil && i.Member.User != nil:
		return i.Member.User.ID
	case i.User != nil:
		return i.User.ID
	}
	return ""
}

// HandleInteraction acknowledges the interaction within Discord's 3-second window, then does the work in a goroutine.
// Interactions from any user other than the configured one get no response and a warning in the log.
func (b *Bot) HandleInteraction(e *discordgo.InteractionCreate) {
	i := e.Interaction
	if uid := interactionUser(i); uid != b.cfg.UserID {
		b.log.Warn("bot: ignoring interaction from another user", "user_id", uid, "type", i.Type.String())
		return
	}
	switch i.Type {
	case discordgo.InteractionApplicationCommandAutocomplete:
		if i.ApplicationCommandData().Name == cmdAssist {
			b.onAssistAutocomplete(i)
			break
		}
		b.onAutocomplete(i) // must answer inside the 3 seconds; it reads the cached directories
	case discordgo.InteractionApplicationCommand:
		name := i.ApplicationCommandData().Name
		var flags discordgo.MessageFlags = discordgo.MessageFlagsEphemeral
		if name == cmdPlan || name == cmdNote || name == cmdAssist {
			flags = 0 // the plan launch and the capture are shown in the channel
		}
		if !b.ack(i, discordgo.InteractionResponseDeferredChannelMessageWithSource, flags) {
			return
		}
		b.spawn(func(ctx context.Context) { b.onCommand(ctx, i, name) })
	case discordgo.InteractionMessageComponent:
		data := i.MessageComponentData()
		if verb, id, _, err := parseID(data.CustomID); err == nil {
			if h, ok := components[verb]; ok && h.modal != nil {
				h.modal(b, i, id) // the modal is the first response; there is no separate acknowledgement
				return
			}
		}
		id := data.CustomID
		if !b.ack(i, discordgo.InteractionResponseDeferredMessageUpdate, 0) {
			return
		}
		b.spawn(func(ctx context.Context) { b.onComponent(ctx, i, id) })
	case discordgo.InteractionModalSubmit:
		b.onModalSubmit(i)
	default:
		b.log.Warn("bot: unsupported interaction type", "type", i.Type.String())
	}
}

func (b *Bot) ack(i *discordgo.Interaction, t discordgo.InteractionResponseType, flags discordgo.MessageFlags) bool {
	resp := &discordgo.InteractionResponse{Type: t}
	if flags != 0 {
		resp.Data = &discordgo.InteractionResponseData{Flags: flags}
	}
	if err := b.dc.InteractionRespond(i, resp); err != nil {
		b.log.Error("bot: acknowledge interaction", "err", err)
		return false
	}
	return true
}

// followup sends an ephemeral message that only the user sees.
func (b *Bot) followup(i *discordgo.Interaction, content string) {
	b.webhook(i, &discordgo.WebhookParams{Content: content, Flags: discordgo.MessageFlagsEphemeral})
}

// webhook sends a follow-up message of an interaction: the text is cut to Discord's limit and nothing in it
// mentions anyone. It returns nil when Discord refuses.
func (b *Bot) webhook(i *discordgo.Interaction, p *discordgo.WebhookParams) *discordgo.Message {
	p.Content = truncate(p.Content, maxMessage)
	p.AllowedMentions = &discordgo.MessageAllowedMentions{}
	m, err := b.dc.FollowupMessageCreate(i, true, p)
	if err != nil {
		b.log.Warn("bot: follow-up", "err", err)
		return nil
	}
	return m
}

func (b *Bot) onCommand(ctx context.Context, i *discordgo.Interaction, name string) {
	switch name {
	case cmdReview:
		b.onStartCommand(ctx, i, store.KindManual)
	case cmdWeeklyReview:
		b.onStartCommand(ctx, i, store.KindWeekly)
	case cmdBrainDump:
		b.onStartCommand(ctx, i, store.KindBrainDump)
	case cmdReviewStatus:
		r, ok, err := b.openReviewAlive(ctx)
		switch {
		case err != nil:
			b.followup(i, "Could not read the review: "+err.Error())
		case !ok:
			b.followup(i, b.noOpenReviewText(ctx))
		default:
			n, err := b.st.OpenItemCount(ctx, r.ID)
			if err != nil {
				b.log.Error("bot: count open items", "review_id", r.ID, "err", err)
				b.followup(i, "Could not count the open items: "+err.Error())
				return
			}
			b.followup(i, fmt.Sprintf("Open review: %s · %d open items", b.reviewLink(r), n))
		}
	case cmdPlan:
		b.onPlanCommand(ctx, i)
	case cmdNote:
		b.onNoteCommand(ctx, i)
	case cmdAssist:
		b.onAssistCommand(ctx, i)
	default:
		b.log.Warn("bot: unknown command", "name", name)
		b.followup(i, "Unknown command.")
	}
}

func (b *Bot) onComponent(ctx context.Context, i *discordgo.Interaction, customIDStr string) {
	verb, id, extra, err := parseID(customIDStr)
	if err != nil {
		b.log.Warn("bot: unknown component", "custom_id", customIDStr)
		return
	}
	h, ok := components[verb]
	if !ok || h.run == nil {
		b.log.Warn("bot: unknown component", "custom_id", customIDStr)
		return
	}
	h.run(b, ctx, i, id, extra)
}

// onModalSubmit routes a modal submit to the handler of its verb. The handler answers within the 3-second window.
func (b *Bot) onModalSubmit(i *discordgo.Interaction) {
	data := i.ModalSubmitData()
	verb, id, _, err := parseID(data.CustomID)
	if err != nil {
		b.log.Warn("bot: unknown modal", "custom_id", data.CustomID)
		return
	}
	h, ok := modals[verb]
	if !ok {
		b.log.Warn("bot: unknown modal", "custom_id", data.CustomID)
		return
	}
	h(b, i, id, data)
}

// onStartCommand starts a review of the given kind for a slash command and answers it.
func (b *Bot) onStartCommand(ctx context.Context, i *discordgo.Interaction, kind string) {
	open, alive, aerr := b.openReviewAlive(ctx)
	if aerr != nil {
		b.log.Error("bot: check the open review", "err", aerr)
		b.followup(i, "Could not check the open review: "+aerr.Error())
		return
	}
	if alive {
		b.followup(i, "A review is already open: "+b.reviewLink(open))
		return
	}
	_, err := b.startReview(ctx, kind, func(r store.Review) {
		b.followup(i, "Review started: "+b.reviewLink(r))
	})
	switch {
	case errors.Is(err, store.ErrReviewOpen):
		if r, ok, oerr := b.st.OpenReview(ctx); oerr == nil && ok {
			b.followup(i, "A review is already open: "+b.reviewLink(r))
			return
		}
		b.followup(i, "A review is already open.")
	case err != nil:
		b.log.Error("bot: review run", "err", err)
		b.followup(i, "Review failed: "+err.Error())
	}
}

// HandleMessage routes a message from the user: a reply to an item or capture message, or the next message after
// ✏️ Discuss, revises that item; any other free text in the capture channels is a vault capture, unless it starts
// with "//". A message that starts with "//" is ignored first: it beats a reply and a pending Discuss (the Discuss
// pointer stays armed). Messages from any user other than the configured one are ignored and logged.
func (b *Bot) HandleMessage(e *discordgo.MessageCreate) {
	m := e.Message
	if m.Author == nil || m.Author.Bot {
		return
	}
	if m.Author.ID != b.cfg.UserID {
		b.log.Warn("bot: ignoring message from another user", "user_id", m.Author.ID, "channel_id", m.ChannelID)
		return
	}
	if m.Type != discordgo.MessageTypeDefault && m.Type != discordgo.MessageTypeReply {
		return
	}
	text := strings.TrimSpace(m.Content)
	// A reply that only carries files may answer a relay question; onMessage drops it for any other target.
	if (text == "" && (len(m.Attachments) == 0 || m.MessageReference == nil)) || strings.HasPrefix(text, "//") {
		return
	}
	b.spawn(func(ctx context.Context) { b.onMessage(ctx, m) })
}

func (b *Bot) onMessage(ctx context.Context, m *discordgo.Message) {
	var p store.Proposal
	routed := false
	if m.MessageReference != nil && m.MessageReference.MessageID != "" {
		rm, err := b.st.RelayMessageByDiscord(ctx, m.MessageReference.MessageID)
		switch {
		case err == nil:
			b.answerRelay(ctx, m, rm)
			return
		case !errors.Is(err, store.ErrNotFound):
			b.log.Error("bot: look up relay message", "err", err)
			return
		case strings.TrimSpace(m.Content) == "":
			return
		}
		p, err = b.st.ProposalByMessage(ctx, m.MessageReference.MessageID)
		if errors.Is(err, store.ErrNotFound) { // a reply to a chat plan message goes to the plan's item
			var plan store.ChatPlan
			if plan, err = b.st.ChatPlanByMessage(ctx, m.MessageReference.MessageID); err == nil {
				p, err = b.st.GetProposal(ctx, plan.ProposalID)
			}
		}
		switch {
		case err == nil:
			routed = true
		case !errors.Is(err, store.ErrNotFound):
			b.log.Error("bot: look up replied message", "err", err)
			return
		}
	}
	viaDiscuss := false
	if !routed {
		rev, ok, err := b.st.OpenReview(ctx)
		if err != nil {
			b.log.Error("bot: open review", "err", err)
			return
		}
		inReview := ok && rev.DiscordThreadID == m.ChannelID
		if inReview {
			id, taken, err := b.st.TakeDiscussProposal(ctx, rev.ID)
			if err != nil {
				b.log.Error("bot: take discuss proposal", "err", err)
				return
			}
			if taken {
				if p, err = b.st.GetProposal(ctx, id); err != nil {
					b.log.Error("bot: discuss proposal", "err", err)
					return
				}
				viaDiscuss = true
			}
		}
		if !viaDiscuss {
			if !inReview {
				ours, err := b.captureChannel(m.ChannelID)
				if err != nil {
					b.log.Warn("bot: look up channel of a message", "channel_id", m.ChannelID, "err", err)
					b.reply(m, "Could not read this channel; capture not made.")
					return
				}
				if !ours {
					return
				}
			}
			if inReview {
				if phs := phasesOf(rev.Kind); rev.Phase >= 1 && rev.Phase <= len(phs) && phs[rev.Phase-1].onMessage != nil {
					phs[rev.Phase-1].onMessage(b, ctx, rev, m)
					return
				}
			}
			b.captureMessage(ctx, m)
			return
		}
	}
	if p.Kind == store.ProposalCapture {
		defer b.lockProposal(p.ID)()
		done := b.working(m)
		ok := false
		defer func() { done(ok) }() // a panic still ends with ❌
		reply, err := b.reviseCapture(ctx, p.ID, m.ChannelID, m.Content)
		if err != nil {
			b.log.Error("bot: revise capture", "proposal_id", p.ID, "err", err)
			b.reply(m, "Could not revise that capture: "+truncate(oneLine(err.Error()), maxErrReply))
			return
		}
		b.sayReply(m, reply)
		ok = true
		return
	}
	if viewOf(p.Kind).item == nil {
		b.chat(ctx, m, p, viaDiscuss)
		return
	}
	defer b.lockProposal(p.ID)()
	done := b.working(m)
	ok := false
	defer func() { done(ok) }() // a panic still ends with ❌
	reply, err := b.revise(ctx, p.ID, m.Content)
	if err == nil {
		b.sayReply(m, reply)
		ok = true
	} else {
		b.log.Error("bot: revise", "proposal_id", p.ID, "err", err)
		b.reply(m, "Could not revise that item: "+truncate(oneLine(err.Error()), maxErrReply))
		if viaDiscuss { // keep Discuss armed so the next message is not lost, unless the item is no longer open
			b.rearmDiscuss(ctx, p)
		}
	}
}

// rearmDiscuss arms Discuss on an item again after a failed revision, when the item is still open.
func (b *Bot) rearmDiscuss(ctx context.Context, p store.Proposal) {
	defer b.lockReview(p.ReviewID)()
	cur, err := b.st.GetProposal(ctx, p.ID)
	if err != nil {
		b.log.Warn("bot: re-arm discuss", "err", err)
		return
	}
	if !open(cur.Status) {
		return
	}
	if err := b.st.SetDiscussProposal(ctx, p.ReviewID, &p.ID); err != nil {
		b.log.Warn("bot: re-arm discuss", "err", err)
	}
}

const (
	reactWorking = "👀"
	reactDone    = "✅"
	reactFailed  = "❌"
	// maxErrReply caps the error text of a failure reply to the user's message.
	maxErrReply = 300
)

// working puts 👀 on the user's message and returns the function that swaps it for ✅ (ok) or ❌. Reaction failures are
// logged and never stop the work: without the Add Reactions permission the bot just works silently.
func (b *Bot) working(m *discordgo.Message) (done func(ok bool)) {
	b.react(m, reactWorking)
	return func(ok bool) {
		if err := b.dc.MessageReactionRemove(m.ChannelID, m.ID, reactWorking, "@me"); err != nil {
			b.log.Warn("bot: remove reaction", "message_id", m.ID, "err", err)
		}
		if ok {
			b.react(m, reactDone)
		} else {
			b.react(m, reactFailed)
		}
	}
}

func (b *Bot) react(m *discordgo.Message, emoji string) {
	if err := b.dc.MessageReactionAdd(m.ChannelID, m.ID, emoji); err != nil {
		b.log.Warn("bot: add reaction", "message_id", m.ID, "emoji", emoji, "err", err)
	}
}

// sayReply posts the proposer's answer to the user as a reply to their message; nothing when it has none.
func (b *Bot) sayReply(m *discordgo.Message, reply string) {
	if reply != "" {
		b.reply(m, reply)
	}
}

// reply answers m in its own channel.
func (b *Bot) reply(m *discordgo.Message, content string) {
	if _, err := b.post(m.ChannelID, content, nil, &discordgo.MessageReference{
		MessageID: m.ID, ChannelID: m.ChannelID, GuildID: m.GuildID,
	}); err != nil {
		b.log.Warn("bot: reply", "err", err)
	}
}
