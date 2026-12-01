package bot

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"sort"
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

// followUp is the next step Alex typed in the modal. It is stored in the row so a Retry repeats it.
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
	var w waitingInfo
	if p.Kind != store.ProposalWaitingFor || len(p.Proposal) == 0 || json.Unmarshal(p.Proposal, &w) != nil {
		return waitingInfo{}, false
	}
	return w, true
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
	return []discordgo.MessageComponent{row(cs...)}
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

// isWaitingFor reports a waiting_for label, with or without the @ some tasks still carry.
func isWaitingFor(t todoist.Task) bool {
	labels := todoist.NormalizeLabels(t.Labels)
	return slices.Contains(labels, proposer.LabelWaitingFor) || slices.Contains(labels, "@"+proposer.LabelWaitingFor)
}

// waitingPrepare reads the waiting tasks; its post function posts the heading and one row per task.
func waitingPrepare(b *Bot, ctx context.Context, rev store.Review) (func(ctx context.Context) error, error) {
	projects, err := b.todo.ListProjects(ctx)
	if err != nil {
		return nil, fmt.Errorf("read projects: %w", err)
	}
	tasks, err := b.todo.ListTasks(ctx, todoist.TaskQuery{})
	if err != nil {
		return nil, fmt.Errorf("read tasks: %w", err)
	}
	someday := map[string]bool{}
	for _, p := range projects {
		if strings.EqualFold(p.Name, proposer.SomedayProject) {
			someday[p.ID] = true
		}
	}
	var waiting []todoist.Task
	for _, t := range tasks {
		if isOpenTask(t) && !someday[t.ProjectID] && isWaitingFor(t) {
			waiting = append(waiting, t)
		}
	}
	sort.SliceStable(waiting, func(i, j int) bool {
		if !waiting[i].AddedAt.Equal(waiting[j].AddedAt) {
			return waiting[i].AddedAt.Before(waiting[j].AddedAt)
		}
		return waiting[i].ID < waiting[j].ID
	})
	return func(ctx context.Context) error {
		head := "**Phase 4 · Waiting-for** — nothing is waiting."
		if len(waiting) > 0 {
			head = fmt.Sprintf("**Phase 4 · Waiting-for** — %s.", plural(len(waiting), "task"))
		}
		if !b.sayIfOpen(ctx, rev.ID, rev.DiscordThreadID, head) {
			return nil
		}
		names := projectNames(projects)
		for _, t := range waiting {
			raw, merr := json.Marshal(waitingInfoFor(t, names))
			if merr != nil {
				return merr
			}
			added := t.AddedAt
			row := store.Proposal{
				ReviewID: rev.ID, Kind: store.ProposalWaitingFor, TodoistTaskID: t.ID, TodoistProjectID: t.ProjectID,
				RawContent: t.Content, TaskContent: t.Content, Fingerprint: todoist.Fingerprint(t), Proposal: raw,
			}
			if !added.IsZero() {
				row.TaskAddedAt = &added
			}
			closed, perr := b.insertAndPost(ctx, rev.DiscordThreadID, row)
			if perr != nil || closed {
				return perr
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
		left: leftAsItIs,
		retryRequest: func(p store.Proposal, req *apply.Request) {
			if w, ok := parseWaiting(p); ok && w.FollowUp != nil && req.Kind == apply.KindFollowUp {
				req.Text, req.Labels = w.FollowUp.Text, w.FollowUp.Labels
			}
		},
	})
	registerComponent(verbResolve, componentHandler{run: func(b *Bot, ctx context.Context, i *discordgo.Interaction, id int64, _ string) {
		b.onApply(ctx, i, id, apply.KindResolve, false)
	}})
	registerComponent(verbFollowUp, componentHandler{modal: func(b *Bot, i *discordgo.Interaction, id int64) {
		b.openFollowUpModal(i, id)
	}})
	registerModal(verbFollowUpModal, func(b *Bot, i *discordgo.Interaction, id int64, data discordgo.ModalSubmitInteractionData) {
		b.onFollowUpSubmit(i, id, data)
	})
}
