package bot

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"

	"github.com/bwmarrin/discordgo"

	"github.com/mononendev/gtd-review/internal/apply"
	"github.com/mononendev/gtd-review/internal/proposer"
	"github.com/mononendev/gtd-review/internal/store"
)

// Vault captures: text Alex sends outside a review (free text, or /note) becomes a proposal of kind capture with no
// review. The message offers ✅ Write, ✏️ Discuss and 🗑 Discard. A capture has no Discuss pointer on a review, so
// ✏️ Discuss only says to reply to the message; a reply to a capture message revises it (the same reply routing the
// Inbox items use).

const (
	captureDiscussPrompt = "Reply to this message with your correction."
	maxPreview           = 400
)

// captureChannel reports whether free text in the channel is a capture: the DM (DM mode), or the configured channel
// and its threads (thread mode). The channel of the open review is checked by the caller.
func (b *Bot) captureChannel(channelID string) (bool, error) {
	if b.cfg.DM {
		return channelID == b.dmID, nil
	}
	if channelID == b.cfg.ChannelID {
		return true, nil
	}
	b.mu.Lock()
	parent, ok := b.parents[channelID]
	b.mu.Unlock()
	if !ok {
		ch, err := b.dc.Channel(channelID)
		if err != nil {
			return false, err
		}
		parent = ch.ParentID
		b.mu.Lock()
		b.parents[channelID] = parent // a thread never changes its parent
		b.mu.Unlock()
	}
	return parent == b.cfg.ChannelID, nil
}

// lockProposal serializes the work on one capture. Captures never take a review lock.
func (b *Bot) lockProposal(id int64) (unlock func()) {
	b.mu.Lock()
	l := b.propLocks[id]
	if l == nil {
		l = &sync.Mutex{}
		b.propLocks[id] = l
	}
	b.mu.Unlock()
	l.Lock()
	return l.Unlock
}

// newCapture proposes a note for text and stores it as an open capture.
func (b *Bot) newCapture(ctx context.Context, text string) (store.Proposal, string, error) {
	it, err := b.rv.Capture(ctx, text)
	if err != nil {
		return store.Proposal{}, "", err
	}
	rc, err := b.rv.LoadContext(ctx)
	if err != nil {
		return store.Proposal{}, "", err
	}
	rc.Prompt.PlanDirs = b.planDirs(ctx)
	prop, problem, err := b.rv.ProposeItem(ctx, rc, it, nil)
	if err != nil {
		return store.Proposal{}, "", fmt.Errorf("proposer error: %w", err)
	}
	raw, err := json.Marshal(prop)
	if err != nil {
		return store.Proposal{}, "", err
	}
	p, err := b.st.InsertProposal(ctx, store.Proposal{
		Kind: store.ProposalCapture, RawContent: strings.TrimSpace(text), Proposal: raw, Problem: problem,
	})
	return p, replyText(prop, problem), err
}

// shown records the message that shows a capture; replies and taps find the capture through it.
func (b *Bot) shown(ctx context.Context, p store.Proposal, messageID string) {
	if err := b.st.SetProposalMessage(ctx, p.ID, messageID); err != nil {
		b.log.Error("bot: store capture message", "proposal_id", p.ID, "err", err)
	}
}

// discard drops a capture that never reached Discord.
func (b *Bot) discard(ctx context.Context, p store.Proposal) {
	if _, err := b.ap.Apply(ctx, apply.Request{ProposalID: p.ID, Kind: apply.KindTrash}); err != nil {
		b.log.Error("bot: discard unposted capture", "proposal_id", p.ID, "err", err)
	}
}

// captureMessage turns a free text message into a capture and posts it as a reply to the message.
func (b *Bot) captureMessage(ctx context.Context, m *discordgo.Message) {
	done := b.working(m)
	ok := false
	defer func() { done(ok) }()
	p, reply, err := b.newCapture(ctx, m.Content)
	if err != nil {
		b.log.Error("bot: capture", "err", err)
		b.reply(m, "Could not propose a note: "+truncate(oneLine(err.Error()), maxErrReply))
		return
	}
	id, err := b.post(m.ChannelID, b.itemText(p), b.buttons(p, buttonOpts{}), &discordgo.MessageReference{
		MessageID: m.ID, ChannelID: m.ChannelID, GuildID: m.GuildID,
	})
	if err != nil {
		b.log.Error("bot: post capture", "proposal_id", p.ID, "err", err)
		b.discard(ctx, p)
		return
	}
	b.shown(ctx, p, id)
	b.sayReply(m, reply)
	ok = true
}

