package bot

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"
	"golang.org/x/crypto/ssh"

	"github.com/mononendev/gtd-review/internal/apply"
	"github.com/mononendev/gtd-review/internal/plansession"
	"github.com/mononendev/gtd-review/internal/proposer"
	"github.com/mononendev/gtd-review/internal/store"
	"github.com/mononendev/gtd-review/internal/todoist"
)

func projectProp(title string) proposer.Proposal {
	p := prop(proposer.ActionProject)
	p.Title = new(title)
	p.FirstActions = []string{"first"}
	return p
}

// buttonLabels returns every button label of a message, whatever the rows hold.
func buttonLabels(comps []discordgo.MessageComponent) []string {
	var out []string
	for _, c := range comps {
		for _, x := range c.(discordgo.ActionsRow).Components {
			if b, ok := x.(discordgo.Button); ok {
				out = append(out, b.Label)
			}
		}
	}
	return out
}

func findButton(comps []discordgo.MessageComponent, prefix string) string {
	for _, c := range comps {
		for _, x := range c.(discordgo.ActionsRow).Components {
			if b, ok := x.(discordgo.Button); ok && strings.HasPrefix(b.CustomID, prefix) {
				return b.CustomID
			}
		}
	}
	return ""
}

func findSelect(comps []discordgo.MessageComponent) (discordgo.SelectMenu, bool) {
	for _, c := range comps {
		for _, x := range c.(discordgo.ActionsRow).Components {
			if m, ok := x.(discordgo.SelectMenu); ok {
				return m, true
			}
		}
	}
	return discordgo.SelectMenu{}, false
}

// tapPlan taps [🧭 Plan in omp] on a proposal and returns the picker message ID and the launch ID.
func (e *env) tapPlan(p store.Proposal) (msgID string, launchID int64) {
	e.t.Helper()
	before := len(e.dc.sentOrder)
	e.click(testUser, customID(verbPlan, p.ID))
	e.bot.Wait()
	if len(e.dc.sentOrder) != before+1 {
		e.t.Fatalf("plan tap posted %d messages", len(e.dc.sentOrder)-before)
	}
	msgID = e.dc.sentOrder[before]
	id := findButton(e.dc.msg(msgID).Comps, verbPlanLaunch+":")
	_, launchID, _, err := parseID(id)
	if err != nil {
		e.t.Fatalf("picker has no launch button: %v", e.dc.msg(msgID).Comps)
	}
	return msgID, launchID
}

func (e *env) launchTap(msgID, id string) {
	e.clickIn(e.dc.msg(msgID).Channel, msgID, id)
	e.bot.Wait()
}

func (e *env) stepStatuses(proposalID int64) map[string]string {
	e.t.Helper()
	steps, err := e.st.ApplySteps(context.Background(), proposalID)
	if err != nil {
		e.t.Fatal(err)
	}
	out := map[string]string{}
	for _, s := range steps {
		out[s.Step] = s.Status
	}
	return out
}

func TestPlanButtonOnlyForTaskAndProjectWhenDirsExist(t *testing.T) {
	e := newPlanEnv(t)
	e.addItem("t1", "plan garden", taskProp("Plan garden"), "")
	e.addItem("t2", "big thing", projectProp("Big thing"), "")
	e.addItem("t3", "idea", prop(proposer.ActionTrash), "")
	e.addItem("t4", "huh", prop(proposer.ActionUnsure), "")
	r := e.start()
	ps := e.proposals(r.ID)
	want := [][]string{
		{"✅ Apply", "✔ Complete", "✏️ Discuss", "💤 Someday", "🗑 Trash", "🧭 Plan in omp"},
		{"✅ Apply", "✔ Complete", "✏️ Discuss", "💤 Someday", "🗑 Trash", "🧭 Plan in omp"},
		{"✅ Apply", "✔ Complete", "✏️ Discuss", "💤 Someday", "🗑 Trash"},
		{"✔ Complete", "✏️ Discuss", "💤 Someday", "🗑 Trash"},
	}
	for i, p := range ps {
		if got := buttonLabels(e.dc.msg(p.DiscordMessageID).Comps); !slices.Equal(got, want[i]) {
			t.Errorf("item %d buttons = %v, want %v", i, got, want[i])
		}
	}
	if got := findButton(e.dc.msg(ps[0].DiscordMessageID).Comps, "plan:"); got != customID(verbPlan, ps[0].ID) {
		t.Errorf("plan custom id = %q", got)
	}
	for _, dirs := range e.rv.planDirs {
		if !slices.Equal(dirs, e.pl.dirs) {
			t.Errorf("proposer saw plan dirs %v", dirs)
		}
	}
}

