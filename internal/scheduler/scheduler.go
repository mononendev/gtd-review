// Package scheduler runs the timed jobs of the service: the daily review, the midday nudge and the weekly review. All
// schedules are cron specs evaluated in the configured time zone.
package scheduler

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/robfig/cron/v3"

	"github.com/mononendev/gtd-review/internal/store"
)

// Store is what the jobs read and write.
type Store interface {
	OpenReview(ctx context.Context) (store.Review, bool, error)
	OpenItemCount(ctx context.Context, reviewID int64) (int, error)
	LatestWeeklyStart(ctx context.Context) (time.Time, bool, error)
	OldestOpenItem(ctx context.Context, reviewID int64) (store.Proposal, bool, error)
	SetReviewNudged(ctx context.Context, id int64) error
}

// Reviews is the part of the bot the jobs drive. *bot.Bot implements it.
type Reviews interface {
	// OpenReview returns the open review that still exists in Discord; one whose thread or header was deleted is
	// closed and reported as none. The nudge uses it; the daily job supersedes whatever the store says is open.
	OpenReview(ctx context.Context) (store.Review, bool, error)
	// StartReview opens a review of the given kind and returns once its items are posted.
	StartReview(ctx context.Context, kind string) (store.Review, error)
	// Supersede closes an open review as superseded and removes the buttons of its open items.
	Supersede(ctx context.Context, reviewID int64) error
	// Remind posts a reminder in a review thread.
	Remind(threadID, text string) error
	// WarmProposer loads the review prompt into the proposer's cache; it does nothing for a proposer without a cache.
	WarmProposer(ctx context.Context) error
}

// Config holds the schedules. Location is the zone all specs are read in.
type Config struct {
	Schedule       string // daily review, 5-field cron
	NudgeSchedule  string // nudge, 5-field cron
	WeeklySchedule string // weekly review, 5-field cron
	Location       *time.Location
	Now            func() time.Time
	Logger         *slog.Logger
}

// Job names, as accepted by Next and used in logs and errors.
const (
	JobDaily  = "daily review"
	JobNudge  = "nudge"
	JobWeekly = "weekly review"
)

// Scheduler owns the cron runner.
type Scheduler struct {
	cfg  Config
	st   Store
	cron *cron.Cron
	log  *slog.Logger
	jobs map[string]cron.EntryID

	ctx context.Context
	rv  Reviews

	stop     chan struct{}
	stopOnce sync.Once
	warm     sync.WaitGroup
}

// warmLead is how long before a daily or weekly slot the proposer is warmed.
const warmLead = 10 * time.Minute

