package store_test

import (
	"context"
	"encoding/json"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mononendev/gtd-review/internal/db/dbtest"
	"github.com/mononendev/gtd-review/internal/store"
)

func newStore(t *testing.T) *store.Store {
	t.Helper()
	return store.New(dbtest.New(t))
}

func mustReview(t *testing.T, s *store.Store, kind string) store.Review {
	t.Helper()
	r, err := s.StartReview(context.Background(), kind)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func mustProposal(t *testing.T, s *store.Store, reviewID int64, fp string) store.Proposal {
	t.Helper()
	p, err := s.InsertProposal(context.Background(), store.Proposal{
		ReviewID: reviewID, Kind: "inbox", TodoistTaskID: "t1", RawContent: "buy milk", Fingerprint: fp,
		Proposal: json.RawMessage(`{"action":"task","title":null}`), DiscordMessageID: "m1",
	})
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// sameJSON reports whether a and b decode to equal values (jsonb reorders keys and adds spaces).
func sameJSON(t *testing.T, a, b json.RawMessage) bool {
	t.Helper()
	var av, bv any
	if err := json.Unmarshal(a, &av); err != nil {
		t.Fatalf("decode %s: %v", a, err)
	}
	if err := json.Unmarshal(b, &bv); err != nil {
		t.Fatalf("decode %s: %v", b, err)
	}
	return reflect.DeepEqual(av, bv)
}

func TestInsertProposalKeepsTaskTree(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	r := mustReview(t, s, "daily")
	tree := json.RawMessage(`{"ancestors":[{"id":"p","content":"parent"}],"subtasks":[{"id":"c","content":"child","children":[{"id":"g","content":"grandchild"}]}]}`)
	p, err := s.InsertProposal(ctx, store.Proposal{ReviewID: r.ID, Kind: "inbox", TodoistTaskID: "t1", RawContent: "buy milk", TaskTree: tree})
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := s.GetProposal(ctx, p.ID); !sameJSON(t, got.TaskTree, tree) {
		t.Errorf("task tree = %s, want %s", got.TaskTree, tree)
	}
	if bare := mustProposal(t, s, r.ID, "fp"); bare.TaskTree != nil {
		t.Errorf("task tree of a row without one = %s, want nil", bare.TaskTree)
	}
}

func TestOneOpenReview(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	if _, ok, err := s.OpenReview(ctx); err != nil || ok {
		t.Fatalf("OpenReview on empty = ok %v err %v", ok, err)
	}
	r := mustReview(t, s, "daily")
	if _, err := s.StartReview(ctx, "manual"); !errors.Is(err, store.ErrReviewOpen) {
		t.Fatalf("second StartReview err = %v, want ErrReviewOpen", err)
	}
	got, ok, err := s.OpenReview(ctx)
	if err != nil || !ok || got.ID != r.ID || got.Phase != 1 {
		t.Fatalf("OpenReview = %+v ok %v err %v", got, ok, err)
	}
	if _, err := s.CloseReview(ctx, r.ID, "done"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.StartReview(ctx, "manual"); err != nil {
		t.Fatalf("StartReview after close: %v", err)
	}
}

func TestCloseReviewSupersedes(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	r := mustReview(t, s, "daily")
	proposed := mustProposal(t, s, r.ID, "a")
	failed := mustProposal(t, s, r.ID, "b")
	applied := mustProposal(t, s, r.ID, "c")
	for _, id := range []int64{failed.ID, applied.ID} {
		if _, ok, err := s.ClaimForApply(ctx, id); err != nil || !ok {
			t.Fatal(ok, err)
		}
	}
	if err := s.FinishApply(ctx, failed.ID, "failed", ""); err != nil {
		t.Fatal(err)
	}
	if err := s.FinishApply(ctx, applied.ID, "applied", "filed"); err != nil {
		t.Fatal(err)
	}
	closed, err := s.CloseReview(ctx, r.ID, "superseded")
	if err != nil {
		t.Fatal(err)
	}
	if len(closed) != 2 || closed[0].ID != proposed.ID || closed[1].ID != failed.ID {
		t.Fatalf("superseded = %+v", closed)
	}
	for id, want := range map[int64]string{proposed.ID: "superseded", failed.ID: "superseded", applied.ID: "applied"} {
		p, err := s.GetProposal(ctx, id)
		if err != nil || p.Status != want {
			t.Errorf("proposal %d status = %q err %v, want %q", id, p.Status, err, want)
		}
	}
	rv, err := s.GetReview(ctx, r.ID)
	if err != nil || rv.EndedAt == nil || rv.EndReason != "superseded" {
		t.Fatalf("review = %+v err %v", rv, err)
	}
	if _, err := s.CloseReview(ctx, r.ID, "done"); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("closing a closed review err = %v, want ErrNotFound", err)
	}
	if n, _ := s.OpenItemCount(ctx, r.ID); n != 0 {
		t.Errorf("open items = %d, want 0", n)
	}
}

func TestClaimForApplyDoubleTap(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	r := mustReview(t, s, "daily")
	p := mustProposal(t, s, r.ID, "a")
	var wins atomic.Int32
	var wg sync.WaitGroup
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			got, ok, err := s.ClaimForApply(ctx, p.ID)
			if err != nil {
				t.Error(err)
				return
			}
			if ok {
				wins.Add(1)
				if got.Status != "applying" {
					t.Errorf("claimed status = %q", got.Status)
				}
			}
		}()
	}
	wg.Wait()
	if wins.Load() != 1 {
		t.Fatalf("winners = %d, want 1", wins.Load())
	}
	// failed rows can be claimed again (Retry); applied rows cannot.
	if err := s.FinishApply(ctx, p.ID, "failed", ""); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := s.ClaimForApply(ctx, p.ID); !ok {
		t.Error("retry claim after failed lost")
	}
	if err := s.FinishApply(ctx, p.ID, "applied", "noted"); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := s.ClaimForApply(ctx, p.ID); ok {
		t.Error("claim after applied won")
	}
	if err := s.FinishApply(ctx, p.ID, "applied", "noted"); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("FinishApply on non-applying err = %v", err)
	}
}

