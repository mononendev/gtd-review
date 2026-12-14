package bot

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/bwmarrin/discordgo"

	"github.com/mononendev/gtd-review/internal/apply"
	"github.com/mononendev/gtd-review/internal/proposer"
	"github.com/mononendev/gtd-review/internal/store"
	"github.com/mononendev/gtd-review/internal/todoist"
)

const (
	verbChatRun    = "chatrun"
	verbChatCancel = "chatcancel"

	// maxChatHistory is how many of an item's latest plans go to the model as earlier exchanges.
	maxChatHistory = 10
	// maxChatBody leaves room under Discord's limit for the status line that compose appends to a plan message.
	maxChatBody = maxMessage - 200
	// maxChatTitle and maxChatLine cap a task title and one action line of a plan message.
	maxChatTitle = 80
	maxChatLine  = 200
	// minChatReply is the room for the reply that the action lines of a full plan leave.
	minChatReply = 200
)

// chatTaskOps are the ops of a kind that works on Todoist tasks: every task op, or closing the item as it is.
var chatTaskOps = append(slices.Clone(proposer.ChatTaskOps), proposer.ChatOpCloseItem)

// ownTaskChat is the chat of a kind whose row is about one task.
func ownTaskChat(about string) func(*Bot, store.Proposal) (chatScope, error) {
	return func(_ *Bot, p store.Proposal) (chatScope, error) {
		return chatScope{about: about, taskIDs: []string{p.TodoistTaskID}, ops: chatTaskOps}, nil
	}
}

// noTaskScope is the scope of a row that has no Todoist task.
func noTaskScope(about string, ops []string) chatScope { return chatScope{about: about, ops: ops} }

// noTaskChat is the chat of a kind whose row has no Todoist task and no note options.
func noTaskChat(about string, ops []string) func(*Bot, store.Proposal) (chatScope, error) {
	return func(*Bot, store.Proposal) (chatScope, error) { return noTaskScope(about, ops), nil }
}

// optionIDs are the task IDs a select menu offers.
func optionIDs(opts []pickOption) []string {
	ids := make([]string, 0, len(opts))
	for _, o := range opts {
		ids = append(ids, o.ID)
	}
	return ids
}

// chat answers a reply on an item that takes no revision: it asks the proposer for an answer and shows it with the
// actions it proposes. Nothing is written to Todoist until the user taps ✅ Do it.
func (b *Bot) chat(ctx context.Context, m *discordgo.Message, p store.Proposal, viaDiscuss bool) {
	defer b.lockProposal(p.ID)()
	done := b.working(m)
	ok := false
	defer func() { done(ok) }() // a panic still ends with ❌
	fail := func(err error) {
		b.log.Error("bot: chat", "proposal_id", p.ID, "err", err)
		b.reply(m, "Could not answer: "+truncate(oneLine(err.Error()), maxErrReply))
		if viaDiscuss { // keep Discuss armed so the next message is not lost, unless the item is no longer open
			b.rearmDiscuss(ctx, p)
		}
	}

	p, err := b.st.GetProposal(ctx, p.ID)
	if err != nil {
		fail(err)
		return
	}
	if !open(p.Status) {
		b.reply(m, "That item is already "+p.Status+".")
		return
	}
	sc, err := viewOf(p.Kind).chat(b, p)
	if err != nil {
		fail(err)
		return
	}
	in, fps, err := b.chatInput(ctx, p, sc)
	if err != nil {
		fail(err)
		return
	}
	rc, err := b.loadPrompt(ctx, false)
	if err != nil {
		fail(err)
		return
	}
	history, err := b.chatHistory(ctx, p.ID)
	if err != nil {
		fail(err)
		return
	}
	ans, err := b.rv.ChatItem(ctx, rc, in, history, m.Content)
	if err != nil {
		fail(err)
		return
	}
	tasks := make(map[string]proposer.ChatTask, len(in.Tasks))
	for _, t := range in.Tasks {
		tasks[t.ID] = t
	}
	if err := b.commitChat(ctx, m, p, ans, m.Content, fps, tasks); err != nil {
		if errors.Is(err, errChatItemClosed) {
			b.reply(m, "The item closed while I was answering; nothing to do.")
			return
		}
		fail(err)
		return
	}
	ok = true
}

var errChatItemClosed = errors.New("the item closed")