// New parses the schedules and returns a Scheduler that is not running yet. A bad spec is an error.
func New(cfg Config, st Store) (*Scheduler, error) {
	if cfg.Location == nil {
		return nil, errors.New("scheduler: no time zone")
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	s := &Scheduler{cfg: cfg, st: st, log: cfg.Logger, jobs: map[string]cron.EntryID{}, stop: make(chan struct{})}
	s.cron = cron.New(cron.WithLocation(cfg.Location), cron.WithChain(cron.SkipIfStillRunning(cron.DiscardLogger)))
	for _, j := range []struct {
		name, spec string
		run        func(context.Context, Reviews) error
	}{
		{JobDaily, cfg.Schedule, s.Daily},
		{JobNudge, cfg.NudgeSchedule, s.Nudge},
		{JobWeekly, cfg.WeeklySchedule, s.Weekly},
	} {
		id, err := s.cron.AddFunc(s.spec(j.spec), func() { s.run(j.name, j.run) })
		if err != nil {
			return nil, fmt.Errorf("scheduler: %s schedule %q: %w", j.name, j.spec, err)
		}
		s.jobs[j.name] = id
	}
	return s, nil
}

// spec pins the zone into the spec, so the parsed schedule does not depend on the zone of the caller's clock.
func (s *Scheduler) spec(spec string) string {
	return "CRON_TZ=" + s.cfg.Location.String() + " " + spec
}

// Next returns the next time job (one of the Job constants) fires after from.
func (s *Scheduler) Next(job string, from time.Time) time.Time {
	return s.cron.Entry(s.jobs[job]).Schedule.Next(from)
}

// nextWarm returns the next warm-up after from: slot is the earlier of the next daily and weekly slots, at is
// warmLead before it. at may be before from when from is inside the lead window.
func (s *Scheduler) nextWarm(from time.Time) (at, slot time.Time) {
	slot = s.Next(JobDaily, from)
	if w := s.Next(JobWeekly, from); slot.IsZero() || (!w.IsZero() && w.Before(slot)) {
		slot = w
	}
	return slot.Add(-warmLead), slot
}

// Start runs the jobs against rv until Stop or until ctx ends. ctx is the context the jobs run with. It also warms the
// proposer warmLead before each daily and weekly slot.
func (s *Scheduler) Start(ctx context.Context, rv Reviews) {
	s.ctx, s.rv = ctx, rv
	s.cron.Start()
	s.warm.Add(1)
	go s.warmLoop()
}

func (s *Scheduler) warmLoop() {
	defer s.warm.Done()
	from := s.cfg.Now()
	for {
		at, slot := s.nextWarm(from)
		if slot.IsZero() {
			return
		}
		t := time.NewTimer(max(0, at.Sub(s.cfg.Now())))
		select {
		case <-s.stop:
			t.Stop()
			return
		case <-s.ctx.Done():
			t.Stop()
			return
		case <-t.C:
		}
		if err := s.rv.WarmProposer(s.ctx); err != nil {
			s.log.Error("scheduler: proposer warm-up failed", "err", err)
		}
		from = slot
	}
}

// Stop ends the schedule and waits for a running job and the warm-up loop.
func (s *Scheduler) Stop() {
	s.stopOnce.Do(func() { close(s.stop) })
	s.warm.Wait()
	<-s.cron.Stop().Done()
}

func (s *Scheduler) run(name string, job func(context.Context, Reviews) error) {
	if err := job(s.ctx, s.rv); err != nil {
		s.log.Error("scheduler: job failed", "job", name, "err", err)
	}
}

// Daily starts a daily review. While a weekly review is open it only reminds in the weekly thread. On a day when
// the weekly job fires it starts nothing: the weekly review replaces the daily one.
func (s *Scheduler) Daily(ctx context.Context, rv Reviews) error {
	open, ok, err := rv.OpenReview(ctx)
	if err != nil {
		// The Discord check failed: fall back to what the store says, so a daily review still starts.
		s.log.Warn("scheduler: could not check the open review in Discord", "err", err)
		open, ok, err = s.st.OpenReview(ctx)
		if err != nil {
			return fmt.Errorf("read open review: %w", err)
		}
	}
	if ok && open.Kind == store.KindWeekly {
		return s.pester(ctx, rv, open)
	}
	if s.weeklyToday(s.cfg.Now()) {
		s.log.Info("scheduler: daily review skipped: weekly review runs today")
		return nil
	}
	if ok {
		s.log.Info("scheduler: superseding the open review", "review_id", open.ID)
		if err := rv.Supersede(ctx, open.ID); err != nil {
			return fmt.Errorf("supersede review %d: %w", open.ID, err)
		}
	}
	_, err = rv.StartReview(ctx, store.KindDaily)
	if errors.Is(err, store.ErrReviewOpen) {
		s.log.Warn("scheduler: a review was started meanwhile; no daily review")
		return nil
	}
	return err
}

// Weekly starts a weekly review, closing the open review of any kind as superseded first. It does nothing when a
// weekly review already started today in the configured zone and was not superseded, open or done, such as a
// /weekly-review run earlier the same day.
func (s *Scheduler) Weekly(ctx context.Context, rv Reviews) error {
	open, ok, err := rv.OpenReview(ctx)
	if err != nil {
		// The Discord check failed: fall back to what the store says, so the weekly review still starts.
		s.log.Warn("scheduler: could not check the open review in Discord", "err", err)
		open, ok, err = s.st.OpenReview(ctx)
		if err != nil {
			return fmt.Errorf("read open review: %w", err)
		}
	}
	last, found, err := s.st.LatestWeeklyStart(ctx)
	if err != nil {
		return fmt.Errorf("read latest weekly review: %w", err)
	}
	loc := s.cfg.Location
	if found && sameDay(last.In(loc), s.cfg.Now().In(loc)) {
		s.log.Info("scheduler: weekly review skipped: one started today")
		return nil
	}
	if ok {
		s.log.Info("scheduler: superseding the open review", "review_id", open.ID)
		if err := rv.Supersede(ctx, open.ID); err != nil {
			return fmt.Errorf("supersede review %d: %w", open.ID, err)
		}
	}
	_, err = rv.StartReview(ctx, store.KindWeekly)
	if errors.Is(err, store.ErrReviewOpen) {
		s.log.Warn("scheduler: a review was started meanwhile; no weekly review")
		return nil
	}
	return err
}

// weeklyToday reports whether the weekly job fires on the calendar day of now, in the configured zone.
func (s *Scheduler) weeklyToday(now time.Time) bool {
	loc := s.cfg.Location
	y, m, d := now.In(loc).Date()
	start := time.Date(y, m, d, 0, 0, 0, 0, loc)
	tomorrow := time.Date(y, m, d+1, 0, 0, 0, 0, loc)
	next := s.Next(JobWeekly, start.Add(-time.Nanosecond))
	return !next.IsZero() && next.Before(tomorrow)
}

// pester reminds in the thread of an open weekly review. It does not record anything: it repeats at every slot.
func (s *Scheduler) pester(ctx context.Context, rv Reviews, rev store.Review) error {
	if rev.DiscordThreadID == "" {
		return nil // the weekly review is still starting; its header is not posted yet
	}
	n, err := s.st.OpenItemCount(ctx, rev.ID)
	if err != nil {
		return fmt.Errorf("count open items: %w", err)
	}
	state := "no open items, tap Done on the header"
	switch n {
	case 0:
	case 1:
		state = "1 open item"
	default:
		state = fmt.Sprintf("%d open items", n)
	}
	text := fmt.Sprintf("⏰ Weekly review still open · phase %d of 7 · %s", rev.Phase, state)
	if err := rv.Remind(rev.DiscordThreadID, text); err != nil {
		return fmt.Errorf("post reminder: %w", err)
	}
	return nil
}

// Nudge posts one reminder in the open daily review's thread when it started today and still has open items.
func (s *Scheduler) Nudge(ctx context.Context, rv Reviews) error {
	rev, ok, err := rv.OpenReview(ctx)
	if err != nil {
		return fmt.Errorf("read open review: %w", err)
	}
	if ok && rev.Kind == store.KindWeekly {
		return s.pester(ctx, rv, rev)
	}
	if !ok || rev.Kind != store.KindDaily || rev.NudgedAt != nil || rev.DiscordThreadID == "" {
		return nil
	}
	loc := s.cfg.Location
	if !sameDay(rev.StartedAt.In(loc), s.cfg.Now().In(loc)) {
		return nil
	}
	n, err := s.st.OpenItemCount(ctx, rev.ID)
	if err != nil {
		return fmt.Errorf("count open items: %w", err)
	}
	if n == 0 {
		return nil
	}
	oldest, ok, err := s.st.OldestOpenItem(ctx, rev.ID)
	if err != nil {
		return fmt.Errorf("find oldest open item: %w", err)
	}
	if !ok {
		return nil // the last item closed meanwhile
	}
	since := oldest.CreatedAt
	if oldest.TaskAddedAt != nil {
		since = *oldest.TaskAddedAt
	}
	noun := "items"
	if n == 1 {
		noun = "item"
	}
	text := fmt.Sprintf("%d %s still open, oldest from %s", n, noun, since.In(loc).Format("2006-01-02"))
	if err := rv.Remind(rev.DiscordThreadID, text); err != nil {
		return fmt.Errorf("post nudge: %w", err)
	}
	if err := s.st.SetReviewNudged(ctx, rev.ID); err != nil {
		return fmt.Errorf("record nudge: %w", err)
	}
	return nil
}

func sameDay(a, b time.Time) bool {
	ay, am, ad := a.Date()
	by, bm, bd := b.Date()
	return ay == by && am == bm && ad == bd
}
