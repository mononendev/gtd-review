package bot

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/bwmarrin/discordgo"

	"github.com/mononendev/gtd-review/internal/apply"
	"github.com/mononendev/gtd-review/internal/proposer"
	"github.com/mononendev/gtd-review/internal/store"
	"github.com/mononendev/gtd-review/internal/todoist"
)

// Weekly review phase 4: every open task that waits for someone, with the buttons to keep waiting, follow up
// (date), close it, or create the next step.

const (
	verbResolve       = "resolve"
	verbFollowUp      = "followup"
	verbFollowUpModal = "followupmodal"

	followUpStepField   = "next_step"
	followUpLabelsField = "labels"
	maxWaitingDesc      = 300
	maxFollowUpStep     = 500
	maxFollowUpLabels   = 100
)

// followUp is the next step the user typed in the modal. It is stored in the row so a Retry repeats it.
type followUp struct {
	Text   string   `json:"text"`
	Labels []string `json:"labels,omitempty"`
}

// waitingInfo is what a waiting-for item message shows; it is stored in the proposal column of the row.
type waitingInfo struct {
	Project     string    `json:"project"`
	Due         string    `json:"due,omitempty"`
	Description string    `json:"description,omitempty"`
	FollowUp    *followUp `json:"follow_up,omitempty"`
}

func parseWaiting(p store.Proposal) (waitingInfo, bool) {
	return parseProposalJSON[waitingInfo](p, store.ProposalWaitingFor)
}

func waitingInfoFor(t todoist.Task, names map[string]string) waitingInfo {
	w := waitingInfo{Project: names[t.ProjectID], Description: truncate(strings.TrimSpace(t.Description), maxWaitingDesc)}
	if t.Due != nil {
		w.Due = t.Due.Date
	}
	return w
}

func waitingText(b *Bot, p store.Proposal) string {
	var sb strings.Builder
	sb.WriteString(b.titleLine(p))
	if w, ok := parseWaiting(p); ok {
		parts := []string{"Waiting"}
		if w.Project != "" {
			parts = append(parts, w.Project)
		}
		if w.Due != "" {
			parts = append(parts, "due "+w.Due)
		}
		fmt.Fprintf(&sb, "\n→ %s", strings.Join(parts, " · "))
		if d := strings.TrimSpace(w.Description); d != "" {
			sb.WriteString("\n> " + strings.ReplaceAll(strings.ReplaceAll(d, "\r\n", "\n"), "\n", "\n> "))
		}
	}
	return truncate(sb.String(), maxItemText)
}

func waitingButtons(_ *Bot, p store.Proposal, o buttonOpts) []discordgo.MessageComponent {
	var cs []discordgo.MessageComponent
	if o.Retry {
		cs = append(cs, retryBtn(p, o))
	}
	cs = append(cs,
		keepBtn(closeID(p.ID, store.OutcomeKept), "⏳ Still blocked"),
		btn("📅 Follow up…", customID(verbResched, p.ID), discordgo.SecondaryButton),
		btn("✅ Resolved", customID(verbResolve, p.ID), discordgo.SuccessButton),
		btn("➡ Next step…", customID(verbFollowUp, p.ID), discordgo.SecondaryButton),
	)
	return append([]discordgo.MessageComponent{row(cs...)}, taskLaunchRow(p, o)...)
}

// parseLabelInput splits the modal's labels on spaces and commas, drops a leading @ and lower-cases.
func parseLabelInput(s string) []string {
	var out []string
	for _, f := range strings.FieldsFunc(s, func(r rune) bool { return r == ' ' || r == ',' || r == '\t' || r == '\n' }) {
		if f = strings.ToLower(strings.TrimLeft(f, "@")); f != "" {
			out = append(out, f)
		}
	}
	return out
}

func (b *Bot) openFollowUpModal(i *discordgo.Interaction, proposalID int64) {
	err := b.dc.InteractionRespond(i, &discordgo.InteractionResponse{
		Type: discordgo.InteractionResponseModal,
		Data: &discordgo.InteractionResponseData{
			CustomID: customID(verbFollowUpModal, proposalID),
			Title:    "Next step",
			Components: []discordgo.MessageComponent{
				row(discordgo.TextInput{
					CustomID: followUpStepField, Label: "Next step (new task in the same project)",
					Style: discordgo.TextInputParagraph, Required: true, MaxLength: maxFollowUpStep,
				}),
				row(discordgo.TextInput{
					CustomID: followUpLabelsField, Label: "Labels (optional, e.g. calls next)",
					Style: discordgo.TextInputShort, Required: false, MaxLength: maxFollowUpLabels,
				}),
			},
		},
	})
	if err != nil {
		b.log.Error("bot: open follow-up modal", "err", err)
	}
}