// commitChat stores the answer as a plan and posts it. It runs under the review's lock: the item must still be open,
// and the plans it replaces lose their buttons.
func (b *Bot) commitChat(ctx context.Context, m *discordgo.Message, p store.Proposal, ans proposer.ChatAnswer, userMessage string, fps map[string]string, tasks map[string]proposer.ChatTask) error {
	if p.ReviewID != 0 {
		defer b.lockReview(p.ReviewID)()
	}
	cur, err := b.st.GetProposal(ctx, p.ID)
	if err != nil {
		return err
	}
	if !open(cur.Status) {
		return errChatItemClosed
	}
	old, err := b.st.SupersedeChatPlans(ctx, p.ID)
	if err != nil {
		return err
	}
	for _, o := range old {
		b.edit(m.ChannelID, o.DiscordMessageID, compose(o.Body, "_superseded by a newer reply_"), nil)
	}
	actions := ans.Actions
	if actions == nil {
		actions = []proposer.ChatAction{}
	}
	raw, err := json.Marshal(actions)
	if err != nil {
		return err
	}
	body := chatBody(ans, tasks)
	status := store.ChatPlanAnswered
	if len(actions) > 0 {
		status = store.ChatPlanPending
	}
	plan, err := b.st.InsertChatPlan(ctx, store.ChatPlan{
		ProposalID: p.ID, UserMessage: userMessage, Reply: ans.Reply, Body: body, Actions: raw,
		TaskFingerprints: fps, Status: status,
	})
	if err != nil {
		return err
	}
	var comps []discordgo.MessageComponent
	if status == store.ChatPlanPending {
		comps = chatButtons(plan.ID, false)
	}
	msgID, err := b.post(m.ChannelID, body, comps, &discordgo.MessageReference{MessageID: m.ID, ChannelID: m.ChannelID})
	if err != nil {
		return fmt.Errorf("post the answer: %w", err)
	}
	if err := b.st.SetChatPlanMessage(ctx, plan.ID, msgID); err != nil {
		b.log.Warn("bot: set chat plan message", "plan_id", plan.ID, "err", err)
	}
	return nil
}

// chatButtons is the button row of a plan message: ✅ Do it (🔁 Retry after a failure) and ❌ Cancel.
func chatButtons(planID int64, retry bool) []discordgo.MessageComponent {
	label := "✅ Do it"
	if retry {
		label = "🔁 Retry"
	}
	return []discordgo.MessageComponent{row(
		btn(label, customID(verbChatRun, planID), discordgo.SuccessButton),
		btn("❌ Cancel", customID(verbChatCancel, planID), discordgo.SecondaryButton),
	)}
}

// chatHistory is the item's latest plans as earlier exchanges for the model.
func (b *Bot) chatHistory(ctx context.Context, proposalID int64) ([]proposer.ChatTurn, error) {
	plans, err := b.st.ChatPlans(ctx, proposalID)
	if err != nil {
		return nil, err
	}
	if len(plans) > maxChatHistory {
		plans = plans[len(plans)-maxChatHistory:]
	}
	turns := make([]proposer.ChatTurn, 0, len(plans))
	for _, pl := range plans {
		var actions []proposer.ChatAction
		if err := json.Unmarshal(pl.Actions, &actions); err != nil {
			return nil, fmt.Errorf("decode the actions of chat plan %d: %w", pl.ID, err)
		}
		turns = append(turns, proposer.ChatTurn{
			Message: pl.UserMessage, Answer: proposer.ChatAnswer{Reply: pl.Reply, Actions: actions}, Status: pl.Status,
		})
	}
	return turns, nil
}

