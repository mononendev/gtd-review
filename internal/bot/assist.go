package bot

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/bwmarrin/discordgo"

	"github.com/mononendev/gtd-review/internal/apply"
	"github.com/mononendev/gtd-review/internal/assist"
	"github.com/mononendev/gtd-review/internal/plansession"
	"github.com/mononendev/gtd-review/internal/proposer"
	"github.com/mononendev/gtd-review/internal/store"
	"github.com/mononendev/gtd-review/internal/todoist"
)

const (
	assistRunningText = "An assist session for this task is already running."

	maxAssistTitle    = 200
	maxAssistSummary  = 1200
	maxAssistSubtask  = 80
	maxAssistSubtasks = 600
)

// onAssist handles [🤖 Assist]: it stores and claims an assist launch for the item and launches it at once, showing
// the progress on a message in the review thread. Inbox items launch on their assist offer; taskLaunch items launch
// on their task's title, as /assist does without a request.
func (b *Bot) onAssist(ctx context.Context, i *discordgo.Interaction, proposalID int64) {
	p, err := b.st.GetProposal(ctx, proposalID)
	if err != nil {
		b.lookupFailed(i, "item", err)
		return
	}
	var request string
	prop := parseProposal(p)
	switch {
	case p.Kind == store.ProposalInbox && prop != nil && prop.Assist != nil &&
		(prop.Action == proposer.ActionTask || prop.Action == proposer.ActionProject):
		request = *prop.Assist
	case viewOf(p.Kind).taskLaunch:
		request = p.RawContent
	default:
		b.followup(i, "Assist is for task and project items with an assist suggestion.")
		return
	}
	if !open(p.Status) {
		b.followup(i, "That item is already "+p.Status+".")
		return
	}
	rev, err := b.st.GetReview(ctx, p.ReviewID)
	if err != nil {
		b.lookupFailed(i, "review", err)
		return
	}
	ins, err := b.st.InsertLaunch(ctx, store.Launch{
		Kind: store.LaunchKindAssist, ProposalID: &p.ID, ReviewID: &p.ReviewID, Request: request,
		TodoistTaskID: p.TodoistTaskID, DiscordChannelID: rev.DiscordThreadID,
	})
	if errors.Is(err, store.ErrAssistRunning) {
		b.followup(i, assistRunningText)
		return
	}
	if err != nil {
		b.log.Error("bot: insert assist launch", "proposal_id", p.ID, "err", err)
		b.followup(i, "Could not prepare the launch: "+err.Error())
		return
	}
	l, ok, err := b.st.ClaimLaunch(ctx, ins.ID)
	if errors.Is(err, store.ErrAssistRunning) {
		b.followup(i, assistRunningText)
		return
	}
	if err != nil || !ok {
		b.log.Error("bot: claim assist launch", "launch_id", ins.ID, "ok", ok, "err", err)
		b.followup(i, "Could not claim the launch.")
		return
	}
	var ref *discordgo.MessageReference
	if p.DiscordMessageID != "" {
		ref = &discordgo.MessageReference{MessageID: p.DiscordMessageID, ChannelID: rev.DiscordThreadID}
	}
	msgID, err := b.post(rev.DiscordThreadID, "🤖 Starting assist session: **"+truncate(oneLine(l.Request), maxFieldText)+"**…", nil, ref)
	if err != nil {
		b.log.Error("bot: post assist start", "launch_id", l.ID, "err", err)
		text, _ := b.launchFailed(ctx, l, err)
		b.followup(i, text)
		return
	}
	if err := b.st.SetLaunchMessage(ctx, l.ID, msgID); err != nil {
		b.log.Warn("bot: store launch message", "launch_id", l.ID, "err", err)
	}
	b.runLaunch(ctx, l, nil, func(text string, comps []discordgo.MessageComponent) {
		b.edit(rev.DiscordThreadID, msgID, text, comps)
	})
}

