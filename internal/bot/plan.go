package bot

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/bwmarrin/discordgo"

	"github.com/mononendev/gtd-review/internal/apply"
	"github.com/mononendev/gtd-review/internal/assist"
	"github.com/mononendev/gtd-review/internal/plansession"
	"github.com/mononendev/gtd-review/internal/proposer"
	"github.com/mononendev/gtd-review/internal/store"
	"github.com/mononendev/gtd-review/internal/todoist"
)

// Planner is the part of *plansession.Client the bot uses.
type Planner interface {
	ListDirs(ctx context.Context) ([]string, error)
	Launch(ctx context.Context, req plansession.LaunchRequest) (plansession.LaunchResult, error)
	RelayPoll(ctx context.Context, acks []plansession.RelayAck) ([]plansession.RelayMessage, error)
	RelayAnswer(ctx context.Context, req plansession.RelayAnswerRequest) (waiting bool, err error)
	RelayClose(ctx context.Context, launchID int64) error
	PutFile(ctx context.Context, name string, data []byte) (path string, err error)
}

var _ Planner = (*plansession.Client)(nil)

const (
	autocompleteBudget = 2 * time.Second // Discord wants the answer within 3 seconds
	maxOptionText      = 100             // Discord limit for select labels and values, and for autocomplete choices
	maxLaunchTitle     = 80
	// Apply steps the bot records itself, next to the steps of internal/apply.
	stepLaunch  = "launch"
	stepComment = "comment"
)

// refreshPlanDirs asks the agents VM for the allowed directories and caches them. A failure is logged and keeps the
// last good list, so a short outage does not switch the plan buttons off.
func (b *Bot) refreshPlanDirs(ctx context.Context) []string {
	dirs, err := b.cfg.Planner.ListDirs(ctx)
	if err != nil {
		b.log.Error("bot: list plan dirs", "err", err)
		b.mu.Lock()
		defer b.mu.Unlock()
		return b.dirs
	}
	return b.setPlanDirs(dirs)
}

// usableDirs drops the directories a select option or autocomplete choice cannot hold (Discord limits both to 100
// characters), so the proposal's plan_dir and the default of the picker are always options.
func usableDirs(dirs []string) []string {
	return slices.DeleteFunc(slices.Clone(dirs), func(d string) bool { return len(d) > maxOptionText })
}

// setPlanDirs caches the usable directories and returns them.
func (b *Bot) setPlanDirs(dirs []string) []string {
	dirs = usableDirs(dirs)
	b.mu.Lock()
	b.dirs = dirs
	b.mu.Unlock()
	return dirs
}

// planDirs returns the cached directories; when there are none it asks the VM again.
func (b *Bot) planDirs(ctx context.Context) []string {
	b.mu.Lock()
	dirs := b.dirs
	b.mu.Unlock()
	if len(dirs) > 0 {
		return dirs
	}
	return b.refreshPlanDirs(ctx)
}

// planOn reports whether item messages get a Plan button.
func (b *Bot) planOn() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.dirs) > 0
}

// buttons is itemButtons with the Plan button switched on when plan sessions work.
func (b *Bot) buttons(p store.Proposal, o buttonOpts) []discordgo.MessageComponent {
	o.Plan = b.planOn()
	return b.itemButtons(p, o)
}

// taskRows is the button set of a taskLaunch item: its decision buttons, then taskLaunchRow. After a failed apply a
// Retry row leads; it is a row of its own because the decisions can fill Discord's limit of five buttons.
func taskRows(p store.Proposal, o buttonOpts, decisions ...discordgo.MessageComponent) []discordgo.MessageComponent {
	var rows []discordgo.MessageComponent
	if o.Retry {
		rows = append(rows, row(retryBtn(p, o)))
	}
	rows = append(rows, row(decisions...))
	return append(rows, taskLaunchRow(p, o)...)
}

// taskLaunchRow is the extra row of a taskLaunch item: Plan and Assist on its task when plan sessions work, then a
// link to the task in Todoist. The first row of these items can hold five buttons, so these get their own row.
func taskLaunchRow(p store.Proposal, o buttonOpts) []discordgo.MessageComponent {
	var cs []discordgo.MessageComponent
	if o.Plan {
		cs = append(cs,
			btn("🧭 Plan in omp", customID(verbPlan, p.ID), discordgo.SecondaryButton),
			btn("🤖 Assist", customID(verbAssist, p.ID), discordgo.PrimaryButton),
		)
	}
	cs = append(cs, discordgo.Button{Label: "Open in Todoist", Style: discordgo.LinkButton, URL: todoist.TaskURL(p.TodoistTaskID)})
	return []discordgo.MessageComponent{row(cs...)}
}

