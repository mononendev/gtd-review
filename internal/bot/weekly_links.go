package bot

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/bwmarrin/discordgo"

	"github.com/mononendev/gtd-review/internal/apply"
	"github.com/mononendev/gtd-review/internal/proposer"
	"github.com/mononendev/gtd-review/internal/store"
	"github.com/mononendev/gtd-review/internal/vault"
)

// Weekly review phase 6: the vault notes changed in the last 7 days get their wikilinks checked. Fixes with one
// possible answer are applied with no tap and summarised in one line; unclear dead links and orphan notes get one
// row each, with a select of notes to link to or from.

const (
	verbRelink   = "relink"
	verbUnlink   = "unlink"
	verbLinkFrom = "linkfrom"

	maxLinkRows      = 10 // dead-link rows, and orphan rows, per review
	maxLinkSummary   = 15 // note lines in the summary
	maxLinkItemEdits = 10 // edit lines in a link_edit row
)

// linkSelect builds the select of link options; the value of an option is its index, since a path can be longer than
// the 100 characters Discord allows in a value.
func linkSelect(verb string, id int64, placeholder string, opts []vault.LinkOption) discordgo.MessageComponent {
	menu := make([]discordgo.SelectMenuOption, 0, len(opts))
	for i, o := range opts {
		menu = append(menu, discordgo.SelectMenuOption{Label: truncate(o.Path, maxOptionText), Value: strconv.Itoa(i)})
	}
	return row(discordgo.SelectMenu{CustomID: customID(verb, id), Placeholder: placeholder, Options: menu})
}

func parseNoteEdits(p store.Proposal) (vault.NoteEdits, bool) {
	return parseProposalJSON[vault.NoteEdits](p, store.ProposalLinkEdit)
}

func parseDeadLink(p store.Proposal) (vault.DeadLink, bool) {
	return parseProposalJSON[vault.DeadLink](p, store.ProposalDeadLink)
}

func parseOrphan(p store.Proposal) (vault.Orphan, bool) {
	return parseProposalJSON[vault.Orphan](p, store.ProposalOrphanNote)
}

func linkEditText(_ *Bot, p store.Proposal) string {
	text := "🔗 **" + truncate(oneLine(p.RawContent), maxCapture) + "**"
	if n, ok := parseNoteEdits(p); ok {
		for i, e := range n.Edits {
			if i == maxLinkItemEdits {
				text += fmt.Sprintf("\n… and %d more", len(n.Edits)-i)
				break
			}
			text += "\n• " + oneLine(e.Old) + " → " + oneLine(e.New)
		}
	}
	return truncate(text, maxItemText)
}

func linkEditButtons(_ *Bot, p store.Proposal, o buttonOpts) []discordgo.MessageComponent {
	var cs []discordgo.MessageComponent
	if o.Retry {
		cs = append(cs, retryBtn(p, o))
	}
	cs = append(cs, keepBtn(closeID(p.ID, store.OutcomeSkipped), "Skip"))
	return []discordgo.MessageComponent{row(cs...)}
}

func deadLinkText(_ *Bot, p store.Proposal) string {
	text := "⛓️‍💥 **" + truncate(oneLine(p.RawContent), maxCapture) + "**"
	if d, ok := parseDeadLink(p); ok {
		text = "⛓️‍💥 **" + truncate(d.Path, maxCapture) + "** has a dead link `" + truncate(oneLine(d.Old), maxCapture) + "`"
	}
	return truncate(text+"\nPick the note it should point to, unlink it, or skip.", maxItemText)
}

// deadLinkButtons shows the same set after a failed apply: a retry would fail the same way.
func deadLinkButtons(_ *Bot, p store.Proposal, _ buttonOpts) []discordgo.MessageComponent {
	var comps []discordgo.MessageComponent
	if d, ok := parseDeadLink(p); ok && len(d.Options) > 0 {
		comps = append(comps, linkSelect(verbRelink, p.ID, "Link to…", d.Options))
	}
	comps = append(comps, row(
		btn("Unlink", customID(verbUnlink, p.ID), discordgo.SecondaryButton),
		keepBtn(closeID(p.ID, store.OutcomeSkipped), "Skip"),
	))
	return comps
}

