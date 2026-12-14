package proposer

import "testing"

type routeFake struct{ Proposer }

func TestRoutesFor(t *testing.T) {
	d, o := &routeFake{}, &routeFake{}
	r := Routes{Default: d, ByKind: map[string]Proposer{"overdue": o}}
	if r.For("overdue") != o || r.For("inbox") != d {
		t.Error("For must return the kind's route, else the default")
	}
	if Single(d).For("overdue") != d {
		t.Error("Single must route every kind to the proposer")
	}
}

func TestRoutesDistinctOrder(t *testing.T) {
	d, a, b := &routeFake{}, &routeFake{}, &routeFake{}
	r := Routes{Default: d, ByKind: map[string]Proposer{"zombie": b, "capture": a, "inbox": d, "overdue": a}}
	got := r.Distinct()
	if len(got) != 3 || got[0] != d || got[1] != a || got[2] != b {
		t.Errorf("distinct = %v", got)
	}
}