func TestMarkStale(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	r := mustReview(t, s, "daily")
	p := mustProposal(t, s, r.ID, "old")
	if _, ok, _ := s.ClaimForApply(ctx, p.ID); !ok {
		t.Fatal("claim")
	}
	if err := s.SetDiscussProposal(ctx, r.ID, &p.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.AddTurn(ctx, p.ID, "user", "hello"); err != nil {
		t.Fatal(err)
	}
	if err := s.SetReviewPhase(ctx, r.ID, 2); err != nil {
		t.Fatal(err)
	}
	tree := json.RawMessage(`{"ancestors":[{"id":"p","content":"parent"}]}`)
	np, err := s.MarkStale(ctx, p.ID, "new", "fresh title", tree, json.RawMessage(`{"action":"note"}`), "why")
	if err != nil {
		t.Fatal(err)
	}
	if !sameJSON(t, np.TaskTree, tree) {
		t.Errorf("new task tree = %s, want %s", np.TaskTree, tree)
	}
	if np.ID == p.ID || np.Status != "proposed" || np.Fingerprint != "new" || np.DiscordMessageID != "m1" ||
		np.Problem != "why" || np.TodoistTaskID != "t1" || np.ReviewID != r.ID || np.RawContent != "buy milk" || np.TaskContent != "fresh title" {
		t.Fatalf("new row = %+v", np)
	}
	var m map[string]string
	if err := json.Unmarshal(np.Proposal, &m); err != nil || m["action"] != "note" {
		t.Errorf("new proposal json = %s err %v", np.Proposal, err)
	}
	if rv, _ := s.GetReview(ctx, r.ID); rv.DiscussProposalID == nil || *rv.DiscussProposalID != np.ID {
		t.Errorf("discuss pointer = %v, want %d", rv.DiscussProposalID, np.ID)
	}
	if ts, _ := s.Turns(ctx, np.ID); len(ts) != 1 || ts[0].Content != "hello" {
		t.Errorf("turns on new row = %+v", ts)
	}
	if ts, _ := s.Turns(ctx, p.ID); len(ts) != 0 {
		t.Errorf("turns left on old row = %+v", ts)
	}
	if got, err := s.ProposalByMessage(ctx, "m1"); err != nil || got.ID != np.ID {
		t.Errorf("ProposalByMessage = %+v err %v, want %d", got, err, np.ID)
	}
	old, _ := s.GetProposal(ctx, p.ID)
	if old.Status != "stale" {
		t.Errorf("old status = %q", old.Status)
	}
	if n, _ := s.OpenItemCount(ctx, r.ID); n != 1 {
		t.Errorf("open items = %d, want 1", n)
	}
	if n, _ := s.OpenPhaseItemCount(ctx, r.ID, 1); n != 1 {
		t.Errorf("open phase 1 items = %d, want 1: the new row keeps the phase of the stale row", n)
	}
	if n, _ := s.OpenPhaseItemCount(ctx, r.ID, 2); n != 0 {
		t.Errorf("open phase 2 items = %d, want 0", n)
	}
	if _, err := s.MarkStale(ctx, p.ID, "x", "", nil, nil, ""); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("MarkStale on stale err = %v", err)
	}
	if err := s.MarkGone(ctx, np.ID); err != nil {
		t.Fatal(err)
	}
	if g, _ := s.GetProposal(ctx, np.ID); g.Status != "gone" {
		t.Errorf("status = %q, want gone", g.Status)
	}
}

func TestLastFingerprint(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	r := mustReview(t, s, "daily")
	p := mustProposal(t, s, r.ID, "orig")
	rec := func(step, status, fp string) {
		t.Helper()
		if _, err := s.RecordApplyStep(ctx, store.ApplyStep{ProposalID: p.ID, Step: step, Status: status, TaskFingerprintAfter: fp}); err != nil {
			t.Fatal(err)
		}
	}
	check := func(want string) {
		t.Helper()
		got, err := s.LastFingerprint(ctx, p.ID)
		if err != nil || got != want {
			t.Errorf("LastFingerprint = %q err %v, want %q", got, err, want)
		}
	}
	check("orig")
	rec("move", "ok", "afterMove")
	check("afterMove")
	rec("update", "failed", "")
	check("afterMove")
	rec("update", "dry_run", "ignored")
	check("afterMove")
	rec("update", "ok", "afterUpdate")
	check("afterUpdate")
	steps, err := s.ApplySteps(ctx, p.ID)
	if err != nil || len(steps) != 4 {
		t.Fatalf("steps = %+v err %v", steps, err)
	}
	for i, st := range steps {
		if st.Seq != i+1 {
			t.Errorf("step %d seq = %d", i, st.Seq)
		}
	}
	if steps[1].Status != "failed" || steps[1].TaskFingerprintAfter != "" {
		t.Errorf("failed step = %+v", steps[1])
	}
}

func TestReviewFieldsAndTurns(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	r := mustReview(t, s, "daily")
	p := mustProposal(t, s, r.ID, "a")
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(s.SetReviewThread(ctx, r.ID, "th"))
	must(s.SetReviewHeaderMessage(ctx, r.ID, "hm"))
	must(s.SetReviewPhase(ctx, r.ID, 2))
	must(s.SetDiscussProposal(ctx, r.ID, &p.ID))
	must(s.SetReviewNudged(ctx, r.ID))
	must(s.SetProposalMessage(ctx, p.ID, "m9"))
	must(s.UpdateProposal(ctx, p.ID, json.RawMessage(`{"action":"trash"}`), "bad"))
	got, _ := s.GetReview(ctx, r.ID)
	if got.DiscordThreadID != "th" || got.HeaderMessageID != "hm" || got.Phase != 2 ||
		got.DiscussProposalID == nil || *got.DiscussProposalID != p.ID || got.NudgedAt == nil {
		t.Errorf("review = %+v", got)
	}
	must(s.SetDiscussProposal(ctx, r.ID, nil))
	if got, _ = s.GetReview(ctx, r.ID); got.DiscussProposalID != nil {
		t.Error("discuss proposal not cleared")
	}
	gp, _ := s.GetProposal(ctx, p.ID)
	if gp.DiscordMessageID != "m9" || gp.Problem != "bad" || string(gp.Proposal) != `{"action": "trash"}` {
		t.Errorf("proposal = %+v (%s)", gp, gp.Proposal)
	}
	must(s.AddTurn(ctx, p.ID, "user", "make it a note"))
	must(s.AddTurn(ctx, p.ID, "assistant", "ok"))
	turns, err := s.Turns(ctx, p.ID)
	if err != nil || len(turns) != 2 || turns[0].Role != "user" || turns[1].Content != "ok" {
		t.Errorf("turns = %+v err %v", turns, err)
	}
	if err := s.SetReviewPhase(ctx, 9999, 2); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("missing review err = %v", err)
	}
	if _, err := s.GetProposal(ctx, 9999); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("missing proposal err = %v", err)
	}
}