// onNoteCommand handles /note: the capture message is the response of the command, in the channel it ran in.
func (b *Bot) onNoteCommand(ctx context.Context, i *discordgo.Interaction) {
	var text string
	for _, o := range i.ApplicationCommandData().Options {
		if o.Name == optText {
			text = strings.TrimSpace(o.StringValue())
		}
	}
	if text == "" {
		b.respond(i, "📝 /note needs some text.", nil)
		return
	}
	p, reply, err := b.newCapture(ctx, text)
	if err != nil {
		b.log.Error("bot: capture", "err", err)
		b.respond(i, "📝 could not propose a note: "+truncate(oneLine(err.Error()), 300), nil)
		return
	}
	msg := b.respond(i, b.itemText(p), b.buttons(p, buttonOpts{}))
	if msg == nil {
		b.discard(ctx, p)
		return
	}
	b.shown(ctx, p, msg.ID)
	if reply != "" {
		b.respond(i, reply, nil)
	}
}

// reviseCapture sends a correction to the proposer and edits the capture message in place. The caller holds the
// capture's lock. Both turns are stored only after the proposer answered.
func (b *Bot) reviseCapture(ctx context.Context, proposalID int64, channelID, text string) (reply string, err error) {
	p, err := b.st.GetProposal(ctx, proposalID)
	if err != nil {
		return "", err
	}
	if !open(p.Status) {
		return "", fmt.Errorf("the capture is already %s", p.Status)
	}
	it, err := b.rv.Capture(ctx, p.RawContent)
	if err != nil {
		return "", err
	}
	rc, err := b.rv.LoadContext(ctx)
	if err != nil {
		return "", err
	}
	rc.Prompt.PlanDirs = b.planDirs(ctx)
	history, seed, err := b.conversation(ctx, p)
	if err != nil {
		return "", err
	}
	prop, problem, err := b.rv.ReviseItem(ctx, rc, it, history, text, nil)
	if err != nil {
		return "", err
	}
	raw, err := json.Marshal(prop)
	if err != nil {
		return "", err
	}
	if err := b.st.UpdateProposal(ctx, proposalID, raw, problem); err != nil {
		return "", err
	}
	if err := b.recordTurns(ctx, proposalID, seed, text, raw); err != nil {
		return "", err
	}
	if p, err = b.st.GetProposal(ctx, proposalID); err != nil {
		return "", err
	}
	b.edit(channelID, p.DiscordMessageID, b.itemText(p), b.buttons(p, buttonOpts{}))
	return replyText(prop, problem), nil
}

// applyCapture runs ✅ Write, 🗑 Discard and Retry on a capture and shows the result on its message. It takes the
// capture's lock, never a review's, and touches no review header.
func (b *Bot) applyCapture(ctx context.Context, i *discordgo.Interaction, req apply.Request) {
	defer b.lockProposal(req.ProposalID)()
	res, err := b.ap.Apply(ctx, req)
	if err != nil {
		b.log.Error("bot: apply capture", "proposal_id", req.ProposalID, "kind", req.Kind, "err", err)
		b.followup(i, "Internal error while applying: "+err.Error())
		return
	}
	if res.Status == apply.StatusDuplicate {
		return
	}
	p, err := b.st.GetProposal(ctx, req.ProposalID)
	if err != nil {
		b.lookupFailed(i, "capture", err)
		return
	}
	ch := i.ChannelID
	if ch == "" && i.Message != nil {
		ch = i.Message.ChannelID
	}
	switch res.Status {
	case apply.StatusApplied, apply.StatusFailed, apply.StatusRefused:
		b.showResult(ch, p, req, res, captureResultLines(p, res, req.Kind))
	default:
		b.log.Error("bot: apply capture returned an unexpected status", "proposal_id", p.ID, "status", res.Status)
		b.followup(i, fmt.Sprintf("Internal error: apply returned %q for a capture", res.Status))
	}
}

