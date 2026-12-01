package scheduler

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mononendev/gtd-review/internal/db/dbtest"
	"github.com/mononendev/gtd-review/internal/store"
)

func newYork(t *testing.T) *time.Location {
	t.Helper()
	loc, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatal(err)
	}
	return loc
}

func cfgFor(t *testing.T) Config {
	// The weekly spec never fires (Feb 30), so the daily tests do not depend on the weekday they run on.
	return Config{Schedule: "30 7 * * 1-5", NudgeSchedule: "0 12 * * 1-5", WeeklySchedule: "0 19 30 2 *", Location: newYork(t)}
}

func TestNewParsesGoodSpecs(t *testing.T) {
	if _, err := New(cfgFor(t), nil); err != nil {
		t.Fatal(err)
	}
}

func TestNewFailsFastOnBadSpecs(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*Config)
		want   string
	}{
		{"daily minute out of range", func(c *Config) { c.Schedule = "61 7 * * *" }, `schedule "61 7 * * *"`},
		{"daily words", func(c *Config) { c.Schedule = "every morning" }, `schedule "every morning"`},
		{"daily six fields", func(c *Config) { c.Schedule = "0 30 7 * * 1-5" }, "schedule"},
		{"daily empty", func(c *Config) { c.Schedule = "" }, "schedule"},
		{"nudge bad", func(c *Config) { c.NudgeSchedule = "0 25 * * *" }, `nudge schedule "0 25 * * *"`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cfg := cfgFor(t)
			c.mutate(&cfg)
			_, err := New(cfg, nil)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("err = %v, want it to contain %q", err, c.want)
			}
		})
	}
	cfg := cfgFor(t)
	cfg.Location = nil
	if _, err := New(cfg, nil); err == nil {
		t.Fatal("no time zone accepted")
	}
}

func utc(y int, m time.Month, d, h, min int) time.Time {
	return time.Date(y, m, d, h, min, 0, 0, time.UTC)
}

func TestSchedulesRunInTheConfiguredZone(t *testing.T) {
	s, err := New(cfgFor(t), nil)
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name         string
		from         time.Time
		daily, nudge time.Time
	}{
		// Mon 2026-11-30, EST (UTC-5): 07:30 is 12:30 UTC, 12:00 is 17:00 UTC.
		{"before both", utc(2026, 11, 30, 12, 29), utc(2026, 11, 30, 12, 30), utc(2026, 11, 30, 17, 0)},
		{"between", utc(2026, 11, 30, 12, 31), utc(2026, 12, 1, 12, 30), utc(2026, 11, 30, 17, 0)},
		// Friday evening: both skip the weekend.
		{"weekend", utc(2026, 12, 4, 23, 0), utc(2026, 12, 7, 12, 30), utc(2026, 12, 7, 17, 0)},
		// July, EDT (UTC-4): the same wall clock is an hour earlier in UTC.
		{"summer time", utc(2026, 7, 1, 11, 0), utc(2026, 7, 1, 11, 30), utc(2026, 7, 1, 16, 0)},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			daily, nudge := s.next(JobDaily, c.from), s.next(JobNudge, c.from)
			if !daily.Equal(c.daily) || !nudge.Equal(c.nudge) {
				t.Fatalf("next = %s, %s; want %s, %s", daily.UTC(), nudge.UTC(), c.daily, c.nudge)
			}
		})
	}
}

func TestWeeklyRunsSundayEveningInTheConfiguredZone(t *testing.T) {
	cfg := cfgFor(t)
	cfg.WeeklySchedule = "0 19 * * 0"
	s, err := New(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name       string
		from, want time.Time
	}{
		// Sat 2026-12-05 -> Sun 2026-12-06 19:00 EST = Mon 00:00 UTC.
		{"from a Saturday", utc(2026, 12, 5, 15, 0), utc(2026, 12, 7, 0, 0)},
		// Sun 2027-03-07 19:00 EST has passed; the next Sunday, 03-14, is after the DST change: 19:00 EDT = 23:00 UTC.
		{"across DST", utc(2027, 3, 8, 1, 0), utc(2027, 3, 14, 23, 0)},
		// Sun 2026-10-25 19:00 EDT = 23:00 UTC has passed; Sun 11-01 is after the DST end: 19:00 EST = Mon 00:00 UTC.
		{"across the end of DST", utc(2026, 10, 25, 23, 30), utc(2026, 11, 2, 0, 0)},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := s.next(JobWeekly, c.from); !got.Equal(c.want) {
				t.Fatalf("next = %s, want %s", got.UTC(), c.want)
			}
		})
	}
}

