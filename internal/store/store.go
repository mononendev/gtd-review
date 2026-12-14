// Package store holds all bot state in Postgres: reviews, proposals, apply steps, discussion turns, plan launches.
//
// State transitions that guard against double taps (ClaimForApply, ClaimLaunch) are single conditional UPDATEs, so
// exactly one concurrent caller wins. Proposal JSON is kept opaque (json.RawMessage) so this package does not depend
// on internal/proposer.
package store

import (
	"context"
	"encoding/json"
	"errors"
	"sort"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

var (
	// ErrReviewOpen is returned by StartReview when another review has no ended_at.
	ErrReviewOpen = errors.New("a review is already open")
	// ErrAssistRunning is returned when an open assist launch exists for the same Todoist task.
	ErrAssistRunning = errors.New("store: an assist session for this task is already running")
	// ErrNotFound is returned when a row does not exist or is not in a state the call may change.
	ErrNotFound = errors.New("not found")
)

// Review kinds, end reasons, proposal statuses, outcomes, and apply-step statuses.
const (
	KindDaily     = "daily"
	KindManual    = "manual"
	KindWeekly    = "weekly"
	KindBrainDump = "brain_dump" // a /brain-dump session: one phase, the weekly review's brain dump

	ProposalInbox           = "inbox"
	ProposalOverdue         = "overdue"
	ProposalNextCoverage    = "next_coverage"
	ProposalNextMultiple    = "next_multiple"
	ProposalZombie          = "zombie"
	ProposalSomedayList     = "someday_list"
	ProposalSomedayActivate = "someday_activate"
	ProposalSomedayStale    = "someday_stale"
	ProposalWaitingFor      = "waiting_for"
	ProposalNotesCandidate  = "notes_candidate"
	ProposalBrainDump       = "brain_dump"
	ProposalLinkEdit        = "link_edit"   // weekly vault links: edits that need no choice (JSON vault.NoteEdits)
	ProposalDeadLink        = "dead_link"   // weekly vault links: a dead link with no single fix (JSON vault.DeadLink)
	ProposalOrphanNote      = "orphan_note" // weekly vault links: a note with no inbound link (JSON vault.Orphan)
	// ProposalCapture is a vault capture sent to the bot: no review (ReviewID 0, stored NULL) and no Todoist task.
	ProposalCapture = "capture"
	// ProposalAssistResult is the result of an omp assist session: no review (ReviewID 0, stored NULL); JSON assist.Result.
	ProposalAssistResult = "assist_result"

	// OutcomeDiscarded is the outcome of a capture that the user dropped with the trash button.
	OutcomeDiscarded = "discarded"

	OutcomeKept       = "kept"
	OutcomeNextSet    = "next_set"
	OutcomeActivated  = "activated"
	OutcomeResolved   = "resolved"
	OutcomeFollowedUp = "followed_up"
	OutcomeCaptured   = "captured"
	OutcomeSkipped    = "skipped"
	OutcomeLinked     = "linked"
	OutcomeUnlinked   = "unlinked"
	OutcomeAssisted   = "assisted"
	OutcomeActioned   = "actioned" // an approved chat plan wrote something

	// Chat plan statuses.
	ChatPlanAnswered   = "answered"   // a reply with no actions
	ChatPlanPending    = "pending"    // actions waiting for ✅ / ❌
	ChatPlanRunning    = "running"    // claimed by ✅
	ChatPlanDone       = "done"       // applied
	ChatPlanFailed     = "failed"     // apply failed or was refused; Retry works
	ChatPlanCancelled  = "cancelled"  // ❌
	ChatPlanSuperseded = "superseded" // a newer reply, or the item closed

	// Launch kinds: an omp plan session (a project dir, plan mode) or an assist session (legwork for one task).
	LaunchKindPlan   = "plan"
	LaunchKindAssist = "assist"

	// Relay message kinds, as the agents-VM relay sends them.
	RelayPost   = "post"
	RelayAsk    = "ask"
	RelayResult = "result"
	RelayDone   = "done"

	EndDone       = "done"
	EndSuperseded = "superseded"

	StatusProposed   = "proposed"
	StatusApplying   = "applying"
	StatusApplied    = "applied"
	StatusStale      = "stale"
	StatusGone       = "gone"
	StatusFailed     = "failed"
	StatusSuperseded = "superseded"

	StepOK     = "ok"
	StepFailed = "failed"
	StepDryRun = "dry_run"

	LaunchPending   = "pending"
	LaunchLaunching = "launching"
	LaunchLaunched  = "launched"
	LaunchFailed    = "failed"
)

// Store wraps the pool. The methods that finish or close work already done elsewhere (FinishApply, MarkStale, MarkGone,
// RecordApplyStep, CloseItem, CloseReview, FinishLaunch, SetReviewPhase, MarkWrapped, DropProposal, FailInterrupted)
// ignore cancellation of their context, bounded by finalizeTimeout, so a shutdown cannot leave a row half-finished.
// Callers pass their own context.
type Store struct {
	pool *pgxpool.Pool
}

// finalizeTimeout bounds a finalizing write that runs after its caller's context was cancelled.
const finalizeTimeout = 10 * time.Second

// detach returns a context that ignores cancellation of ctx but ends after finalizeTimeout.
func detach(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), finalizeTimeout)
}

// openStatuses is the SQL set of statuses of an item still awaiting the user.
const openStatuses = "('proposed','applying','failed')"

// found maps ErrNotFound to ok=false with no error.
func found[T any](v T, err error) (T, bool, error) {
	if errors.Is(err, ErrNotFound) {
		var zero T
		return zero, false, nil
	}
	return v, err == nil, err
}