func TestNoPlanButtonWhenDirsFailOrAreEmpty(t *testing.T) {
	// The VM is down from the start, so there is no cached list to keep.
	e := newEnvWith(t, func(c *Config) {
		c.Planner = &fakePlanner{dirs: []string{"/home/u/homelab"}, listErr: errors.New("ssh down")}
		c.PlanPromptPath, c.TernWebURL = "../plansession/testdata/plan-prompt.md", "https://tern.example"
	})
	e.addItem("t1", "plan garden", taskProp("Plan garden"), "")
	r := e.start()
	got := buttonLabels(e.dc.msg(e.proposals(r.ID)[0].DiscordMessageID).Comps)
	if slices.Contains(got, "🧭 Plan in omp") {
		t.Fatalf("buttons = %v", got)
	}
	if len(e.rv.planDirs) != 1 || len(e.rv.planDirs[0]) != 0 {
		t.Fatalf("proposer plan dirs = %v", e.rv.planDirs)
	}

	e = newEnv(t) // the default planner has no directories
	e.addItem("t1", "plan garden", taskProp("Plan garden"), "")
	r = e.start()
	if got := buttonLabels(e.dc.msg(e.proposals(r.ID)[0].DiscordMessageID).Comps); slices.Contains(got, "🧭 Plan in omp") {
		t.Fatalf("buttons without directories = %v", got)
	}
}

func TestSetupRequiresPlanner(t *testing.T) {
	b := New(Config{UserID: testUser, ChannelID: testChannel}, newFakeDiscord(), nil, nil, nil, nil)
	if err := b.Setup(context.Background(), "app-1"); err == nil || !strings.Contains(err.Error(), "Planner is required") {
		t.Fatalf("Setup = %v", err)
	}
}

func TestPlanCommandRegistration(t *testing.T) {
	e := newPlanEnv(t)
	var plan *discordgo.ApplicationCommand
	for _, c := range e.dc.cmds {
		if c.Name == cmdPlan {
			plan = c
		}
	}
	if plan == nil || len(plan.Options) != 3 {
		t.Fatalf("commands = %+v", e.dc.cmds)
	}
	if o := plan.Options[0]; o.Name != "prompt" || !o.Required || o.Autocomplete {
		t.Errorf("prompt option = %+v", o)
	}
	if o := plan.Options[1]; o.Name != "dir" || !o.Required || !o.Autocomplete {
		t.Errorf("dir option = %+v", o)
	}
	if o := plan.Options[2]; o.Name != "file" || o.Required || o.Type != discordgo.ApplicationCommandOptionAttachment {
		t.Errorf("file option = %+v", o)
	}
}