// ---- jobs ----

type fakeReviews struct {
	st *store.Store

	mu    sync.Mutex
	calls []string
	said  []string
	// sayErr fails Remind once when set.
	sayErr error
	// openErr fails OpenReview when set.
	openErr error
	// phases is what PhaseCount returns; 7 when zero.
	phases int
	// warmBlocks makes WarmProposer wait for its context to end.
	warmBlocks bool
	// gone closes the open review as superseded and reports none, like a review whose Discord thread was deleted.
	gone bool
}

func (f *fakeReviews) record(s string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, s)
}

func (f *fakeReviews) OpenReview(ctx context.Context) (store.Review, bool, error) {
	if f.openErr != nil {
		return store.Review{}, false, f.openErr
	}
	if f.gone {
		if r, ok, err := f.st.OpenReview(ctx); err != nil || ok {
			if err == nil {
				_, err = f.st.CloseReview(ctx, r.ID, store.EndSuperseded)
			}
			return store.Review{}, false, err
		}
	}
	return f.st.OpenReview(ctx)
}

func (f *fakeReviews) StartReview(ctx context.Context, kind string) (store.Review, error) {
	f.record("start:" + kind)
	r, err := f.st.StartReview(ctx, kind)
	if err != nil {
		return store.Review{}, err
	}
	return r, f.st.SetReviewThread(ctx, r.ID, fmt.Sprintf("thread-%d", r.ID))
}

func (f *fakeReviews) Supersede(ctx context.Context, id int64) error {
	f.record(fmt.Sprintf("supersede:%d", id))
	_, err := f.st.CloseReview(ctx, id, store.EndSuperseded)
	return err
}

func (f *fakeReviews) WarmProposer(ctx context.Context) error {
	f.record("warm")
	if f.warmBlocks {
		<-ctx.Done()
		return ctx.Err()
	}
	return nil
}

func (f *fakeReviews) PhaseCount(string) int {
	if f.phases != 0 {
		return f.phases
	}
	return 7
}

func (f *fakeReviews) Remind(threadID, text string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.sayErr != nil {
		err := f.sayErr
		f.sayErr = nil
		return err
	}
	f.said = append(f.said, threadID+": "+text)
	return nil
}

type fixture struct {
	t  *testing.T
	st *store.Store
	rv *fakeReviews
	s  *Scheduler
}

func newFixture(t *testing.T, mutate ...func(*Config)) *fixture {
	t.Helper()
	st := store.New(dbtest.New(t))
	cfg := cfgFor(t)
	for _, m := range mutate {
		m(&cfg)
	}
	s, err := New(cfg, st)
	if err != nil {
		t.Fatal(err)
	}
	return &fixture{t: t, st: st, rv: &fakeReviews{st: st}, s: s}
}

func (f *fixture) openReview(kind string) store.Review {
	f.t.Helper()
	r, err := f.rv.StartReview(context.Background(), kind)
	if err != nil {
		f.t.Fatal(err)
	}
	f.rv.calls = nil
	return r
}

func (f *fixture) addItem(reviewID int64, added time.Time) store.Proposal {
	f.t.Helper()
	p, err := f.st.InsertProposal(context.Background(), store.Proposal{
		ReviewID: reviewID, Kind: store.ProposalInbox, TodoistTaskID: fmt.Sprint("t", added.Unix()), RawContent: "x", TaskAddedAt: &added,
	})
	if err != nil {
		f.t.Fatal(err)
	}
	return p
}