func TestOpenItems(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	r := mustReview(t, s, "daily")
	if _, ok, err := s.OldestOpenItem(ctx, r.ID); err != nil || ok {
		t.Fatalf("empty OldestOpenItem ok %v err %v", ok, err)
	}
	a := mustProposal(t, s, r.ID, "a")
	b := mustProposal(t, s, r.ID, "b")
	if _, ok, _ := s.ClaimForApply(ctx, a.ID); !ok {
		t.Fatal("claim")
	}
	if err := s.FinishApply(ctx, a.ID, "applied", "noted"); err != nil {
		t.Fatal(err)
	}
	got, ok, err := s.OldestOpenItem(ctx, r.ID)
	if err != nil || !ok || got.ID != b.ID {
		t.Fatalf("oldest = %+v ok %v err %v", got, ok, err)
	}
	if n, _ := s.OpenItemCount(ctx, r.ID); n != 1 {
		t.Errorf("open = %d", n)
	}
}

func TestOutcomeCounts(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	r := mustReview(t, s, "daily")
	for _, o := range []string{"noted", "noted", "filed", "deleted"} {
		p := mustProposal(t, s, r.ID, "x")
		if _, ok, _ := s.ClaimForApply(ctx, p.ID); !ok {
			t.Fatal("claim")
		}
		if err := s.FinishApply(ctx, p.ID, "applied", o); err != nil {
			t.Fatal(err)
		}
	}
	mustProposal(t, s, r.ID, "open")
	stray, err := s.InsertProposal(ctx, store.Proposal{ReviewID: r.ID, Kind: "inbox", Status: "failed", Outcome: "filed"})
	if err != nil || stray.ID == 0 {
		t.Fatal(err)
	}
	got, err := s.OutcomeCounts(ctx, r.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 || got["noted"] != 2 || got["filed"] != 1 || got["deleted"] != 1 {
		t.Errorf("counts = %v", got)
	}
}

func TestLaunches(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	r := mustReview(t, s, "daily")
	p := mustProposal(t, s, r.ID, "a")
	l, err := s.InsertLaunch(ctx, store.Launch{ProposalID: &p.ID, ReviewID: &r.ID, Request: "plan it", Dir: "/home/x/a"})
	if err != nil {
		t.Fatal(err)
	}
	if l.Status != "pending" || l.Dir != "/home/x/a" || l.ProposalID == nil || *l.ProposalID != p.ID {
		t.Fatalf("launch = %+v", l)
	}
	if err := s.SetLaunchDir(ctx, l.ID, "/home/x/b"); err != nil {
		t.Fatal(err)
	}
	if err := s.SetLaunchMessage(ctx, l.ID, "msg"); err != nil {
		t.Fatal(err)
	}
	var wins atomic.Int32
	var wg sync.WaitGroup
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			got, ok, err := s.ClaimLaunch(ctx, l.ID)
			if err != nil {
				t.Error(err)
			}
			if ok {
				wins.Add(1)
				if got.Dir != "/home/x/b" || got.Status != "launching" {
					t.Errorf("claimed = %+v", got)
				}
			}
		}()
	}
	wg.Wait()
	if wins.Load() != 1 {
		t.Fatalf("winners = %d, want 1", wins.Load())
	}
	if err := s.SetLaunchDir(ctx, l.ID, "/x"); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("SetLaunchDir while launching err = %v", err)
	}
	if err := s.FinishLaunch(ctx, l.ID, "failed", "ssh: refused", "", 0); err != nil {
		t.Fatal(err)
	}
	got, _ := s.GetLaunch(ctx, l.ID)
	if got.Status != "failed" || got.Error != "ssh: refused" || got.LaunchedAt != nil {
		t.Fatalf("failed launch = %+v", got)
	}
	if _, ok, _ := s.ClaimLaunch(ctx, l.ID); !ok {
		t.Fatal("retry claim lost")
	}
	if err := s.FinishLaunch(ctx, l.ID, "launched", "", "gtd-review", 3); err != nil {
		t.Fatal(err)
	}
	got, _ = s.GetLaunch(ctx, l.ID)
	if got.Status != "launched" || got.Error != "" || got.TernSession != "gtd-review" || got.TernTabNumber != 3 ||
		got.LaunchedAt == nil || got.DiscordMessageID != "msg" {
		t.Fatalf("launched = %+v", got)
	}
	if _, ok, _ := s.ClaimLaunch(ctx, l.ID); ok {
		t.Error("claim after launched won")
	}
	// /plan launch without an item.
	free, err := s.InsertLaunch(ctx, store.Launch{Request: "free text", Dir: "/d"})
	if err != nil || free.ProposalID != nil || free.ReviewID != nil {
		t.Fatalf("free launch = %+v err %v", free, err)
	}
	if len(free.Files) != 0 {
		t.Errorf("free launch files = %v, want none", free.Files)
	}
	withFiles, err := s.InsertLaunch(ctx, store.Launch{Request: "with files", Dir: "/d", Files: []string{"/tmp/gtd-review-files-1/a.txt", "/tmp/gtd-review-files-2/b.pdf"}})
	if err != nil {
		t.Fatal(err)
	}
	if got, err := s.GetLaunch(ctx, withFiles.ID); err != nil || !slices.Equal(got.Files, withFiles.Files) || len(got.Files) != 2 {
		t.Errorf("files round trip = %v err %v", got.Files, err)
	}
	if _, err := s.GetLaunch(ctx, 9999); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("missing launch err = %v", err)
	}
}

func TestUpdateProposalGuard(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	r := mustReview(t, s, "daily")
	p := mustProposal(t, s, r.ID, "a")
	if err := s.UpdateProposal(ctx, p.ID, json.RawMessage(`{"a":1}`), ""); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := s.ClaimForApply(ctx, p.ID); !ok {
		t.Fatal("claim")
	}
	if err := s.UpdateProposal(ctx, p.ID, json.RawMessage(`{"a":2}`), ""); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("update while applying err = %v, want ErrNotFound", err)
	}
}

func TestTakeDiscussProposal(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	r := mustReview(t, s, "daily")
	p := mustProposal(t, s, r.ID, "a")
	if _, ok, err := s.TakeDiscussProposal(ctx, r.ID); err != nil || ok {
		t.Fatalf("empty take ok %v err %v", ok, err)
	}
	if err := s.SetDiscussProposal(ctx, r.ID, &p.ID); err != nil {
		t.Fatal(err)
	}
	var wins atomic.Int32
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			id, ok, err := s.TakeDiscussProposal(ctx, r.ID)
			if err != nil {
				t.Error(err)
			}
			if ok {
				wins.Add(1)
				if id != p.ID {
					t.Errorf("took %d, want %d", id, p.ID)
				}
			}
		}()
	}
	wg.Wait()
	if wins.Load() != 1 {
		t.Fatalf("winners = %d, want 1", wins.Load())
	}
}

