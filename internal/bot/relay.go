package bot

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/bwmarrin/discordgo"

	"github.com/mononendev/gtd-review/internal/plansession"
	"github.com/mononendev/gtd-review/internal/store"
)

const (
	// relayPollInterval is how often the bot asks the agents VM for session messages while a relay is open.
	relayPollInterval = 10 * time.Second
	// relayIdleLimit closes a relay that has had no message in either direction for this long.
	relayIdleLimit = 24 * time.Hour
	maxRelayTitle  = 60
)

// relayLoop polls the agents VM every relayPollInterval until ctx is cancelled.
func (b *Bot) relayLoop(ctx context.Context) {
	t := time.NewTicker(relayPollInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			b.pollRelayRecovering(ctx)
		}
	}
}

// pollRelayRecovering is pollRelay that survives a panic, so one bad message cannot stop the loop.
func (b *Bot) pollRelayRecovering(ctx context.Context) {
	defer func() {
		if r := recover(); r != nil {
			b.log.Error("bot: relay poll panic", "panic", fmt.Sprint(r))
		}
	}()
	b.pollRelay(ctx)
}

// pollRelay closes the idle relays, then fetches the pending session messages and delivers them. It does nothing,
// and makes no SSH call, while no relay is open and no delivery waits for its ack.
func (b *Bot) pollRelay(ctx context.Context) {
	n, err := b.st.OpenRelayCount(ctx)
	if err != nil {
		b.log.Error("bot: count open relays", "err", err)
		return
	}
	if n == 0 && len(b.relayAcks) == 0 {
		return
	}
	b.closeIdleRelays(ctx)
	msgs, err := b.cfg.Planner.RelayPoll(ctx, b.relayAcks)
	if err != nil {
		if !b.relayDown {
			b.log.Warn("bot: relay poll failed", "err", err)
		}
		b.relayDown = true
		return
	}
	if b.relayDown {
		b.log.Info("bot: relay poll recovered")
	}
	b.relayDown = false
	b.relayAcks = nil
	for _, m := range msgs {
		if b.deliverRelay(ctx, m) {
			b.relayAcks = append(b.relayAcks, plansession.RelayAck{LaunchID: m.LaunchID, ID: m.ID})
		}
	}
}

// closeIdleRelays closes the relays with no activity for relayIdleLimit, on the VM first so a failure retries.
func (b *Bot) closeIdleRelays(ctx context.Context) {
	idle, err := b.st.IdleRelays(ctx, b.cfg.Now().Add(-relayIdleLimit))
	if err != nil {
		b.log.Error("bot: list idle relays", "err", err)
		return
	}
	for _, l := range idle {
		if err := b.cfg.Planner.RelayClose(ctx, l.ID); err != nil {
			b.log.Warn("bot: close idle relay on the VM", "launch_id", l.ID, "err", err)
			continue
		}
		if err := b.st.CloseRelay(ctx, l.ID); err != nil && !errors.Is(err, store.ErrNotFound) {
			b.log.Error("bot: close idle relay", "launch_id", l.ID, "err", err)
			continue
		}
		if _, err := b.post(l.DiscordChannelID, "🔕 Relay closed: no message for 24 h. Continue in Tern.", nil, launchRef(l)); err != nil {
			b.log.Warn("bot: post relay closed", "launch_id", l.ID, "err", err)
		}
	}
}

// relayAskText is the Discord text of an ask message.
func relayAskText(l store.Launch, text string) string {
	return "❓ **" + truncate(oneLine(l.Request), maxRelayTitle) + "** asks:\n" + text + "\n_Reply to this message to answer._"
}

