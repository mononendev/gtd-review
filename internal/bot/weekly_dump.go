package bot

import (
	"context"
	"fmt"
	"strings"

	"github.com/bwmarrin/discordgo"

	"github.com/mononendev/gtd-review/internal/apply"
	"github.com/mononendev/gtd-review/internal/proposer"
	"github.com/mononendev/gtd-review/internal/store"
)

// Brain dump: every line the user sends in the thread becomes an Inbox task, with no tap. It is phase 7 of the weekly
// review and the only phase of a /brain-dump session. The phase stays open until Done.

const maxBrainDumpLines = 20

// dumpPrepare posts the brain dump prompt under heading.
func dumpPrepare(heading string) func(b *Bot, ctx context.Context, rev store.Review) (func(ctx context.Context) error, error) {
	return func(b *Bot, _ context.Context, rev store.Review) (func(ctx context.Context) error, error) {
		return func(ctx context.Context) error {
			b.sayIfOpen(ctx, rev.ID, rev.DiscordThreadID, heading+
				" — What's on your mind? Each line you send here becomes an Inbox task (no tap). Tap Done on the header when you are finished.")
			return nil
		}, nil
	}
}

// refreshDumpHeader rewrites the header of a brain dump session: its title, and Done while it is open.
func (b *Bot) refreshDumpHeader(rev store.Review) {
	text := "**Brain dump**"
	if b.cfg.DM {
		text = b.reviewTitle(rev.Kind, rev.StartedAt) // the DM has no thread name
	}
	var comps []discordgo.MessageComponent
	switch {
	case rev.EndedAt == nil:
		comps = []discordgo.MessageComponent{row(btn("Done", customID(verbDone, rev.ID), discordgo.SecondaryButton))}
	case rev.EndReason == store.EndSuperseded:
		text += "\n" + supersededText
	default:
		text += "\nBrain dump done."
	}
	text, allowed := b.withMention(text) // the edit keeps the line; an edit sends no notification
	b.editAllowing(rev.DiscordThreadID, rev.HeaderMessageID, text, comps, allowed)
}

// dumpLines splits a message into task titles: trimmed, one leading bullet marker removed, empty lines dropped. more
// is true when lines past the cap were cut.
func dumpLines(s string) (lines []string, more bool) {
	for _, l := range strings.Split(s, "\n") {
		l = strings.TrimSpace(l)
		for _, pre := range []string{"- [ ] ", "- [x] ", "- [X] ", "- ", "* ", "• "} {
			if rest, ok := strings.CutPrefix(l, pre); ok {
				l = strings.TrimSpace(rest)
				break
			}
		}
		if l == "" {
			continue
		}
		if len(lines) == maxBrainDumpLines {
			return lines, true
		}
		lines = append(lines, l)
	}
	return lines, false
}

// brainDump adds each line of a message to the Inbox.
func (b *Bot) brainDump(ctx context.Context, rev store.Review, m *discordgo.Message) {
	done := b.working(m)
	ok := false
	defer func() { done(ok) }() // a panic still ends with ❌
	lines, more := dumpLines(m.Content)
	if len(lines) == 0 {
		ok = true
		return
	}

	var added, failed int
	var dry bool
	var firstErr string
	fail := func(msg string) {
		failed++
		if firstErr == "" {
			firstErr = msg
		}
	}
	func() {
		defer b.lockReview(rev.ID)()
		for _, line := range lines {
			p, err := b.st.InsertProposal(ctx, store.Proposal{ReviewID: rev.ID, Kind: store.ProposalBrainDump, RawContent: line})
			if err != nil {
				b.log.Error("bot: insert brain dump line", "review_id", rev.ID, "err", err)
				fail(err.Error())
				continue
			}
			req := apply.Request{ProposalID: p.ID, Kind: apply.KindToInbox}
			res, err := b.ap.Apply(ctx, req)
			switch {
			case err != nil:
				b.log.Error("bot: apply brain dump line", "proposal_id", p.ID, "err", err)
				fail(err.Error())
				res = apply.Result{Status: apply.StatusFailed}
			case res.Status == apply.StatusApplied:
				added++
				dry = dry || res.DryRun
				continue
			case res.Status == apply.StatusRefused:
				fail(res.Problem)
			default:
				msg := string(res.Status)
				for _, s := range res.Steps {
					if s.Error != "" {
						msg = s.Error
						break
					}
				}
				fail(msg)
			}
			// The row stays open until Retry or Skip, so it needs a message to tap.
			b.postFailedRow(ctx, rev, p, req, res)
		}
	}()

	reply := fmt.Sprintf("📥 %s added to the Inbox", plural(added, "task"))
	if dry {
		reply = fmt.Sprintf("🧪 dry-run: would add %s to the Inbox", plural(added, "task"))
	}
	if more {
		reply += fmt.Sprintf(" (only the first %d lines)", maxBrainDumpLines)
	}
	if failed > 0 {
		reply += fmt.Sprintf(" · ❌ %d failed: %s", failed, truncate(oneLine(firstErr), maxFieldText))
	}
	b.reply(m, reply)
	ok = failed == 0
}

func init() {
	registerPhase(store.KindWeekly, 7, phase{name: "Brain dump", prepare: dumpPrepare("**Phase 7 · Brain dump**"),
		waitForDone: true, onMessage: (*Bot).brainDump})
	registerPhase(store.KindBrainDump, 1, phase{name: "Brain dump", prepare: dumpPrepare("**Brain dump**"),
		waitForDone: true, onMessage: (*Bot).brainDump})
	// A line that was added has no message; one that failed gets its own, with Retry (when the apply can be repeated)
	// and Skip.
	registerKind(store.ProposalBrainDump, kindView{
		text: func(_ *Bot, p store.Proposal) string { return "📥 " + truncate(oneLine(p.RawContent), maxCapture) },
		buttons: func(_ *Bot, p store.Proposal, o buttonOpts) []discordgo.MessageComponent {
			var cs []discordgo.MessageComponent
			if o.Retry {
				cs = append(cs, retryBtn(p, o))
			}
			cs = append(cs, keepBtn(closeID(p.ID, store.OutcomeSkipped), "Skip"))
			return []discordgo.MessageComponent{row(cs...)}
		},
		left: "_not added_",
		chat: noTaskChat("A brain dump line that did not become an Inbox task. Alex adds it as a task or skips it.",
			[]string{proposer.ChatOpCreateTask, proposer.ChatOpCloseItem}),
	})
}