// onAssistCommand handles /assist: it launches at once and shows the result in the channel.
func (b *Bot) onAssistCommand(ctx context.Context, i *discordgo.Interaction) {
	var taskID, request string
	for _, o := range i.ApplicationCommandData().Options {
		switch o.Name {
		case optTask:
			taskID = strings.TrimSpace(o.StringValue())
		case optRequest:
			request = strings.TrimSpace(o.StringValue())
		}
	}
	t, err := b.todo.GetTask(ctx, taskID)
	switch {
	case todoist.IsGone(t, err):
		b.respond(i, "🤖 No open task with that ID: pick one from the list.", nil)
		return
	case err != nil:
		b.log.Error("bot: read task for assist", "task_id", taskID, "err", err)
		b.respond(i, "🤖 launch failed: could not read the task: "+truncate(oneLine(err.Error()), maxFailText), nil)
		return
	}
	if request == "" {
		request = t.Content
	}
	files, err := b.commandFiles(ctx, i)
	if err != nil {
		b.log.Error("bot: upload assist files", "task_id", t.ID, "err", err)
		b.respond(i, "🤖 launch failed: could not send the file: "+truncate(oneLine(err.Error()), maxFailText), nil)
		return
	}
	ins, err := b.st.InsertLaunch(ctx, store.Launch{
		Kind: store.LaunchKindAssist, Request: request, TodoistTaskID: t.ID, DiscordChannelID: i.ChannelID, Files: files,
	})
	if errors.Is(err, store.ErrAssistRunning) {
		b.respond(i, "🤖 "+assistRunningText, nil)
		return
	}
	if err != nil {
		b.log.Error("bot: insert assist launch", "task_id", t.ID, "err", err)
		b.respond(i, "🤖 launch failed: "+err.Error(), nil)
		return
	}
	l, ok, err := b.st.ClaimLaunch(ctx, ins.ID)
	if errors.Is(err, store.ErrAssistRunning) {
		b.respond(i, "🤖 "+assistRunningText, nil)
		return
	}
	if err != nil || !ok {
		b.log.Error("bot: claim assist launch", "launch_id", ins.ID, "ok", ok, "err", err)
		b.respond(i, "🤖 launch failed: could not claim the launch", nil)
		return
	}
	b.runLaunch(ctx, l, nil, func(text string, comps []discordgo.MessageComponent) {
		if msg := b.respond(i, text, comps); msg != nil {
			if err := b.st.SetLaunchMessage(ctx, l.ID, msg.ID); err != nil {
				b.log.Warn("bot: store launch message", "launch_id", l.ID, "err", err)
			}
		}
	})
}

// assistSearchReplacer blanks the characters that are operators in a Todoist filter.
var assistSearchReplacer = strings.NewReplacer("&", " ", "|", " ", "!", " ", "(", " ", ")", " ", ",", " ")

// onAssistAutocomplete answers the task option of /assist: open tasks whose text contains what was typed.
func (b *Bot) onAssistAutocomplete(i *discordgo.Interaction) {
	var typed string
	for _, o := range i.ApplicationCommandData().Options {
		if o.Focused && o.Name == optTask {
			typed = strings.TrimSpace(assistSearchReplacer.Replace(o.StringValue()))
		}
	}
	choices := []*discordgo.ApplicationCommandOptionChoice{}
	if len([]rune(typed)) >= 3 {
		ctx, cancel := context.WithTimeout(b.ctx, autocompleteBudget)
		defer cancel()
		type allTasks struct {
			tasks []todoist.Task
			err   error
		}
		allCh := make(chan allTasks, 1)
		go func() {
			tasks, err := b.todo.ListTasks(ctx, todoist.TaskQuery{})
			allCh <- allTasks{tasks, err}
		}()
		tasks, err := b.todo.ListTasksByFilter(ctx, "search: "+typed)
		if err != nil {
			b.log.Warn("bot: assist autocomplete", "err", err)
		}
		all := <-allCh
		if all.err != nil {
			b.log.Warn("bot: assist autocomplete tree", "err", all.err)
		}
		forest := todoist.NewForest(all.tasks) // empty on error: the choices show bare titles
		for _, t := range tasks {
			if len(choices) == maxSelectOptions {
				break
			}
			choices = append(choices, &discordgo.ApplicationCommandOptionChoice{
				Name: pathChoiceName(forest.Ancestors(t), t.Content), Value: t.ID,
			})
		}
	}
	err := b.dc.InteractionRespond(i, &discordgo.InteractionResponse{
		Type: discordgo.InteractionApplicationCommandAutocompleteResult,
		Data: &discordgo.InteractionResponseData{Choices: choices},
	})
	if err != nil {
		b.log.Warn("bot: autocomplete", "err", err)
	}
}