func TestDailySupersedesTheOpenReviewThenStarts(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	old := f.openReview(store.KindManual)

	if err := f.s.Daily(ctx, f.rv); err != nil {
		t.Fatal(err)
	}
	if want := []string{fmt.Sprintf("supersede:%d", old.ID), "start:daily"}; !slices.Equal(f.rv.calls, want) {
		t.Fatalf("calls = %v, want %v", f.rv.calls, want)
	}
	got, err := f.st.GetReview(ctx, old.ID)
	if err != nil || got.EndedAt == nil || got.EndReason != store.EndSuperseded {
		t.Fatalf("old review = %+v err %v", got, err)
	}
	cur, ok, err := f.st.OpenReview(ctx)
	if err != nil || !ok || cur.ID == old.ID || cur.Kind != store.KindDaily {
		t.Fatalf("open review = %+v ok %v err %v", cur, ok, err)
	}
}

func TestDailyWithNoOpenReviewJustStarts(t *testing.T) {
	f := newFixture(t)
	if err := f.s.Daily(context.Background(), f.rv); err != nil {
		t.Fatal(err)
	}
	if want := []string{"start:daily"}; !slices.Equal(f.rv.calls, want) {
		t.Fatalf("calls = %v", f.rv.calls)
	}
}

type racingReviews struct{ *fakeReviews }

// StartReview loses a race with a /review that opened a review after the job looked.
func (r racingReviews) StartReview(ctx context.Context, kind string) (store.Review, error) {
	return store.Review{}, store.ErrReviewOpen
}

func TestDailyIgnoresAReviewThatOpenedMeanwhile(t *testing.T) {
	f := newFixture(t)
	if err := f.s.Daily(context.Background(), racingReviews{f.rv}); err != nil {
		t.Fatalf("err = %v", err)
	}
}

func TestDailyReportsAFailedStart(t *testing.T) {
	f := newFixture(t)
	boom := errors.New("boom")
	err := f.s.Daily(context.Background(), failingStart{f.rv, boom})
	if !errors.Is(err, boom) {
		t.Fatalf("err = %v", err)
	}
}

type failingStart struct {
	*fakeReviews
	err error
}

func (r failingStart) StartReview(context.Context, string) (store.Review, error) {
	return store.Review{}, r.err
}

func TestNudgeFiresOnceForAnOpenDailyReview(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	r := f.openReview(store.KindDaily)
	// 2026-11-21 03:00 UTC is 22:00 on the 20th in New York: the date shown is the task's date in TZ.
	f.addItem(r.ID, utc(2026, 11, 21, 3, 0))
	f.addItem(r.ID, utc(2026, 11, 25, 15, 0))

	if err := f.s.Nudge(ctx, f.rv); err != nil {
		t.Fatal(err)
	}
	want := fmt.Sprintf("thread-%d: 2 items still open, oldest from 2026-11-20", r.ID)
	if !slices.Equal(f.rv.said, []string{want}) {
		t.Fatalf("said = %q, want %q", f.rv.said, want)
	}
	got, _ := f.st.GetReview(ctx, r.ID)
	if got.NudgedAt == nil {
		t.Fatal("nudged_at not set")
	}
	for range 3 {
		if err := f.s.Nudge(ctx, f.rv); err != nil {
			t.Fatal(err)
		}
	}
	if len(f.rv.said) != 1 {
		t.Fatalf("nudged %d times: %q", len(f.rv.said), f.rv.said)
	}
}

func TestNudgeSingularItem(t *testing.T) {
	f := newFixture(t)
	r := f.openReview(store.KindDaily)
	f.addItem(r.ID, utc(2026, 11, 25, 15, 0))
	if err := f.s.Nudge(context.Background(), f.rv); err != nil {
		t.Fatal(err)
	}
	if want := fmt.Sprintf("thread-%d: 1 item still open, oldest from 2026-11-25", r.ID); !slices.Equal(f.rv.said, []string{want}) {
		t.Fatalf("said = %q", f.rv.said)
	}
}