// planPicker is the follow-up message of a Plan tap: the directory select (the launch's dir first and selected) and
// the Launch button.
func planPicker(l store.Launch, dirs []string) (string, []discordgo.MessageComponent) {
	opts := make([]discordgo.SelectMenuOption, 0, maxSelectOptions)
	add := func(d string) {
		if len(opts) < maxSelectOptions && !slices.ContainsFunc(opts, func(o discordgo.SelectMenuOption) bool { return o.Value == d }) {
			opts = append(opts, discordgo.SelectMenuOption{Label: d, Value: d, Default: d == l.Dir})
		}
	}
	if slices.Contains(dirs, l.Dir) {
		add(l.Dir) // first and selected, even when it is not among the first 25
	}
	for _, d := range dirs {
		add(d)
	}
	if len(opts) == 0 {
		return "🧭 Plan session: **" + truncate(oneLine(l.Request), maxFieldText) + "**\nNo plan directories are available.", nil
	}
	content := "🧭 Plan session: **" + truncate(oneLine(l.Request), maxFieldText) + "**\nPick a directory, then launch."
	return content, []discordgo.MessageComponent{
		row(discordgo.SelectMenu{MenuType: discordgo.StringSelectMenu, CustomID: customID(verbPlanDir, l.ID),
			Placeholder: "Directory", Options: opts}),
		row(btn("🚀 Launch", customID(verbPlanLaunch, l.ID), discordgo.PrimaryButton)),
	}
}

// onPlan handles [🧭 Plan in omp]: it stores a pending launch and posts the directory picker in the review thread.
// Inbox task and project items launch on their proposal; taskLaunch items launch on their task's title.
func (b *Bot) onPlan(ctx context.Context, i *discordgo.Interaction, proposalID int64) {
	p, err := b.st.GetProposal(ctx, proposalID)
	if err != nil {
		b.lookupFailed(i, "item", err)
		return
	}
	prop := parseProposal(p)
	inboxLaunch := p.Kind == store.ProposalInbox && prop != nil &&
		(prop.Action == proposer.ActionTask || prop.Action == proposer.ActionProject)
	if !inboxLaunch && !viewOf(p.Kind).taskLaunch {
		b.followup(i, "Plan sessions are for task and project items.")
		return
	}
	if !open(p.Status) {
		b.followup(i, "That item is already "+p.Status+".")
		return
	}
	dirs := b.planDirs(ctx)
	if len(dirs) == 0 {
		b.followup(i, "No plan directories are available right now.")
		return
	}
	dir := dirs[0]
	request := p.RawContent
	if inboxLaunch {
		if prop.PlanDir != nil && slices.Contains(dirs, *prop.PlanDir) {
			dir = *prop.PlanDir
		}
		if prop.Title != nil && *prop.Title != "" {
			request = *prop.Title
		}
	}
	rev, err := b.st.GetReview(ctx, p.ReviewID)
	if err != nil {
		b.lookupFailed(i, "review", err)
		return
	}
	l, err := b.st.InsertLaunch(ctx, store.Launch{ProposalID: &p.ID, ReviewID: &p.ReviewID, Request: request, Dir: dir,
		TodoistTaskID: p.TodoistTaskID, DiscordChannelID: rev.DiscordThreadID})
	if err != nil {
		b.log.Error("bot: insert launch", "proposal_id", p.ID, "err", err)
		b.followup(i, "Could not prepare the launch: "+err.Error())
		return
	}
	content, comps := planPicker(l, dirs)
	var ref *discordgo.MessageReference
	if p.DiscordMessageID != "" {
		ref = &discordgo.MessageReference{MessageID: p.DiscordMessageID, ChannelID: rev.DiscordThreadID}
	}
	msgID, err := b.post(rev.DiscordThreadID, content, comps, ref)
	if err != nil {
		b.log.Error("bot: post plan picker", "launch_id", l.ID, "err", err)
		b.followup(i, "Could not post the launch picker: "+err.Error())
		return
	}
	if err := b.st.SetLaunchMessage(ctx, l.ID, msgID); err != nil {
		b.log.Warn("bot: store launch message", "launch_id", l.ID, "err", err)
	}
}