func TestFinishApplyAfterClose(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	r := mustReview(t, s, "daily")
	failing := mustProposal(t, s, r.ID, "a")
	succeeding := mustProposal(t, s, r.ID, "b")
	for _, id := range []int64{failing.ID, succeeding.ID} {
		if _, ok, _ := s.ClaimForApply(ctx, id); !ok {
			t.Fatal("claim")
		}
	}
	closed, err := s.CloseReview(ctx, r.ID, "superseded")
	if err != nil || len(closed) != 0 {
		t.Fatalf("applying rows must stay: %+v err %v", closed, err)
	}
	if err := s.FinishApply(ctx, failing.ID, "failed", ""); err != nil {
		t.Fatal(err)
	}
	if err := s.FinishApply(ctx, succeeding.ID, "applied", "filed"); err != nil {
		t.Fatal(err)
	}
	if g, _ := s.GetProposal(ctx, failing.ID); g.Status != "superseded" {
		t.Errorf("failed after close = %q, want superseded", g.Status)
	}
	if g, _ := s.GetProposal(ctx, succeeding.ID); g.Status != "applied" {
		t.Errorf("applied after close = %q, want applied", g.Status)
	}
}

func TestOldestOpenItemUsesTaskAge(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	r := mustReview(t, s, "daily")
	newer := time.Date(2026, 11, 29, 8, 0, 0, 0, time.UTC)
	older := time.Date(2026, 11, 1, 8, 0, 0, 0, time.UTC)
	for _, ts := range []*time.Time{&newer, &older} {
		if _, err := s.InsertProposal(ctx, store.Proposal{ReviewID: r.ID, Kind: "inbox", RawContent: ts.String(), TaskAddedAt: ts}); err != nil {
			t.Fatal(err)
		}
	}
	got, ok, err := s.OldestOpenItem(ctx, r.ID)
	if err != nil || !ok || got.TaskAddedAt == nil || !got.TaskAddedAt.Equal(older) {
		t.Fatalf("oldest = %+v ok %v err %v", got, ok, err)
	}
}

func TestRecordApplyStepConcurrent(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	r := mustReview(t, s, "daily")
	p := mustProposal(t, s, r.ID, "a")
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := s.RecordApplyStep(ctx, store.ApplyStep{ProposalID: p.ID, Step: "update", Status: "ok"}); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	steps, err := s.ApplySteps(ctx, p.ID)
	if err != nil || len(steps) != 8 {
		t.Fatalf("steps = %d err %v", len(steps), err)
	}
	for i, st := range steps {
		if st.Seq != i+1 {
			t.Errorf("step %d seq = %d", i, st.Seq)
		}
	}
}