func orphanText(_ *Bot, p store.Proposal) string {
	path := p.RawContent
	if o, ok := parseOrphan(p); ok {
		path = o.Path
	}
	return truncate("🏝 **"+truncate(oneLine(path), maxCapture)+"** has no inbound link.\nPick a note to link it from, or skip.", maxItemText)
}

func orphanButtons(_ *Bot, p store.Proposal, o buttonOpts) []discordgo.MessageComponent {
	skip := keepBtn(closeID(p.ID, store.OutcomeSkipped), "Skip")
	orphan, ok := parseOrphan(p)
	if ok && orphan.Auto && o.Retry {
		return []discordgo.MessageComponent{row(retryBtn(p, o), skip)}
	}
	if !ok || len(orphan.Hubs) == 0 {
		return []discordgo.MessageComponent{row(skip)}
	}
	return []discordgo.MessageComponent{linkSelect(verbLinkFrom, p.ID, "Link from…", orphan.Hubs), row(skip)}
}

// onLinkPick handles the select of a dead_link (relink) or orphan_note (linkfrom) message.
func (b *Bot) onLinkPick(ctx context.Context, i *discordgo.Interaction, proposalID int64, kind apply.Kind) {
	vals := i.MessageComponentData().Values
	if len(vals) != 1 {
		b.followup(i, "Pick one note.")
		return
	}
	p, err := b.st.GetProposal(ctx, proposalID)
	if err != nil {
		b.lookupFailed(i, "item", err)
		return
	}
	var opts []vault.LinkOption
	if d, ok := parseDeadLink(p); ok && kind == apply.KindRelink {
		opts = d.Options
	} else if o, ok := parseOrphan(p); ok && kind == apply.KindLinkFrom {
		opts = o.Hubs
	}
	n, err := strconv.Atoi(vals[0])
	if err != nil || n < 0 || n >= len(opts) {
		b.followup(i, "That note is not one of the options.")
		return
	}
	b.onApplyReq(ctx, i, apply.Request{ProposalID: proposalID, Kind: kind, NotePath: opts[n].Path})
}

func linksPrepare(b *Bot, ctx context.Context, rev store.Review) (func(ctx context.Context) error, error) {
	rep, err := b.rv.CheckLinks(ctx)
	if err != nil {
		return nil, fmt.Errorf("check vault links: %w", err)
	}
	return func(ctx context.Context) error {
		nothing := len(rep.Edits) == 0 && len(rep.Dead) == 0 && len(rep.Orphans) == 0 && rep.NoHub == 0
		head := fmt.Sprintf("**Phase 6 · Vault links** — checked %s changed in the last 7 days", plural(len(rep.Scanned), "note"))
		if nothing {
			head = fmt.Sprintf("**Phase 6 · Vault links** — %s changed in the last 7 days; no link fixes", plural(len(rep.Scanned), "note"))
		}
		if rep.More > 0 {
			head += fmt.Sprintf(" (%d more not checked)", rep.More)
		}
		if !b.sayIfOpen(ctx, rev.ID, rev.DiscordThreadID, head+".") {
			return nil
		}

		if closed, err := b.autoLinks(ctx, rev, rep); err != nil || closed {
			return err
		}

		sent := 0
		for _, d := range rep.Dead {
			if sent == maxLinkRows {
				break
			}
			raw, err := json.Marshal(d)
			if err != nil {
				return err
			}
			closed, err := b.insertAndPost(ctx, rev.DiscordThreadID,
				store.Proposal{ReviewID: rev.ID, Kind: store.ProposalDeadLink, RawContent: d.Path, Proposal: raw})
			if err != nil || closed {
				return err
			}
			sent++
		}
		deadCut := len(rep.Dead) - sent

		sent = 0
		var manual int
		for _, o := range rep.Orphans {
			if o.Auto {
				continue
			}
			manual++
			if sent == maxLinkRows {
				continue
			}
			raw, err := json.Marshal(o)
			if err != nil {
				return err
			}
			closed, err := b.insertAndPost(ctx, rev.DiscordThreadID,
				store.Proposal{ReviewID: rev.ID, Kind: store.ProposalOrphanNote, RawContent: o.Path, Proposal: raw})
			if err != nil || closed {
				return err
			}
			sent++
		}
		orphanCut := manual - sent

		var cut []string
		if deadCut > 0 {
			cut = append(cut, plural(deadCut, "dead link"))
		}
		if orphanCut > 0 {
			cut = append(cut, plural(orphanCut, "orphan note"))
		}
		if len(cut) > 0 || rep.NoHub > 0 {
			line := "…"
			if len(cut) > 0 {
				line += " " + strings.Join(cut, " and ") + " not shown"
			}
			if rep.NoHub > 0 {
				if len(cut) > 0 {
					line += ";"
				}
				line += fmt.Sprintf(" %s no hub candidate", plural(rep.NoHub, "orphan note")+" have")
			}
			b.sayIfOpen(ctx, rev.ID, rev.DiscordThreadID, line+".")
		}
		return nil
	}, nil
}

