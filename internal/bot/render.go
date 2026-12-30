package bot

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"

	"github.com/bwmarrin/discordgo"

	"github.com/mononendev/gtd-review/internal/apply"
	"github.com/mononendev/gtd-review/internal/proposer"
	"github.com/mononendev/gtd-review/internal/review"
	"github.com/mononendev/gtd-review/internal/store"
	"github.com/mononendev/gtd-review/internal/todoist"
)

const (
	maxMessage = 2000
	maxCapture = 300
	// maxCaptured cuts the original capture shown beside a changed task title.
	maxCaptured = 120
	maxReason   = 600
	// maxFailText caps an error text shown in a failure line; maxFieldText caps a title, path or request in an item line.
	maxFailText  = 500
	maxFieldText = 200
	maxStepErr   = 160
	maxSteps     = 400
	// maxItemText leaves room under Discord's limit for the result lines that compose appends.
	maxItemText = 1500
	// maxSelectOptions is Discord's limit for the options of a select menu.
	maxSelectOptions = 25
)

// truncate cuts s to n runes, ending with an ellipsis when it cut.
func truncate(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n-1]) + "…"
}

// oneLine collapses whitespace runs, so a multi-line capture stays on the bold first line.
func oneLine(s string) string { return strings.Join(strings.Fields(s), " ") }

// parseProposal decodes the stored proposal of an Inbox item; nil when the row has none (the proposer failed), it
// does not decode (logged), or it is a phase 2 row (their JSON is display data, not a proposal).
func parseProposal(p store.Proposal) *proposer.Proposal {
	if len(p.Proposal) == 0 || !viewOf(p.Kind).proposal {
		return nil
	}
	out, err := proposer.ParseStored(p.Proposal)
	if err != nil {
		slog.Warn("bot: stored proposal does not decode", "proposal_id", p.ID, "err", err)
		return nil
	}
	return &out
}