// onFollowUpSubmit checks the step before it acknowledges; an empty step gets an ephemeral error and changes nothing.
func (b *Bot) onFollowUpSubmit(i *discordgo.Interaction, id int64, data discordgo.ModalSubmitInteractionData) {
	text := strings.TrimSpace(modalValue(data, followUpStepField))
	if text == "" {
		err := b.dc.InteractionRespond(i, &discordgo.InteractionResponse{
			Type: discordgo.InteractionResponseChannelMessageWithSource,
			Data: &discordgo.InteractionResponseData{Flags: discordgo.MessageFlagsEphemeral, Content: "The next step is empty."},
		})
		if err != nil {
			b.log.Error("bot: answer empty next step", "err", err)
		}
		return
	}
	fu := followUp{Text: text, Labels: parseLabelInput(modalValue(data, followUpLabelsField))}
	if !b.ack(i, discordgo.InteractionResponseDeferredMessageUpdate, 0) {
		return
	}
	b.spawn(func(ctx context.Context) {
		if !b.storeFollowUp(ctx, i, id, fu) {
			return
		}
		b.onApplyReq(ctx, i, apply.Request{ProposalID: id, Kind: apply.KindFollowUp, Text: fu.Text, Labels: fu.Labels})
	})
}

// storeFollowUp keeps the typed step in the row so Retry can repeat it. It reports whether the apply may go on.
func (b *Bot) storeFollowUp(ctx context.Context, i *discordgo.Interaction, id int64, fu followUp) bool {
	p, err := b.st.GetProposal(ctx, id)
	if err != nil {
		b.lookupFailed(i, "item", err)
		return false
	}
	defer b.lockReview(p.ReviewID)()
	p, err = b.st.GetProposal(ctx, id)
	if err != nil {
		b.lookupFailed(i, "item", err)
		return false
	}
	if !open(p.Status) {
		return false // a duplicate tap
	}
	w, _ := parseWaiting(p)
	w.FollowUp = &fu
	raw, err := json.Marshal(w)
	if err != nil {
		b.followup(i, "Internal error: "+err.Error())
		return false
	}
	if err := b.st.UpdateProposal(ctx, id, raw, p.Problem); err != nil {
		b.log.Error("bot: store follow-up", "proposal_id", id, "err", err)
		b.followup(i, "Internal error: "+err.Error())
		return false
	}
	return true
}

// waitingTasks are the open tasks that wait for someone and are not in a Someday/Maybe project (phase 4 posts them).
func waitingTasks(tasks []todoist.Task, projects []todoist.Project) []todoist.Task {
	someday := somedayIDs(projects)
	var out []todoist.Task
	for _, t := range tasks {
		if isOpenTask(t) && !someday[t.ProjectID] && slices.Contains(t.Labels, proposer.LabelWaitingFor) {
			out = append(out, t)
		}
	}
	return out
}

// waitingPrepare reads the waiting tasks; its post function posts the heading and one row per task.
func waitingPrepare(b *Bot, ctx context.Context, rev store.Review) (func(ctx context.Context) error, error) {
	projects, tasks, err := b.readProjectsAndTasks(ctx)
	if err != nil {
		return nil, err
	}
	waiting := waitingTasks(tasks, projects)
	slices.SortStableFunc(waiting, todoist.ByAddedThenID)
	return func(ctx context.Context) error {
		head := "**Phase 4 · Waiting-for** — nothing is waiting."
		if len(waiting) > 0 {
			head = fmt.Sprintf("**Phase 4 · Waiting-for** — %s.", plural(len(waiting), "task"))
		}
		if !b.sayIfOpen(ctx, rev.ID, rev.DiscordThreadID, head) {
			return nil
		}
		names := projectNames(projects)
		forest := todoist.NewForest(tasks)
		for _, t := range waiting {
			if closed, err := b.postTaskRow(ctx, rev, store.ProposalWaitingFor, t, forest.Lineage(t), waitingInfoFor(t, names)); err != nil || closed {
				return err
			}
		}
		return nil
	}, nil
}

func init() {
	registerPhase(store.KindWeekly, 4, phase{name: "Waiting-for", prepare: waitingPrepare})
	registerKind(store.ProposalWaitingFor, kindView{
		text:    waitingText,
		buttons: waitingButtons,
		restale: func(b *Bot, ctx context.Context, rev store.Review, old store.Proposal, res apply.Result) error {
			return b.restaleInfo(ctx, rev, old, res, func(t todoist.Task, n map[string]string) any { return waitingInfoFor(t, n) })
		},
		left:       leftAsItIs,
		taskLaunch: true,
		chat:       ownTaskChat("A waiting-for task. Alex says the thing came (complete it) or adds a follow-up."),
		retryRequest: func(p store.Proposal, req *apply.Request) {
			if w, ok := parseWaiting(p); ok && w.FollowUp != nil && req.Kind == apply.KindFollowUp {
				req.Text, req.Labels = w.FollowUp.Text, w.FollowUp.Labels
			}
		},
	})
	registerComponent(verbResolve, componentHandler{run: func(b *Bot, ctx context.Context, i *discordgo.Interaction, id int64, _ string) {
		b.onApply(ctx, i, id, apply.KindResolve)
	}})
	registerComponent(verbFollowUp, componentHandler{modal: func(b *Bot, i *discordgo.Interaction, id int64) {
		b.openFollowUpModal(i, id)
	}})
	registerModal(verbFollowUpModal, func(b *Bot, i *discordgo.Interaction, id int64, data discordgo.ModalSubmitInteractionData) {
		b.onFollowUpSubmit(i, id, data)
	})
}