// chatInput reads the tasks of the scope from Todoist and builds the proposer input. fps maps each task read to its
// fingerprint, for the guard in apply.
func (b *Bot) chatInput(ctx context.Context, p store.Proposal, sc chatScope) (proposer.ChatInput, map[string]string, error) {
	var tasks []todoist.Task
	for _, id := range sc.taskIDs {
		t, err := b.todo.GetTask(ctx, id)
		if todoist.IsGone(t, err) {
			if id == p.TodoistTaskID {
				return proposer.ChatInput{}, nil, errors.New("the task is gone in Todoist")
			}
			continue
		}
		if err != nil {
			return proposer.ChatInput{}, nil, fmt.Errorf("fetch task %s: %w", id, err)
		}
		tasks = append(tasks, t)
	}
	projects, err := b.todo.ListProjects(ctx)
	if err != nil {
		return proposer.ChatInput{}, nil, fmt.Errorf("list projects: %w", err)
	}
	names := projectNames(projects)
	sections := map[string]map[string]string{} // project ID → section ID → name
	sectionName := func(projectID, sectionID string) (string, error) {
		if sectionID == "" {
			return "", nil
		}
		byID, ok := sections[projectID]
		if !ok {
			secs, err := b.todo.ListSections(ctx, projectID)
			if err != nil {
				return "", fmt.Errorf("list sections: %w", err)
			}
			byID = make(map[string]string, len(secs))
			for _, s := range secs {
				byID[s.ID] = s.Name
			}
			sections[projectID] = byID
		}
		return byID[sectionID], nil
	}

	in := proposer.ChatInput{
		Kind: p.Kind, LogID: fmt.Sprintf("proposal %d", p.ID), About: sc.about, Item: b.itemText(p),
		Ops: sc.ops, NoteOptions: sc.noteOptions,
	}
	fps := make(map[string]string, len(tasks))
	for _, t := range tasks {
		sec, err := sectionName(t.ProjectID, t.SectionID)
		if err != nil {
			return proposer.ChatInput{}, nil, err
		}
		ct := proposer.ChatTask{
			ID: t.ID, Content: t.Content, Description: t.Description, Project: names[t.ProjectID], Section: sec,
			Labels: t.Labels, Priority: todoist.PriorityFromAPI(t.Priority), AddedAt: t.AddedAt,
		}
		if t.Due != nil {
			ct.Due, ct.DueString, ct.Recurring = truncate(t.Due.Date, 10), t.Due.String, t.Due.IsRecurring
		}
		if len(tasks) == 1 {
			comments, err := b.todo.ListComments(ctx, t.ID)
			if err != nil {
				return proposer.ChatInput{}, nil, fmt.Errorf("list comments: %w", err)
			}
			for _, c := range comments {
				if !c.IsDeleted {
					ct.Comments = append(ct.Comments, c.Content)
				}
			}
			subs, err := b.todo.ListTasks(ctx, todoist.TaskQuery{ParentID: t.ID})
			if err != nil {
				return proposer.ChatInput{}, nil, fmt.Errorf("list subtasks: %w", err)
			}
			for _, s := range subs {
				if isOpenTask(s) {
					ct.Subtasks = append(ct.Subtasks, s.Content)
				}
			}
		}
		in.Tasks = append(in.Tasks, ct)
		fps[t.ID] = todoist.Fingerprint(t)
	}
	return in, fps, nil
}

// chatBody renders an answer as the text of a plan message: the reply, then the numbered actions. Every action line
// shows: ✅ runs all of them, so the lines share the body first and the reply takes what is left.
func chatBody(ans proposer.ChatAnswer, tasks map[string]proposer.ChatTask) string {
	var list strings.Builder
	if len(ans.Actions) > 0 {
		lineCap := min(maxChatLine, (maxChatBody-minChatReply)/len(ans.Actions)-len("\n10. "))
		list.WriteString("\n\n**If you approve:**")
		for n, a := range ans.Actions {
			fmt.Fprintf(&list, "\n%d. %s", n+1, truncate(describeChatAction(a, tasks), lineCap))
		}
	}
	note := ""
	if ans.AnsweredBy == proposer.AnsweredByClaude {
		note = "\n_answered by Claude: the local model was unavailable_"
	}
	budget := maxChatBody - utf8.RuneCountInString(list.String()) - utf8.RuneCountInString(note)
	return compose(truncate(ans.Reply, budget) + note + list.String())
}