// execOne runs a statement that must change exactly the row it names; no row changed is ErrNotFound.
func (s *Store) execOne(ctx context.Context, sql string, args ...any) error {
	tag, err := s.pool.Exec(ctx, sql, args...)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// New returns a Store on pool.
func New(pool *pgxpool.Pool) *Store { return &Store{pool: pool} }

// Review is one review thread. Empty strings stand for NULL text columns.
type Review struct {
	ID                int64
	Kind              string
	StartedAt         time.Time
	EndedAt           *time.Time
	EndReason         string
	DiscordThreadID   string
	HeaderMessageID   string
	Phase             int
	DiscussProposalID *int64
	NudgedAt          *time.Time
}

// Proposal is one item of a review. Proposal holds the proposer's JSON (nil when none). Empty strings stand for NULL.
// A ReviewID of 0 stands for NULL: only a capture (Kind ProposalCapture) has none.
type Proposal struct {
	ID               int64
	ReviewID         int64
	Kind             string
	TodoistTaskID    string
	TodoistProjectID string
	RawContent       string
	// TaskContent is the Todoist task's current content; empty on rows from before it was stored.
	TaskContent string
	// TaskTree is the todoist.Lineage JSON of the row's task; nil when the task has no open ancestor or subtask.
	TaskTree         json.RawMessage
	Fingerprint      string
	Proposal         json.RawMessage
	Problem          string
	Status           string
	Outcome          string
	DiscordMessageID string
	// TaskAddedAt is the Todoist task's added_at; nil when unknown.
	TaskAddedAt *time.Time
	CreatedAt   time.Time
	UpdatedAt   time.Time
}

// ApplyStep is one recorded step of an apply. Seq is assigned by RecordApplyStep.
type ApplyStep struct {
	ID                   int64
	ProposalID           int64
	Seq                  int
	Step                 string
	Status               string
	Error                string
	TaskFingerprintAfter string
	// Detail identifies what a step wrote (for write_note: mode and path), so a retry can tell a repeated write.
	Detail string
	At     time.Time
}

// ChatPlan is the bot's answer to one reply on a review item and the actions it proposes. Empty strings stand for
// NULL text columns.
type ChatPlan struct {
	ID, ProposalID     int64
	UserMessage, Reply string
	Body               string            // the Discord message text without status lines
	Actions            json.RawMessage   // []proposer.ChatAction
	TaskFingerprints   map[string]string // task ID → todoist.Fingerprint when the plan was made
	Status             string
	DiscordMessageID   string
	CreatedAt          time.Time
	UpdatedAt          time.Time
}

// Turn is one message of an item's discussion.
type Turn struct {
	ID         int64
	ProposalID int64
	Role       string
	Content    string
	At         time.Time
}

// Launch is one omp session launch (plan or assist). ProposalID and ReviewID are nil for a launch with no item.
// RelayOpen is true while the session's relay is polled; RelaySeenAt is the last relay activity.
type Launch struct {
	ID               int64
	ProposalID       *int64
	ReviewID         *int64
	Request          string
	Dir              string
	Status           string
	Error            string
	TernSession      string
	TernTabNumber    int
	DiscordMessageID string
	CreatedAt        time.Time
	LaunchedAt       *time.Time
	Kind             string
	TodoistTaskID    string
	DiscordChannelID string
	RelayOpen        bool
	RelaySeenAt      *time.Time
	Files            []string // paths of uploaded files on the agents VM
}

// ---- reviews ----

const reviewCols = `id, kind, started_at, ended_at, coalesce(end_reason,''), coalesce(discord_thread_id,''),
	coalesce(header_message_id,''), phase, discuss_proposal_id, nudged_at`

func scanReview(row pgx.Row) (Review, error) {
	var r Review
	err := row.Scan(&r.ID, &r.Kind, &r.StartedAt, &r.EndedAt, &r.EndReason, &r.DiscordThreadID,
		&r.HeaderMessageID, &r.Phase, &r.DiscussProposalID, &r.NudgedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return r, ErrNotFound
	}
	return r, err
}

// StartReview inserts an open review. It returns ErrReviewOpen when one is already open.
func (s *Store) StartReview(ctx context.Context, kind string) (Review, error) {
	r, err := scanReview(s.pool.QueryRow(ctx, `insert into reviews (kind) values ($1) returning `+reviewCols, kind))
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23505" && pgErr.ConstraintName == "reviews_one_open" {
		return Review{}, ErrReviewOpen
	}
	return r, err
}

// OpenReview returns the open review; ok is false when none is open.
func (s *Store) OpenReview(ctx context.Context) (Review, bool, error) {
	return found(scanReview(s.pool.QueryRow(ctx, `select `+reviewCols+` from reviews where ended_at is null`)))
}

// LastReview returns the most recently started review; ok is false when there is none.
func (s *Store) LastReview(ctx context.Context) (Review, bool, error) {
	return found(scanReview(s.pool.QueryRow(ctx, `select `+reviewCols+` from reviews order by id desc limit 1`)))
}

// LatestWeeklyStart returns when the latest weekly review that was not superseded started (open or done); ok is false
// when there is none. A weekly review that was superseded, such as one whose Discord thread was deleted, does not count.
func (s *Store) LatestWeeklyStart(ctx context.Context) (t time.Time, ok bool, err error) {
	var at *time.Time
	err = s.pool.QueryRow(ctx, `select max(started_at) from reviews
		where kind = 'weekly' and (ended_at is null or end_reason is distinct from 'superseded')`).Scan(&at)
	if err != nil || at == nil {
		return time.Time{}, false, err
	}
	return *at, true, nil
}