func TestNudgeCountsOnlyOpenItemsAndSkipsWhenNoneIsOpen(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	r := f.openReview(store.KindDaily)
	done := f.addItem(r.ID, utc(2026, 11, 1, 15, 0))
	if _, ok, err := f.st.ClaimForApply(ctx, done.ID); err != nil || !ok {
		t.Fatalf("claim: %v %v", ok, err)
	}
	if err := f.st.FinishApply(ctx, done.ID, store.StatusApplied, "filed"); err != nil {
		t.Fatal(err)
	}
	if err := f.s.Nudge(ctx, f.rv); err != nil {
		t.Fatal(err)
	}
	if len(f.rv.said) != 0 {
		t.Fatalf("nudged with no open item: %q", f.rv.said)
	}
	if got, _ := f.st.GetReview(ctx, r.ID); got.NudgedAt != nil {
		t.Fatal("nudged_at set without a nudge")
	}
	// an item opens later (phase 2): the nudge may still fire
	f.addItem(r.ID, utc(2026, 11, 20, 15, 0))
	if err := f.s.Nudge(ctx, f.rv); err != nil {
		t.Fatal(err)
	}
	if len(f.rv.said) != 1 {
		t.Fatalf("said = %q", f.rv.said)
	}
	contains(t, f.rv.said[0], "1 item still open, oldest from 2026-11-20")
}

func TestNudgeSkipsManualReviewsAndReviewsOfAnotherDay(t *testing.T) {
	f := newFixture(t)
	r := f.openReview(store.KindManual)
	f.addItem(r.ID, utc(2026, 11, 20, 15, 0))
	if err := f.s.Nudge(context.Background(), f.rv); err != nil {
		t.Fatal(err)
	}
	if len(f.rv.said) != 0 {
		t.Fatalf("nudged a manual review: %q", f.rv.said)
	}

	// A daily review that started on another day than "today" (the clock is two days ahead).
	late := newFixture(t, func(c *Config) { c.Now = func() time.Time { return time.Now().Add(48 * time.Hour) } })
	r = late.openReview(store.KindDaily)
	late.addItem(r.ID, utc(2026, 11, 20, 15, 0))
	if err := late.s.Nudge(context.Background(), late.rv); err != nil {
		t.Fatal(err)
	}
	if len(late.rv.said) != 0 {
		t.Fatalf("nudged yesterday's review: %q", late.rv.said)
	}
}

func TestNudgeWithoutOpenReviewDoesNothing(t *testing.T) {
	f := newFixture(t)
	if err := f.s.Nudge(context.Background(), f.rv); err != nil || len(f.rv.said) != 0 {
		t.Fatalf("err %v said %q", err, f.rv.said)
	}
}

func TestNudgeSameDayIsJudgedInTheConfiguredZone(t *testing.T) {
	// The review starts "now". 23:30 New York time on the same calendar day (in New York) is still today, even when
	// that moment is already the next day in UTC.
	ny := newYork(t)
	now := time.Now().In(ny)
	endOfDay := time.Date(now.Year(), now.Month(), now.Day(), 23, 30, 0, 0, ny)
	f := newFixture(t, func(c *Config) { c.Now = func() time.Time { return endOfDay } })
	r := f.openReview(store.KindDaily)
	f.addItem(r.ID, utc(2026, 11, 20, 15, 0))
	if err := f.s.Nudge(context.Background(), f.rv); err != nil {
		t.Fatal(err)
	}
	if len(f.rv.said) != 1 {
		t.Fatalf("said = %q", f.rv.said)
	}
}

func TestFailedNudgePostIsRetriedNotRecorded(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	r := f.openReview(store.KindDaily)
	f.addItem(r.ID, utc(2026, 11, 20, 15, 0))
	f.rv.sayErr = errors.New("discord down")
	if err := f.s.Nudge(ctx, f.rv); err == nil {
		t.Fatal("post failure not reported")
	}
	if got, _ := f.st.GetReview(ctx, r.ID); got.NudgedAt != nil {
		t.Fatal("nudged_at set although nothing was posted")
	}
	if err := f.s.Nudge(ctx, f.rv); err != nil || len(f.rv.said) != 1 {
		t.Fatalf("retry: err %v said %q", err, f.rv.said)
	}
}