func mustCapture(t *testing.T, s *store.Store, msg string) store.Proposal {
	t.Helper()
	p, err := s.InsertProposal(context.Background(), store.Proposal{
		Kind: store.ProposalCapture, RawContent: "bench 5x5", Proposal: json.RawMessage(`{"action":"note"}`), DiscordMessageID: msg,
	})
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestCaptureLifecycle(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	p := mustCapture(t, s, "m9")
	if p.ReviewID != 0 || p.Kind != "capture" || p.TodoistTaskID != "" || p.Fingerprint != "" || p.Status != "proposed" {
		t.Fatalf("capture row = %+v", p)
	}
	got, err := s.ProposalByMessage(ctx, "m9")
	if err != nil || got.ID != p.ID || got.ReviewID != 0 {
		t.Fatalf("ProposalByMessage = %+v, %v", got, err)
	}
	// A capture outlives reviews: opening and closing one leaves it alone.
	r := mustReview(t, s, "daily")
	if closed, err := s.CloseReview(ctx, r.ID, "done"); err != nil || len(closed) != 0 {
		t.Fatalf("CloseReview touched captures: %v %v", closed, err)
	}
	if err := s.AddTurn(ctx, p.ID, "user", "put it in Swole"); err != nil {
		t.Fatal(err)
	}
	if err := s.UpdateProposal(ctx, p.ID, json.RawMessage(`{"action":"unsure"}`), "p"); err != nil {
		t.Fatal(err)
	}
	caps, err := s.OpenCaptures(ctx)
	if err != nil || len(caps) != 1 || caps[0].ID != p.ID {
		t.Fatalf("OpenCaptures = %+v, %v", caps, err)
	}
	claimed, ok, err := s.ClaimForApply(ctx, p.ID)
	if err != nil || !ok || claimed.ReviewID != 0 {
		t.Fatalf("claim = %+v ok %v err %v", claimed, ok, err)
	}
	if _, ok, _ := s.ClaimForApply(ctx, p.ID); ok {
		t.Error("double claim won")
	}
	if _, err := s.RecordApplyStep(ctx, store.ApplyStep{ProposalID: p.ID, Step: "write_note", Status: "ok", Detail: "create Swole/x.md"}); err != nil {
		t.Fatal(err)
	}
	// A failure on a capture stays failed (no review can close under it) so Retry works.
	if err := s.FinishApply(ctx, p.ID, "failed", ""); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.GetProposal(ctx, p.ID); got.Status != "failed" {
		t.Errorf("failed capture status = %q", got.Status)
	}
	if _, ok, _ := s.ClaimForApply(ctx, p.ID); !ok {
		t.Fatal("retry claim lost")
	}
	if err := s.FinishApply(ctx, p.ID, "applied", "noted"); err != nil {
		t.Fatal(err)
	}
	if caps, _ := s.OpenCaptures(ctx); len(caps) != 0 {
		t.Errorf("applied capture still open: %+v", caps)
	}
	if turns, _ := s.Turns(ctx, p.ID); len(turns) != 1 {
		t.Errorf("turns = %v", turns)
	}
	d := mustCapture(t, s, "m10")
	if _, ok, _ := s.ClaimForApply(ctx, d.ID); !ok {
		t.Fatal("claim")
	}
	if err := s.FinishApply(ctx, d.ID, "applied", store.OutcomeDiscarded); err != nil {
		t.Fatalf("discarded outcome: %v", err)
	}
}

func TestCaptureConstraints(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	if _, err := s.InsertProposal(ctx, store.Proposal{Kind: "inbox", TodoistTaskID: "t1", RawContent: "x"}); err == nil {
		t.Error("inbox proposal without a review accepted")
	}
	if _, err := s.InsertProposal(ctx, store.Proposal{Kind: "capture", TodoistTaskID: "t1", RawContent: "x"}); err == nil {
		t.Error("capture with a task accepted")
	}
}

func TestWeeklyReviewPhase7(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	r := mustReview(t, s, store.KindWeekly)
	for n := 2; n <= 7; n++ {
		if err := s.SetReviewPhase(ctx, r.ID, n); err != nil {
			t.Fatalf("phase %d: %v", n, err)
		}
	}
	got, err := s.GetReview(ctx, r.ID)
	if err != nil || got.Kind != store.KindWeekly || got.Phase != 7 {
		t.Fatalf("review = %+v, %v", got, err)
	}
}

// The database keeps only phase >= 1; the bot owns the upper bound.
func TestSetReviewPhaseBeyondOldRange(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	r := mustReview(t, s, store.KindWeekly)
	if err := s.SetReviewPhase(ctx, r.ID, 8); err != nil {
		t.Fatalf("phase 8: %v", err)
	}
	if got, _ := s.GetReview(ctx, r.ID); got.Phase != 8 {
		t.Errorf("phase = %d, want 8", got.Phase)
	}
	if err := s.SetReviewPhase(ctx, r.ID, 0); err == nil {
		t.Error("phase 0 accepted")
	}
}

func TestFinishApplyWithCancelledContext(t *testing.T) {
	s := newStore(t)
	r := mustReview(t, s, store.KindDaily)
	p := mustProposal(t, s, r.ID, "a")
	if _, ok, _ := s.ClaimForApply(context.Background(), p.ID); !ok {
		t.Fatal("claim")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := s.FinishApply(ctx, p.ID, store.StatusApplied, store.OutcomeKept); err != nil {
		t.Fatalf("FinishApply with a cancelled context: %v", err)
	}
	if got, _ := s.GetProposal(context.Background(), p.ID); got.Status != store.StatusApplied || got.Outcome != store.OutcomeKept {
		t.Errorf("row = %q/%q, want applied/kept", got.Status, got.Outcome)
	}
}

func TestFinishApplyFailedCapture(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	p := mustCapture(t, s, "m1")
	if _, ok, _ := s.ClaimForApply(ctx, p.ID); !ok {
		t.Fatal("claim")
	}
	if err := s.FinishApply(ctx, p.ID, store.StatusFailed, ""); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.GetProposal(ctx, p.ID); got.Status != store.StatusFailed {
		t.Errorf("failed capture = %q, want failed (no review can close under it)", got.Status)
	}
}

func TestFailInterrupted(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	r := mustReview(t, s, store.KindDaily)
	applying := mustProposal(t, s, r.ID, "a")
	proposed := mustProposal(t, s, r.ID, "b")
	if _, ok, _ := s.ClaimForApply(ctx, applying.ID); !ok {
		t.Fatal("claim")
	}
	launching, err := s.InsertLaunch(ctx, store.Launch{Request: "x", Dir: "/d"})
	if err != nil {
		t.Fatal(err)
	}
	pending, err := s.InsertLaunch(ctx, store.Launch{Request: "y", Dir: "/d"})
	if err != nil {
		t.Fatal(err)
	}
	stuckAssist, err := s.InsertLaunch(ctx, store.Launch{Kind: store.LaunchKindAssist, Request: "z", TodoistTaskID: "t1"})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := s.ClaimLaunch(ctx, launching.ID); !ok {
		t.Fatal("claim launch")
	}
	applies, launches, err := s.FailInterrupted(ctx)
	if err != nil || applies != 1 || launches != 2 {
		t.Fatalf("FailInterrupted = %d, %d, %v; want 1, 2, nil", applies, launches, err)
	}
	if got, _ := s.GetProposal(ctx, applying.ID); got.Status != store.StatusFailed {
		t.Errorf("applying row = %q, want failed", got.Status)
	}
	if got, _ := s.GetProposal(ctx, proposed.ID); got.Status != store.StatusProposed {
		t.Errorf("proposed row = %q, want proposed", got.Status)
	}
	l, _ := s.GetLaunch(ctx, launching.ID)
	if l.Status != store.LaunchFailed || l.Error != "interrupted by a restart; check Tern before launching again" {
		t.Errorf("launching row = %q / %q", l.Status, l.Error)
	}
	if got, _ := s.GetLaunch(ctx, pending.ID); got.Status != store.LaunchPending {
		t.Errorf("pending launch = %q", got.Status)
	}
	if got, _ := s.GetLaunch(ctx, stuckAssist.ID); got.Status != store.LaunchFailed {
		t.Errorf("pending assist launch = %q, want failed", got.Status)
	}
	if a, l, err := s.FailInterrupted(ctx); err != nil || a != 0 || l != 0 {
		t.Errorf("second call = %d, %d, %v; want 0, 0, nil", a, l, err)
	}
	if _, err := s.InsertLaunch(ctx, store.Launch{Kind: store.LaunchKindAssist, Request: "z", TodoistTaskID: "t1"}); err != nil {
		t.Errorf("assist launch after the restart: %v", err)
	}
}

func TestDropProposal(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	r := mustReview(t, s, store.KindDaily)
	unposted, err := s.InsertProposal(ctx, store.Proposal{ReviewID: r.ID, Kind: "inbox", RawContent: "x"})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.DropProposal(ctx, unposted.ID); err != nil {
		t.Fatalf("drop unposted: %v", err)
	}
	if _, err := s.GetProposal(ctx, unposted.ID); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("row still there: %v", err)
	}
	posted := mustProposal(t, s, r.ID, "a")
	if err := s.DropProposal(ctx, posted.ID); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("drop of a posted row = %v, want ErrNotFound", err)
	}
}

func TestInsertProposalTaskContentDefaultsToRawContent(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	r := mustReview(t, s, store.KindDaily)
	p, err := s.InsertProposal(ctx, store.Proposal{ReviewID: r.ID, Kind: "inbox", TodoistTaskID: "t1", RawContent: "buy milk"})
	if err != nil || p.TaskContent != "buy milk" {
		t.Errorf("task content = %q, %v; want the raw content", p.TaskContent, err)
	}
	p, err = s.InsertProposal(ctx, store.Proposal{ReviewID: r.ID, Kind: "inbox", TodoistTaskID: "t2", RawContent: "raw", TaskContent: "own"})
	if err != nil || p.TaskContent != "own" {
		t.Errorf("task content = %q, %v; want own", p.TaskContent, err)
	}
	p, err = s.InsertProposal(ctx, store.Proposal{ReviewID: r.ID, Kind: "dead_link", RawContent: "n.md"})
	if err != nil || p.TaskContent != "" {
		t.Errorf("task-less row content = %q, %v; want empty", p.TaskContent, err)
	}
}

