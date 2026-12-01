// Package scheduler runs the two timed jobs of the service: the daily review and the midday nudge. Both schedules are
// cron specs evaluated in the configured time zone.
package scheduler

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/robfig/cron/v3"

	"github.com/mononendev/gtd-review/internal/store"
)

// Store is what the jobs read and write.
type Store interface {
	OpenReview(ctx context.Context) (store.Review, bool, error)
	OpenItemCount(ctx context.Context, reviewID int64) (int, error)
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
}

// Config holds the schedules. Location is the zone both specs are read in.
type Config struct {
	Schedule      string // daily review, 5-field cron
	NudgeSchedule string // nudge, 5-field cron
	Location      *time.Location
	Now           func() time.Time
	Logger        *slog.Logger
}

// Scheduler owns the cron runner.
type Scheduler struct {
	cfg   Config
	st    Store
	cron  *cron.Cron
	log   *slog.Logger
	daily cron.EntryID
	nudge cron.EntryID

	ctx context.Context
	rv  Reviews
}

// New parses both schedules and returns a Scheduler that is not running yet. A bad spec is an error.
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
	s := &Scheduler{cfg: cfg, st: st, log: cfg.Logger}
	s.cron = cron.New(cron.WithLocation(cfg.Location), cron.WithChain(cron.SkipIfStillRunning(cron.DiscardLogger)))
	var err error
	if s.daily, err = s.cron.AddFunc(s.spec(cfg.Schedule), func() { s.run("daily review", s.Daily) }); err != nil {
		return nil, fmt.Errorf("scheduler: schedule %q: %w", cfg.Schedule, err)
	}
	if s.nudge, err = s.cron.AddFunc(s.spec(cfg.NudgeSchedule), func() { s.run("nudge", s.Nudge) }); err != nil {
		return nil, fmt.Errorf("scheduler: nudge schedule %q: %w", cfg.NudgeSchedule, err)
	}
	return s, nil
}

// spec pins the zone into the spec, so the parsed schedule does not depend on the zone of the caller's clock.
func (s *Scheduler) spec(spec string) string {
	return "CRON_TZ=" + s.cfg.Location.String() + " " + spec
}

// Next returns the next daily-review and nudge times after from.
func (s *Scheduler) Next(from time.Time) (daily, nudge time.Time) {
	return s.cron.Entry(s.daily).Schedule.Next(from), s.cron.Entry(s.nudge).Schedule.Next(from)
}

// Start runs the jobs against rv until Stop. ctx is the context the jobs run with.
func (s *Scheduler) Start(ctx context.Context, rv Reviews) {
	s.ctx, s.rv = ctx, rv
	s.cron.Start()
}

// Stop ends the schedule and waits for a running job.
func (s *Scheduler) Stop() { <-s.cron.Stop().Done() }

func (s *Scheduler) run(name string, job func(context.Context, Reviews) error) {
	if err := job(s.ctx, s.rv); err != nil {
		s.log.Error("scheduler: job failed", "job", name, "err", err)
	}
}

// Daily closes the open review as superseded, if there is one, then starts a daily review.
func (s *Scheduler) Daily(ctx context.Context, rv Reviews) error {
	open, ok, err := s.st.OpenReview(ctx)
	if err != nil {
		return fmt.Errorf("read open review: %w", err)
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

// Nudge posts one reminder in the open daily review's thread when it started today and still has open items.
func (s *Scheduler) Nudge(ctx context.Context, rv Reviews) error {
	rev, ok, err := rv.OpenReview(ctx)
	if err != nil {
		return fmt.Errorf("read open review: %w", err)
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