func TestPlanPickerPreselectsProposalDirAndSelectStoresDir(t *testing.T) {
	e := newPlanEnv(t)
	pp := projectProp("Big thing")
	pp.PlanDir = new("/home/u/projects/gtd-review")
	e.addItem("t1", "big thing", pp, "")
	e.addItem("t2", "other", projectProp("Other"), "")
	r := e.start()
	ps := e.proposals(r.ID)

	msgID, id := e.tapPlan(ps[0])
	m := e.dc.msg(msgID)
	menu, ok := findSelect(m.Comps)
	if !ok || menu.CustomID != customID(verbPlanDir, id) {
		t.Fatalf("picker = %+v", m.Comps)
	}
	var got []string
	for _, o := range menu.Options {
		got = append(got, o.Value)
	}
	if !slices.Equal(got, []string{"/home/u/projects/gtd-review", "/home/u/homelab"}) || !menu.Options[0].Default || menu.Options[1].Default {
		t.Fatalf("options = %+v", menu.Options)
	}
	if m.Channel != r.DiscordThreadID || m.Ref == nil || m.Ref.MessageID != ps[0].DiscordMessageID {
		t.Errorf("picker channel/ref = %q %+v", m.Channel, m.Ref)
	}
	contains(t, m.Content, "Big thing")
	if l, _ := e.st.GetLaunch(context.Background(), id); l.Dir != "/home/u/projects/gtd-review" || l.Request != "Big thing" || l.ProposalID == nil || *l.ProposalID != ps[0].ID || l.DiscordMessageID != msgID {
		t.Fatalf("launch = %+v", l)
	}

	// picking another dir is stored, and shown as the selection
	e.clickIn(m.Channel, msgID, customID(verbPlanDir, id), "/home/u/homelab")
	e.bot.Wait()
	if l, _ := e.st.GetLaunch(context.Background(), id); l.Dir != "/home/u/homelab" {
		t.Fatalf("dir after select = %q", l.Dir)
	}
	menu, _ = findSelect(e.dc.msg(msgID).Comps)
	if menu.Options[0].Value != "/home/u/homelab" || !menu.Options[0].Default {
		t.Fatalf("options after select = %+v", menu.Options)
	}
	// a dir outside the list is refused
	e.clickIn(m.Channel, msgID, customID(verbPlanDir, id), "/etc")
	e.bot.Wait()
	if l, _ := e.st.GetLaunch(context.Background(), id); l.Dir != "/home/u/homelab" {
		t.Fatalf("dir after bad select = %q", l.Dir)
	}
	contains(t, e.dc.lastFollowup(), "not allowed")

	// without a proposal plan_dir the first allowed dir is the default
	_, id2 := e.tapPlan(ps[1])
	if l, _ := e.st.GetLaunch(context.Background(), id2); l.Dir != "/home/u/homelab" {
		t.Fatalf("default dir = %q", l.Dir)
	}
}

func TestPlanLaunchFilesLaunchesAndComments(t *testing.T) {
	e := newPlanEnv(t)
	e.todo.projects = nil
	e.addItem("t1", "plan garden", taskProp("Plan garden"), "")
	e.todo.comments = map[string][]todoist.Comment{"t1": {{Content: "see the shed"}}}
	r := e.start()
	p := e.proposals(r.ID)[0]
	for _, turn := range []struct{ role, text string }{{"user", "make it a project"}, {"assistant", `{"action":"task"}`}} {
		if err := e.st.AddTurn(context.Background(), p.ID, turn.role, turn.text); err != nil {
			t.Fatal(err)
		}
	}
	msgID, id := e.tapPlan(p)
	e.launchTap(msgID, customID(verbPlanLaunch, id))

	if reqs := e.ap.requests(); len(reqs) != 1 || reqs[0].Kind != apply.KindApply || reqs[0].ProposalID != p.ID {
		t.Fatalf("apply requests = %+v", reqs)
	}
	got := e.pl.launched()
	if len(got) != 1 || got[0].Dir != "/home/u/homelab" || got[0].Title != "Plan garden" {
		t.Fatalf("launches = %+v", got)
	}
	contains(t, got[0].Prompt, "2026-11-30", "Plan garden", "https://app.todoist.com/app/task/t1", "see the shed",
		"user: make it a project", "Review note: because", "/home/u/homelab")
	if c := e.ap.comments(); len(c) != 1 || c[0] != "omp plan session started 2026-11-30 07:30 in /home/u/homelab (tern session gtd-review, tab 3)" {
		t.Fatalf("comments = %q", c)
	}
	if rev, _ := e.st.GetReview(context.Background(), r.ID); rev.Phase != 2 {
		t.Errorf("the review did not move on after filing the last open item: phase %d", rev.Phase)
	}
	if st := e.stepStatuses(p.ID); st["launch"] != "ok" || st["comment"] != "ok" {
		t.Fatalf("steps = %v", st)
	}
	m := e.dc.msg(msgID)
	contains(t, m.Content, "🧭 Plan session started in /home/u/homelab · tern session gtd-review, tab 3 · https://tern.example", "commented")
	if len(m.Comps) != 0 {
		t.Errorf("result keeps buttons: %v", buttonLabels(m.Comps))
	}
	contains(t, e.dc.msg(p.DiscordMessageID).Content, "✅ applied")
	if l, _ := e.st.GetLaunch(context.Background(), id); l.Status != store.LaunchLaunched || l.TernTabNumber != 3 || l.TernSession != "gtd-review" {
		t.Fatalf("launch = %+v", l)
	}
}