// GetReview returns one review or ErrNotFound.
func (s *Store) GetReview(ctx context.Context, id int64) (Review, error) {
	return scanReview(s.pool.QueryRow(ctx, `select `+reviewCols+` from reviews where id = $1`, id))
}

// CloseReview ends an open review with reason ("done" or "superseded") and moves its proposed and failed items to
// superseded. It returns those items so the caller can remove their buttons. A review that is not open is ErrNotFound.
func (s *Store) CloseReview(ctx context.Context, id int64, reason string) ([]Proposal, error) {
	ctx, cancel := detach(ctx)
	defer cancel()
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	tag, err := tx.Exec(ctx, `update reviews set ended_at = now(), end_reason = $2 where id = $1 and ended_at is null`, id, reason)
	if err != nil {
		return nil, err
	}
	if tag.RowsAffected() == 0 {
		return nil, ErrNotFound
	}
	rows, err := tx.Query(ctx, `update proposals set status = 'superseded', updated_at = now()
		where review_id = $1 and status in ('proposed','failed') returning `+proposalCols, id)
	if err != nil {
		return nil, err
	}
	out, err := collectProposals(rows)
	if err != nil {
		return nil, err
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return out, nil
}

func (s *Store) setReview(ctx context.Context, id int64, set string, args ...any) error {
	return s.execOne(ctx, `update reviews set `+set+` where id = $1`, append([]any{id}, args...)...)
}

// SetReviewThread stores the Discord thread ID.
func (s *Store) SetReviewThread(ctx context.Context, id int64, threadID string) error {
	return s.setReview(ctx, id, `discord_thread_id = $2`, threadID)
}

// SetReviewHeaderMessage stores the header message ID.
func (s *Store) SetReviewHeaderMessage(ctx context.Context, id int64, messageID string) error {
	return s.setReview(ctx, id, `header_message_id = $2`, messageID)
}

// SetReviewPhase sets the review's current phase; the bot owns the range (the database only requires phase >= 1).
func (s *Store) SetReviewPhase(ctx context.Context, id int64, phase int) error {
	ctx, cancel := detach(ctx)
	defer cancel()
	return s.setReview(ctx, id, `phase = $2`, phase)
}

// SetDiscussProposal sets the item the next thread message revises; nil clears it.
func (s *Store) SetDiscussProposal(ctx context.Context, id int64, proposalID *int64) error {
	return s.setReview(ctx, id, `discuss_proposal_id = $2`, proposalID)
}

// TakeDiscussProposal atomically clears the review's discuss pointer and returns its previous value; ok is false when
// it was not set.
func (s *Store) TakeDiscussProposal(ctx context.Context, reviewID int64) (id int64, ok bool, err error) {
	err = s.pool.QueryRow(ctx, `with old as (select id, discuss_proposal_id from reviews where id = $1 for update),
		upd as (update reviews set discuss_proposal_id = null
			where id = $1 and discuss_proposal_id is not null returning id)
		select old.discuss_proposal_id from old join upd on upd.id = old.id`, reviewID).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, false, nil
	}
	return id, err == nil, err
}

// MarkWrapped records that the wrap-up was posted. ok is false when it was already recorded.
func (s *Store) MarkWrapped(ctx context.Context, id int64) (ok bool, err error) {
	ctx, cancel := detach(ctx)
	defer cancel()
	tag, err := s.pool.Exec(ctx, `update reviews set wrapped_at = now() where id = $1 and wrapped_at is null`, id)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() == 1, nil
}

// SetReviewNudged records that the reminder was posted.
func (s *Store) SetReviewNudged(ctx context.Context, id int64) error {
	return s.setReview(ctx, id, `nudged_at = now()`)
}

// ---- proposals ----

const proposalCols = `id, coalesce(review_id,0), kind, coalesce(todoist_task_id,''), coalesce(todoist_project_id,''), raw_content, coalesce(task_content,''), task_tree,
	coalesce(fingerprint,''), proposal, coalesce(problem,''), status, coalesce(outcome,''),
	coalesce(discord_message_id,''), task_added_at, created_at, updated_at`

func scanProposal(row pgx.Row) (Proposal, error) {
	var p Proposal
	err := row.Scan(&p.ID, &p.ReviewID, &p.Kind, &p.TodoistTaskID, &p.TodoistProjectID, &p.RawContent, &p.TaskContent, &p.TaskTree,
		&p.Fingerprint, &p.Proposal, &p.Problem, &p.Status, &p.Outcome, &p.DiscordMessageID, &p.TaskAddedAt, &p.CreatedAt, &p.UpdatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return p, ErrNotFound
	}
	return p, err
}