// constValues returns the string value of every constant in store.go whose name starts with prefix.
func constValues(t *testing.T, prefix string) []string {
	t.Helper()
	f, err := parser.ParseFile(token.NewFileSet(), "store.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, d := range f.Decls {
		gd, ok := d.(*ast.GenDecl)
		if !ok || gd.Tok != token.CONST {
			continue
		}
		for _, spec := range gd.Specs {
			vs := spec.(*ast.ValueSpec)
			for i, n := range vs.Names {
				if !strings.HasPrefix(n.Name, prefix) || i >= len(vs.Values) {
					continue
				}
				v, err := strconv.Unquote(vs.Values[i].(*ast.BasicLit).Value)
				if err != nil {
					t.Fatal(err)
				}
				out = append(out, v)
			}
		}
	}
	if len(out) == 0 {
		t.Fatalf("no constants with prefix %s", prefix)
	}
	return out
}

func TestNewProposalKindsInsert(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	r := mustReview(t, s, store.KindWeekly)
	for _, kind := range constValues(t, "Proposal") {
		for _, task := range []string{"", "t1"} {
			if kind == store.ProposalCapture && task != "" {
				continue // a capture has no task (CaptureConstraints)
			}
			p, err := s.InsertProposal(ctx, store.Proposal{ReviewID: r.ID, Kind: kind, TodoistTaskID: task, RawContent: "x"})
			if err != nil || p.Kind != kind || p.TodoistTaskID != task {
				t.Errorf("kind %s task %q: %+v, %v", kind, task, p, err)
			}
		}
	}
	for _, outcome := range constValues(t, "Outcome") {
		p, err := s.InsertProposal(ctx, store.Proposal{ReviewID: r.ID, Kind: store.ProposalDeadLink, RawContent: "n.md"})
		if err != nil {
			t.Fatal(err)
		}
		if got, ok, err := s.CloseItem(ctx, p.ID, outcome); err != nil || !ok || got.Outcome != outcome {
			t.Errorf("close %s = %+v ok=%v err=%v", outcome, got, ok, err)
		}
	}
}

func TestCloseItem(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	r := mustReview(t, s, store.KindWeekly)
	p, err := s.InsertProposal(ctx, store.Proposal{ReviewID: r.ID, Kind: store.ProposalZombie, TodoistTaskID: "t1", RawContent: "x"})
	if err != nil {
		t.Fatal(err)
	}
	got, ok, err := s.CloseItem(ctx, p.ID, store.OutcomeKept)
	if err != nil || !ok || got.Status != store.StatusApplied || got.Outcome != store.OutcomeKept {
		t.Fatalf("first close = %+v ok=%v err=%v", got, ok, err)
	}
	if _, ok, err := s.CloseItem(ctx, p.ID, store.OutcomeKept); err != nil || ok {
		t.Errorf("second close ok=%v err=%v", ok, err)
	}
	counts, err := s.OutcomeCounts(ctx, r.ID)
	if err != nil || len(counts) != 1 || counts["kept"] != 1 {
		t.Errorf("counts = %v, %v", counts, err)
	}
	// An empty outcome is stored as NULL and still closes the item.
	q, err := s.InsertProposal(ctx, store.Proposal{ReviewID: r.ID, Kind: store.ProposalSomedayList, RawContent: "list"})
	if err != nil {
		t.Fatal(err)
	}
	got, ok, err = s.CloseItem(ctx, q.ID, "")
	if err != nil || !ok || got.Status != store.StatusApplied || got.Outcome != "" {
		t.Errorf("no-outcome close = %+v ok=%v err=%v", got, ok, err)
	}
	if n, _ := s.OpenItemCount(ctx, r.ID); n != 0 {
		t.Errorf("open items = %d", n)
	}
}

func TestLastReview(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	if _, ok, err := s.LastReview(ctx); err != nil || ok {
		t.Fatalf("LastReview on empty = ok %v err %v", ok, err)
	}
	first := mustReview(t, s, "daily")
	if _, err := s.CloseReview(ctx, first.ID, "done"); err != nil {
		t.Fatal(err)
	}
	second := mustReview(t, s, "manual")
	got, ok, err := s.LastReview(ctx)
	if err != nil || !ok || got.ID != second.ID {
		t.Fatalf("LastReview = %+v ok %v err %v, want review %d", got, ok, err, second.ID)
	}
}

func TestLatestWeeklyStart(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	if _, ok, err := s.LatestWeeklyStart(ctx); err != nil || ok {
		t.Fatalf("LatestWeeklyStart on empty = ok %v err %v", ok, err)
	}
	// A daily review does not count.
	d := mustReview(t, s, "daily")
	if _, err := s.CloseReview(ctx, d.ID, store.EndDone); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := s.LatestWeeklyStart(ctx); err != nil || ok {
		t.Fatalf("LatestWeeklyStart with only a daily = ok %v err %v", ok, err)
	}
	// A superseded weekly does not count.
	sup := mustReview(t, s, "weekly")
	if _, err := s.CloseReview(ctx, sup.ID, store.EndSuperseded); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := s.LatestWeeklyStart(ctx); err != nil || ok {
		t.Fatalf("LatestWeeklyStart with only a superseded weekly = ok %v err %v", ok, err)
	}
	// A closed, non-superseded weekly counts.
	done := mustReview(t, s, "weekly")
	if _, err := s.CloseReview(ctx, done.ID, store.EndDone); err != nil {
		t.Fatal(err)
	}
	got, ok, err := s.LatestWeeklyStart(ctx)
	if err != nil || !ok || !got.Equal(done.StartedAt) {
		t.Fatalf("LatestWeeklyStart after a done weekly = %v ok %v err %v, want %v", got, ok, err, done.StartedAt)
	}
	// An open weekly counts and is the latest.
	open := mustReview(t, s, "weekly")
	got, ok, err = s.LatestWeeklyStart(ctx)
	if err != nil || !ok || !got.Equal(open.StartedAt) {
		t.Fatalf("LatestWeeklyStart with an open weekly = %v ok %v err %v, want %v", got, ok, err, open.StartedAt)
	}
}

func TestMarkWrapped(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	r := mustReview(t, s, "daily")
	if ok, err := s.MarkWrapped(ctx, r.ID); err != nil || !ok {
		t.Fatalf("first MarkWrapped = ok %v err %v", ok, err)
	}
	if ok, err := s.MarkWrapped(ctx, r.ID); err != nil || ok {
		t.Fatalf("second MarkWrapped = ok %v err %v", ok, err)
	}
}

