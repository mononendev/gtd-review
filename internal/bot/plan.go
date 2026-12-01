package bot

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"slices"
	"strings"
	"time"

	"github.com/bwmarrin/discordgo"
	"golang.org/x/crypto/ssh"

	"github.com/mononendev/gtd-review/internal/apply"
	"github.com/mononendev/gtd-review/internal/plansession"
	"github.com/mononendev/gtd-review/internal/proposer"
	"github.com/mononendev/gtd-review/internal/store"
	"github.com/mononendev/gtd-review/internal/todoist"
)

// Planner is the part of *plansession.Client the bot uses.
type Planner interface {
	ListDirs(ctx context.Context) ([]string, error)
	Launch(ctx context.Context, req plansession.LaunchRequest) (plansession.LaunchResult, error)
}

var _ Planner = (*plansession.Client)(nil)

const (
	maxOptionText  = 100 // Discord limit for select labels and values, and for autocomplete choices
	maxLaunchTitle = 80
	ternSession    = "gtd-review"
	// Apply steps the bot records itself, next to the steps of internal/apply.
	stepLaunch  = "launch"
	stepComment = "comment"
)

// refreshPlanDirs asks the agents VM for the allowed directories and caches them. A failure is logged and leaves
// the list empty: no plan buttons, no plan_dir in proposals.
func (b *Bot) refreshPlanDirs(ctx context.Context) []string {
	if b.cfg.Planner == nil {
		return nil
	}
	dirs, err := b.cfg.Planner.ListDirs(ctx)
	if err != nil {
		b.log.Error("bot: list plan dirs", "err", err)
		dirs = nil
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
	if len(dirs) > 0 || b.cfg.Planner == nil {
		return dirs
	}
	return b.refreshPlanDirs(ctx)
}

// planOn reports whether item messages get a Plan button.
func (b *Bot) planOn() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.cfg.Planner != nil && len(b.dirs) > 0
}

// buttons is itemButtons with the Plan button switched on when plan sessions work.
func (b *Bot) buttons(p store.Proposal, o buttonOpts) []discordgo.MessageComponent {
	o.Plan = b.planOn()
	return b.itemButtons(p, o)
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
		return "🧭 Plan session: **" + truncate(oneLine(l.Request), 200) + "**\nNo plan directories are available.", nil
	}
	content := "🧭 Plan session: **" + truncate(oneLine(l.Request), 200) + "**\nPick a directory, then launch."
	return content, []discordgo.MessageComponent{
		row(discordgo.SelectMenu{MenuType: discordgo.StringSelectMenu, CustomID: customID(verbPlanDir, l.ID),
			Placeholder: "Directory", Options: opts}),
		row(btn("🚀 Launch", customID(verbPlanLaunch, l.ID), discordgo.PrimaryButton)),
	}
}