// autoLinks applies the fixes that need no choice, under the review lock, and posts the summary line. Fixes that
// fail get their row at once and stay open. closed is true when the review ended meanwhile.
func (b *Bot) autoLinks(ctx context.Context, rev store.Review, rep vault.LinkReport) (closed bool, err error) {
	var autoOrphans []vault.Orphan
	for _, o := range rep.Orphans {
		if o.Auto && len(o.Hubs) > 0 {
			autoOrphans = append(autoOrphans, o)
		}
	}
	if len(rep.Edits) == 0 && len(autoOrphans) == 0 {
		return false, nil
	}

	var mentions, dead, orphans, failed int
	var dry bool
	var lines []string
	func() {
		defer b.lockReview(rev.ID)()
		cur, gerr := b.st.GetReview(ctx, rev.ID)
		if gerr != nil || cur.EndedAt != nil {
			closed, err = true, gerr
			return
		}
		// run stores one row, applies it and reports whether it was applied.
		run := func(kind string, key string, payload any, req apply.Request) bool {
			raw, merr := json.Marshal(payload)
			if merr != nil {
				b.log.Error("bot: marshal link fix", "path", key, "err", merr)
				failed++
				return false
			}
			p, ierr := b.st.InsertProposal(ctx, store.Proposal{ReviewID: rev.ID, Kind: kind, RawContent: key, Proposal: raw})
			if ierr != nil {
				b.log.Error("bot: insert link fix", "review_id", rev.ID, "path", key, "err", ierr)
				failed++
				return false
			}
			req.ProposalID = p.ID
			res, aerr := b.ap.Apply(ctx, req)
			if aerr != nil {
				b.log.Error("bot: apply link fix", "proposal_id", p.ID, "err", aerr)
				res = apply.Result{Status: apply.StatusFailed}
			}
			if aerr == nil && res.Status == apply.StatusApplied {
				dry = dry || res.DryRun
				return true
			}
			failed++
			// The row stays open, so the phase waits for Retry or Skip.
			b.postFailedRow(ctx, rev, p, req, res)
			return false
		}
		for _, n := range rep.Edits {
			if !run(store.ProposalLinkEdit, n.Path, n, apply.Request{Kind: apply.KindLinkEdit}) {
				continue
			}
			news := make([]string, 0, len(n.Edits))
			for _, e := range n.Edits {
				news = append(news, e.New)
				if e.Why == "mention" {
					mentions++
				} else {
					dead++
				}
			}
			lines = append(lines, "• "+n.Path+": "+strings.Join(news, ", "))
		}
		for _, o := range autoOrphans {
			if run(store.ProposalOrphanNote, o.Path, o, apply.Request{Kind: apply.KindLinkFrom, NotePath: o.Hubs[0].Path}) {
				orphans++
			}
		}
	}()
	if closed || err != nil {
		return closed, err
	}

	summary := fmt.Sprintf("🔗 linked %s, fixed %s, linked %s from their hub",
		plural(mentions, "mention"), plural(dead, "dead link"), plural(orphans, "new note"))
	if dry {
		summary = fmt.Sprintf("🧪 dry-run: would link %s, fix %s, link %s from their hub",
			plural(mentions, "mention"), plural(dead, "dead link"), plural(orphans, "new note"))
	}
	if failed > 0 {
		summary += fmt.Sprintf(" · ❌ %d failed", failed)
	}
	if len(lines) > maxLinkSummary {
		lines = append(lines[:maxLinkSummary], fmt.Sprintf("… and %d more", len(lines)-maxLinkSummary))
	}
	if len(lines) > 0 {
		summary += "\n" + strings.Join(lines, "\n")
	}
	if !b.sayIfOpen(ctx, rev.ID, rev.DiscordThreadID, summary) {
		return true, nil
	}
	return false, nil
}