func contains(t *testing.T, got, want string) {
	t.Helper()
	if !strings.Contains(got, want) {
		t.Errorf("missing %q in %q", want, got)
	}
}

func TestNudgeSurfacesAnOpenReviewError(t *testing.T) {
	f := newFixture(t)
	f.openReview(store.KindDaily)
	boom := errors.New("boom")
	f.rv.openErr = boom
	if err := f.s.Nudge(context.Background(), f.rv); !errors.Is(err, boom) {
		t.Fatalf("nudge err = %v", err)
	}
	if len(f.rv.said) != 0 {
		t.Fatalf("nudged an unchecked review: %q", f.rv.said)
	}
}

func TestDailyIgnoresAFailedDiscordCheck(t *testing.T) {
	f := newFixture(t)
	old := f.openReview(store.KindManual)
	f.rv.openErr = errors.New("boom")
	if err := f.s.Daily(context.Background(), f.rv); err != nil {
		t.Fatal(err)
	}
	if want := []string{fmt.Sprintf("supersede:%d", old.ID), "start:daily"}; !slices.Equal(f.rv.calls, want) {
		t.Fatalf("calls = %v, want %v", f.rv.calls, want)
	}
}

func TestDailyWithAWeeklyReviewOpenOnlyReminds(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	r := f.openReview(store.KindWeekly)
	if err := f.st.SetReviewPhase(ctx, r.ID, 3); err != nil {
		t.Fatal(err)
	}
	f.addItem(r.ID, utc(2026, 11, 20, 15, 0))
	f.addItem(r.ID, utc(2026, 11, 21, 15, 0))

	if err := f.s.Daily(ctx, f.rv); err != nil {
		t.Fatal(err)
	}
	if len(f.rv.calls) != 0 {
		t.Fatalf("calls = %v, want none", f.rv.calls)
	}
	want := fmt.Sprintf("thread-%d: ⏰ Weekly review still open · phase 3 of 7 · 2 open items", r.ID)
	if !slices.Equal(f.rv.said, []string{want}) {
		t.Fatalf("said = %q, want %q", f.rv.said, want)
	}
	if cur, ok, _ := f.st.OpenReview(ctx); !ok || cur.ID != r.ID {
		t.Fatalf("weekly review no longer open: %+v", cur)
	}
}

func TestPesterTextForOneAndNoOpenItems(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	r := f.openReview(store.KindWeekly)
	if err := f.s.Nudge(ctx, f.rv); err != nil {
		t.Fatal(err)
	}
	contains(t, f.rv.said[0], "phase 1 of 7 · no open items, tap Done on the header")
	f.addItem(r.ID, utc(2026, 11, 20, 15, 0))
	if err := f.s.Nudge(ctx, f.rv); err != nil {
		t.Fatal(err)
	}
	contains(t, f.rv.said[1], "phase 1 of 7 · 1 open item")
}

func TestNudgeWithAWeeklyReviewOpenRemindsEveryTime(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	r := f.openReview(store.KindWeekly)
	f.addItem(r.ID, utc(2026, 11, 20, 15, 0))
	for range 3 {
		if err := f.s.Nudge(ctx, f.rv); err != nil {
			t.Fatal(err)
		}
	}
	if len(f.rv.said) != 3 {
		t.Fatalf("said %d times: %q", len(f.rv.said), f.rv.said)
	}
	if got, _ := f.st.GetReview(ctx, r.ID); got.NudgedAt != nil {
		t.Fatal("pester recorded nudged_at")
	}
}

func TestPesterReportsAFailedPost(t *testing.T) {
	f := newFixture(t)
	f.openReview(store.KindWeekly)
	f.rv.sayErr = errors.New("discord down")
	err := f.s.Nudge(context.Background(), f.rv)
	if err == nil || !strings.Contains(err.Error(), "post reminder") {
		t.Fatalf("err = %v", err)
	}
}