// describeChatAction is the one-line preview of an action.
func describeChatAction(a proposer.ChatAction, tasks map[string]proposer.ChatTask) string {
	title := func() string {
		id := str(a.TaskID)
		if t, ok := tasks[id]; ok {
			return "“" + truncate(oneLine(t.Content), maxChatTitle) + "”"
		}
		return "“" + id + "”"
	}
	text := func() string { return truncate(oneLine(str(a.Text)), maxChatTitle) }
	switch a.Type {
	case proposer.ChatOpSetDue:
		old := "none"
		if t, ok := tasks[str(a.TaskID)]; ok && t.Due != "" {
			old = t.Due
		}
		date := str(a.Date)
		if d, err := time.Parse("2006-01-02", date); err == nil {
			date = d.Format("Mon 2006-01-02")
		}
		return fmt.Sprintf("📅 Due of %s: %s → %s", title(), old, date)
	case proposer.ChatOpClearDue:
		return "📅 Remove the due date of " + title()
	case proposer.ChatOpComplete:
		return "✔ Complete " + title()
	case proposer.ChatOpDelete:
		return "🗑 Delete " + title()
	case proposer.ChatOpSetPriority:
		return fmt.Sprintf("⚑ Priority of %s → %s", title(), str(a.Priority))
	case proposer.ChatOpAddLabels:
		return fmt.Sprintf("🏷 Add %s to %s", strings.Join(a.Labels, ", "), title())
	case proposer.ChatOpRemoveLabels:
		return fmt.Sprintf("🏷 Remove %s from %s", strings.Join(a.Labels, ", "), title())
	case proposer.ChatOpMove:
		return fmt.Sprintf("📁 Move %s to %s", title(), place(a, ""))
	case proposer.ChatOpRename:
		return fmt.Sprintf("✏ Rename %s to “%s”", title(), text())
	case proposer.ChatOpSetDescription:
		return fmt.Sprintf("📝 Description of %s: %s", title(), text())
	case proposer.ChatOpComment:
		return fmt.Sprintf("💬 Comment on %s: %s", title(), text())
	case proposer.ChatOpCreateSubtask:
		return fmt.Sprintf("➕ Subtask of %s: %s", title(), text())
	case proposer.ChatOpCreateTask:
		line := fmt.Sprintf("➕ New task in %s: %s", place(a, proposer.InboxProject), text())
		if len(a.Labels) > 0 {
			line += " · " + strings.Join(a.Labels, ", ")
		}
		return line
	case proposer.ChatOpRelink:
		return "🔗 Point the link at " + str(a.NotePath)
	case proposer.ChatOpUnlink:
		return "🔗 Unlink (keep the text)"
	case proposer.ChatOpLinkFrom:
		return "🔗 Link from " + str(a.NotePath)
	case proposer.ChatOpApplyLinkEdit:
		return "🔗 Apply the link fixes"
	case proposer.ChatOpCloseItem:
		return "✔ Leave it as it is and close this item"
	}
	return a.Type
}

// place is "Project[ / Section]" of an action; def stands for a missing project.
func place(a proposer.ChatAction, def string) string {
	s := def
	if a.Project != nil {
		s = *a.Project
	}
	if a.Section != nil {
		s += " / " + *a.Section
	}
	return s
}

