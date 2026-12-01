package bot

import (
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"

	"github.com/mononendev/gtd-review/internal/store"
	"github.com/mononendev/gtd-review/internal/todoist"
)

func TestCloseIDEmptyOutcomeRoundTrips(t *testing.T) {
	id := closeID(42, "")
	if id != "close:42:" {
		t.Fatalf("closeID = %q", id)
	}
	verb, n, extra, err := parseID(id)
	if err != nil || verb != verbClose || n != 42 || extra != "" {
		t.Fatalf("parseID = %q %d %q %v", verb, n, extra, err)
	}
	if _, ok := closeLines[extra]; !ok {
		t.Fatal("the empty outcome has no close line")
	}
}

func TestOverdueOrderSortsUndatedLast(t *testing.T) {
	day := func(d int) time.Time { return time.Date(2026, 1, d, 0, 0, 0, 0, time.UTC) }
	due := func(s string) *todoist.Due { return &todoist.Due{Date: s} }
	tasks := []todoist.Task{
		{ID: "undated-old", AddedAt: day(1)},
		{ID: "empty-date", AddedAt: day(2), Due: due("")},
		{ID: "late", AddedAt: day(1), Due: due("2026-03-01")},
		{ID: "early-new", AddedAt: day(9), Due: due("2026-02-01")},
		{ID: "early-old-b", AddedAt: day(3), Due: due("2026-02-01")},
		{ID: "early-old-a", AddedAt: day(3), Due: due("2026-02-01")},
	}
	var got []string
	for _, tk := range overdueOrder(tasks, nil) {
		got = append(got, tk.ID)
	}
	want := []string{"early-old-a", "early-old-b", "early-new", "late", "undated-old", "empty-date"}
	if !slices.Equal(got, want) {
		t.Fatalf("order = %v, want %v", got, want)
	}
}

func TestDumpLines(t *testing.T) {
	got, more := dumpLines("- [ ] a\n* b\n• c\n\n  d  ")
	if !slices.Equal(got, []string{"a", "b", "c", "d"}) || more {
		t.Fatalf("got %v %v", got, more)
	}
	for _, in := range []string{"- [x] done", "- [X] done"} {
		if got, _ := dumpLines(in); !slices.Equal(got, []string{"done"}) {
			t.Fatalf("%q -> %v", in, got)
		}
	}
	var many string
	for i := 0; i < 21; i++ {
		many += fmt.Sprintf("line %d\n", i)
	}
	got, more = dumpLines(many)
	if len(got) != 20 || !more {
		t.Fatalf("21 lines -> %d, more=%v", len(got), more)
	}
	if got, more := dumpLines(" \n\n"); len(got) != 0 || more {
		t.Fatalf("blank -> %v %v", got, more)
	}
}

func TestDiscordCode(t *testing.T) {
	if c, ok := discordCode(restErr(discordgo.ErrCodeMissingAccess)); !ok || c != discordgo.ErrCodeMissingAccess {
		t.Fatalf("got %d %v", c, ok)
	}
	if c, ok := discordCode(fmt.Errorf("wrapped: %w", restErr(discordgo.ErrCodeUnknownMessage))); !ok || c != discordgo.ErrCodeUnknownMessage {
		t.Fatalf("wrapped: %d %v", c, ok)
	}
	if _, ok := discordCode(errors.New("plain")); ok {
		t.Fatal("plain error has a code")
	}
	if _, ok := discordCode(&discordgo.RESTError{}); ok {
		t.Fatal("RESTError without message has a code")
	}
	if _, ok := discordCode(nil); ok {
		t.Fatal("nil error has a code")
	}
}

func TestParseProposalJSON(t *testing.T) {
	p := store.Proposal{Kind: store.ProposalOverdue, Proposal: []byte(`{"project":"P","due":"2026-01-01"}`)}
	o, ok := parseProposalJSON[overdueInfo](p, store.ProposalOverdue)
	if !ok || o.Project != "P" || o.Due != "2026-01-01" {
		t.Fatalf("got %+v %v", o, ok)
	}
	if _, ok := parseProposalJSON[overdueInfo](p, store.ProposalZombie); ok {
		t.Fatal("wrong kind parsed")
	}
	p.Proposal = nil
	if _, ok := parseProposalJSON[overdueInfo](p, store.ProposalOverdue); ok {
		t.Fatal("empty JSON parsed")
	}
	p.Proposal = []byte(`{`)
	if _, ok := parseProposalJSON[overdueInfo](p, store.ProposalOverdue); ok {
		t.Fatal("bad JSON parsed")
	}
}
