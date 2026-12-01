package vault

import (
	"strings"
	"testing"
)

func TestWriteNoteRoundTripDotsInName(t *testing.T) {
	v := newVault(t)
	p := "10-Resources/So... anyway.md"
	if err := v.WriteNote(NoteRequest{Path: p, Mode: ModeCreate, Body: "text"}); err != nil {
		t.Fatal(err)
	}
	got, err := v.ReadNote(p)
	if err != nil || got != "text\n" {
		t.Fatalf("ReadNote = %q, %v", got, err)
	}
}

func TestWriteNoteCreateIdempotent(t *testing.T) {
	v := newVault(t)
	p := "10-Resources/Note.md"
	req := NoteRequest{Path: p, Mode: ModeCreate, Body: "# Hi\n\ntext\n\n"}
	if err := v.WriteNote(req); err != nil {
		t.Fatal(err)
	}
	if err := v.WriteNote(req); err != nil {
		t.Fatalf("same body again = %v, want nil", err)
	}
	if got := read(t, v, p); got != "# Hi\n\ntext\n" {
		t.Errorf("content = %q", got)
	}
	err := v.WriteNote(NoteRequest{Path: p, Mode: ModeCreate, Body: "different"})
	if err == nil || !strings.Contains(err.Error(), "file exists") {
		t.Errorf("different body err = %v, want file exists", err)
	}
	if got := read(t, v, p); got != "# Hi\n\ntext\n" {
		t.Errorf("content after refused create = %q", got)
	}
}

func TestWriteNoteAppendIdempotent(t *testing.T) {
	v := newVault(t)
	p := "10-Resources/Note.md"
	put(t, v.root, p, "old\n")
	req := NoteRequest{Path: p, Mode: ModeAppend, Title: "T", Body: "b"}
	for range 2 {
		if err := v.WriteNote(req); err != nil {
			t.Fatal(err)
		}
	}
	if got := read(t, v, p); got != "old\n\n## T\n\nb\n" {
		t.Fatalf("content = %q", got)
	}
	if err := v.WriteNote(NoteRequest{Path: p, Mode: ModeAppend, Title: "T", Body: "c"}); err != nil {
		t.Fatal(err)
	}
	if got := read(t, v, p); got != "old\n\n## T\n\nb\n\n## T\n\nc\n" {
		t.Errorf("content = %q", got)
	}
}

func TestWriteNoteAppendRefusesWhenChangedMeanwhile(t *testing.T) {
	v := newVault(t)
	p := "10-Resources/Note.md"
	put(t, v.root, p, "a\n")
	v.beforeCommit = func() { put(t, v.root, p, "edited\n") }
	err := v.WriteNote(NoteRequest{Path: p, Mode: ModeAppend, Body: "more"})
	if err == nil || !strings.Contains(err.Error(), "changed while writing") {
		t.Fatalf("err = %v, want changed while writing", err)
	}
	if got := read(t, v, p); got != "edited\n" {
		t.Errorf("content = %q, want the concurrent edit kept", got)
	}
	noTemps(t, v.root+"/10-Resources")
}

func TestRewriteNoteRefusesWhenChangedMeanwhile(t *testing.T) {
	v := newVault(t)
	p := "10-Resources/Note.md"
	put(t, v.root, p, "a\n")
	v.beforeCommit = func() { put(t, v.root, p, "edited\n") }
	err := v.RewriteNote(p, func(old string) (string, error) { return old + "b\n", nil })
	if err == nil || !strings.Contains(err.Error(), "changed while writing") {
		t.Fatalf("err = %v, want changed while writing", err)
	}
	if got := read(t, v, p); got != "edited\n" {
		t.Errorf("content = %q, want the concurrent edit kept", got)
	}
	noTemps(t, v.root+"/10-Resources")
}

func TestWriteNoteCreateDoesNotCallBeforeCommit(t *testing.T) {
	v := newVault(t)
	v.beforeCommit = func() { t.Error("beforeCommit called for create") }
	if err := v.WriteNote(NoteRequest{Path: "10-Resources/N.md", Mode: ModeCreate, Body: "x"}); err != nil {
		t.Fatal(err)
	}
}