func TestProposalsByReview(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	a := mustReview(t, s, "daily")
	p1 := mustProposal(t, s, a.ID, "1")
	p2 := mustProposal(t, s, a.ID, "2")
	if _, err := s.CloseReview(ctx, a.ID, "done"); err != nil {
		t.Fatal(err)
	}
	b := mustReview(t, s, "daily")
	p3 := mustProposal(t, s, b.ID, "3")

	got, err := s.ProposalsByReview(ctx, a.ID)
	if err != nil || len(got) != 2 || got[0].ID != p1.ID || got[1].ID != p2.ID {
		t.Fatalf("ProposalsByReview(a) = %+v err %v", got, err)
	}
	got, err = s.ProposalsByReview(ctx, b.ID)
	if err != nil || len(got) != 1 || got[0].ID != p3.ID {
		t.Fatalf("ProposalsByReview(b) = %+v err %v", got, err)
	}
}

func TestSettersOnMissingRowsReturnNotFound(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	const id = 999
	for name, err := range map[string]error{
		"SetReviewPhase":     s.SetReviewPhase(ctx, id, 2),
		"SetReviewThread":    s.SetReviewThread(ctx, id, "th"),
		"SetProposalMessage": s.SetProposalMessage(ctx, id, "m"),
		"UpdateProposal":     s.UpdateProposal(ctx, id, json.RawMessage(`{}`), ""),
		"SetLaunchDir":       s.SetLaunchDir(ctx, id, "/d"),
		"MarkGone":           s.MarkGone(ctx, id),
		"FinishLaunch":       s.FinishLaunch(ctx, id, "failed", "boom", "", 0),
	} {
		if !errors.Is(err, store.ErrNotFound) {
			t.Errorf("%s on a missing row err = %v, want ErrNotFound", name, err)
		}
	}
}

func TestClaimAndCloseNotFoundAreNotErrors(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	if _, ok, err := s.ClaimForApply(ctx, 999); err != nil || ok {
		t.Errorf("ClaimForApply = ok %v err %v", ok, err)
	}
	if _, ok, err := s.CloseItem(ctx, 999, "done"); err != nil || ok {
		t.Errorf("CloseItem = ok %v err %v", ok, err)
	}
	if _, ok, err := s.ClaimLaunch(ctx, 999); err != nil || ok {
		t.Errorf("ClaimLaunch = ok %v err %v", ok, err)
	}
	if _, ok, err := s.OldestOpenItem(ctx, 999); err != nil || ok {
		t.Errorf("OldestOpenItem = ok %v err %v", ok, err)
	}
	if _, ok, err := s.OpenReview(ctx); err != nil || ok {
		t.Errorf("OpenReview = ok %v err %v", ok, err)
	}
}

func TestRelayMessageDuplicate(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	l, err := s.InsertLaunch(ctx, store.Launch{Request: "x", Dir: "/d"})
	if err != nil {
		t.Fatal(err)
	}
	m := store.RelayMessage{LaunchID: l.ID, RelayID: "0000000000000000001-0000000a", Kind: store.RelayPost, Body: "first"}
	a, ins, err := s.InsertRelayMessage(ctx, m)
	if err != nil || !ins {
		t.Fatalf("first insert = %+v ins=%v err=%v", a, ins, err)
	}
	m.Body = "second"
	b, ins, err := s.InsertRelayMessage(ctx, m)
	if err != nil || ins || b.ID != a.ID || b.Body != "first" {
		t.Fatalf("duplicate insert = %+v ins=%v err=%v", b, ins, err)
	}
	if err := s.SetRelayMessageDiscord(ctx, a.ID, "dm1"); err != nil {
		t.Fatal(err)
	}
	got, err := s.RelayMessageByDiscord(ctx, "dm1")
	if err != nil || got.ID != a.ID {
		t.Fatalf("by discord = %+v err=%v", got, err)
	}
	if _, err := s.RelayMessageByDiscord(ctx, "nope"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("unknown discord id err = %v", err)
	}
	if err := s.AnswerRelayMessage(ctx, a.ID, "yes"); err != nil {
		t.Fatal(err)
	}
	if err := s.AnswerRelayMessage(ctx, a.ID, "again"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("second answer err = %v", err)
	}
	got, _ = s.RelayMessageByDiscord(ctx, "dm1")
	if got.Answer != "yes" || got.AnsweredAt == nil {
		t.Fatalf("answered = %+v", got)
	}
}

