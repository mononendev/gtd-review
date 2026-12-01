package vault

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestParseWikiLinks(t *testing.T) {
	text := "---\ntags: [[fm]]\n---\nSee [[Ceph#Pools|pools]], ![[img.png]], `[[code]]` and a fenced [[x]]\n" +
		"```\n[[fenced]]\n```\n[[ Spaced ]] [[#only heading]] [[Ceph#^blk]]"
	got := ParseWikiLinks(text)
	want := []WikiLink{
		{Target: "Ceph", Heading: "#Pools", Alias: "pools"},
		{Target: "img.png", Embed: true},
		{Target: "x"},
		{Target: "Spaced"},
		{Target: "Ceph", Heading: "#^blk"},
	}
	if len(got) != len(want) {
		t.Fatalf("got %+v", got)
	}
	for i, w := range want {
		g := got[i]
		if g.Target != w.Target || g.Heading != w.Heading || g.Alias != w.Alias || g.Embed != w.Embed {
			t.Errorf("link %d = %+v, want %+v", i, g, w)
		}
		if text[g.Start:g.End][len(text[g.Start:g.End])-2:] != "]]" || !strings.Contains(text[g.Start:g.End], "[[") {
			t.Errorf("link %d offsets cover %q", i, text[g.Start:g.End])
		}
	}
	if got[1].Display() != "img.png" || got[0].Display() != "pools" {
		t.Errorf("Display = %q, %q", got[1].Display(), got[0].Display())
	}
}

func TestParseWikiLinksFenceDoesNotLeak(t *testing.T) {
	// An unclosed fence hides the rest; a closed one must not hide what follows.
	got := ParseWikiLinks("```\n[[a]]\n```\n[[b]]\n```\n[[c]]")
	if len(got) != 1 || got[0].Target != "b" {
		t.Errorf("got %+v", got)
	}
}

func TestFormatWikiLink(t *testing.T) {
	for _, c := range []struct {
		t, h, a string
		e       bool
		want    string
	}{
		{"A", "", "", false, "[[A]]"},
		{"A", "#H", "x", false, "[[A#H|x]]"},
		{"A", "", "x", true, "![[A|x]]"},
	} {
		if got := FormatWikiLink(c.t, c.h, c.a, c.e); got != c.want {
			t.Errorf("FormatWikiLink = %q, want %q", got, c.want)
		}
	}
}

func TestGraphResolve(t *testing.T) {
	v := newVault(t)
	put(t, v.root, "10-Resources/Dev/Ceph.md", "# Ceph\n")
	put(t, v.root, "10-Resources/Dev/Same.md", "[[Ceph]] [[Missing]] ![[pic.png]] [[Nope.canvas]]")
	put(t, v.root, "10-Resources/Car/Same.md", "x")
	put(t, v.root, ".obsidian/Hidden.md", "[[Ceph]]")
	g, err := v.Graph()
	if err != nil {
		t.Fatal(err)
	}
	if got := g.Resolve("ceph"); !reflect.DeepEqual(got, []string{"10-Resources/Dev/Ceph.md"}) {
		t.Errorf("Resolve(ceph) = %v", got)
	}
	if got := g.Resolve("Dev/Ceph.md"); !reflect.DeepEqual(got, []string{"10-Resources/Dev/Ceph.md"}) {
		t.Errorf("Resolve(Dev/Ceph.md) = %v", got)
	}
	if got := g.Resolve("Same"); len(got) != 2 {
		t.Errorf("Resolve(Same) = %v, want 2 paths", got)
	}
	if got := g.Resolve("Car/Same"); len(got) != 1 {
		t.Errorf("Resolve(Car/Same) = %v", got)
	}
	if g.LinkName("10-Resources/Dev/Ceph.md") != "Ceph" || g.LinkName("10-Resources/Car/Same.md") != "10-Resources/Car/Same" {
		t.Errorf("LinkName = %q, %q", g.LinkName("10-Resources/Dev/Ceph.md"), g.LinkName("10-Resources/Car/Same.md"))
	}
	same := "10-Resources/Dev/Same.md"
	if d := g.deadLinks("[[Ceph]] [[Missing]] ![[pic.png]] [[Nope.canvas]]"); len(d) != 1 || d[0].Target != "Missing" {
		t.Errorf("dead = %+v, want only Missing (attachments are not dead)", d)
	}
	if !reflect.DeepEqual(g.Inbound("10-Resources/Dev/Ceph.md"), []string{same}) {
		t.Errorf("Inbound = %v (hidden notes must not count)", g.Inbound("10-Resources/Dev/Ceph.md"))
	}
	if !reflect.DeepEqual(g.Neighbors(same), []string{"10-Resources/Dev/Ceph.md"}) {
		t.Errorf("Neighbors = %v", g.Neighbors(same))
	}
}