// onPlan handles [🧭 Plan in omp]: it stores a pending launch and posts the directory picker in the review thread.
func (b *Bot) onPlan(ctx context.Context, i *discordgo.Interaction, proposalID int64) {
	if b.cfg.Planner == nil {
		b.followup(i, "Plan sessions are not set up.")
		return
	}
	p, err := b.st.GetProposal(ctx, proposalID)
	if err != nil {
		b.lookupFailed(i, "item", err)
		return
	}
	prop := parseProposal(p)
	if p.Kind != store.ProposalInbox || prop == nil || (prop.Action != proposer.ActionTask && prop.Action != proposer.ActionProject) {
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
	if prop.PlanDir != nil && slices.Contains(dirs, *prop.PlanDir) {
		dir = *prop.PlanDir
	}
	request := p.RawContent
	if prop.Title != nil && *prop.Title != "" {
		request = *prop.Title
	}
	rev, err := b.st.GetReview(ctx, p.ReviewID)
	if err != nil {
		b.lookupFailed(i, "review", err)
		return
	}
	l, err := b.st.InsertLaunch(ctx, store.Launch{ProposalID: &p.ID, ReviewID: &p.ReviewID, Request: request, Dir: dir})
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
	if b.cfg.Planner == nil {
		b.followup(i, "Plan sessions are not set up.")
		return
	}
	l, ok, err := b.st.ClaimLaunch(ctx, launchID)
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
	b.edit(i.ChannelID, msgID, "🧭 Launching in "+l.Dir+"…", nil)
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
	if b.cfg.Planner == nil || prompt == "" {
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
		b.respond(i, "🧭 unknown directory "+truncate(oneLine(dir), 200)+": pick one from the list.", nil)
		return
	}
	l, err := b.st.InsertLaunch(ctx, store.Launch{Request: prompt, Dir: dir})
	if err != nil {
		b.log.Error("bot: insert launch", "err", err)
		b.respond(i, "🧭 launch failed: "+err.Error(), nil)
		return
	}
	l, ok, err := b.st.ClaimLaunch(ctx, l.ID)
	if err != nil || !ok {
		b.log.Error("bot: claim launch", "launch_id", l.ID, "ok", ok, "err", err)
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
	m, err := b.dc.FollowupMessageCreate(i, true, &discordgo.WebhookParams{
		Content: truncate(content, maxMessage), Components: comps, AllowedMentions: &discordgo.MessageAllowedMentions{},
	})
	if err != nil {
		b.log.Warn("bot: reply", "err", err)
		return nil
	}
	return m
}

// onAutocomplete answers the dir option of /plan: the allowed directories that contain what was typed.
func (b *Bot) onAutocomplete(i *discordgo.Interaction) {
	var typed string
	for _, o := range i.ApplicationCommandData().Options {
		if o.Focused && o.Name == optDir {
			typed = strings.ToLower(o.StringValue())
		}
	}
	ctx, cancel := context.WithTimeout(b.ctx, 2*time.Second)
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

// retryable reports whether a launch failure is worth a Retry button: the connection to the VM failed or dropped.
// An error the launcher itself reported (RemoteError: a refused dir, a bad request, a tern failure), a template or
// size error and a database error are not: repeating the same launch gives the same answer.
func retryable(err error) bool {
	var op *net.OpError
	var missing *ssh.ExitMissingError
	return errors.As(err, &op) || errors.As(err, &missing) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF)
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

// launch is the body of runLaunch: the dir check, the file step (item launches), the launch, the comment step.
// filedIn is the review of an item that the file step ran for.
func (b *Bot) launch(ctx context.Context, l store.Launch, dirs []string) (text string, comps []discordgo.MessageComponent, filedIn int64) {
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
	var p store.Proposal
	var task *todoist.Task
	if l.ProposalID != nil {
		var err error
		if p, err = b.st.GetProposal(ctx, *l.ProposalID); err != nil {
			text, comps = b.launchFailed(ctx, l, err)
			return text, comps, 0
		}
		if b.fileStep(ctx, p) {
			filedIn = p.ReviewID
		}
		t, err := b.todo.GetTask(ctx, p.TodoistTaskID)
		switch {
		case errors.Is(err, todoist.ErrNotFound) || (err == nil && (t.IsDeleted || t.Checked)):
			// gone: the prompt falls back to the stored capture
		case err != nil:
			b.log.Warn("bot: fetch task for plan prompt", "task_id", p.TodoistTaskID, "err", err)
		default:
			task = &t
		}
	}
	prompt, err := b.renderPrompt(ctx, l, p, task)
	if err != nil {
		text, comps = b.launchFailed(ctx, l, err)
		return text, comps, filedIn
	}
	res, err := b.cfg.Planner.Launch(ctx, plansession.LaunchRequest{Dir: l.Dir, Title: truncate(oneLine(l.Request), maxLaunchTitle), Prompt: prompt})
	if err != nil {
		text, comps = b.launchFailed(ctx, l, err)
		return text, comps, filedIn
	}
	session := res.Session
	if session == "" {
		session = ternSession
	}
	bg := context.WithoutCancel(ctx)
	if err := b.st.FinishLaunch(bg, l.ID, store.LaunchLaunched, "", session, res.TabNumber); err != nil {
		b.log.Error("bot: finish launch", "launch_id", l.ID, "err", err)
	}
	text = b.launchedText(l.Dir, session, res.TabNumber)
	if l.ProposalID == nil {
		return text, nil, filedIn
	}
	b.recordStep(bg, p.ID, stepLaunch, store.StepOK, "")
	return compose(text, b.commentStep(bg, p, l.Dir, session, res.TabNumber)), nil, filedIn
}

func (b *Bot) launchedText(dir, session string, tab int) string {
	text := "🧭 Plan session started in " + dir + " · tern session " + session
	if tab > 0 {
		text += fmt.Sprintf(", tab %d", tab)
	}
	if b.cfg.TernWebURL != "" {
		text += " · " + b.cfg.TernWebURL
	}
	return text
}

// launchFailed stores the failure and builds the failure message; only retryable errors get a Retry button.
func (b *Bot) launchFailed(ctx context.Context, l store.Launch, err error) (string, []discordgo.MessageComponent) {
	b.log.Error("bot: plan launch", "launch_id", l.ID, "err", err)
	bg := context.WithoutCancel(ctx)
	if ferr := b.st.FinishLaunch(bg, l.ID, store.LaunchFailed, err.Error(), "", 0); ferr != nil {
		b.log.Error("bot: finish launch", "launch_id", l.ID, "err", ferr)
	}
	if l.ProposalID != nil {
		b.recordStep(bg, *l.ProposalID, stepLaunch, store.StepFailed, err.Error())
	}
	text := "🧭 launch failed: " + truncate(oneLine(err.Error()), 500)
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
	res, err := b.applyLocked(ctx, apply.Request{ProposalID: p.ID, Kind: apply.KindApply, Retry: p.Status == store.StatusFailed})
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

// renderPrompt builds the prompt file text from the template (read on every launch), the live task and the item's
// conversation, dropping the oldest turns and comments when the request is too large.
func (b *Bot) renderPrompt(ctx context.Context, l store.Launch, p store.Proposal, task *todoist.Task) (string, error) {
	tmpl, err := plansession.LoadTemplate(b.cfg.PlanPromptPath)
	if err != nil {
		return "", err
	}
	data := plansession.PlanPromptData{
		Request: l.Request, Dir: l.Dir, Date: b.cfg.Now().In(b.cfg.Location).Format("2006-01-02"),
	}
	if l.ProposalID != nil {
		pt := &plansession.PlanTask{ID: p.TodoistTaskID, Content: p.RawContent,
			URL: "https://app.todoist.com/app/task/" + p.TodoistTaskID}
		if prop := parseProposal(p); prop != nil {
			pt.ProposalReason = prop.Reason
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
		if data.Conversation, err = b.st.Turns(ctx, p.ID); err != nil {
			return "", err
		}
	}
	return plansession.RenderFit(tmpl, data, truncate(oneLine(l.Request), maxLaunchTitle))
}

// commentStep leaves a Todoist comment on the task through apply, which records the step (and logs it in dry-run). A
// task that is gone gets none.
func (b *Bot) commentStep(ctx context.Context, p store.Proposal, dir, session string, tab int) string {
	where := "tern session " + session
	if tab > 0 {
		where += fmt.Sprintf(", tab %d", tab)
	}
	text := fmt.Sprintf("omp plan session started %s in %s (%s)",
		b.cfg.Now().In(b.cfg.Location).Format("2006-01-02 15:04"), dir, where)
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