func TestReviewTaskItemOffersPlanAndAssistAndStaysOpen(t *testing.T) {
	e := newPlanEnv(t)
	e.setupPhase2Data()
	r := e.startThenFinishInbox()
	p := e.phase2Item(r.ID, "o-a")
	m := e.dc.msg(p.DiscordMessageID)
	if len(m.Comps) != 2 || !slices.Equal(labels(m.Comps[1:]), []string{"🧭 Plan in omp", "🤖 Assist", "Open in Todoist"}) {
		t.Fatalf("rows = %v", buttonLabels(m.Comps))
	}
	if link := m.Comps[1].(discordgo.ActionsRow).Components[2].(discordgo.Button); link.Style != discordgo.LinkButton ||
		link.URL != "https://app.todoist.com/app/task/o-a" || link.CustomID != "" {
		t.Fatalf("todoist link = %+v", link)
	}

	msgID, id := e.tapPlan(p)
	e.launchTap(msgID, customID(verbPlanLaunch, id))
	e.click(testUser, customID(verbAssist, p.ID))
	e.bot.Wait()

	got := e.pl.launched()
	if len(got) != 2 || got[0].Kind != store.LaunchKindPlan || got[0].Dir != "/home/u/homelab" || got[0].Title != "renew license" ||
		got[1].Kind != store.LaunchKindAssist || got[1].Title != "assist: renew license" {
		t.Fatalf("launches = %+v", got)
	}
	contains(t, got[1].Prompt, "https://app.todoist.com/app/task/o-a")
	for _, req := range e.ap.requests() {
		if req.ProposalID == p.ID {
			t.Fatalf("a launch applied the item: %+v", req)
		}
	}
	if c := e.ap.comments(); len(c) != 2 {
		t.Fatalf("comments = %q", c)
	}
	if q, err := e.st.GetProposal(context.Background(), p.ID); err != nil || !open(q.Status) {
		t.Fatalf("item = %+v, %v", q, err)
	}
}

func TestPlanLaunchOfProjectDoesNotFile(t *testing.T) {
	e := newPlanEnv(t)
	e.addItem("t1", "big thing", projectProp("Big thing"), "")
	r := e.start()
	p := e.proposals(r.ID)[0]
	msgID, id := e.tapPlan(p)
	e.launchTap(msgID, customID(verbPlanLaunch, id))
	if len(e.ap.requests()) != 0 || len(e.pl.launched()) != 1 {
		t.Fatalf("applies = %v launches = %d", e.ap.requests(), len(e.pl.launched()))
	}
	if st := e.stepStatuses(p.ID); st["launch"] != "ok" || st["comment"] != "ok" || len(e.ap.comments()) != 1 {
		t.Fatalf("steps = %v comments = %v", st, e.ap.comments())
	}
}

func TestPlanLaunchDoubleTapLaunchesOnce(t *testing.T) {
	e := newPlanEnv(t)
	e.addItem("t1", "big thing", projectProp("Big thing"), "")
	p := e.proposals(e.start().ID)[0]
	msgID, id := e.tapPlan(p)
	e.pl.gate, e.pl.started = make(chan struct{}), make(chan struct{})

	e.clickIn(e.dc.msg(msgID).Channel, msgID, customID(verbPlanLaunch, id))
	<-e.pl.started
	e.clickIn(e.dc.msg(msgID).Channel, msgID, customID(verbPlanLaunch, id))
	// the second tap is answered while the first launch is still running
	for deadline := time.Now().Add(5 * time.Second); e.dc.lastFollowup() == "" && time.Now().Before(deadline); {
		time.Sleep(time.Millisecond)
	}
	contains(t, e.dc.lastFollowup(), "already running or done")
	close(e.pl.gate)
	e.bot.Wait()
	if n := len(e.pl.launched()); n != 1 {
		t.Fatalf("launches = %d", n)
	}
	if len(e.ap.comments()) != 1 {
		t.Fatalf("comments = %v", e.ap.comments())
	}
}