func str(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// chatChannel is the channel an interaction came from.
func chatChannel(i *discordgo.Interaction) string {
	if i.ChannelID == "" && i.Message != nil {
		return i.Message.ChannelID
	}
	return i.ChannelID
}

// onChatRun runs an approved plan: ✅ Do it and 🔁 Retry.
func (b *Bot) onChatRun(ctx context.Context, i *discordgo.Interaction, planID int64) {
	plan, claimed, err := b.st.ClaimChatPlan(ctx, planID)
	if err != nil {
		b.lookupFailed(i, "plan", err)
		return
	}
	if !claimed {
		return // a duplicate tap
	}
	ch := chatChannel(i)
	finish := func(status string, line string, comps []discordgo.MessageComponent) {
		if err := b.st.FinishChatPlan(ctx, plan.ID, status); err != nil {
			b.log.Error("bot: finish chat plan", "plan_id", plan.ID, "err", err)
		}
		b.edit(ch, plan.DiscordMessageID, compose(plan.Body, line), comps)
	}
	// A plan that ran while a newer reply was answered missed that reply's supersede; its Retry must not run it.
	plans, err := b.st.ChatPlans(ctx, plan.ProposalID)
	if err != nil {
		finish(store.ChatPlanFailed, "❌ not done; I could not read the item. Tap 🔁 Retry.", chatButtons(plan.ID, true))
		b.lookupFailed(i, "item", err)
		return
	}
	if plans[len(plans)-1].ID != plan.ID {
		finish(store.ChatPlanSuperseded, "_superseded by a newer reply_", nil)
		return
	}
	p, err := b.st.GetProposal(ctx, plan.ProposalID)
	if err != nil {
		finish(store.ChatPlanFailed, "❌ not done; I could not read the item. Tap 🔁 Retry.", chatButtons(plan.ID, true))
		b.lookupFailed(i, "item", err)
		return
	}
	if !open(p.Status) {
		finish(store.ChatPlanSuperseded, "_the item is closed; nothing done_", nil)
		return
	}
	var actions []proposer.ChatAction
	if err := json.Unmarshal(plan.Actions, &actions); err != nil || len(actions) == 0 {
		finish(store.ChatPlanFailed, "❌ not done; the plan cannot be read.", nil)
		b.log.Error("bot: decode chat plan", "plan_id", plan.ID, "err", err)
		return
	}
	switch a := actions[0]; {
	case len(actions) == 1 && a.Type == proposer.ChatOpCloseItem:
		b.closeItem(ctx, i, p.ID, store.OutcomeKept, closeLines[store.OutcomeKept])
	case len(actions) == 1 && slices.Contains(proposer.ChatVaultOps, a.Type):
		kind := map[string]apply.Kind{
			proposer.ChatOpRelink: apply.KindRelink, proposer.ChatOpUnlink: apply.KindUnlink,
			proposer.ChatOpLinkFrom: apply.KindLinkFrom, proposer.ChatOpApplyLinkEdit: apply.KindLinkEdit,
		}[a.Type]
		b.onApplyReq(ctx, i, apply.Request{ProposalID: p.ID, Kind: kind, NotePath: str(a.NotePath)})
	default:
		req := apply.Request{ProposalID: p.ID, Kind: apply.KindActions, ChatPlanID: plan.ID}
		if p.Kind == store.ProposalAssistResult {
			b.applyAssist(ctx, i, req)
		} else {
			b.onApplyReq(ctx, i, req)
		}
	}

	p, err = b.st.GetProposal(ctx, p.ID)
	if err != nil {
		b.log.Error("bot: get proposal after chat plan", "proposal_id", plan.ProposalID, "err", err)
		finish(store.ChatPlanFailed, "❌ not done; I could not read the item. Tap 🔁 Retry.", chatButtons(plan.ID, true))
		return
	}
	switch p.Status {
	case store.StatusApplied:
		line := "✅ done"
		if b.chatDryRun(ctx, p.ID, plan.ID) {
			line = "🧪 dry-run: nothing was changed"
		}
		finish(store.ChatPlanDone, line, nil)
	case store.StatusFailed:
		finish(store.ChatPlanFailed, "❌ not done; the item above shows why. Tap 🔁 Retry or reply again.", chatButtons(plan.ID, true))
	case store.StatusProposed, store.StatusApplying:
		// Another tap holds the item (apply returned duplicate); it may still fail and reopen it.
		finish(store.ChatPlanFailed, "❌ not done; the item was busy. Tap 🔁 Retry.", chatButtons(plan.ID, true))
	default:
		finish(store.ChatPlanSuperseded, "_the item is closed; nothing more done_", nil)
	}
}

// chatDryRun reports whether a plan's actions were only logged.
func (b *Bot) chatDryRun(ctx context.Context, proposalID, planID int64) bool {
	steps, err := b.st.ApplySteps(ctx, proposalID)
	if err != nil {
		b.log.Warn("bot: read apply steps", "proposal_id", proposalID, "err", err)
		return false
	}
	prefix := fmt.Sprintf("chat %d action ", planID)
	return slices.ContainsFunc(steps, func(s store.ApplyStep) bool {
		return s.Status == store.StepDryRun && strings.HasPrefix(s.Detail, prefix)
	})
}

// onChatCancel drops a plan that has not run.
func (b *Bot) onChatCancel(ctx context.Context, i *discordgo.Interaction, planID int64) {
	plan, claimed, err := b.st.CancelChatPlan(ctx, planID)
	if err != nil {
		b.lookupFailed(i, "plan", err)
		return
	}
	if claimed {
		b.edit(chatChannel(i), plan.DiscordMessageID, compose(plan.Body, "✖ cancelled"), nil)
	}
}

func init() {
	registerComponent(verbChatRun, componentHandler{run: func(b *Bot, ctx context.Context, i *discordgo.Interaction, id int64, _ string) {
		b.onChatRun(ctx, i, id)
	}})
	registerComponent(verbChatCancel, componentHandler{run: func(b *Bot, ctx context.Context, i *discordgo.Interaction, id int64, _ string) {
		b.onChatCancel(ctx, i, id)
	}})
}