// captureResultLines renders what an apply did to a capture, below its text.
func captureResultLines(p store.Proposal, res apply.Result, kind apply.Kind) string {
	var lines []string
	if len(res.Steps) > 0 && res.Status != apply.StatusApplied {
		lines = append(lines, stepsLine(res.Steps))
	}
	path := ""
	if prop := parseProposal(p); prop != nil && prop.Note != nil {
		path = truncate(prop.Note.Path, 200)
	}
	switch res.Status {
	case apply.StatusApplied:
		switch {
		case kind == apply.KindTrash:
			lines = append(lines, "🗑 discarded")
		case res.DryRun:
			lines = append(lines, "🧪 dry-run: would write "+path)
		default:
			lines = append(lines, "✅ written "+path)
		}
	case apply.StatusFailed:
		lines = append(lines, "❌ failed — tap Retry")
	case apply.StatusRefused:
		lines = append(lines, "❓ "+truncate(res.Problem, maxReason))
	}
	return strings.Join(lines, "\n")
}

// captureText renders a capture message: the text, the proposed note (or the question or problem), the reason, and a
// short preview of the body.
func captureText(p store.Proposal) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "📝 **%s**", truncate(oneLine(p.RawContent), maxCapture))
	prop := parseProposal(p)
	switch {
	case prop == nil:
		if p.Problem != "" {
			fmt.Fprintf(&sb, "\n❓ %s", truncate(p.Problem, maxReason))
		}
	case prop.Action == proposer.ActionUnsure:
		q := deref(prop.Question)
		if q == "" {
			q = "What should I do with this?"
		}
		fmt.Fprintf(&sb, "\n❓ %s", truncate(q, maxReason))
		if p.Problem != "" {
			fmt.Fprintf(&sb, "\n❓ %s", truncate(p.Problem, maxReason))
		}
	default:
		if p.Problem != "" {
			fmt.Fprintf(&sb, "\n❓ %s", truncate(p.Problem, maxReason))
		}
		if prop.Note != nil {
			fmt.Fprintf(&sb, "\n→ Note · %s %s", prop.Note.Mode, truncate(prop.Note.Path, 200))
			if prop.Note.Mode == "create" && prop.Note.Title != "" {
				fmt.Fprintf(&sb, " · %q", truncate(oneLine(prop.Note.Title), 200))
			}
		} else {
			fmt.Fprintf(&sb, "\n%s", proposalLine(*prop))
		}
	}
	if prop != nil && prop.Reason != "" {
		fmt.Fprintf(&sb, "\n_%s_", truncate(oneLine(prop.Reason), maxReason))
	}
	if prop != nil && prop.AnsweredBy != "" {
		sb.WriteString("\n_answered by Claude: the local model was unavailable_")
	}
	if prop != nil && prop.Note != nil && strings.TrimSpace(prop.Note.Body) != "" {
		sb.WriteString("\n> ")
		sb.WriteString(strings.ReplaceAll(truncate(strings.TrimSpace(prop.Note.Body), maxPreview), "\n", "\n> "))
	}
	return truncate(sb.String(), maxItemText)
}

// captureButtons returns the buttons of a capture: ✅ Write only for a note without a problem.
func captureButtons(p store.Proposal, o buttonOpts) []discordgo.MessageComponent {
	prop := parseProposal(p)
	var cs []discordgo.MessageComponent
	switch {
	case o.Retry:
		cs = append(cs, retryBtn(p, o))
	case !o.NoApply && prop != nil && prop.Action == proposer.ActionNote && p.Problem == "":
		cs = append(cs, btn("✅ Write", customID(verbApply, p.ID), discordgo.SuccessButton))
	}
	cs = append(cs, discussBtn(p.ID), deleteBtn(p.ID, "🗑 Discard"))
	return []discordgo.MessageComponent{row(cs...)}
}

// replyText is the proposer's short answer to Alex, empty when it has none. A proposal with a problem failed
// validation, so its reply is not to be trusted and is not posted.
func replyText(p proposer.Proposal, problem string) string {
	if p.Reply == nil || problem != "" {
		return ""
	}
	return strings.TrimSpace(*p.Reply)
}

func init() {
	registerKind(store.ProposalCapture, kindView{
		text:     func(_ *Bot, p store.Proposal) string { return captureText(p) },
		buttons:  func(_ *Bot, p store.Proposal, o buttonOpts) []discordgo.MessageComponent { return captureButtons(p, o) },
		proposal: true,
		left:     leftAsItIs,
	})
}