func TestPlanLaunchDryRunLaunchesForReal(t *testing.T) {
	e := newPlanEnv(t)
	e.ap.dry = true
	e.addItem("t1", "plan garden", taskProp("Plan garden"), "")
	p := e.proposals(e.start().ID)[0]
	e.ap.results[p.ID] = apply.Result{Status: apply.StatusApplied, DryRun: true, Outcome: "filed",
		Steps: []apply.StepResult{{Step: "move", Status: "dry_run"}}}
	msgID, id := e.tapPlan(p)
	e.launchTap(msgID, customID(verbPlanLaunch, id))

	if len(e.pl.launched()) != 1 {
		t.Fatalf("the launch is real in dry-run: %d", len(e.pl.launched()))
	}
	if st := e.stepStatuses(p.ID); st["launch"] != "ok" || st["comment"] != "dry_run" {
		t.Fatalf("steps = %v", st)
	}
	contains(t, e.dc.msg(msgID).Content, "🧭 Plan session started", "🧪 dry-run: would comment")
	contains(t, e.dc.msg(p.DiscordMessageID).Content, "🧪 dry-run: would move")
}

func TestPlanLaunchStillRunsWhenFilingFails(t *testing.T) {
	e := newPlanEnv(t)
	e.addItem("t1", "plan garden", taskProp("Plan garden"), "")
	p := e.proposals(e.start().ID)[0]
	e.ap.results[p.ID] = apply.Result{Status: apply.StatusFailed, Steps: []apply.StepResult{{Step: "move", Status: "failed", Error: "HTTP 503"}}}
	msgID, id := e.tapPlan(p)
	e.launchTap(msgID, customID(verbPlanLaunch, id))

	if len(e.pl.launched()) != 1 {
		t.Fatalf("launches = %d", len(e.pl.launched()))
	}
	contains(t, e.dc.msg(p.DiscordMessageID).Content, "move ❌ (HTTP 503)", "failed — tap Retry")
	if st := e.stepStatuses(p.ID); st["launch"] != "ok" {
		t.Fatalf("steps = %v", st)
	}
}

func TestPlanLaunchSkipsFilingForProblemOrNonProposedItems(t *testing.T) {
	e := newPlanEnv(t)
	e.addItem("t1", "plan garden", taskProp("Plan garden"), "project Software already has next: X")
	p := e.proposals(e.start().ID)[0]
	msgID, id := e.tapPlan(p)
	e.launchTap(msgID, customID(verbPlanLaunch, id))
	if len(e.ap.requests()) != 0 || len(e.pl.launched()) != 1 {
		t.Fatalf("applies = %v launches = %d", e.ap.requests(), len(e.pl.launched()))
	}
}

func TestPlanLaunchOfGoneTaskLaunchesWithoutComment(t *testing.T) {
	e := newPlanEnv(t)
	e.addItem("t1", "plan garden", taskProp("Plan garden"), "")
	p := e.proposals(e.start().ID)[0]
	e.ap.results[p.ID] = apply.Result{Status: apply.StatusGone}
	e.ap.gone = true
	delete(e.todo.tasks, "t1")
	msgID, id := e.tapPlan(p)
	e.launchTap(msgID, customID(verbPlanLaunch, id))

	got := e.pl.launched()
	if len(got) != 1 {
		t.Fatalf("launches = %d", len(got))
	}
	contains(t, got[0].Prompt, "plan garden") // falls back to the stored capture
	if st := e.stepStatuses(p.ID); st["launch"] != "ok" || st["comment"] != "" {
		t.Fatalf("steps = %v", st)
	}
	contains(t, e.dc.msg(msgID).Content, "🧭 Plan session started")
}

