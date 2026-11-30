package apply_test

import (
	"context"
	"errors"
	"testing"

	"github.com/mononendev/gtd-review/internal/apply"
	"github.com/mononendev/gtd-review/internal/config"
	"github.com/mononendev/gtd-review/internal/store"
)

func (e *env) comment(mode config.WriteMode, id int64) (apply.StepResult, bool) {
	e.t.Helper()
	res, gone, err := e.app(mode).Comment(context.Background(), id, "omp plan session started")
	if err != nil {
		e.t.Fatal(err)
	}
	return res, gone
}

func (e *env) steps(id int64) []store.ApplyStep {
	e.t.Helper()
	s, err := e.st.ApplySteps(context.Background(), id)
	if err != nil {
		e.t.Fatal(err)
	}
	return s
}

func TestCommentThenSomedayIsNotStale(t *testing.T) {
	e := newEnv(t)
	p := e.add(inbox("t1"), nil)
	res, gone := e.comment(config.WriteLive, p.ID)
	if gone || res.Step != "comment" || res.Status != store.StepOK {
		t.Fatalf("comment = %+v gone=%v", res, gone)
	}
	eq(t, "writes", e.td.writes, []string{"comment"})
	if st := e.steps(p.ID); len(st) != 1 || st[0].TaskFingerprintAfter == "" {
		t.Fatalf("steps = %+v (the step must record the fingerprint after the note count changed)", st)
	}
	got := e.apply(config.WriteLive, apply.Request{ProposalID: p.ID, Kind: apply.KindSomeday})
	eq(t, "status after comment", got.Status, apply.StatusApplied)
}

func TestCommentOnChangedTaskRecordsNoFingerprint(t *testing.T) {
	e := newEnv(t)
	p := e.add(inbox("t1"), nil)
	changed := e.td.tasks["t1"]
	changed.Content = "edited elsewhere"
	e.td.tasks["t1"] = changed
	if res, _ := e.comment(config.WriteLive, p.ID); res.Status != store.StepOK {
		t.Fatalf("comment = %+v", res)
	}
	if st := e.steps(p.ID); st[0].TaskFingerprintAfter != "" {
		t.Fatalf("fingerprint recorded for a changed task: %+v", st)
	}
	// the guard still sees the outside edit
	eq(t, "status", e.apply(config.WriteLive, apply.Request{ProposalID: p.ID, Kind: apply.KindSomeday}).Status, apply.StatusStale)
}

func TestCommentDryRunRecordsAndWritesNothing(t *testing.T) {
	e := newEnv(t)
	p := e.add(inbox("t1"), nil)
	res, gone := e.comment(config.WriteDryRun, p.ID)
	if gone || res.Status != store.StepDryRun {
		t.Fatalf("comment = %+v gone=%v", res, gone)
	}
	eq(t, "writes", len(e.td.writes), 0)
	if st := e.steps(p.ID); len(st) != 1 || st[0].Step != "comment" || st[0].Status != store.StepDryRun {
		t.Fatalf("steps = %+v", st)
	}
}

func TestCommentOnGoneTaskRecordsNothing(t *testing.T) {
	e := newEnv(t)
	p := e.add(inbox("t1"), nil)
	delete(e.td.tasks, "t1")
	if _, gone := e.comment(config.WriteLive, p.ID); !gone {
		t.Fatal("not reported gone")
	}
	if st := e.steps(p.ID); len(st) != 0 || len(e.td.writes) != 0 {
		t.Fatalf("steps = %+v writes = %v", st, e.td.writes)
	}
}

func TestCommentFailureIsRecorded(t *testing.T) {
	e := newEnv(t)
	p := e.add(inbox("t1"), nil)
	e.td.failOn["comment"] = errors.New("HTTP 500")
	res, _ := e.comment(config.WriteLive, p.ID)
	if res.Status != store.StepFailed || res.Error == "" {
		t.Fatalf("comment = %+v", res)
	}
	if st := e.steps(p.ID); len(st) != 1 || st[0].Status != store.StepFailed {
		t.Fatalf("steps = %+v", st)
	}
}