func init() {
	registerPhase(store.KindWeekly, 6, phase{name: "Vault links", prepare: linksPrepare})
	registerKind(store.ProposalLinkEdit, kindView{
		text: linkEditText, buttons: linkEditButtons, left: "_not linked_",
		chat: noTaskChat("Link fixes in a vault note that need no choice. Alex applies them or skips.",
			[]string{proposer.ChatOpApplyLinkEdit, proposer.ChatOpCloseItem}),
	})
	registerKind(store.ProposalDeadLink, kindView{
		text: deadLinkText, buttons: deadLinkButtons, left: "_not linked_",
		chat: func(_ *Bot, p store.Proposal) (chatScope, error) {
			d, ok := parseDeadLink(p)
			if !ok {
				return chatScope{}, errors.New("the stored item cannot be read")
			}
			sc := noTaskScope("A wikilink to a note that does not exist. Alex points it at one of the options, unlinks it, "+
				"or skips.", []string{proposer.ChatOpRelink, proposer.ChatOpUnlink, proposer.ChatOpCloseItem})
			for _, o := range d.Options {
				sc.noteOptions = append(sc.noteOptions, o.Path)
			}
			return sc, nil
		},
	})
	registerKind(store.ProposalOrphanNote, kindView{
		text: orphanText, buttons: orphanButtons, left: "_not linked_",
		chat: func(_ *Bot, p store.Proposal) (chatScope, error) {
			o, ok := parseOrphan(p)
			if !ok {
				return chatScope{}, errors.New("the stored item cannot be read")
			}
			sc := noTaskScope("A vault note with no inbound link. Alex links it from one of the hub notes or skips.",
				[]string{proposer.ChatOpLinkFrom, proposer.ChatOpCloseItem})
			for _, h := range o.Hubs {
				sc.noteOptions = append(sc.noteOptions, h.Path)
			}
			return sc, nil
		},
		retryRequest: func(p store.Proposal, req *apply.Request) {
			if o, ok := parseOrphan(p); ok && o.Auto && len(o.Hubs) > 0 {
				req.NotePath = o.Hubs[0].Path
			}
		},
	})
	registerComponent(verbRelink, componentHandler{run: func(b *Bot, ctx context.Context, i *discordgo.Interaction, id int64, _ string) {
		b.onLinkPick(ctx, i, id, apply.KindRelink)
	}})
	registerComponent(verbLinkFrom, componentHandler{run: func(b *Bot, ctx context.Context, i *discordgo.Interaction, id int64, _ string) {
		b.onLinkPick(ctx, i, id, apply.KindLinkFrom)
	}})
	registerComponent(verbUnlink, componentHandler{run: func(b *Bot, ctx context.Context, i *discordgo.Interaction, id int64, _ string) {
		b.onApply(ctx, i, id, apply.KindUnlink)
	}})
}