// parseProposalJSON decodes the display data of a row of the given kind; false for another kind, an empty column or
// JSON that does not decode.
func parseProposalJSON[T any](p store.Proposal, kind string) (T, bool) {
	var v T
	if p.Kind != kind || len(p.Proposal) == 0 || json.Unmarshal(p.Proposal, &v) != nil {
		var zero T
		return zero, false
	}
	return v, true
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// oneTap reports whether the row gets a one-tap apply button: a proposal that passed validation and the bot-side
// rules, whose action is not unsure.
func oneTap(p store.Proposal, prop *proposer.Proposal) bool {
	if prop == nil || p.Problem != "" {
		return false
	}
	switch prop.Action {
	case proposer.ActionTask, proposer.ActionSomeday, proposer.ActionNote, proposer.ActionTrash, proposer.ActionDoNow, proposer.ActionProject:
		return true
	}
	return false
}

// eligibleForApplyAll: an Inbox row with a task, note or someday, no problem, still proposed. trash, do_now and
// project always need their own tap, and so does every row of the weekly phases.
func eligibleForApplyAll(p store.Proposal, prop *proposer.Proposal) bool {
	if p.Kind != store.ProposalInbox || p.Status != store.StatusProposed || !oneTap(p, prop) {
		return false
	}
	switch prop.Action {
	case proposer.ActionTask:
		// A task that writes to the vault needs its own tap on the note it shows.
		return prop.Note == nil
	case proposer.ActionSomeday, proposer.ActionNote:
		return true
	}
	return false
}

func actionLabel(a string) string {
	switch a {
	case proposer.ActionDoNow:
		return "Do now"
	case "":
		return ""
	}
	return strings.ToUpper(a[:1]) + a[1:]
}

// proposalLine is line 2 of an item message.
func proposalLine(prop proposer.Proposal) string {
	parts := []string{actionLabel(prop.Action)}
	if prop.Title != nil && *prop.Title != "" {
		parts = append(parts, fmt.Sprintf("%q", truncate(oneLine(*prop.Title), maxFieldText)))
	}
	if prop.Action == proposer.ActionNote && prop.Note != nil {
		parts = append(parts, prop.Note.Mode+" "+truncate(prop.Note.Path, maxFieldText))
		return "→ " + strings.Join(parts, " · ")
	}
	if prop.Project != nil && *prop.Project != "" {
		proj := *prop.Project
		if prop.Section != nil && *prop.Section != "" {
			proj += " / " + *prop.Section
		}
		parts = append(parts, proj)
	}
	if len(prop.Labels) > 0 {
		ls := make([]string, len(prop.Labels))
		for i, l := range prop.Labels {
			ls[i] = "@" + l
		}
		parts = append(parts, strings.Join(ls, " "))
	}
	if prop.Next {
		parts = append(parts, "next")
	}
	if prop.Priority != nil && *prop.Priority != "" {
		parts = append(parts, *prop.Priority)
	}
	if prop.Due != nil && *prop.Due != "" {
		parts = append(parts, "due "+*prop.Due)
	}
	if prop.Action == proposer.ActionTask && prop.Note != nil {
		parts = append(parts, "+ note "+prop.Note.Mode+" "+truncate(prop.Note.Path, maxFieldText))
	}
	return "→ " + strings.Join(parts, " · ")
}

// titleLine is the head of an item about one task: the task's current title in bold, then the original capture when
// the task has since changed, then the date added, drawn inside the stored tree of its open ancestors and subtasks.
// Rows from before the task content was stored show the capture alone.
func (b *Bot) titleLine(p store.Proposal) string {
	title := p.RawContent
	capture := ""
	if tc := strings.TrimSpace(p.TaskContent); tc != "" && tc != strings.TrimSpace(p.RawContent) {
		title, capture = p.TaskContent, p.RawContent
	}
	var sb strings.Builder
	fmt.Fprintf(&sb, "**%s**", truncate(oneLine(title), maxCapture))
	if capture != "" {
		fmt.Fprintf(&sb, "  ·  captured as “%s”", truncate(oneLine(capture), maxCaptured))
	}
	if p.TaskAddedAt != nil {
		fmt.Fprintf(&sb, "  ·  added %s", p.TaskAddedAt.In(b.cfg.Location).Format("2006-01-02"))
	}
	return treeAround(lineageOf(p), sb.String())
}

// itemText renders lines 1-3 of an item message: the capture, the proposal (or the question or problem), the reason.
func (b *Bot) itemText(p store.Proposal) string { return viewOf(p.Kind).text(b, p) }

// inboxText is itemText of an Inbox item.
func (b *Bot) inboxText(p store.Proposal) string {
	var sb strings.Builder
	sb.WriteString(b.titleLine(p))
	prop := parseProposal(p)
	switch {
	case prop == nil:
		if p.Problem != "" {
			fmt.Fprintf(&sb, "\n❓ %s", truncate(p.Problem, maxReason))
		}
	case prop.Action == proposer.ActionUnsure:
		q := deref(prop.Question)
		if q == "" {
			q = "What is this?"
		}
		fmt.Fprintf(&sb, "\n❓ %s", truncate(q, maxReason))
		if p.Problem != "" {
			fmt.Fprintf(&sb, "\n❓ %s", truncate(p.Problem, maxReason))
		}
	default:
		if p.Problem != "" {
			fmt.Fprintf(&sb, "\n❓ %s", truncate(p.Problem, maxReason))
		}
		fmt.Fprintf(&sb, "\n%s", proposalLine(*prop))
		if prop.Action == proposer.ActionProject {
			for i, a := range prop.FirstActions {
				fmt.Fprintf(&sb, "\n%d. %s", i+1, truncate(oneLine(a), maxFieldText))
			}
		}
	}
	if prop != nil && prop.Reason != "" {
		fmt.Fprintf(&sb, "\n_%s_", truncate(oneLine(prop.Reason), maxReason))
	}
	if prop != nil && prop.Assist != nil {
		fmt.Fprintf(&sb, "\n🤖 %s", truncate(oneLine(*prop.Assist), maxReason))
	}
	if prop != nil && prop.AnsweredBy != "" {
		sb.WriteString("\n_answered by Claude: the local model was unavailable_")
	}
	return truncate(sb.String(), maxItemText)
}

func btn(label, id string, style discordgo.ButtonStyle) discordgo.Button {
	return discordgo.Button{Label: label, CustomID: id, Style: style}
}

func row(cs ...discordgo.MessageComponent) discordgo.MessageComponent {
	return discordgo.ActionsRow{Components: cs}
}

// buttonOpts picks the button set of an item message.
type buttonOpts struct {
	Retry     bool       // the last apply failed: a Retry button leads
	RetryKind apply.Kind // what Retry repeats
	NoApply   bool       // the apply was refused: no ✅ button
	RetryDate string     // the date a retried reschedule repeats
	Plan      bool       // plan sessions work: task and project items get a Plan button
}

func retryBtn(p store.Proposal, o buttonOpts) discordgo.Button {
	return btn("🔁 Retry", retryID(p.ID, o.RetryKind, o.RetryDate), discordgo.PrimaryButton)
}

func discussBtn(id int64) discordgo.Button {
	return btn("✏️ Discuss", customID(verbDiscuss, id), discordgo.SecondaryButton)
}

func somedayBtn(id int64) discordgo.Button {
	return btn("💤 Someday", customID(verbSomeday, id), discordgo.SecondaryButton)
}

// completeBtn closes the item's task in Todoist: it is already done.
func completeBtn(id int64) discordgo.Button {
	return btn("✔ Complete", customID(verbComplete, id), discordgo.SecondaryButton)
}

func deleteBtn(id int64, label string) discordgo.Button {
	return btn(label, customID(verbTrash, id), discordgo.DangerButton)
}

// keepBtn is a green button with the given custom ID: Keep today (verbKeep) or a no-write close.
func keepBtn(customID, label string) discordgo.Button {
	return btn(label, customID, discordgo.SuccessButton)
}

// itemButtons returns the item's buttons.
func (b *Bot) itemButtons(p store.Proposal, o buttonOpts) []discordgo.MessageComponent {
	return viewOf(p.Kind).buttons(b, p, o)
}

// inboxButtons is itemButtons of an Inbox item.
func inboxButtons(p store.Proposal, o buttonOpts) []discordgo.MessageComponent {
	var cs []discordgo.MessageComponent
	prop := parseProposal(p)
	doneIt := false // the apply button already completes the task
	switch {
	case o.Retry:
		cs = append(cs, retryBtn(p, o))
	case !o.NoApply && oneTap(p, prop):
		label := "✅ Apply"
		if prop.Action == proposer.ActionDoNow {
			label, doneIt = "✅ Done it", true
		}
		cs = append(cs, btn(label, customID(verbApply, p.ID), discordgo.SuccessButton))
	}
	if !doneIt {
		cs = append(cs, completeBtn(p.ID))
	}
	cs = append(cs,
		discussBtn(p.ID),
		somedayBtn(p.ID),
		deleteBtn(p.ID, "🗑 Trash"),
	)
	rows := []discordgo.MessageComponent{row(cs...)}
	if prop == nil || (prop.Action != proposer.ActionTask && prop.Action != proposer.ActionProject) {
		return rows
	}
	// The first row can hold Discord's limit of five buttons, so Plan and Assist get their own.
	var launch []discordgo.MessageComponent
	if o.Plan {
		launch = append(launch, btn("🧭 Plan in omp", customID(verbPlan, p.ID), discordgo.SecondaryButton))
	}
	if prop.Assist != nil {
		launch = append(launch, btn("🤖 Assist", customID(verbAssist, p.ID), discordgo.PrimaryButton))
	}
	if len(launch) > 0 {
		rows = append(rows, row(launch...))
	}
	return rows
}

// stepsLine renders per-step status: "move ✅, update ❌ (HTTP 503)".
func stepsLine(steps []apply.StepResult) string {
	parts := make([]string, 0, len(steps))
	for _, s := range steps {
		switch s.Status {
		case store.StepOK:
			parts = append(parts, s.Step+" ✅")
		case store.StepDryRun:
			parts = append(parts, s.Step+" 🧪")
		default:
			e := ""
			if s.Error != "" {
				e = " (" + truncate(oneLine(s.Error), maxStepErr) + ")"
			}
			parts = append(parts, s.Step+" ❌"+e)
		}
	}
	return truncate(strings.Join(parts, ", "), maxSteps)
}

func kindLabel(k apply.Kind) string {
	switch k {
	case apply.KindActions:
		return "💬 chat actions"
	case apply.KindSomeday:
		return "💤 Someday"
	case apply.KindTrash:
		return "🗑 Trash"
	case apply.KindComplete:
		return "✔ Complete"
	case apply.KindKeepToday:
		return "📅 Keep today"
	case apply.KindReschedule:
		return "📅 Reschedule"
	case apply.KindSetNext:
		return "🎯 Next set"
	case apply.KindResolve:
		return "✅ Resolved"
	case apply.KindFollowUp:
		return "➡ Follow-up created"
	case apply.KindToInbox:
		return "📥 To Inbox"
	case apply.KindKeepNext:
		return "🎯 Next kept"
	case apply.KindLinkEdit:
		return "link fix"
	case apply.KindRelink:
		return "relink"
	case apply.KindUnlink:
		return "unlink"
	case apply.KindLinkFrom:
		return "link"
	}
	return ""
}

// resultLines renders what an apply did, below the item text. ok is false for results that edit nothing.
func resultLines(res apply.Result, kind apply.Kind) string {
	var lines []string
	// A dry-run apply lists its steps once, in the "would …" line, not also as a per-step status line.
	if len(res.Steps) > 0 && !(res.Status == apply.StatusApplied && res.DryRun) {
		lines = append(lines, stepsLine(res.Steps))
	}
	switch res.Status {
	case apply.StatusApplied:
		if res.DryRun {
			names := make([]string, len(res.Steps))
			for i, s := range res.Steps {
				names[i] = s.Step
			}
			lines = append(lines, "🧪 dry-run: would "+strings.Join(names, ", "))
		} else if k := kindLabel(kind); k != "" {
			lines = append(lines, "✅ applied · "+k)
		} else {
			lines = append(lines, "✅ applied")
		}
	case apply.StatusFailed:
		lines = append(lines, failedLine(kind))
	case apply.StatusRefused:
		lines = append(lines, "❓ "+truncate(res.Problem, maxReason))
	case apply.StatusGone:
		lines = append(lines, "🫥 gone — completed or deleted in Todoist")
	}
	return strings.Join(lines, "\n")
}

// failedLine is the status line of a failed apply. A chat plan's Retry is on the plan message, not on the item.
func failedLine(kind apply.Kind) string {
	if kind == apply.KindActions {
		return "❌ failed — tap 🔁 Retry on the plan message"
	}
	return "❌ failed — tap Retry"
}

// compose joins text blocks and cuts the result to Discord's message limit.
func compose(blocks ...string) string {
	var keep []string
	for _, b := range blocks {
		if b != "" {
			keep = append(keep, b)
		}
	}
	return truncate(strings.Join(keep, "\n"), maxMessage)
}

func init() {
	registerKind(store.ProposalInbox, kindView{
		text:    func(b *Bot, p store.Proposal) string { return b.inboxText(p) },
		buttons: func(_ *Bot, p store.Proposal, o buttonOpts) []discordgo.MessageComponent { return inboxButtons(p, o) },
		restale: (*Bot).restaleInbox,
		item: func(b *Bot, ctx context.Context, t todoist.Task) (review.Item, error) {
			return b.rv.Item(ctx, t)
		},
		proposal: true,
		left:     "_left in Inbox_",
	})
}
