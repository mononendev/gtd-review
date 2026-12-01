package bot

import (
	"context"
	"fmt"
	"strings"

	"github.com/bwmarrin/discordgo"

	"github.com/mononendev/gtd-review/internal/apply"
	"github.com/mononendev/gtd-review/internal/store"
)

// Weekly review phase 7: every line Alex sends in the thread becomes an Inbox task, with no tap. The phase stays
// open until Done.

const maxBrainDumpLines = 20

func dumpPrepare(b *Bot, _ context.Context, rev store.Review) (func(ctx context.Context) error, error) {
	return func(ctx context.Context) error {
		b.sayIfOpen(ctx, rev.ID, rev.DiscordThreadID,
			"**Phase 7 · Brain dump** — What's on your mind? Each line you send here becomes an Inbox task (no tap). Tap Done on the header when you are finished.")
		return nil
	}, nil
}

// dumpLines splits a message into task titles: trimmed, one leading bullet marker removed, empty lines dropped. more
// is true when lines past the cap were cut.
func dumpLines(s string) (lines []string, more bool) {
	for _, l := range strings.Split(s, "\n") {
		l = strings.TrimSpace(l)
		for _, pre := range []string{"- [ ] ", "- ", "* ", "• "} {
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
			res, err := b.ap.Apply(ctx, apply.Request{ProposalID: p.ID, Kind: apply.KindToInbox})
			switch {
			case err != nil:
				b.log.Error("bot: apply brain dump line", "proposal_id", p.ID, "err", err)
				fail(err.Error())
			case res.Status == apply.StatusApplied:
				added++
				dry = dry || res.DryRun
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
		}
		if failed > 0 { // failed rows stay open: the header counts them
			if cur, err := b.st.GetReview(ctx, rev.ID); err != nil {
				b.log.Warn("bot: refresh header", "err", err)
			} else {
				b.refreshHeader(ctx, cur)
			}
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
		reply += fmt.Sprintf(" · ❌ %d failed: %s", failed, truncate(oneLine(firstErr), 200))
	}
	b.reply(m, reply)
	ok = failed == 0
}

func init() {
	registerPhase(store.KindWeekly, 7, phase{name: "Brain dump", prepare: dumpPrepare, waitForDone: true})
	// The rows have no message; the view exists for Done, which edits the messages of open items.
	registerKind(store.ProposalBrainDump, kindView{
		text:    func(_ *Bot, p store.Proposal) string { return "📥 " + truncate(oneLine(p.RawContent), maxCapture) },
		buttons: func(*Bot, store.Proposal, buttonOpts) []discordgo.MessageComponent { return nil },
		left:    "_not added_",
	})
}
