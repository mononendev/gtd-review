package apply_test

import (
	"testing"

	"github.com/mononendev/gtd-review/internal/apply"
	"github.com/mononendev/gtd-review/internal/config"
	"github.com/mononendev/gtd-review/internal/proposer"
	"github.com/mononendev/gtd-review/internal/store"
	"github.com/mononendev/gtd-review/internal/vault"
)

const hub = "10-Resources/Dev/Dev Overview.md"

func linkedNote(mode string) *proposer.Proposal {
	return prop("note", func(p *proposer.Proposal) {
		p.Note = &proposer.NoteProposal{Path: "10-Resources/Dev/New Thing.md", Mode: mode, Title: "New Thing", Body: "b", LinkFrom: new(hub)}
	})
}

func TestNoteLinkFromStepOrder(t *testing.T) {
	e := newEnv(t)
	e.v.notes[hub] = "# Dev\n"
	p := e.add(inbox("t1"), linkedNote("create"))
	res := e.apply(config.WriteLive, apply.Request{ProposalID: p.ID, Kind: apply.KindApply})
	eq(t, "status", res.Status, apply.StatusApplied)
	eq(t, "steps", stepNames(res), "write_note:ok,write_note:ok,delete:ok")
	eq(t, "calls", len(e.v.calls), 2)
	eq(t, "create path", e.v.calls[0].Path, "10-Resources/Dev/New Thing.md")
	eq(t, "hub path", e.v.calls[1].Path, hub)
	eq(t, "hub mode", e.v.calls[1].Mode, vault.ModeAppend)
	eq(t, "hub body", e.v.calls[1].Body, "- [[New Thing]]")
	eq(t, "hub title", e.v.calls[1].Title, "")
}

func TestNoteLinkFromDryRun(t *testing.T) {
	e := newEnv(t)
	p := e.add(inbox("t1"), linkedNote("create"))
	res := e.apply(config.WriteDryRun, apply.Request{ProposalID: p.ID, Kind: apply.KindApply})
	eq(t, "steps", stepNames(res), "write_note:dry_run,write_note:dry_run,delete:dry_run")
	eq(t, "writes", len(e.td.writes)+len(e.v.calls), 0)
}

func TestNoteLinkFromWithAppendRefused(t *testing.T) {
	e := newEnv(t)
	p := e.add(inbox("t1"), linkedNote("append"))
	res := e.apply(config.WriteLive, apply.Request{ProposalID: p.ID, Kind: apply.KindApply})
	eq(t, "status", res.Status, apply.StatusRefused)
	eq(t, "problem", res.Problem, "note link_from is only valid for create")
	eq(t, "writes", len(e.td.writes)+len(e.v.calls), 0)
}

func TestCaptureLinkFrom(t *testing.T) {
	e := newEnv(t)
	n := linkedNote("create")
	n.Note.Path = "Swole/Bench.md"
	p := e.addCapture(n)
	res := e.applyCapture(config.WriteLive, apply.Request{ProposalID: p.ID, Kind: apply.KindApply})
	eq(t, "steps", stepNames(res), "write_note:ok,write_note:ok")
	eq(t, "hub body", e.v.calls[1].Body, "- [[Bench]]")
}

func TestTaskNoteLinkFromAfterWrite(t *testing.T) {
	e := newEnv(t)
	p := e.add(inbox("t1"), prop("task", func(p *proposer.Proposal) {
		p.Project, p.Priority = new("Software"), new("p3")
		p.Note = &proposer.NoteProposal{Path: "Swole/x.md", Mode: "create", Title: "x", Body: "b", LinkFrom: new(hub)}
	}))
	res := e.apply(config.WriteDryRun, apply.Request{ProposalID: p.ID, Kind: apply.KindApply})
	eq(t, "steps", stepNames(res), "write_note:dry_run,write_note:dry_run,move:dry_run,update:dry_run")
}

const noteText = "See [[Ceph]] and [[Missing]] here."

func linkRow(e *env, kind string, stored any) store.Proposal {
	e.v.notes["10-Resources/Dev/A.md"] = noteText
	return e.addRow(kind, nil, "", "10-Resources/Dev/A.md", stored)
}

func TestLinkEditRewrite(t *testing.T) {
	e := newEnv(t)
	p := linkRow(e, store.ProposalLinkEdit, vault.NoteEdits{Path: "10-Resources/Dev/A.md", Edits: []vault.LinkEdit{
		{Start: 4, End: 10, Old: "[[Ceph]]", New: "[[Ceph Pools]]", Why: "dead"},
	}})
	// Old does not match text[4:10]: the rewrite must fail and leave the note untouched.
	res := e.apply(config.WriteLive, apply.Request{ProposalID: p.ID, Kind: apply.KindLinkEdit})
	eq(t, "status", res.Status, apply.StatusFailed)
	eq(t, "note", e.v.notes["10-Resources/Dev/A.md"], noteText)

	e2 := newEnv(t)
	p = linkRow(e2, store.ProposalLinkEdit, vault.NoteEdits{Path: "10-Resources/Dev/A.md", Edits: []vault.LinkEdit{
		{Start: 4, End: 12, Old: "[[Ceph]]", New: "[[Ceph Pools|Ceph]]", Why: "dead"},
	}})
	res = e2.apply(config.WriteLive, apply.Request{ProposalID: p.ID, Kind: apply.KindLinkEdit})
	eq(t, "status", res.Status, apply.StatusApplied)
	eq(t, "outcome", res.Outcome, store.OutcomeLinked)
	eq(t, "note", e2.v.notes["10-Resources/Dev/A.md"], "See [[Ceph Pools|Ceph]] and [[Missing]] here.")
	eq(t, "calls", len(e2.v.calls), 0)
}