// onPlanDir stores the directory picked in the select and shows it as the selection.
func (b *Bot) onPlanDir(ctx context.Context, i *discordgo.Interaction, launchID int64) {
	vals := i.MessageComponentData().Values
	if len(vals) != 1 {
		return
	}
	l, err := b.st.GetLaunch(ctx, launchID)
	if err != nil {
		b.lookupFailed(i, "launch", err)
		return
	}
	dirs := b.planDirs(ctx)
	if !slices.Contains(dirs, vals[0]) {
		b.followup(i, "That directory is not allowed.")
		return
	}
	if err := b.st.SetLaunchDir(ctx, launchID, vals[0]); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			b.followup(i, "That launch already started.")
			return
		}
		b.log.Error("bot: set launch dir", "launch_id", launchID, "err", err)
		b.followup(i, "Could not store the directory: "+err.Error())
		return
	}
	l.Dir = vals[0]
	content, comps := planPicker(l, dirs)
	b.edit(i.ChannelID, l.DiscordMessageID, content, comps)
}

// onLaunchTap handles [🚀 Launch] and [Retry]: it claims the launch (a second tap finds it taken), runs it and shows
// the result on the tapped message.
func (b *Bot) onLaunchTap(ctx context.Context, i *discordgo.Interaction, launchID int64) {
	l, ok, err := b.st.ClaimLaunch(ctx, launchID)
	if errors.Is(err, store.ErrAssistRunning) {
		b.followup(i, assistRunningText)
		return
	}
	if err != nil {
		b.log.Error("bot: claim launch", "launch_id", launchID, "err", err)
		b.followup(i, "Internal error: "+err.Error())
		return
	}
	if !ok {
		b.followup(i, "That launch is already running or done.")
		return
	}
	msgID := l.DiscordMessageID
	if i.Message != nil {
		msgID = i.Message.ID
	}
	interim := "🧭 Launching in " + l.Dir + "…"
	if l.Kind == store.LaunchKindAssist {
		interim = "🤖 Launching assist session…"
	}
	b.edit(i.ChannelID, msgID, interim, nil)
	b.runLaunch(ctx, l, nil, func(text string, comps []discordgo.MessageComponent) {
		b.edit(i.ChannelID, msgID, text, comps)
	})
}

// onPlanCommand handles /plan: it launches at once and shows the result in the channel.
func (b *Bot) onPlanCommand(ctx context.Context, i *discordgo.Interaction) {
	var prompt, dir string
	for _, o := range i.ApplicationCommandData().Options {
		switch o.Name {
		case optPrompt:
			prompt = strings.TrimSpace(o.StringValue())
		case optDir:
			dir = o.StringValue()
		}
	}
	if prompt == "" {
		b.respond(i, "🧭 /plan needs a prompt.", nil)
		return
	}
	dirs, err := b.cfg.Planner.ListDirs(ctx)
	if err != nil {
		b.log.Error("bot: list plan dirs", "err", err)
		b.respond(i, "🧭 launch failed: could not list the directories: "+truncate(oneLine(err.Error()), 300), nil)
		return
	}
	dirs = b.setPlanDirs(dirs)
	if !slices.Contains(dirs, dir) {
		b.respond(i, "🧭 unknown directory "+truncate(oneLine(dir), maxFieldText)+": pick one from the list.", nil)
		return
	}
	files, err := b.commandFiles(ctx, i)
	if err != nil {
		b.log.Error("bot: upload plan files", "err", err)
		b.respond(i, "🧭 launch failed: could not send the file: "+truncate(oneLine(err.Error()), maxFailText), nil)
		return
	}
	ins, err := b.st.InsertLaunch(ctx, store.Launch{Request: prompt, Dir: dir, DiscordChannelID: i.ChannelID, Files: files})
	if err != nil {
		b.log.Error("bot: insert launch", "err", err)
		b.respond(i, "🧭 launch failed: "+err.Error(), nil)
		return
	}
	l, ok, err := b.st.ClaimLaunch(ctx, ins.ID)
	if err != nil || !ok {
		b.log.Error("bot: claim launch", "launch_id", ins.ID, "ok", ok, "err", err)
		b.respond(i, "🧭 launch failed: could not claim the launch", nil)
		return
	}
	b.runLaunch(ctx, l, dirs, func(text string, comps []discordgo.MessageComponent) {
		if msg := b.respond(i, text, comps); msg != nil {
			if err := b.st.SetLaunchMessage(ctx, l.ID, msg.ID); err != nil {
				b.log.Warn("bot: store launch message", "launch_id", l.ID, "err", err)
			}
		}
	})
}