func TestDailyOnTheWeeklyDayStartsNothing(t *testing.T) {
	f := newFixture(t, func(c *Config) { c.WeeklySchedule = "0 19 * * *" })
	old := f.openReview(store.KindManual)
	if err := f.s.Daily(context.Background(), f.rv); err != nil {
		t.Fatal(err)
	}
	if len(f.rv.calls) != 0 {
		t.Fatalf("calls = %v, want none", f.rv.calls)
	}
	if cur, ok, _ := f.st.OpenReview(context.Background()); !ok || cur.ID != old.ID {
		t.Fatal("the open review was touched")
	}
}

func TestWeeklySupersedesAnOpenDailyReviewAndStartsWeekly(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	old := f.openReview(store.KindDaily)
	if err := f.s.Weekly(ctx, f.rv); err != nil {
		t.Fatal(err)
	}
	if want := []string{fmt.Sprintf("supersede:%d", old.ID), "start:weekly"}; !slices.Equal(f.rv.calls, want) {
		t.Fatalf("calls = %v, want %v", f.rv.calls, want)
	}
	cur, ok, err := f.st.OpenReview(ctx)
	if err != nil || !ok || cur.Kind != store.KindWeekly || cur.ID == old.ID {
		t.Fatalf("open review = %+v ok %v err %v", cur, ok, err)
	}
}

func TestWeeklyIgnoresAReviewThatOpenedMeanwhile(t *testing.T) {
	f := newFixture(t)
	if err := f.s.Weekly(context.Background(), racingReviews{f.rv}); err != nil {
		t.Fatalf("err = %v", err)
	}
}

func TestWeeklySkipsWhenAWeeklyReviewStartedTodayIsOpen(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	old := f.openReview(store.KindWeekly)
	if err := f.s.Weekly(ctx, f.rv); err != nil {
		t.Fatal(err)
	}
	if len(f.rv.calls) != 0 {
		t.Fatalf("calls = %v, want none", f.rv.calls)
	}
	if cur, ok, _ := f.st.OpenReview(ctx); !ok || cur.ID != old.ID {
		t.Fatal("the open weekly review was touched")
	}
}

func TestWeeklySupersedesLastWeeksWeeklyReview(t *testing.T) {
	week := 7 * 24 * time.Hour
	f := newFixture(t, func(c *Config) { c.Now = func() time.Time { return time.Now().Add(week) } })
	ctx := context.Background()
	old := f.openReview(store.KindWeekly)
	if err := f.s.Weekly(ctx, f.rv); err != nil {
		t.Fatal(err)
	}
	if want := []string{fmt.Sprintf("supersede:%d", old.ID), "start:weekly"}; !slices.Equal(f.rv.calls, want) {
		t.Fatalf("calls = %v, want %v", f.rv.calls, want)
	}
}

func TestWeeklySkipsWhenAWeeklyReviewStartedTodayIsDone(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	r := f.openReview(store.KindWeekly)
	if _, err := f.st.CloseReview(ctx, r.ID, store.EndDone); err != nil {
		t.Fatal(err)
	}
	if err := f.s.Weekly(ctx, f.rv); err != nil {
		t.Fatal(err)
	}
	if len(f.rv.calls) != 0 {
		t.Fatalf("calls = %v, want none", f.rv.calls)
	}
}

func TestWeeklyStartsWhenTodaysWeeklyThreadWasDeleted(t *testing.T) {
	f := newFixture(t)
	f.openReview(store.KindWeekly)
	f.rv.gone = true
	if err := f.s.Weekly(context.Background(), f.rv); err != nil {
		t.Fatal(err)
	}
	if want := []string{"start:weekly"}; !slices.Equal(f.rv.calls, want) {
		t.Fatalf("calls = %v, want %v", f.rv.calls, want)
	}
}

func TestWeeklyIgnoresAFailedDiscordCheck(t *testing.T) {
	f := newFixture(t)
	old := f.openReview(store.KindDaily)
	f.rv.openErr = errors.New("discord down")
	if err := f.s.Weekly(context.Background(), f.rv); err != nil {
		t.Fatal(err)
	}
	if want := []string{fmt.Sprintf("supersede:%d", old.ID), "start:weekly"}; !slices.Equal(f.rv.calls, want) {
		t.Fatalf("calls = %v, want %v", f.rv.calls, want)
	}
}