func deadLink() vault.DeadLink {
	return vault.DeadLink{
		Path: "10-Resources/Dev/A.md", Old: "[[Missing#H|x]]",
		Link:    vault.WikiLink{Start: 21, End: 36, Target: "Missing", Heading: "#H", Alias: "x"},
		Options: []vault.LinkOption{{Path: "10-Resources/Dev/Other.md", Name: "Other"}, {Path: "10-Resources/Car/Belt.md", Name: "Belt"}},
	}
}

func TestDeadLinkRelinkAndUnlink(t *testing.T) {
	d := deadLink()
	d.Old, d.Link = "[[Missing]]", vault.WikiLink{Start: 17, End: 28, Target: "Missing"}

	e := newEnv(t)
	p := linkRow(e, store.ProposalDeadLink, d)
	res := e.apply(config.WriteLive, apply.Request{ProposalID: p.ID, Kind: apply.KindRelink, NotePath: "10-Resources/Car/Belt.md"})
	eq(t, "status", res.Status, apply.StatusApplied)
	eq(t, "outcome", res.Outcome, store.OutcomeLinked)
	eq(t, "relinked", e.v.notes["10-Resources/Dev/A.md"], "See [[Ceph]] and [[Belt|Missing]] here.")

	e = newEnv(t)
	p = linkRow(e, store.ProposalDeadLink, d)
	res = e.apply(config.WriteLive, apply.Request{ProposalID: p.ID, Kind: apply.KindUnlink})
	eq(t, "status", res.Status, apply.StatusApplied)
	eq(t, "outcome", res.Outcome, store.OutcomeUnlinked)
	eq(t, "unlinked", e.v.notes["10-Resources/Dev/A.md"], "See [[Ceph]] and Missing here.")
}

func TestLinkRowRefusals(t *testing.T) {
	e := newEnv(t)
	dead := linkRow(e, store.ProposalDeadLink, deadLink())
	res := e.apply(config.WriteLive, apply.Request{ProposalID: dead.ID, Kind: apply.KindRelink, NotePath: "10-Resources/Dev/Nope.md"})
	eq(t, "status", res.Status, apply.StatusRefused)
	eq(t, "problem", res.Problem, "that note is not one of the options")

	orphan := linkRow(e, store.ProposalOrphanNote, vault.Orphan{
		Path: "10-Resources/Dev/A.md", Name: "A", Hubs: []vault.LinkOption{{Path: hub, Name: "Dev Overview"}},
	})
	res = e.apply(config.WriteLive, apply.Request{ProposalID: orphan.ID, Kind: apply.KindLinkFrom, NotePath: "10-Resources/Dev/Other.md"})
	eq(t, "orphan problem", res.Problem, "that note is not one of the options")
	res = e.apply(config.WriteLive, apply.Request{ProposalID: orphan.ID, Kind: apply.KindApply})
	eq(t, "wrong kind", res.Problem, `"apply" does not apply to this item`)
	eq(t, "writes", len(e.v.calls)+len(e.v.rewrites), 0)
}

func TestOrphanLinkFrom(t *testing.T) {
	e := newEnv(t)
	e.v.notes[hub] = "# Dev\n"
	p := linkRow(e, store.ProposalOrphanNote, vault.Orphan{
		Path: "10-Resources/Dev/A.md", Name: "A", Hubs: []vault.LinkOption{{Path: hub, Name: "Dev Overview"}},
	})
	res := e.apply(config.WriteDryRun, apply.Request{ProposalID: p.ID, Kind: apply.KindLinkFrom, NotePath: hub})
	eq(t, "dry steps", stepNames(res), "write_note:dry_run")
	eq(t, "dry calls", len(e.v.calls), 0)

	p = linkRow(e, store.ProposalOrphanNote, vault.Orphan{
		Path: "10-Resources/Dev/A.md", Name: "A", Hubs: []vault.LinkOption{{Path: hub, Name: "Dev Overview"}},
	})
	res = e.apply(config.WriteLive, apply.Request{ProposalID: p.ID, Kind: apply.KindLinkFrom, NotePath: hub})
	eq(t, "status", res.Status, apply.StatusApplied)
	eq(t, "outcome", res.Outcome, store.OutcomeLinked)
	eq(t, "body", e.v.calls[0].Body, "- [[A]]")
	eq(t, "path", e.v.calls[0].Path, hub)
}
