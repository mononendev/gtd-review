package review

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mononendev/gtd-review/internal/proposer"
	"github.com/mononendev/gtd-review/internal/vault"
)

type scanProposer struct {
	fakeProposer
	calls []proposer.ScanInput
	out   []proposer.ScannedAction
	err   error
}

func (s *scanProposer) ScanNotes(_ context.Context, in proposer.ScanInput) ([]proposer.ScannedAction, error) {
	s.calls = append(s.calls, in)
	return s.out, s.err
}

func scanRunner(t *testing.T, p proposer.Proposer) (*Runner, *vault.Vault, string) {
	t.Helper()
	dir := t.TempDir()
	v, err := vault.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 6, 19, 0, 0, 0, time.UTC) // Sunday
	return New(fakeTodo{}, v, proposer.Single(p), Options{Now: func() time.Time { return now }}), v, dir
}

func writeDaily(t *testing.T, v *vault.Vault, name, body string) {
	t.Helper()
	if err := v.WriteNote(vault.NoteRequest{Path: vault.DailyDir + "/" + name + ".md", Mode: vault.ModeCreate, Body: body}); err != nil {
		t.Fatal(err)
	}
}

func TestScanDailyNotes(t *testing.T) {
	sp := &scanProposer{}
	r, v, dir := scanRunner(t, sp)
	writeDaily(t, v, "12-05-2026", "- [ ] call dentist")
	writeDaily(t, v, "12-03-2026", "- [ ] pay rent")
	if err := os.WriteFile(filepath.Join(dir, vault.DailyDir, "12-04-2026.md"), []byte("  \n"), 0o644); err != nil { // blank: skipped
		t.Fatal(err)
	}
	writeDaily(t, v, "12-06-2026", "today") // today: not scanned
	writeDaily(t, v, "11-20-2026", "old")   // outside 7 days
	sp.out = []proposer.ScannedAction{
		{Text: "Call dentist", NotePath: vault.DailyDir + "/12-05-2026.md", Quote: "- [ ] call dentist"},
		{Text: "Foreign", NotePath: vault.DailyDir + "/01-01-2020.md", Quote: "x"},
		{Text: "  ", NotePath: vault.DailyDir + "/12-03-2026.md", Quote: "x"},
		{Text: "Pay rent", NotePath: vault.DailyDir + "/12-03-2026.md", Quote: "- [ ] pay rent"},
	}
	actions, paths, err := r.ScanDailyNotes(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	wantPaths := []string{vault.DailyDir + "/12-05-2026.md", vault.DailyDir + "/12-03-2026.md"}
	if len(paths) != 2 || paths[0] != wantPaths[0] || paths[1] != wantPaths[1] {
		t.Fatalf("paths = %v, want %v (newest first)", paths, wantPaths)
	}
	if len(actions) != 2 || actions[0].Text != "Call dentist" || actions[1].Text != "Pay rent" {
		t.Fatalf("actions = %+v", actions)
	}
	if len(sp.calls) != 1 || len(sp.calls[0].Notes) != 2 || sp.calls[0].Notes[0].Path != wantPaths[0] {
		t.Fatalf("scanner calls = %+v", sp.calls)
	}
	// Open tasks: the checked fake task is excluded.
	if got := sp.calls[0].OpenTasks; len(got) != 2 || got[0] != "second" || got[1] != "first" {
		t.Errorf("open tasks = %v", got)
	}
}

func TestScanDailyNotesNoNotesNoCall(t *testing.T) {
	sp := &scanProposer{}
	r, _, _ := scanRunner(t, sp)
	actions, paths, err := r.ScanDailyNotes(context.Background())
	if err != nil || actions != nil || paths != nil || len(sp.calls) != 0 {
		t.Errorf("got %v %v %v, %d calls", actions, paths, err, len(sp.calls))
	}
}

func TestScanDailyNotesCapsAndErrors(t *testing.T) {
	sp := &scanProposer{}
	r, v, _ := scanRunner(t, sp)
	writeDaily(t, v, "12-05-2026", "x")
	for i := 0; i < 20; i++ {
		sp.out = append(sp.out, proposer.ScannedAction{Text: "a", NotePath: vault.DailyDir + "/12-05-2026.md"})
	}
	if a, _, err := r.ScanDailyNotes(context.Background()); err != nil || len(a) != proposer.MaxScannedActions {
		t.Errorf("len %d err %v, want %d", len(a), err, proposer.MaxScannedActions)
	}
	sp.err = errors.New("boom")
	if _, _, err := r.ScanDailyNotes(context.Background()); err == nil {
		t.Error("scanner error swallowed")
	}
	r2, v2, _ := scanRunner(t, fakeProposer{})
	writeDaily(t, v2, "12-05-2026", "x")
	if _, _, err := r2.ScanDailyNotes(context.Background()); err == nil {
		t.Error("proposer without ScanNotes accepted")
	}
}

func TestActivationItem(t *testing.T) {
	r, _, _ := scanRunner(t, fakeProposer{})
	it, err := r.Inbox(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	a, err := r.ActivationItem(context.Background(), it[0].Task)
	if err != nil || a.Input.Source != proposer.SourceActivate || a.IsCapture() || a.Fingerprint == "" {
		t.Errorf("activation item = %+v, %v", a, err)
	}
}

func TestScanDailyNotesTruncates(t *testing.T) {
	sp := &scanProposer{}
	r, v, _ := scanRunner(t, sp)
	writeDaily(t, v, "12-05-2026", strings.Repeat("é", 13000))
	sp.out = []proposer.ScannedAction{{Text: strings.Repeat("ü", 600), NotePath: vault.DailyDir + "/12-05-2026.md"}}
	actions, _, err := r.ScanDailyNotes(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if n := len([]rune(sp.calls[0].Notes[0].Body)); n != 12000 {
		t.Errorf("note body = %d runes, want 12000", n)
	}
	if len(actions) != 1 || len([]rune(actions[0].Text)) != 500 {
		t.Errorf("actions = %+v, want one 500-rune text", actions)
	}
}