func warmScheduler(t *testing.T, now func() time.Time) *Scheduler {
	t.Helper()
	s, err := New(Config{Schedule: "30 7 * * 1-5", NudgeSchedule: "0 12 * * 1-5", WeeklySchedule: "0 19 * * 0",
		Location: newYork(t), Now: now}, nil)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestNextWarm(t *testing.T) {
	loc := newYork(t)
	s := warmScheduler(t, nil)
	at := func(day, h, m int) time.Time { return time.Date(2026, 11, day, h, m, 0, 0, loc) }
	cases := []struct {
		name         string
		from         time.Time
		wantAt, slot time.Time
	}{
		{"before the daily lead", at(30, 6, 0), at(30, 7, 20), at(30, 7, 30)},
		{"inside the lead window", at(30, 7, 25), at(30, 7, 20), at(30, 7, 30)},
		{"weekly slot is the next", at(29, 12, 0), at(29, 18, 50), at(29, 19, 0)},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			gotAt, gotSlot := s.nextWarm(c.from)
			if !gotAt.Equal(c.wantAt) || !gotSlot.Equal(c.slot) {
				t.Errorf("nextWarm = %v, %v; want %v, %v", gotAt, gotSlot, c.wantAt, c.slot)
			}
		})
	}
}

func TestWarmLoopWarmsInsideLeadWindowAndStops(t *testing.T) {
	loc := newYork(t)
	now := time.Date(2026, 11, 30, 7, 25, 0, 0, loc)
	s := warmScheduler(t, func() time.Time { return now })
	rv := &fakeReviews{}
	s.Start(context.Background(), rv)
	deadline := time.Now().Add(5 * time.Second)
	for {
		rv.mu.Lock()
		n := len(rv.calls)
		rv.mu.Unlock()
		if n > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("no warm-up inside the lead window")
		}
		time.Sleep(time.Millisecond)
	}
	done := make(chan struct{})
	go func() { s.Stop(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Stop blocked")
	}
	if got := strings.Join(rv.calls, ","); got != "warm" {
		t.Errorf("calls = %q, want one warm-up (the next slot is a day away)", got)
	}
}

func TestStopWithoutStartDoesNotBlock(t *testing.T) {
	s := warmScheduler(t, nil)
	done := make(chan struct{})
	go func() { s.Stop(); s.Stop(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Stop blocked")
	}
}

func TestWarmLoopStopsWithContext(t *testing.T) {
	loc := newYork(t)
	now := time.Date(2026, 11, 30, 8, 0, 0, 0, loc)
	s := warmScheduler(t, func() time.Time { return now })
	ctx, cancel := context.WithCancel(context.Background())
	s.Start(ctx, &fakeReviews{})
	cancel()
	done := make(chan struct{})
	go func() { s.warm.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("warm loop kept running after ctx was cancelled")
	}
	s.Stop()
}

func TestPesterUsesPhaseCount(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	r := f.openReview(store.KindWeekly)
	if err := f.st.SetReviewPhase(ctx, r.ID, 3); err != nil {
		t.Fatal(err)
	}
	f.rv.phases = 5
	if err := f.s.Nudge(ctx, f.rv); err != nil {
		t.Fatal(err)
	}
	contains(t, f.rv.said[0], "phase 3 of 5")
}

func TestStopCancelsABlockedWarmUp(t *testing.T) {
	f := newFixture(t, func(c *Config) {
		slot := time.Date(2026, 11, 30, 7, 30, 0, 0, c.Location)
		c.Now = func() time.Time { return slot.Add(-time.Minute) }
	})
	f.rv.warmBlocks = true
	f.s.Start(context.Background(), f.rv)
	deadline := time.Now().Add(5 * time.Second)
	for {
		f.rv.mu.Lock()
		warmed := slices.Contains(f.rv.calls, "warm")
		f.rv.mu.Unlock()
		if warmed {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("warm-up never started")
		}
		time.Sleep(10 * time.Millisecond)
	}
	done := make(chan struct{})
	go func() { f.s.Stop(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Stop did not return while the warm-up was blocked")
	}
}