// deliverResult posts the result of an assist session as an assist_result item with ✅ Apply / 🗑 Discard and returns
// the Discord message ID. It is idempotent per relay row: a row that has its proposal posts that proposal again. A
// task that is gone gets a plain message and no item.
func (b *Bot) deliverResult(ctx context.Context, l store.Launch, row store.RelayMessage, m plansession.RelayMessage) (string, error) {
	var p store.Proposal
	if row.ProposalID != nil {
		var err error
		if p, err = b.st.GetProposal(ctx, *row.ProposalID); err != nil {
			return "", err
		}
	} else {
		problem := ""
		res, perr := assist.Parse(m.Result)
		if perr == nil {
			perr = res.Validate()
		}
		if perr != nil {
			problem = perr.Error()
		}
		t, err := b.todo.GetTask(ctx, l.TodoistTaskID)
		switch {
		case todoist.IsGone(t, err):
			text := fmt.Sprintf("🤖 **%s** result arrived, but the task is gone.\n%s",
				truncate(oneLine(l.Request), 60), truncate(oneLine(res.Summary), assist.MaxSummary))
			return b.post(l.DiscordChannelID, text, nil, launchRef(l))
		case err != nil:
			return "", err
		}
		lineage, err := b.readLineage(ctx, t)
		if err != nil {
			return "", err
		}
		p, err = b.st.InsertProposal(ctx, store.Proposal{
			Kind: store.ProposalAssistResult, TodoistTaskID: t.ID, TodoistProjectID: t.ProjectID,
			RawContent: t.Content, TaskContent: t.Content, TaskTree: treeJSON(lineage), Fingerprint: todoist.Fingerprint(t),
			Proposal: m.Result, Problem: problem,
		})
		if err != nil {
			return "", err
		}
		if err := b.st.SetRelayMessageProposal(ctx, row.ID, p.ID); err != nil {
			return "", err
		}
	}
	msgID, err := b.post(l.DiscordChannelID, b.itemText(p), b.itemButtons(p, buttonOpts{}), launchRef(l))
	if err != nil {
		return "", err
	}
	if err := b.st.SetProposalMessage(ctx, p.ID, msgID); err != nil {
		b.log.Warn("bot: store assist result message", "proposal_id", p.ID, "err", err)
	}
	return msgID, nil
}

// launchRef makes a message reply to the launch message, when it has one.
func launchRef(l store.Launch) *discordgo.MessageReference {
	if l.DiscordMessageID == "" {
		return nil
	}
	// The user may delete the launch message; the relay message then posts without the reply instead of failing.
	failIfNotExists := false
	return &discordgo.MessageReference{MessageID: l.DiscordMessageID, ChannelID: l.DiscordChannelID, FailIfNotExists: &failIfNotExists}
}

// assistText renders an assist result: the task, the summary and one line per write ✅ Apply makes.
func assistText(_ *Bot, p store.Proposal) string {
	var sb strings.Builder
	sb.WriteString("🤖 " + treeAround(lineageOf(p), fmt.Sprintf("**%s**", truncate(oneLine(p.TaskContent), maxAssistTitle))))
	if r, err := assist.Parse(p.Proposal); err == nil {
		fmt.Fprintf(&sb, "\n%s", truncate(strings.TrimSpace(r.Summary), maxAssistSummary))
		if r.Note != nil {
			fmt.Fprintf(&sb, "\n→ note: %s %s", r.Note.Mode, truncate(oneLine(r.Note.Path), maxFieldText))
		}
		if r.Comment != nil {
			sb.WriteString("\n→ Todoist comment")
		}
		if len(r.Subtasks) > 0 {
			subs := make([]string, len(r.Subtasks))
			for i, s := range r.Subtasks {
				subs[i] = truncate(oneLine(s), maxAssistSubtask)
			}
			fmt.Fprintf(&sb, "\n→ subtasks: %s", truncate(strings.Join(subs, " · "), maxAssistSubtasks))
		}
		if n := len(r.ProfileFacts); n > 0 {
			fmt.Fprintf(&sb, "\n→ profile: %d facts → %s", n, assist.ProfileNotePath)
		}
	}
	if p.Problem != "" {
		fmt.Fprintf(&sb, "\n❓ %s", truncate(p.Problem, maxReason))
	}
	return truncate(sb.String(), maxMessage)
}

// assistButtons returns the buttons of an assist result: ✅ Apply only for a result without a problem.
func assistButtons(_ *Bot, p store.Proposal, o buttonOpts) []discordgo.MessageComponent {
	var cs []discordgo.MessageComponent
	switch {
	case o.Retry:
		cs = append(cs, retryBtn(p, o))
	case !o.NoApply && p.Problem == "":
		cs = append(cs, btn("✅ Apply", customID(verbApply, p.ID), discordgo.SuccessButton))
	}
	cs = append(cs, deleteBtn(p.ID, "🗑 Discard"))
	return []discordgo.MessageComponent{row(cs...)}
}