// deliverRelay posts one session message in Discord. It reports whether the VM may drop the message: false keeps it
// in the VM outbox, so the next poll brings it again.
func (b *Bot) deliverRelay(ctx context.Context, m plansession.RelayMessage) (ack bool) {
	l, err := b.st.GetLaunch(ctx, m.LaunchID)
	if errors.Is(err, store.ErrNotFound) {
		b.log.Warn("bot: relay message for an unknown launch", "launch_id", m.LaunchID, "id", m.ID)
		return true
	}
	if err != nil {
		b.log.Error("bot: get launch for a relay message", "launch_id", m.LaunchID, "err", err)
		return false
	}
	if l.DiscordChannelID == "" {
		b.log.Warn("bot: relay message for a launch without a channel", "launch_id", m.LaunchID, "id", m.ID)
		return true
	}
	switch m.Kind {
	case store.RelayPost, store.RelayAsk, store.RelayDone, store.RelayResult:
	default: // a newer launcher or a hand-made outbox file: the store would refuse it, and the VM would send it forever
		b.log.Warn("bot: relay message of an unknown kind", "launch_id", l.ID, "id", m.ID, "kind", m.Kind)
		return true
	}
	body := m.Text
	if m.Kind == store.RelayResult {
		body = string(m.Result)
	}
	row, inserted, err := b.st.InsertRelayMessage(ctx, store.RelayMessage{LaunchID: l.ID, RelayID: m.ID, Kind: m.Kind, Body: body})
	if err != nil {
		b.log.Error("bot: store relay message", "launch_id", l.ID, "id", m.ID, "err", err)
		return false
	}
	if !inserted && row.DiscordMessageID != "" {
		return true // redelivered after a restart: Discord has it
	}
	title := truncate(oneLine(l.Request), maxRelayTitle)
	ch, ref := l.DiscordChannelID, launchRef(l)
	var msgID string
	switch m.Kind {
	case store.RelayPost:
		msgID, err = b.post(ch, "🛰 **"+title+"**\n"+m.Text, nil, ref)
	case store.RelayAsk:
		msgID, err = b.postMention(ch, relayAskText(l, m.Text), nil)
	case store.RelayDone:
		text := "✅ **" + title + "** finished."
		if m.Text != "" {
			text += "\n" + m.Text
		}
		msgID, err = b.post(ch, text, nil, ref)
	case store.RelayResult:
		msgID, err = b.deliverResult(ctx, l, row, m)
	}
	if err != nil {
		if deletedInDiscord(err) || refusedByDiscord(err) {
			b.log.Warn("bot: Discord refuses relay messages for this launch; closing the relay", "launch_id", l.ID, "id", m.ID, "err", err)
			b.closeRelay(ctx, l.ID)
			if cerr := b.cfg.Planner.RelayClose(ctx, l.ID); cerr != nil {
				b.log.Warn("bot: close relay on the VM", "launch_id", l.ID, "err", cerr)
			}
			return true
		}
		b.log.Error("bot: deliver relay message", "launch_id", l.ID, "id", m.ID, "kind", m.Kind, "err", err)
		return false
	}
	if err := b.st.SetRelayMessageDiscord(ctx, row.ID, msgID); err != nil {
		b.log.Error("bot: store relay message post", "launch_id", l.ID, "id", m.ID, "err", err)
	}
	if m.Kind == store.RelayDone || m.Kind == store.RelayResult {
		b.closeRelay(ctx, l.ID)
	}
	if err := b.st.TouchRelay(ctx, l.ID); err != nil {
		b.log.Warn("bot: touch relay", "launch_id", l.ID, "err", err)
	}
	return true
}

// closeRelay closes the relay in the store; a relay that is closed already is fine.
func (b *Bot) closeRelay(ctx context.Context, launchID int64) {
	if err := b.st.CloseRelay(ctx, launchID); err != nil && !errors.Is(err, store.ErrNotFound) {
		b.log.Error("bot: close relay", "launch_id", launchID, "err", err)
	}
}

// answerRelay hands the user's reply to an ask message to the session on the VM.
func (b *Bot) answerRelay(ctx context.Context, m *discordgo.Message, rm store.RelayMessage) {
	switch {
	case rm.Kind != store.RelayAsk:
		b.reply(m, "Only questions from a session take answers.")
		return
	case rm.AnsweredAt != nil:
		b.reply(m, "That question already has an answer.")
		return
	}
	l, err := b.st.GetLaunch(ctx, rm.LaunchID)
	if err != nil {
		b.log.Error("bot: get launch of a relay answer", "launch_id", rm.LaunchID, "err", err)
		b.reply(m, "Could not read that session: "+truncate(oneLine(err.Error()), maxErrReply))
		return
	}
	if !l.RelayOpen {
		b.reply(m, "That session's relay is closed; continue in Tern.")
		return
	}
	done := b.working(m)
	paths, err := b.uploadFiles(ctx, m.Attachments)
	if err != nil {
		b.log.Error("bot: upload relay answer files", "launch_id", l.ID, "err", err)
		b.reply(m, "Could not send the files: "+truncate(oneLine(err.Error()), maxErrReply))
		done(false)
		return
	}
	text := withFiles(m.Content, paths)
	waiting, err := b.cfg.Planner.RelayAnswer(ctx, plansession.RelayAnswerRequest{LaunchID: l.ID, AskID: rm.RelayID, Text: text})
	if err != nil {
		b.log.Error("bot: deliver relay answer", "launch_id", l.ID, "id", rm.RelayID, "err", err)
		b.reply(m, "Could not deliver the answer: "+truncate(oneLine(err.Error()), maxErrReply))
		done(false)
		return
	}
	if err := b.st.AnswerRelayMessage(ctx, rm.ID, text); err != nil {
		b.log.Warn("bot: store relay answer", "relay_id", rm.RelayID, "err", err)
	}
	if err := b.st.TouchRelay(ctx, l.ID); err != nil {
		b.log.Warn("bot: touch relay", "launch_id", l.ID, "err", err)
	}
	b.edit(m.ChannelID, rm.DiscordMessageID, relayAskText(l, rm.Body)+"\n↩️ answered", nil)
	if !waiting {
		b.reply(m, "Delivered, but the session stopped waiting for an answer (timeout). Continue in Tern.")
	}
	done(true)
}