func TestAssistRunningUnique(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	al := store.Launch{Kind: store.LaunchKindAssist, Request: "find", TodoistTaskID: "t1", DiscordChannelID: "c1"}
	first, err := s.InsertLaunch(ctx, al)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.InsertLaunch(ctx, al); !errors.Is(err, store.ErrAssistRunning) {
		t.Fatalf("second assist err = %v, want ErrAssistRunning", err)
	}
	other := al
	other.TodoistTaskID = "t2"
	if _, err := s.InsertLaunch(ctx, other); err != nil {
		t.Fatalf("other task: %v", err)
	}
	if _, ok, err := s.ClaimLaunch(ctx, first.ID); err != nil || !ok {
		t.Fatalf("claim = %v, %v", ok, err)
	}
	if err := s.FinishLaunch(ctx, first.ID, "launched", "", "s", 1); err != nil {
		t.Fatal(err)
	}
	if _, err := s.InsertLaunch(ctx, al); !errors.Is(err, store.ErrAssistRunning) {
		t.Fatalf("assist with open relay err = %v, want ErrAssistRunning", err)
	}
	if err := s.CloseRelay(ctx, first.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.CloseRelay(ctx, first.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("second close err = %v", err)
	}
	if _, err := s.InsertLaunch(ctx, al); err != nil {
		t.Fatalf("insert after close: %v", err)
	}
}

func TestFinishLaunchOpensRelay(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	for _, ch := range []string{"", "c1"} {
		l, err := s.InsertLaunch(ctx, store.Launch{Request: "x", Dir: "/d", DiscordChannelID: ch})
		if err != nil {
			t.Fatal(err)
		}
		if _, ok, err := s.ClaimLaunch(ctx, l.ID); err != nil || !ok {
			t.Fatalf("claim = %v, %v", ok, err)
		}
		if err := s.FinishLaunch(ctx, l.ID, "launched", "", "s", 1); err != nil {
			t.Fatal(err)
		}
		got, err := s.GetLaunch(ctx, l.ID)
		if err != nil {
			t.Fatal(err)
		}
		if got.RelayOpen != (ch != "") || got.Kind != store.LaunchKindPlan {
			t.Errorf("channel %q: relay_open=%v kind=%s", ch, got.RelayOpen, got.Kind)
		}
	}
	if n, err := s.OpenRelayCount(ctx); err != nil || n != 1 {
		t.Fatalf("OpenRelayCount = %d, %v", n, err)
	}
}

func TestIdleRelays(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	l, err := s.InsertLaunch(ctx, store.Launch{Request: "x", Dir: "/d", DiscordChannelID: "c1"})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok, err := s.ClaimLaunch(ctx, l.ID); err != nil || !ok {
		t.Fatalf("claim = %v, %v", ok, err)
	}
	if err := s.FinishLaunch(ctx, l.ID, "launched", "", "s", 1); err != nil {
		t.Fatal(err)
	}
	if got, err := s.IdleRelays(ctx, time.Now().Add(-time.Hour)); err != nil || len(got) != 0 {
		t.Fatalf("fresh relay idle = %v, %v", got, err)
	}
	got, err := s.IdleRelays(ctx, time.Now().Add(time.Minute))
	if err != nil || len(got) != 1 || got[0].ID != l.ID {
		t.Fatalf("old relay = %v, %v", got, err)
	}
	if err := s.CloseRelay(ctx, l.ID); err != nil {
		t.Fatal(err)
	}
	if got, err := s.IdleRelays(ctx, time.Now().Add(time.Minute)); err != nil || len(got) != 0 {
		t.Fatalf("closed relay idle = %v, %v", got, err)
	}
}

func TestAssistResultNoReview(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	r := mustReview(t, s, "daily")
	p, err := s.InsertProposal(ctx, store.Proposal{Kind: store.ProposalAssistResult, TodoistTaskID: "t1", RawContent: "x",
		Proposal: json.RawMessage(`{"summary":"s"}`)})
	if err != nil || p.ReviewID != 0 {
		t.Fatalf("insert = %+v, %v", p, err)
	}
	if n, err := s.OpenItemCount(ctx, r.ID); err != nil || n != 0 {
		t.Fatalf("OpenItemCount = %d, %v", n, err)
	}
}

func TestChatPlanLifecycle(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	r := mustReview(t, s, "daily")
	p := mustProposal(t, s, r.ID, "fp")
	mk := func(status string) store.ChatPlan {
		cp, err := s.InsertChatPlan(ctx, store.ChatPlan{ProposalID: p.ID, UserMessage: "m", Reply: "r", Body: "b",
			Actions: json.RawMessage(`[{"type":"complete"}]`), TaskFingerprints: map[string]string{"t1": "fp"}, Status: status})
		if err != nil {
			t.Fatal(err)
		}
		return cp
	}
	a := mk(store.ChatPlanPending)
	if a.Status != "pending" || a.TaskFingerprints["t1"] != "fp" || string(a.Actions) != `[{"type": "complete"}]` {
		t.Fatalf("inserted = %+v", a)
	}
	if err := s.SetChatPlanMessage(ctx, a.ID, "dm1"); err != nil {
		t.Fatal(err)
	}
	if got, err := s.ChatPlanByMessage(ctx, "dm1"); err != nil || got.ID != a.ID || got.DiscordMessageID != "dm1" {
		t.Errorf("ChatPlanByMessage = %+v, %v", got, err)
	}
	if _, err := s.ChatPlanByMessage(ctx, "nope"); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("unknown message err = %v", err)
	}
	if _, err := s.GetChatPlan(ctx, 9999); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("GetChatPlan err = %v", err)
	}

	// Claim: only one tap wins; a running plan cannot be claimed or cancelled.
	if cl, ok, err := s.ClaimChatPlan(ctx, a.ID); err != nil || !ok || cl.Status != "running" {
		t.Fatalf("claim = %+v ok=%v err=%v", cl, ok, err)
	}
	if _, ok, _ := s.ClaimChatPlan(ctx, a.ID); ok {
		t.Error("second claim won")
	}
	if _, ok, _ := s.CancelChatPlan(ctx, a.ID); ok {
		t.Error("cancelled a running plan")
	}
	if err := s.FinishChatPlan(ctx, a.ID, store.ChatPlanFailed); err != nil {
		t.Fatal(err)
	}
	if err := s.FinishChatPlan(ctx, a.ID, store.ChatPlanDone); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("finish of a plan that is not running err = %v", err)
	}
	// A failed plan can be claimed again (Retry) and cancelled.
	if _, ok, _ := s.ClaimChatPlan(ctx, a.ID); !ok {
		t.Error("retry claim lost")
	}
	if err := s.FinishChatPlan(ctx, a.ID, store.ChatPlanDone); err != nil {
		t.Fatal(err)
	}

	b, c, d := mk(store.ChatPlanPending), mk(store.ChatPlanFailed), mk(store.ChatPlanAnswered)
	if cp, ok, _ := s.CancelChatPlan(ctx, b.ID); !ok || cp.Status != "cancelled" {
		t.Errorf("cancel = %+v ok=%v", cp, ok)
	}
	if _, ok, _ := s.CancelChatPlan(ctx, b.ID); ok {
		t.Error("cancelled twice")
	}
	e := mk(store.ChatPlanPending)
	sup, err := s.SupersedeChatPlans(ctx, p.ID)
	if err != nil || len(sup) != 2 || sup[0].ID != c.ID || sup[1].ID != e.ID || sup[0].Status != "superseded" {
		t.Fatalf("supersede = %+v err %v", sup, err)
	}
	var got []string
	all, _ := s.ChatPlans(ctx, p.ID)
	for _, cp := range all {
		got = append(got, cp.Status)
	}
	want := []string{"done", "cancelled", "superseded", "answered", "superseded"}
	if !slices.Equal(got, want) {
		t.Errorf("statuses = %v, want %v (answered plan %d untouched)", got, want, d.ID)
	}
}

func TestMarkStaleMovesChatPlans(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	r := mustReview(t, s, "daily")
	p := mustProposal(t, s, r.ID, "old")
	cp, err := s.InsertChatPlan(ctx, store.ChatPlan{ProposalID: p.ID, UserMessage: "m", Reply: "r", Body: "b", Status: store.ChatPlanPending})
	if err != nil {
		t.Fatal(err)
	}
	np, err := s.MarkStale(ctx, p.ID, "new", "", nil, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := s.GetChatPlan(ctx, cp.ID); got.ProposalID != np.ID {
		t.Errorf("plan proposal = %d, want %d", got.ProposalID, np.ID)
	}
	if old, _ := s.ChatPlans(ctx, p.ID); len(old) != 0 {
		t.Errorf("plans left on the stale row: %+v", old)
	}
}