func collectProposals(rows pgx.Rows) ([]Proposal, error) {
	defer rows.Close()
	var out []Proposal
	for rows.Next() {
		p, err := scanProposal(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// nullText maps "" to NULL.
func nullText(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// nullID maps 0 to NULL.
func nullID(id int64) any {
	if id == 0 {
		return nil
	}
	return id
}

// nullJSON maps empty JSON to NULL.
func nullJSON(j json.RawMessage) any {
	if len(j) == 0 {
		return nil
	}
	return []byte(j)
}

// InsertProposal inserts p (ID and timestamps ignored). An empty Status means "proposed". A task row with no
// TaskContent stores RawContent as its task content. A row of a review belongs to the review's current phase.
func (s *Store) InsertProposal(ctx context.Context, p Proposal) (Proposal, error) {
	if p.Status == "" {
		p.Status = StatusProposed
	}
	if p.TodoistTaskID != "" && p.TaskContent == "" {
		p.TaskContent = p.RawContent
	}
	return scanProposal(s.pool.QueryRow(ctx, `insert into proposals
		(review_id, kind, todoist_task_id, todoist_project_id, raw_content, fingerprint, proposal, problem, status, outcome, discord_message_id, task_added_at, task_content, task_tree, phase)
		values ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14, (select phase from reviews where id = $1)) returning `+proposalCols,
		nullID(p.ReviewID), p.Kind, nullText(p.TodoistTaskID), nullText(p.TodoistProjectID), p.RawContent, nullText(p.Fingerprint),
		nullJSON(p.Proposal), nullText(p.Problem), p.Status, nullText(p.Outcome), nullText(p.DiscordMessageID), p.TaskAddedAt, nullText(p.TaskContent),
		nullJSON(p.TaskTree)))
}

// GetProposal returns one proposal or ErrNotFound.
func (s *Store) GetProposal(ctx context.Context, id int64) (Proposal, error) {
	return scanProposal(s.pool.QueryRow(ctx, `select `+proposalCols+` from proposals where id = $1`, id))
}

// ProposalByMessage returns the newest non-stale proposal shown in a Discord message, or ErrNotFound.
func (s *Store) ProposalByMessage(ctx context.Context, messageID string) (Proposal, error) {
	return scanProposal(s.pool.QueryRow(ctx, `select `+proposalCols+` from proposals
		where discord_message_id = $1 and status <> 'stale' order by id desc limit 1`, messageID))
}

// OpenCaptures returns the captures still awaiting the user (proposed, applying or failed), oldest first.
func (s *Store) OpenCaptures(ctx context.Context) ([]Proposal, error) {
	rows, err := s.pool.Query(ctx, `select `+proposalCols+` from proposals
		where kind = 'capture' and status in `+openStatuses+` order by id`)
	if err != nil {
		return nil, err
	}
	return collectProposals(rows)
}

// ProposalsByReview returns every proposal of a review in insertion order, stale rows included.
func (s *Store) ProposalsByReview(ctx context.Context, reviewID int64) ([]Proposal, error) {
	rows, err := s.pool.Query(ctx, `select `+proposalCols+` from proposals where review_id = $1 order by id`, reviewID)
	if err != nil {
		return nil, err
	}
	return collectProposals(rows)
}

// SetProposalMessage stores the Discord message ID of an item.
func (s *Store) SetProposalMessage(ctx context.Context, id int64, messageID string) error {
	return s.setProposal(ctx, id, `discord_message_id = $2`, ``, messageID)
}

// UpdateProposal replaces the proposal JSON and problem text after a revision. Only proposed or failed items change;
// any other state is ErrNotFound.
func (s *Store) UpdateProposal(ctx context.Context, id int64, proposal json.RawMessage, problem string) error {
	return s.setProposal(ctx, id, `proposal = $2, problem = $3`, ` and status in ('proposed','failed')`, nullJSON(proposal), nullText(problem))
}

func (s *Store) setProposal(ctx context.Context, id int64, set, cond string, args ...any) error {
	return s.execOne(ctx, `update proposals set `+set+`, updated_at = now() where id = $1`+cond, append([]any{id}, args...)...)
}

// DropProposal deletes a proposed item that was never shown in Discord. Any other row is ErrNotFound.
func (s *Store) DropProposal(ctx context.Context, id int64) error {
	ctx, cancel := detach(ctx)
	defer cancel()
	return s.execOne(ctx, `delete from proposals where id = $1 and status = 'proposed' and discord_message_id is null`, id)
}

// FailInterrupted ends the work a restart cut off: applies still applying become failed (Retry works), launches
// still launching become failed with a note to check Tern first. A pending assist launch is claimed right after its
// insert, so one that is still pending was cut off too; it becomes failed, or it would block the task's next assist.
// It returns how many of each.
func (s *Store) FailInterrupted(ctx context.Context) (applies, launches int64, err error) {
	ctx, cancel := detach(ctx)
	defer cancel()
	tag, err := s.pool.Exec(ctx, `update proposals set status = 'failed', updated_at = now() where status = 'applying'`)
	if err != nil {
		return 0, 0, err
	}
	applies = tag.RowsAffected()
	// A running chat plan was cut off with its apply; the plan message offers Retry again.
	if _, err = s.pool.Exec(ctx, `update chat_plans set status = 'failed', updated_at = now() where status = 'running'`); err != nil {
		return applies, 0, err
	}
	tag, err = s.pool.Exec(ctx, `update plan_launches set status = 'failed',
		error = 'interrupted by a restart; check Tern before launching again'
		where status = 'launching' or (status = 'pending' and kind = 'assist')`)
	if err != nil {
		return applies, 0, err
	}
	return applies, tag.RowsAffected(), nil
}

// ClaimForApply moves a proposed or failed item to applying. ok is false when it was in another state: the tap is a
// duplicate and the caller does nothing.
func (s *Store) ClaimForApply(ctx context.Context, id int64) (Proposal, bool, error) {
	return found(scanProposal(s.pool.QueryRow(ctx, `update proposals set status = 'applying', updated_at = now()
		where id = $1 and status in ('proposed','failed') returning `+proposalCols, id)))
}

// CloseItem closes a proposed or failed item with no Todoist write (Keep, Still blocked, Skip, list done). An empty
// outcome is stored as NULL. ok is false when the item was in another state: the tap is a duplicate.
func (s *Store) CloseItem(ctx context.Context, id int64, outcome string) (Proposal, bool, error) {
	ctx, cancel := detach(ctx)
	defer cancel()
	return found(scanProposal(s.pool.QueryRow(ctx, `update proposals set status = 'applied', outcome = $2, updated_at = now()
		where id = $1 and status in ('proposed','failed') returning `+proposalCols, id, nullText(outcome))))
}

// FinishApply ends an apply: status is applied or failed (or another terminal status), outcome may be empty.
// The row must be applying. A failure on an item whose review has since closed is stored as superseded, because
// nobody can retry it.
func (s *Store) FinishApply(ctx context.Context, id int64, status, outcome string) error {
	ctx, cancel := detach(ctx)
	defer cancel()
	return s.execOne(ctx, `update proposals p set outcome = $3, updated_at = now(),
		status = case when $2::text = 'failed' and exists (select 1 from reviews r where r.id = p.review_id and r.ended_at is not null)
			then 'superseded' else $2::text end
		where p.id = $1 and p.status = 'applying'`, id, status, nullText(outcome))
}

// MarkStale marks an in-flight item stale and inserts a new proposed row for the changed task with the same review,
// phase, kind, task, raw content, task_added_at and Discord message. The new row carries newTaskContent, newTaskTree, newProposal
// and problem. The review's discuss pointer and the item's turns move to the new row. It returns the new row.
func (s *Store) MarkStale(ctx context.Context, id int64, newFingerprint, newTaskContent string, newTaskTree, newProposal json.RawMessage, problem string) (Proposal, error) {
	ctx, cancel := detach(ctx)
	defer cancel()
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return Proposal{}, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	old, err := scanProposal(tx.QueryRow(ctx, `update proposals set status = 'stale', updated_at = now()
		where id = $1 and status in `+openStatuses+` returning `+proposalCols, id))
	if err != nil {
		return Proposal{}, err
	}
	np, err := scanProposal(tx.QueryRow(ctx, `insert into proposals
		(review_id, kind, todoist_task_id, todoist_project_id, raw_content, fingerprint, proposal, problem, discord_message_id, task_added_at, task_content, task_tree, phase)
		values ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12, (select phase from proposals where id = $13)) returning `+proposalCols,
		nullID(old.ReviewID), old.Kind, nullText(old.TodoistTaskID), nullText(old.TodoistProjectID), old.RawContent,
		nullText(newFingerprint), nullJSON(newProposal), nullText(problem), nullText(old.DiscordMessageID), old.TaskAddedAt, nullText(newTaskContent),
		nullJSON(newTaskTree), id))
	if err != nil {
		return Proposal{}, err
	}
	if _, err := tx.Exec(ctx, `update reviews set discuss_proposal_id = $2 where id = $3 and discuss_proposal_id = $1`, id, np.ID, old.ReviewID); err != nil {
		return Proposal{}, err
	}
	if _, err := tx.Exec(ctx, `update turns set proposal_id = $2 where proposal_id = $1`, id, np.ID); err != nil {
		return Proposal{}, err
	}
	if _, err := tx.Exec(ctx, `update chat_plans set proposal_id = $2 where proposal_id = $1`, id, np.ID); err != nil {
		return Proposal{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return Proposal{}, err
	}
	return np, nil
}

// MarkGone marks an in-flight item gone (task completed, deleted, or 404).
func (s *Store) MarkGone(ctx context.Context, id int64) error {
	ctx, cancel := detach(ctx)
	defer cancel()
	return s.execOne(ctx, `update proposals set status = 'gone', updated_at = now()
		where id = $1 and status in `+openStatuses, id)
}

// OpenItemCount counts items still awaiting the user: proposed, applying, or failed.
func (s *Store) OpenItemCount(ctx context.Context, reviewID int64) (int, error) {
	var n int
	err := s.pool.QueryRow(ctx, `select count(*) from proposals
		where review_id = $1 and status in `+openStatuses, reviewID).Scan(&n)
	return n, err
}

// OpenPhaseItemCount counts the open items (see OpenItemCount) that were posted in one phase of a review.
func (s *Store) OpenPhaseItemCount(ctx context.Context, reviewID int64, phase int) (int, error) {
	var n int
	err := s.pool.QueryRow(ctx, `select count(*) from proposals
		where review_id = $1 and phase = $2 and status in `+openStatuses, reviewID, phase).Scan(&n)
	return n, err
}

// OldestOpenItem returns the open item whose task was added first (else created first); ok is false when none is open.
func (s *Store) OldestOpenItem(ctx context.Context, reviewID int64) (Proposal, bool, error) {
	return found(scanProposal(s.pool.QueryRow(ctx, `select `+proposalCols+` from proposals
		where review_id = $1 and status in `+openStatuses+` order by coalesce(task_added_at, created_at), id limit 1`, reviewID)))
}

// OutcomeCounts counts applied items by outcome (see the Outcome constants; captures belong to no review and are not counted).
func (s *Store) OutcomeCounts(ctx context.Context, reviewID int64) (map[string]int, error) {
	rows, err := s.pool.Query(ctx, `select outcome, count(*) from proposals
		where review_id = $1 and status = 'applied' and outcome is not null group by outcome`, reviewID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int{}
	for rows.Next() {
		var k string
		var n int
		if err := rows.Scan(&k, &n); err != nil {
			return nil, err
		}
		out[k] = n
	}
	return out, rows.Err()
}

// ---- apply steps ----

// RecordApplyStep appends a step to the proposal's list; ProposalID, Step and Status are required, Seq is assigned.
// Allocation runs under a row lock on the proposal, so concurrent writers get distinct seq values.
func (s *Store) RecordApplyStep(ctx context.Context, st ApplyStep) (ApplyStep, error) {
	ctx, cancel := detach(ctx)
	defer cancel()
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return ApplyStep{}, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	var lock int64
	if err := tx.QueryRow(ctx, `select id from proposals where id = $1 for update`, st.ProposalID).Scan(&lock); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return ApplyStep{}, ErrNotFound
		}
		return ApplyStep{}, err
	}
	err = tx.QueryRow(ctx, `insert into apply_steps (proposal_id, seq, step, status, error, task_fingerprint_after, detail)
		values ($1, (select coalesce(max(seq),0)+1 from apply_steps where proposal_id = $1), $2, $3, $4, $5, $6)
		returning id, seq, at`,
		st.ProposalID, st.Step, st.Status, nullText(st.Error), nullText(st.TaskFingerprintAfter), nullText(st.Detail)).Scan(&st.ID, &st.Seq, &st.At)
	if err != nil {
		return ApplyStep{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return ApplyStep{}, err
	}
	return st, nil
}

// ApplySteps returns the steps of a proposal in order.
func (s *Store) ApplySteps(ctx context.Context, proposalID int64) ([]ApplyStep, error) {
	rows, err := s.pool.Query(ctx, `select id, proposal_id, seq, step, status, coalesce(error,''),
		coalesce(task_fingerprint_after,''), coalesce(detail,''), at from apply_steps where proposal_id = $1 order by seq, id`, proposalID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ApplyStep
	for rows.Next() {
		var st ApplyStep
		if err := rows.Scan(&st.ID, &st.ProposalID, &st.Seq, &st.Step, &st.Status, &st.Error, &st.TaskFingerprintAfter, &st.Detail, &st.At); err != nil {
			return nil, err
		}
		out = append(out, st)
	}
	return out, rows.Err()
}

// LastFingerprint is the fingerprint a Retry must match: the one after the latest ok step that recorded one, else the
// proposal's own.
func (s *Store) LastFingerprint(ctx context.Context, proposalID int64) (string, error) {
	var fp string
	err := s.pool.QueryRow(ctx, `select coalesce(
		(select task_fingerprint_after from apply_steps
			where proposal_id = $1 and status = 'ok' and task_fingerprint_after is not null order by seq desc, id desc limit 1),
		(select fingerprint from proposals where id = $1), '')`, proposalID).Scan(&fp)
	return fp, err
}

// ---- turns ----

// AddTurn appends a discussion message (role "user" or "assistant").
func (s *Store) AddTurn(ctx context.Context, proposalID int64, role, content string) error {
	_, err := s.pool.Exec(ctx, `insert into turns (proposal_id, role, content) values ($1,$2,$3)`, proposalID, role, content)
	return err
}

// Turns returns an item's discussion, oldest first.
func (s *Store) Turns(ctx context.Context, proposalID int64) ([]Turn, error) {
	rows, err := s.pool.Query(ctx, `select id, proposal_id, role, content, at from turns where proposal_id = $1 order by id`, proposalID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Turn
	for rows.Next() {
		var t Turn
		if err := rows.Scan(&t.ID, &t.ProposalID, &t.Role, &t.Content, &t.At); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// ---- chat plans ----

const chatPlanCols = `id, proposal_id, user_message, reply, body, actions, task_fingerprints, status,
	coalesce(discord_message_id,''), created_at, updated_at`

func scanChatPlan(row pgx.Row) (ChatPlan, error) {
	var p ChatPlan
	err := row.Scan(&p.ID, &p.ProposalID, &p.UserMessage, &p.Reply, &p.Body, &p.Actions, &p.TaskFingerprints, &p.Status,
		&p.DiscordMessageID, &p.CreatedAt, &p.UpdatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return p, ErrNotFound
	}
	return p, err
}

// InsertChatPlan inserts a plan from the fields p.ProposalID, UserMessage, Reply, Body, Actions (nil is []),
// TaskFingerprints (nil is {}), Status and DiscordMessageID.
func (s *Store) InsertChatPlan(ctx context.Context, p ChatPlan) (ChatPlan, error) {
	if len(p.Actions) == 0 {
		p.Actions = json.RawMessage(`[]`)
	}
	if p.TaskFingerprints == nil {
		p.TaskFingerprints = map[string]string{}
	}
	return scanChatPlan(s.pool.QueryRow(ctx, `insert into chat_plans
		(proposal_id, user_message, reply, body, actions, task_fingerprints, status, discord_message_id)
		values ($1,$2,$3,$4,$5,$6,$7,$8) returning `+chatPlanCols,
		p.ProposalID, p.UserMessage, p.Reply, p.Body, p.Actions, p.TaskFingerprints, p.Status, nullText(p.DiscordMessageID)))
}

// GetChatPlan returns one plan or ErrNotFound.
func (s *Store) GetChatPlan(ctx context.Context, id int64) (ChatPlan, error) {
	return scanChatPlan(s.pool.QueryRow(ctx, `select `+chatPlanCols+` from chat_plans where id = $1`, id))
}

// ChatPlanByMessage returns the plan shown in a Discord message, or ErrNotFound.
func (s *Store) ChatPlanByMessage(ctx context.Context, discordMessageID string) (ChatPlan, error) {
	return scanChatPlan(s.pool.QueryRow(ctx, `select `+chatPlanCols+` from chat_plans where discord_message_id = $1`, discordMessageID))
}

// ChatPlans returns an item's plans, oldest first.
func (s *Store) ChatPlans(ctx context.Context, proposalID int64) ([]ChatPlan, error) {
	rows, err := s.pool.Query(ctx, `select `+chatPlanCols+` from chat_plans where proposal_id = $1 order by id`, proposalID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ChatPlan
	for rows.Next() {
		p, err := scanChatPlan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// SetChatPlanMessage records the Discord message that shows the plan.
func (s *Store) SetChatPlanMessage(ctx context.Context, id int64, discordMessageID string) error {
	return s.execOne(ctx, `update chat_plans set discord_message_id = $2, updated_at = now() where id = $1`, id, discordMessageID)
}

// ClaimChatPlan moves a pending or failed plan to running. ok is false when it was in another state: the tap is a
// duplicate and the caller does nothing.
func (s *Store) ClaimChatPlan(ctx context.Context, id int64) (ChatPlan, bool, error) {
	return found(scanChatPlan(s.pool.QueryRow(ctx, `update chat_plans set status = 'running', updated_at = now()
		where id = $1 and status in ('pending','failed') returning `+chatPlanCols, id)))
}

// FinishChatPlan ends a running plan with status done, failed or superseded.
func (s *Store) FinishChatPlan(ctx context.Context, id int64, status string) error {
	ctx, cancel := detach(ctx)
	defer cancel()
	return s.execOne(ctx, `update chat_plans set status = $2, updated_at = now() where id = $1 and status = 'running'`, id, status)
}

// CancelChatPlan moves a pending or failed plan to cancelled. ok is false when it was in another state.
func (s *Store) CancelChatPlan(ctx context.Context, id int64) (ChatPlan, bool, error) {
	return found(scanChatPlan(s.pool.QueryRow(ctx, `update chat_plans set status = 'cancelled', updated_at = now()
		where id = $1 and status in ('pending','failed') returning `+chatPlanCols, id)))
}

// SupersedeChatPlans moves the item's pending and failed plans to superseded and returns those rows, oldest first.
func (s *Store) SupersedeChatPlans(ctx context.Context, proposalID int64) ([]ChatPlan, error) {
	rows, err := s.pool.Query(ctx, `update chat_plans set status = 'superseded', updated_at = now()
		where proposal_id = $1 and status in ('pending','failed') returning `+chatPlanCols, proposalID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ChatPlan
	for rows.Next() {
		p, err := scanChatPlan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

// ---- plan launches ----

const launchCols = `id, proposal_id, review_id, request, coalesce(dir,''), status, coalesce(error,''),
	coalesce(tern_session,''), coalesce(tern_tab_number,0), coalesce(discord_message_id,''), created_at, launched_at,
	kind, coalesce(todoist_task_id,''), coalesce(discord_channel_id,''), relay_open, relay_seen_at, files`

func scanLaunch(row pgx.Row) (Launch, error) {
	var l Launch
	err := row.Scan(&l.ID, &l.ProposalID, &l.ReviewID, &l.Request, &l.Dir, &l.Status, &l.Error,
		&l.TernSession, &l.TernTabNumber, &l.DiscordMessageID, &l.CreatedAt, &l.LaunchedAt,
		&l.Kind, &l.TodoistTaskID, &l.DiscordChannelID, &l.RelayOpen, &l.RelaySeenAt, &l.Files)
	if errors.Is(err, pgx.ErrNoRows) {
		return l, ErrNotFound
	}
	return l, err
}

// mapAssistRunning maps the one-open-assist unique violation to ErrAssistRunning.
func mapAssistRunning(err error) error {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23505" && pgErr.ConstraintName == "plan_launches_one_open_assist" {
		return ErrAssistRunning
	}
	return err
}

// InsertLaunch inserts a pending launch from l.Kind (empty is plan), l.ProposalID, l.ReviewID, l.Request, l.Dir,
// l.TodoistTaskID, l.DiscordChannelID and l.Files. It returns ErrAssistRunning when an assist launch for the task is open.
func (s *Store) InsertLaunch(ctx context.Context, l Launch) (Launch, error) {
	if l.Kind == "" {
		l.Kind = LaunchKindPlan
	}
	if l.Files == nil {
		l.Files = []string{}
	}
	out, err := scanLaunch(s.pool.QueryRow(ctx, `insert into plan_launches
		(proposal_id, review_id, request, dir, kind, todoist_task_id, discord_channel_id, files)
		values ($1,$2,$3,$4,$5,$6,$7,$8) returning `+launchCols,
		l.ProposalID, l.ReviewID, l.Request, nullText(l.Dir), l.Kind, nullText(l.TodoistTaskID), nullText(l.DiscordChannelID), l.Files))
	return out, mapAssistRunning(err)
}

// GetLaunch returns one launch or ErrNotFound.
func (s *Store) GetLaunch(ctx context.Context, id int64) (Launch, error) {
	return scanLaunch(s.pool.QueryRow(ctx, `select `+launchCols+` from plan_launches where id = $1`, id))
}

// ClaimLaunch moves a pending or failed launch to launching. ok is false for a duplicate tap.
// It returns ErrAssistRunning when retrying a failed assist launch collides with another open one.
func (s *Store) ClaimLaunch(ctx context.Context, id int64) (Launch, bool, error) {
	l, err := scanLaunch(s.pool.QueryRow(ctx, `update plan_launches set status = 'launching', error = null
		where id = $1 and status in ('pending','failed') returning `+launchCols, id))
	if err = mapAssistRunning(err); err != nil {
		if errors.Is(err, ErrNotFound) {
			return Launch{}, false, nil
		}
		return Launch{}, false, err
	}
	return l, true, nil
}

// FinishLaunch ends a launching launch with status launched or failed. A launched launch with a Discord channel
// opens its relay. Empty errMsg / ternSession and tab 0 store NULL.
func (s *Store) FinishLaunch(ctx context.Context, id int64, status, errMsg, ternSession string, tabNumber int) error {
	ctx, cancel := detach(ctx)
	defer cancel()
	var tab any
	if tabNumber != 0 {
		tab = tabNumber
	}
	return s.execOne(ctx, `update plan_launches set status = $2, error = $3, tern_session = $4, tern_tab_number = $5,
		launched_at = case when $2 = 'launched' then now() else launched_at end,
		relay_open = case when $2 = 'launched' then discord_channel_id is not null else relay_open end,
		relay_seen_at = case when $2 = 'launched' then now() else relay_seen_at end
		where id = $1 and status = 'launching'`, id, status, nullText(errMsg), nullText(ternSession), tab)
}

// SetLaunchDir changes the directory of a launch that has not launched yet.
func (s *Store) SetLaunchDir(ctx context.Context, id int64, dir string) error {
	return s.setLaunch(ctx, id, `dir = $2`, ` and status in ('pending','failed')`, dir)
}

// SetLaunchMessage stores the Discord message ID of the launch message.
func (s *Store) SetLaunchMessage(ctx context.Context, id int64, messageID string) error {
	return s.setLaunch(ctx, id, `discord_message_id = $2`, ``, messageID)
}

func (s *Store) setLaunch(ctx context.Context, id int64, set, cond string, args ...any) error {
	return s.execOne(ctx, `update plan_launches set `+set+` where id = $1`+cond, append([]any{id}, args...)...)
}

// ---- relay ----

// OpenRelayCount counts launches whose relay is open.
func (s *Store) OpenRelayCount(ctx context.Context) (int, error) {
	var n int
	err := s.pool.QueryRow(ctx, `select count(*) from plan_launches where relay_open`).Scan(&n)
	return n, err
}

// IdleRelays returns the open relays with no activity since before.
func (s *Store) IdleRelays(ctx context.Context, before time.Time) ([]Launch, error) {
	rows, err := s.pool.Query(ctx, `select `+launchCols+` from plan_launches
		where relay_open and relay_seen_at < $1 order by id`, before)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Launch
	for rows.Next() {
		l, err := scanLaunch(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, l)
	}
	return out, rows.Err()
}

// CloseRelay closes a launch's relay. ErrNotFound means it is already closed (or the launch does not exist).
func (s *Store) CloseRelay(ctx context.Context, launchID int64) error {
	ctx, cancel := detach(ctx)
	defer cancel()
	return s.setLaunch(ctx, launchID, `relay_open = false`, ` and relay_open`)
}

// TouchRelay records relay activity on a launch.
func (s *Store) TouchRelay(ctx context.Context, launchID int64) error {
	return s.setLaunch(ctx, launchID, `relay_seen_at = now()`, ``)
}

// RelayMessage is one message from a session's relay. RelayID is the VM-side message ID. Answer is set on an ask
// once the user replied.
type RelayMessage struct {
	ID               int64
	LaunchID         int64
	RelayID          string
	Kind             string
	Body             string
	DiscordMessageID string
	ProposalID       *int64
	Answer           string
	AnsweredAt       *time.Time
	CreatedAt        time.Time
}

const relayCols = `id, launch_id, relay_id, kind, body, coalesce(discord_message_id,''), proposal_id,
	coalesce(answer,''), answered_at, created_at`

func scanRelayMessage(row pgx.Row) (RelayMessage, error) {
	var m RelayMessage
	err := row.Scan(&m.ID, &m.LaunchID, &m.RelayID, &m.Kind, &m.Body, &m.DiscordMessageID, &m.ProposalID,
		&m.Answer, &m.AnsweredAt, &m.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return m, ErrNotFound
	}
	return m, err
}

// InsertRelayMessage inserts m (LaunchID, RelayID, Kind, Body). When a row with m.RelayID exists, it returns that row
// with inserted=false.
func (s *Store) InsertRelayMessage(ctx context.Context, m RelayMessage) (RelayMessage, bool, error) {
	out, err := scanRelayMessage(s.pool.QueryRow(ctx, `insert into relay_messages (launch_id, relay_id, kind, body)
		values ($1,$2,$3,$4) on conflict (relay_id) do nothing returning `+relayCols, m.LaunchID, m.RelayID, m.Kind, m.Body))
	if err == nil {
		return out, true, nil
	}
	if !errors.Is(err, ErrNotFound) {
		return RelayMessage{}, false, err
	}
	out, err = scanRelayMessage(s.pool.QueryRow(ctx, `select `+relayCols+` from relay_messages where relay_id = $1`, m.RelayID))
	return out, false, err
}

// SetRelayMessageDiscord stores the Discord message ID a relay message was posted as.
func (s *Store) SetRelayMessageDiscord(ctx context.Context, id int64, messageID string) error {
	ctx, cancel := detach(ctx)
	defer cancel()
	return s.execOne(ctx, `update relay_messages set discord_message_id = $2 where id = $1`, id, messageID)
}

// SetRelayMessageProposal links a result message to its assist_result proposal.
func (s *Store) SetRelayMessageProposal(ctx context.Context, id, proposalID int64) error {
	ctx, cancel := detach(ctx)
	defer cancel()
	return s.execOne(ctx, `update relay_messages set proposal_id = $2 where id = $1`, id, proposalID)
}

// RelayMessageByDiscord returns the relay message posted as a Discord message, or ErrNotFound.
func (s *Store) RelayMessageByDiscord(ctx context.Context, messageID string) (RelayMessage, error) {
	return scanRelayMessage(s.pool.QueryRow(ctx, `select `+relayCols+` from relay_messages where discord_message_id = $1`, messageID))
}

// AnswerRelayMessage stores the user's answer to an ask. ErrNotFound means the ask has an answer already.
func (s *Store) AnswerRelayMessage(ctx context.Context, id int64, answer string) error {
	ctx, cancel := detach(ctx)
	defer cancel()
	return s.execOne(ctx, `update relay_messages set answer = $2, answered_at = now()
		where id = $1 and answered_at is null`, id, answer)
}