// respond sends a public message as the response of a deferred interaction.
func (b *Bot) respond(i *discordgo.Interaction, content string, comps []discordgo.MessageComponent) *discordgo.Message {
	return b.webhook(i, &discordgo.WebhookParams{Content: content, Components: comps})
}

// onAutocomplete answers the dir option of /plan: the allowed directories that contain what was typed.
func (b *Bot) onAutocomplete(i *discordgo.Interaction) {
	var typed string
	for _, o := range i.ApplicationCommandData().Options {
		if o.Focused && o.Name == optDir {
			typed = strings.ToLower(o.StringValue())
		}
	}
	ctx, cancel := context.WithTimeout(b.ctx, autocompleteBudget)
	defer cancel()
	choices := []*discordgo.ApplicationCommandOptionChoice{}
	for _, d := range b.planDirs(ctx) {
		if len(choices) < maxSelectOptions && strings.Contains(strings.ToLower(d), typed) {
			choices = append(choices, &discordgo.ApplicationCommandOptionChoice{Name: d, Value: d})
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

// retryable reports whether a launch failure is worth a Retry button: the command never reached the VM. Anything
// that may have run there (a launcher error, a dropped connection) could open a second tab, and a template, size or
// database error repeats itself.
func retryable(err error) bool {
	return errors.Is(err, plansession.ErrNotSent)
}

// runLaunch runs a claimed launch and hands the text and buttons that replace the launch message to show. The
// review moves on after show when the launch filed the item. dirs are the allowed directories when the caller has
// just read them; nil makes runLaunch read them fresh (every launch and every retry does).
func (b *Bot) runLaunch(ctx context.Context, l store.Launch, dirs []string, show func(string, []discordgo.MessageComponent)) {
	text, comps, filedIn := b.launch(ctx, l, dirs)
	show(text, comps)
	if filedIn != 0 {
		b.advance(ctx, filedIn)
	}
}

// launch is the body of runLaunch: the dir check (plan launches), the file step (item launches), the launch, the
// comment step. filedIn is the review of an item that the file step ran for.
func (b *Bot) launch(ctx context.Context, l store.Launch, dirs []string) (text string, comps []discordgo.MessageComponent, filedIn int64) {
	if l.Kind == store.LaunchKindPlan {
		if dirs == nil {
			var err error
			if dirs, err = b.cfg.Planner.ListDirs(ctx); err != nil {
				text, comps = b.launchFailed(ctx, l, err)
				return text, comps, 0
			}
			dirs = b.setPlanDirs(dirs)
		}
		if !slices.Contains(dirs, l.Dir) {
			// The dir is gone from the VM's list (or never was): ask again with the fresh list.
			text, _ = b.launchFailed(ctx, l, fmt.Errorf("%s is not an allowed directory any more; pick another", l.Dir))
			_, comps = planPicker(l, dirs)
			return text, comps, 0
		}
	}
	var p *store.Proposal
	taskID := l.TodoistTaskID
	if l.ProposalID != nil {
		pp, err := b.st.GetProposal(ctx, *l.ProposalID)
		if err != nil {
			text, comps = b.launchFailed(ctx, l, err)
			return text, comps, 0
		}
		p = &pp
		if b.fileStep(ctx, pp) {
			filedIn = pp.ReviewID
		}
		if taskID == "" { // launches from before the task ID was stored
			taskID = pp.TodoistTaskID
		}
	}
	var task *todoist.Task
	if taskID != "" {
		t, err := b.todo.GetTask(ctx, taskID)
		switch {
		case todoist.IsGone(t, err):
			// gone: the prompt falls back to the stored capture
		case err != nil:
			b.log.Warn("bot: fetch task for plan prompt", "task_id", taskID, "err", err)
		default:
			task = &t
		}
	}
	prompt, err := b.renderPrompt(ctx, l, p, taskID, task)
	if err != nil {
		text, comps = b.launchFailed(ctx, l, err)
		return text, comps, filedIn
	}
	title := truncate(oneLine(l.Request), maxLaunchTitle)
	if l.Kind == store.LaunchKindAssist {
		title = truncate(oneLine("assist: "+l.Request), maxLaunchTitle)
	}
	res, err := b.cfg.Planner.Launch(ctx, plansession.LaunchRequest{Kind: l.Kind, LaunchID: l.ID, Dir: l.Dir, Title: title, Prompt: prompt, Files: l.Files})
	if err != nil {
		text, comps = b.launchFailed(ctx, l, err)
		return text, comps, filedIn
	}
	session := res.Session
	if err := b.st.FinishLaunch(ctx, l.ID, store.LaunchLaunched, "", session, res.TabNumber); err != nil {
		b.log.Error("bot: finish launch", "launch_id", l.ID, "err", err)
	}
	text = b.launchedText(l, session, res.TabNumber)
	if l.DiscordChannelID != "" {
		text += "\n🛰 The session can message this channel."
	}
	if p == nil {
		return text, nil, filedIn
	}
	b.recordStep(ctx, p.ID, stepLaunch, store.StepOK, "")
	// The session exists now: the comment on the task must go out even when ctx is cancelled.
	return compose(text, b.commentStep(context.WithoutCancel(ctx), *p, l, session, res.TabNumber)), nil, filedIn
}

// launchedText is the message that replaces the launch message once the session runs.
func (b *Bot) launchedText(l store.Launch, session string, tab int) string {
	where := " · tern session " + session
	if tab > 0 {
		where += fmt.Sprintf(", tab %d", tab)
	}
	if b.cfg.TernWebURL != "" {
		where += " · " + b.cfg.TernWebURL
	}
	if l.Kind == store.LaunchKindAssist {
		return "🤖 Assist session started" + where + "\nQuestions from the session appear here; reply to a question to answer it."
	}
	return "🧭 Plan session started in " + l.Dir + where
}

// launchFailed stores the failure and builds the failure message; only retryable errors get a Retry button.
func (b *Bot) launchFailed(ctx context.Context, l store.Launch, err error) (string, []discordgo.MessageComponent) {
	b.log.Error("bot: launch", "launch_id", l.ID, "kind", l.Kind, "err", err)
	if ferr := b.st.FinishLaunch(ctx, l.ID, store.LaunchFailed, err.Error(), "", 0); ferr != nil {
		b.log.Error("bot: finish launch", "launch_id", l.ID, "err", ferr)
	}
	if l.ProposalID != nil {
		b.recordStep(ctx, *l.ProposalID, stepLaunch, store.StepFailed, err.Error())
	}
	prefix := "🧭 launch failed: "
	if l.Kind == store.LaunchKindAssist {
		prefix = "🤖 launch failed: "
	}
	text := prefix + truncate(oneLine(err.Error()), maxFailText)
	if retryable(err) {
		return text, []discordgo.MessageComponent{row(btn("Retry", customID(verbPlanRetry, l.ID), discordgo.PrimaryButton))}
	}
	return text, nil
}

func (b *Bot) recordStep(ctx context.Context, proposalID int64, step, status, errText string) {
	if _, err := b.st.RecordApplyStep(ctx, store.ApplyStep{ProposalID: proposalID, Step: step, Status: status, Error: errText}); err != nil {
		b.log.Error("bot: record step", "proposal_id", proposalID, "step", step, "err", err)
	}
}

// fileStep files the item first when it is a task with a clean proposal that still waits: the usual apply, shown on
// the item message. A failure does not stop the launch. It reports whether the apply ran, so the review can move on.
func (b *Bot) fileStep(ctx context.Context, p store.Proposal) (ran bool) {
	prop := parseProposal(p)
	if prop == nil || prop.Action != proposer.ActionTask || !oneTap(p, prop) || !open(p.Status) {
		return false
	}
	defer b.lockReview(p.ReviewID)()
	res, err := b.applyLocked(ctx, apply.Request{ProposalID: p.ID, Kind: apply.KindApply})
	if err != nil {
		b.log.Error("bot: apply before plan launch", "proposal_id", p.ID, "err", err)
	}
	if res.Status == apply.StatusDuplicate || err != nil {
		return false
	}
	if rev, err := b.st.GetReview(ctx, p.ReviewID); err != nil {
		b.log.Error("bot: get review", "review_id", p.ReviewID, "err", err)
	} else {
		b.refreshHeader(ctx, rev)
	}
	return true
}

// renderPrompt builds the prompt file text from the template of the launch's kind (read on every launch), the live
// task and the item's conversation, dropping the oldest turns and comments when the request is too large. p is the
// launch's item, nil for /plan and /assist; taskID is the task the launch is about, "" for none.
func (b *Bot) renderPrompt(ctx context.Context, l store.Launch, p *store.Proposal, taskID string, task *todoist.Task) (string, error) {
	path := b.cfg.PlanPromptPath
	if l.Kind == store.LaunchKindAssist {
		path = b.cfg.AssistPromptPath
	}
	tmpl, err := plansession.LoadTemplate(path)
	if err != nil {
		return "", err
	}
	data := plansession.PlanPromptData{
		Request: l.Request, Dir: l.Dir, Date: b.cfg.Now().In(b.cfg.Location).Format("2006-01-02"),
		ProfilePath: assist.ProfileNotePath,
	}
	if taskID != "" {
		content := l.Request
		if p != nil {
			content = p.RawContent
		}
		pt := &plansession.PlanTask{ID: taskID, Content: content, URL: todoist.TaskURL(taskID)}
		if p != nil {
			if prop := parseProposal(*p); prop != nil {
				pt.ProposalReason = prop.Reason
			}
		}
		if task != nil {
			pt.Content, pt.Description = task.Content, task.Description
			if projects, err := b.todo.ListProjects(ctx); err != nil {
				b.log.Warn("bot: projects for plan prompt", "err", err)
			} else if i := slices.IndexFunc(projects, func(pr todoist.Project) bool { return pr.ID == task.ProjectID }); i >= 0 {
				pt.Project = projects[i].Name
			}
			if cs, err := b.todo.ListComments(ctx, task.ID); err != nil {
				b.log.Warn("bot: comments for plan prompt", "task_id", task.ID, "err", err)
			} else {
				for _, c := range cs {
					if !c.IsDeleted {
						pt.Comments = append(pt.Comments, c)
					}
				}
			}
		}
		data.Task = pt
	}
	if p != nil {
		if data.Conversation, err = b.st.Turns(ctx, p.ID); err != nil {
			return "", err
		}
	}
	return plansession.RenderFit(tmpl, data, truncate(oneLine(l.Request), maxLaunchTitle), l.Files)
}

// commentStep leaves a Todoist comment on the task through apply, which records the step (and logs it in dry-run). A
// task that is gone gets none.
func (b *Bot) commentStep(ctx context.Context, p store.Proposal, l store.Launch, session string, tab int) string {
	where := "tern session " + session
	if tab > 0 {
		where += fmt.Sprintf(", tab %d", tab)
	}
	at := b.cfg.Now().In(b.cfg.Location).Format("2006-01-02 15:04")
	text := fmt.Sprintf("omp plan session started %s in %s (%s)", at, l.Dir, where)
	if l.Kind == store.LaunchKindAssist {
		text = fmt.Sprintf("omp assist session started %s (%s)", at, where)
	}
	res, gone, err := b.ap.Comment(ctx, p.ID, text)
	switch {
	case err != nil:
		b.log.Error("bot: comment", "proposal_id", p.ID, "err", err)
		return "⚠️ comment failed: " + truncate(oneLine(err.Error()), maxStepErr)
	case gone:
		return ""
	case res.Status == store.StepDryRun:
		return "🧪 dry-run: would comment on the task"
	case res.Status == store.StepOK:
		return "💬 commented on the task"
	}
	return "⚠️ comment failed: " + truncate(oneLine(res.Error), maxStepErr)
}

func init() {
	registerComponent(verbPlan, componentHandler{run: func(b *Bot, ctx context.Context, i *discordgo.Interaction, id int64, _ string) {
		b.onPlan(ctx, i, id)
	}})
	registerComponent(verbPlanDir, componentHandler{run: func(b *Bot, ctx context.Context, i *discordgo.Interaction, id int64, _ string) {
		b.onPlanDir(ctx, i, id)
	}})
	for _, verb := range []string{verbPlanLaunch, verbPlanRetry} {
		registerComponent(verb, componentHandler{run: func(b *Bot, ctx context.Context, i *discordgo.Interaction, id int64, _ string) {
			b.onLaunchTap(ctx, i, id)
		}})
	}
}