func TestPlanLaunchCommentFailureIsRecordedAndShown(t *testing.T) {
	e := newPlanEnv(t)
	e.addItem("t1", "big thing", projectProp("Big thing"), "")
	p := e.proposals(e.start().ID)[0]
	e.ap.failure = "HTTP 500"
	msgID, id := e.tapPlan(p)
	e.launchTap(msgID, customID(verbPlanLaunch, id))
	if st := e.stepStatuses(p.ID); st["launch"] != "ok" || st["comment"] != "failed" {
		t.Fatalf("steps = %v", st)
	}
	contains(t, e.dc.msg(msgID).Content, "🧭 Plan session started", "comment failed: HTTP 500")
}

func TestPlanResultOmitsTabZeroAndNeverOffersRetryAfterSuccess(t *testing.T) {
	e := newPlanEnv(t)
	e.pl.result = plansession.LaunchResult{Session: "gtd-review"} // tab number unknown: still a launch
	e.planCommand("write a plan", "/home/u/homelab")
	e.bot.Wait()
	m := e.dc.msg(e.dc.public[0])
	if m.Content != "🧭 Plan session started in /home/u/homelab · tern session gtd-review · https://tern.example\n🛰 The session can message this channel." || len(m.Comps) != 0 {
		t.Fatalf("result = %+v", m)
	}
}

func TestPlanRetryOnlyForRetryableErrors(t *testing.T) {
	cases := []struct {
		name  string
		err   error
		retry bool
	}{
		{"remote", &plansession.RemoteError{Command: "launch", ExitCode: 1, Stderr: "tern: no daemon"}, false},
		{"launcher refusal", &plansession.RemoteError{Command: "launch", ExitCode: 2, Stderr: "dir not allowed"}, false},
		{"dropped after send", &ssh.ExitMissingError{}, false},
		{"not sent", fmt.Errorf("%w: dial: %w", plansession.ErrNotSent, &net.OpError{Op: "dial", Err: errors.New("no route")}), true},
		{"too large", plansession.ErrRequestTooLarge, false},
		{"other", errors.New("template exploded"), false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := newPlanEnv(t)
			e.pl.launchErr = c.err
			e.planCommand("write a plan", "/home/u/homelab")
			e.bot.Wait()
			id := e.dc.public[0]
			m := e.dc.msg(id)
			contains(t, m.Content, "🧭 launch failed: ")
			retry := findButton(m.Comps, verbPlanRetry+":")
			if (retry != "") != c.retry {
				t.Fatalf("retry button = %q, want %v", retry, c.retry)
			}
			if !c.retry {
				return
			}
			// Retry launches again, now successfully, and edits the same message.
			e.pl.mu.Lock()
			e.pl.launchErr = nil
			e.pl.mu.Unlock()
			e.clickIn(m.Channel, id, retry)
			e.bot.Wait()
			if n := len(e.pl.launched()); n != 2 {
				t.Fatalf("launches = %d", n)
			}
			after := e.dc.msg(id)
			contains(t, after.Content, "🧭 Plan session started in /home/u/homelab")
			if len(after.Comps) != 0 {
				t.Fatalf("buttons after a successful retry: %v", buttonLabels(after.Comps))
			}
		})
	}
}