// applyAssist runs ✅ Apply, 🗑 Discard and Retry on an assist result and shows the result on its message. It takes
// the row's lock, never a review's, and touches no review header.
func (b *Bot) applyAssist(ctx context.Context, i *discordgo.Interaction, req apply.Request) {
	defer b.lockProposal(req.ProposalID)()
	res, err := b.ap.Apply(ctx, req)
	if err != nil {
		b.log.Error("bot: apply assist result", "proposal_id", req.ProposalID, "kind", req.Kind, "err", err)
		b.followup(i, "Internal error while applying: "+err.Error())
		return
	}
	if res.Status == apply.StatusDuplicate {
		return
	}
	p, err := b.st.GetProposal(ctx, req.ProposalID)
	if err != nil {
		b.lookupFailed(i, "assist result", err)
		return
	}
	ch := i.ChannelID
	if ch == "" && i.Message != nil {
		ch = i.Message.ChannelID
	}
	switch res.Status {
	case apply.StatusApplied, apply.StatusFailed, apply.StatusRefused:
		b.showResult(ch, p, req, res, assistResultLines(res, req.Kind))
	case apply.StatusStale:
		if res.Task == nil {
			b.log.Error("bot: stale assist result without the fresh task", "proposal_id", p.ID)
			b.followup(i, "Internal error: apply reported a stale result without the fresh task")
			return
		}
		lineage, err := b.readLineage(ctx, *res.Task)
		if err != nil {
			b.log.Error("bot: read task tree", "proposal_id", p.ID, "err", err)
			b.followup(i, "Internal error: "+err.Error())
			return
		}
		np, err := b.st.MarkStale(ctx, p.ID, todoist.Fingerprint(*res.Task), res.Task.Content, treeJSON(lineage), p.Proposal, p.Problem)
		if err != nil {
			b.log.Error("bot: mark assist result stale", "proposal_id", p.ID, "err", err)
			b.followup(i, "Internal error: "+err.Error())
			return
		}
		b.edit(ch, np.DiscordMessageID,
			compose(assistText(b, np), "↻ The task changed in Todoist since the result. Tap Apply again."),
			assistButtons(b, np, buttonOpts{}))
	case apply.StatusGone:
		b.edit(ch, p.DiscordMessageID, compose(assistText(b, p), "🗑 task is gone"), nil)
	default:
		b.log.Error("bot: apply assist result returned an unexpected status", "proposal_id", p.ID, "status", res.Status)
		b.followup(i, fmt.Sprintf("Internal error: apply returned %q for an assist result", res.Status))
	}
}

// assistResultLines renders what an apply did to an assist result, below its text.
func assistResultLines(res apply.Result, kind apply.Kind) string {
	var lines []string
	if len(res.Steps) > 0 && res.Status != apply.StatusApplied {
		lines = append(lines, stepsLine(res.Steps))
	}
	switch res.Status {
	case apply.StatusApplied:
		switch {
		case kind == apply.KindTrash:
			lines = append(lines, "🗑 discarded")
		case res.DryRun:
			lines = append(lines, "🧪 dry-run: would apply", stepsLine(res.Steps))
		default:
			lines = append(lines, "✅ applied")
		}
	case apply.StatusFailed:
		lines = append(lines, failedLine(kind))
	case apply.StatusRefused:
		lines = append(lines, "❓ "+truncate(res.Problem, maxReason))
	}
	return strings.Join(lines, "\n")
}

func init() {
	registerComponent(verbAssist, componentHandler{run: func(b *Bot, ctx context.Context, i *discordgo.Interaction, id int64, _ string) {
		b.onAssist(ctx, i, id)
	}})
	registerKind(store.ProposalAssistResult, kindView{
		text: assistText, buttons: assistButtons, left: leftAsItIs,
		// The row has no review, so close_item makes no sense.
		chat: func(_ *Bot, p store.Proposal) (chatScope, error) {
			return chatScope{
				about:   "The result of an assist session for a task. Alex applies or discards it.",
				taskIDs: []string{p.TodoistTaskID}, ops: slices.Clone(proposer.ChatTaskOps),
			}, nil
		},
	})
}