func TestApplyEdits(t *testing.T) {
	text := "aa bb cc"
	got, err := ApplyEdits(text, []LinkEdit{
		{Start: 6, End: 8, Old: "cc", New: "[[cc]]"},
		{Start: 0, End: 2, Old: "aa", New: "[[aa]]"},
	})
	if err != nil || got != "[[aa]] bb [[cc]]" {
		t.Errorf("got %q, %v", got, err)
	}
	if _, err := ApplyEdits(text, []LinkEdit{{Start: 0, End: 2, Old: "zz", New: "x"}}); err == nil ||
		err.Error() != "note changed since the review read it" {
		t.Errorf("changed Old: err = %v", err)
	}
	if _, err := ApplyEdits(text, []LinkEdit{{Start: 6, End: 20, Old: "cc", New: "x"}}); err == nil {
		t.Error("out of bounds: nil error")
	}
	if _, err := ApplyEdits(text, []LinkEdit{{Start: 0, End: 4, Old: "aa b", New: "x"}, {Start: 3, End: 5, Old: "bb", New: "y"}}); err == nil ||
		err.Error() != "edits overlap" {
		t.Errorf("overlap: err = %v", err)
	}
}

func TestRewriteNoteKeepsBytesPastReadCap(t *testing.T) {
	v := newVault(t)
	body := "start Ceph\n" + strings.Repeat("x", 100<<10) + "\nend\n"
	put(t, v.root, "10-Resources/Big.md", body)
	full := filepath.Join(v.root, "10-Resources/Big.md")
	if err := os.Chmod(full, 0o600); err != nil {
		t.Fatal(err)
	}
	err := v.RewriteNote("10-Resources/Big.md", func(old string) (string, error) {
		return ApplyEdits(old, []LinkEdit{{Start: 6, End: 10, Old: "Ceph", New: "[[Ceph]]"}})
	})
	if err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(full)
	if want := strings.Replace(body, "start Ceph", "start [[Ceph]]", 1); string(got) != want {
		t.Errorf("rewritten note lost or changed bytes: len %d, want %d", len(got), len(want))
	}
	if fi, _ := os.Stat(full); fi.Mode().Perm() != 0o600 {
		t.Errorf("mode = %v, want 0600", fi.Mode().Perm())
	}
}

func TestRewriteNoteRefusals(t *testing.T) {
	v := newVault(t)
	put(t, v.root, "10-Resources/A.md", "a")
	put(t, v.root, "Other/B.md", "b")
	if err := v.RewriteNote("Other/B.md", func(s string) (string, error) { return "x", nil }); err == nil {
		t.Error("path outside the write roots: nil error")
	}
	if err := v.RewriteNote("10-Resources/Missing.md", func(s string) (string, error) { return "x", nil }); err == nil {
		t.Error("missing note: nil error")
	}
	if err := v.RewriteNote("10-Resources/A.md", func(s string) (string, error) { return "", os.ErrInvalid }); err == nil ||
		!strings.Contains(err.Error(), "rewrite 10-Resources/A.md") {
		t.Errorf("edit error: %v", err)
	}
	if got, _ := os.ReadFile(filepath.Join(v.root, "10-Resources/A.md")); string(got) != "a" {
		t.Errorf("note changed after a refused rewrite: %q", got)
	}
}