func TestPlanCommandAutocompleteAndValidation(t *testing.T) {
	e := newPlanEnv(t)
	names := func(cs []*discordgo.ApplicationCommandOptionChoice) []string {
		var out []string
		for _, c := range cs {
			out = append(out, c.Value.(string))
		}
		return out
	}
	if got := names(e.autocomplete("")); !slices.Equal(got, e.pl.dirs) {
		t.Fatalf("all = %v", got)
	}
	if got := names(e.autocomplete("GTD")); !slices.Equal(got, []string{"/home/u/projects/gtd-review"}) {
		t.Fatalf("filtered = %v", got)
	}
	if got := e.autocomplete("zzz"); len(got) != 0 {
		t.Fatalf("no match = %v", got)
	}
	many := make([]string, 40)
	for i := range many {
		many[i] = "/p/dir" + strconv.Itoa(i)
	}
	e.bot.mu.Lock()
	e.bot.dirs = many
	e.bot.mu.Unlock()
	if got := e.autocomplete("dir"); len(got) != 25 {
		t.Fatalf("cap = %d", len(got))
	}

	e.planCommand("write a plan", "/etc")
	e.bot.Wait()
	if len(e.pl.launched()) != 0 {
		t.Fatal("launched in an unknown dir")
	}
	contains(t, e.dc.msg(e.dc.public[0]).Content, "unknown directory /etc")
	if last := e.dc.acks[len(e.dc.acks)-1]; last.Data != nil && last.Data.Flags != 0 {
		t.Fatalf("/plan must defer publicly: %+v", e.dc.acks[len(e.dc.acks)-1])
	}

	e.planCommand("write a plan", "/home/u/projects/gtd-review")
	e.bot.Wait()
	got := e.pl.launched()
	if len(got) != 1 || got[0].Dir != "/home/u/projects/gtd-review" || got[0].Title != "write a plan" {
		t.Fatalf("launches = %+v", got)
	}
	contains(t, got[0].Prompt, "write a plan")
	if strings.Contains(got[0].Prompt, "Todoist task") {
		t.Error("a /plan prompt has no task block")
	}
	m := e.dc.msg(e.dc.public[1])
	contains(t, m.Content, "🧭 Plan session started in /home/u/projects/gtd-review · tern session gtd-review, tab 3")
	if l, err := e.st.GetLaunch(context.Background(), 1); err != nil || l.ProposalID != nil || l.Status != store.LaunchLaunched || l.DiscordMessageID != e.dc.public[1] {
		t.Fatalf("launch = %+v, %v", l, err)
	}
}

func TestPlanPromptFitTrimsOldestConversationTurns(t *testing.T) {
	e := newPlanEnv(t)
	tmpl := filepath.Join(t.TempDir(), "p.md")
	if err := os.WriteFile(tmpl, []byte("{{range .Conversation}}{{.Content}}\n{{end}}done"), 0o600); err != nil {
		t.Fatal(err)
	}
	e.bot.cfg.PlanPromptPath = tmpl
	e.addItem("t1", "big thing", projectProp("Big thing"), "")
	p := e.proposals(e.start().ID)[0]
	for _, m := range []string{"OLDEST", "MIDDLE", "NEWEST"} {
		if err := e.st.AddTurn(context.Background(), p.ID, "user", m+strings.Repeat("x", 30_000)); err != nil {
			t.Fatal(err)
		}
	}
	msgID, id := e.tapPlan(p)
	e.launchTap(msgID, customID(verbPlanLaunch, id))

	got := e.pl.launched()
	if len(got) != 1 {
		t.Fatalf("launches = %d (%s)", len(got), e.dc.msg(msgID).Content)
	}
	if strings.Contains(got[0].Prompt, "OLDEST") || !strings.Contains(got[0].Prompt, "MIDDLE") || !strings.Contains(got[0].Prompt, "NEWEST") {
		t.Fatalf("prompt kept the wrong turns (len %d)", len(got[0].Prompt))
	}
}

func TestPlanPromptTemplateErrorFailsLaunchWithoutRetry(t *testing.T) {
	e := newPlanEnv(t)
	e.bot.cfg.PlanPromptPath = filepath.Join(t.TempDir(), "missing.md")
	e.addItem("t1", "big thing", projectProp("Big thing"), "")
	p := e.proposals(e.start().ID)[0]
	msgID, id := e.tapPlan(p)
	e.launchTap(msgID, customID(verbPlanLaunch, id))
	m := e.dc.msg(msgID)
	contains(t, m.Content, "🧭 launch failed: plan prompt template")
	if len(m.Comps) != 0 || len(e.pl.launched()) != 0 {
		t.Fatalf("comps = %v launches = %d", m.Comps, len(e.pl.launched()))
	}
	if st := e.stepStatuses(p.ID); st["launch"] != "failed" {
		t.Fatalf("steps = %v", st)
	}
}

