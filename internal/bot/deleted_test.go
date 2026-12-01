package bot

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"

	"github.com/mononendev/gtd-review/internal/scheduler"
	"github.com/mononendev/gtd-review/internal/store"
)

func restErr(code int) error {
	return &discordgo.RESTError{Message: &discordgo.APIErrorMessage{Code: code}}
}

// deletedCases are the Discord answers for a review whose thread (thread mode) or header (DM mode) is gone, and
// for other failures.
var deletedCases = []struct {
	name    string
	err     error
	deleted bool
}{
	{"unknown channel", restErr(discordgo.ErrCodeUnknownChannel), true},
	{"unknown message", restErr(discordgo.ErrCodeUnknownMessage), true},
	{"other Discord error", restErr(discordgo.ErrCodeMissingAccess), false},
	{"network error", errors.New("dial tcp: i/o timeout"), false},
}

// deleteInDiscord makes the GET of the open review's thread (or DM header) fail with err.
func (e *env) deleteInDiscord(dm bool, err error) {
	if dm {
		e.dc.messageErr = err
	} else {
		e.dc.channelErr = err
	}
}

func (e *env) openReviewOrFail(t *testing.T) store.Review {
	t.Helper()
	r, ok, err := e.st.OpenReview(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !ok {
		t.Fatal("no open review")
	}
	return r
}

func (e *env) assertClosedSuperseded(t *testing.T, id int64) {
	t.Helper()
	r, err := e.st.GetReview(context.Background(), id)
	if err != nil || r.EndedAt == nil || r.EndReason != store.EndSuperseded {
		t.Fatalf("review %d = %+v err %v; want closed as superseded", id, r, err)
	}
}

func TestReviewCommandStartsANewReviewWhenTheThreadIsGone(t *testing.T) {
	for _, dm := range []bool{false, true} {
		for _, c := range deletedCases {
			e := newEnv(t)
			if dm {
				e = newDMEnv(t)
			}
			e.addItem("t1", "call dentist", taskProp("Call dentist"), "")
			old := e.start()
			e.deleteInDiscord(dm, c.err)
			if dm {
				e.dmCommand(cmdReview)
			} else {
				e.command(testUser, cmdReview)
				e.bot.Wait()
			}
			cur, ok, err := e.st.OpenReview(context.Background())
			if err != nil || !ok {
				t.Fatalf("dm=%v %s: open review: %v %v", dm, c.name, ok, err)
			}
			if c.deleted {
				e.assertClosedSuperseded(t, old.ID)
				if cur.ID == old.ID {
					t.Fatalf("dm=%v %s: the review was not replaced", dm, c.name)
				}
				contains(t, e.dc.lastFollowup(), "Review started: ")
			} else {
				if cur.ID != old.ID {
					t.Fatalf("dm=%v %s: the review was closed on a transient error", dm, c.name)
				}
				contains(t, e.dc.lastFollowup(), "Could not check the open review: ")
			}
		}
	}
}

func TestReviewStatusSaysNoneWhenTheThreadIsGone(t *testing.T) {
	for _, dm := range []bool{false, true} {
		for _, c := range deletedCases {
			e := newEnv(t)
			if dm {
				e = newDMEnv(t)
			}
			e.addItem("t1", "call dentist", taskProp("Call dentist"), "")
			old := e.start()
			e.deleteInDiscord(dm, c.err)
			if dm {
				e.dmCommand(cmdReviewStatus)
			} else {
				e.command(testUser, cmdReviewStatus)
				e.bot.Wait()
			}
			if c.deleted {
				contains(t, e.dc.lastFollowup(), "No open review.")
				e.assertClosedSuperseded(t, old.ID)
			} else {
				contains(t, e.dc.lastFollowup(), "Could not read the review: ")
				if cur := e.openReviewOrFail(t); cur.ID != old.ID {
					t.Fatalf("dm=%v %s: wrong review open", dm, c.name)
				}
			}
		}
	}
}

func TestSchedulerJobsDropAReviewWhoseThreadIsGone(t *testing.T) {
	for _, dm := range []bool{false, true} {
		for _, c := range deletedCases {
			mk := func() *env {
				e := newEnv(t)
				if dm {
					e = newDMEnv(t)
				}
				e.addItem("t1", "call dentist", taskProp("Call dentist"), "")
				return e
			}
			sched := func(e *env) *scheduler.Scheduler {
				s, err := scheduler.New(scheduler.Config{
					Schedule: "30 7 * * *", NudgeSchedule: "0 12 * * *", WeeklySchedule: "0 19 30 2 *", Location: e.bot.cfg.Location,
					Now: time.Now,
				}, e.st)
				if err != nil {
					t.Fatal(err)
				}
				return s
			}
			ctx := context.Background()

			// the nudge skips a review that is gone, and does not close one it merely failed to check
			e := mk()
			old, err := e.bot.StartReview(ctx, store.KindDaily)
			if err != nil {
				t.Fatal(err)
			}
			e.addItem("t2", "buy milk", taskProp("Buy milk"), "")
			if _, err := e.st.InsertProposal(ctx, store.Proposal{ReviewID: old.ID, Kind: store.ProposalInbox, TodoistTaskID: "t9", RawContent: "x"}); err != nil {
				t.Fatal(err)
			}
			sent := len(e.dc.sentOrder)
			e.deleteInDiscord(dm, c.err)
			nerr := sched(e).Nudge(ctx, e.bot)
			if len(e.dc.sentOrder) != sent {
				t.Fatalf("dm=%v %s: nudge posted into a missing or unchecked thread", dm, c.name)
			}
			if c.deleted {
				if nerr != nil {
					t.Fatalf("dm=%v %s: nudge: %v", dm, c.name, nerr)
				}
				e.assertClosedSuperseded(t, old.ID)
			} else {
				if nerr == nil {
					t.Fatalf("dm=%v %s: nudge hid the Discord error", dm, c.name)
				}
				if cur := e.openReviewOrFail(t); cur.ID != old.ID {
					t.Fatalf("dm=%v %s: review closed", dm, c.name)
				}
			}

			// the daily job supersedes the review and starts a new one whatever Discord answers
			e = mk()
			old, err = e.bot.StartReview(ctx, store.KindManual)
			if err != nil {
				t.Fatal(err)
			}
			e.deleteInDiscord(dm, c.err)
			if derr := sched(e).Daily(ctx, e.bot); derr != nil {
				t.Fatalf("dm=%v %s: daily: %v", dm, c.name, derr)
			}
			e.assertClosedSuperseded(t, old.ID)
			if cur := e.openReviewOrFail(t); cur.ID == old.ID || cur.Kind != store.KindDaily {
				t.Fatalf("dm=%v %s: no new daily review: %+v", dm, c.name, cur)
			}
		}
	}
}

func TestReviewLinkIsAFullURLInThreadMode(t *testing.T) {
	e := newEnv(t)
	e.addItem("t1", "call dentist", taskProp("Call dentist"), "")
	r := e.start()
	e.command(testUser, cmdReview)
	e.bot.Wait()
	contains(t, e.dc.lastFollowup(), "A review is already open: https://discord.com/channels/"+testGuild+"/"+r.DiscordThreadID)
}