func TestPlanLaunchReadsDirsFreshAndRepostsPickerWhenDirIsGone(t *testing.T) {
	e := newPlanEnv(t)
	e.addItem("t1", "big thing", projectProp("Big thing"), "")
	p := e.proposals(e.start().ID)[0]
	msgID, id := e.tapPlan(p) // dir: /home/u/homelab
	before := e.pl.lists

	e.pl.mu.Lock()
	e.pl.dirs = []string{"/home/u/projects/gtd-review", "/home/u/new"}
	e.pl.mu.Unlock()
	e.launchTap(msgID, customID(verbPlanLaunch, id))
	if e.pl.lists != before+1 || len(e.pl.launched()) != 0 {
		t.Fatalf("lists = %d (was %d), launches = %d", e.pl.lists, before, len(e.pl.launched()))
	}
	m := e.dc.msg(msgID)
	contains(t, m.Content, "🧭 launch failed: /home/u/homelab is not an allowed directory any more")
	menu, ok := findSelect(m.Comps)
	if !ok || findButton(m.Comps, verbPlanRetry) != "" || findButton(m.Comps, verbPlanLaunch+":") == "" {
		t.Fatalf("picker not re-posted: %+v", m.Comps)
	}
	var vals []string
	for _, o := range menu.Options {
		vals = append(vals, o.Value)
		if o.Default {
			t.Errorf("a dir that is gone must not stay selected: %+v", o)
		}
	}
	if !slices.Equal(vals, []string{"/home/u/projects/gtd-review", "/home/u/new"}) {
		t.Fatalf("options = %v", vals)
	}
	if l, _ := e.st.GetLaunch(context.Background(), id); l.Status != store.LaunchFailed {
		t.Fatalf("launch = %+v", l)
	}

	// pick a fresh dir and launch from the same message
	e.clickIn(m.Channel, msgID, customID(verbPlanDir, id), "/home/u/new")
	e.bot.Wait()
	e.launchTap(msgID, customID(verbPlanLaunch, id))
	if got := e.pl.launched(); len(got) != 1 || got[0].Dir != "/home/u/new" {
		t.Fatalf("launches = %+v", got)
	}
}

func TestPlanLaunchListDirsDialErrorIsRetryable(t *testing.T) {
	e := newPlanEnv(t)
	e.addItem("t1", "big thing", projectProp("Big thing"), "")
	p := e.proposals(e.start().ID)[0]
	msgID, id := e.tapPlan(p)
	e.pl.mu.Lock()
	e.pl.listErr = fmt.Errorf("%w: dial: %w", plansession.ErrNotSent, &net.OpError{Op: "dial", Err: errors.New("no route")})
	e.pl.mu.Unlock()
	e.launchTap(msgID, customID(verbPlanLaunch, id))
	retry := findButton(e.dc.msg(msgID).Comps, verbPlanRetry+":")
	if retry == "" || len(e.pl.launched()) != 0 {
		t.Fatalf("retry = %q launches = %d", retry, len(e.pl.launched()))
	}
	e.pl.mu.Lock()
	e.pl.listErr = nil
	e.pl.mu.Unlock()
	e.launchTap(msgID, retry)
	if len(e.pl.launched()) != 1 {
		t.Fatalf("launches after retry = %d", len(e.pl.launched()))
	}
}

func TestLongDirsAreNotOffered(t *testing.T) {
	e := newPlanEnv(t)
	long := "/home/u/" + strings.Repeat("x", 120)
	e.pl.dirs = []string{long, "/home/u/homelab"}
	e.addItem("t1", "big thing", func() proposer.Proposal { p := projectProp("Big thing"); p.PlanDir = &long; return p }(), "")
	e.start()
	for _, dirs := range e.rv.planDirs {
		if !slices.Equal(dirs, []string{"/home/u/homelab"}) {
			t.Fatalf("proposer plan dirs = %v", dirs)
		}
	}
}

func TestNoPlanButtonWhenTheVMHasNoDirs(t *testing.T) {
	e := newPlanEnv(t)
	e.pl.dirs = nil
	e.addItem("t1", "plan garden", taskProp("Plan garden"), "")
	r := e.start()
	if got := buttonLabels(e.dc.msg(e.proposals(r.ID)[0].DiscordMessageID).Comps); slices.Contains(got, "🧭 Plan in omp") {
		t.Fatalf("buttons = %v", got)
	}
}
