package vault

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const testTemplate = "# Obsidian Note Template\n\n```\n# [Descriptive Title]\n\n**Created:** YYYY-MM-DD\n" +
	"**Source:** Todoist — [original task text]\n**Project:** [Todoist project name]\n\n## Notes\n\n" +
	"[Content here — paste stuff]\n```\n\n## Guidelines\n\n- Title: noun phrase\n"

func put(t *testing.T, root, rel, content string) {
	t.Helper()
	p := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func newVault(t *testing.T) *Vault {
	t.Helper()
	v, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func TestOpen(t *testing.T) {
	if _, err := Open(filepath.Join(t.TempDir(), "missing")); err == nil {
		t.Error("Open(missing) = nil error")
	}
	f := filepath.Join(t.TempDir(), "f")
	os.WriteFile(f, nil, 0o644)
	if _, err := Open(f); err == nil {
		t.Error("Open(file) = nil error")
	}
}

func TestReferences(t *testing.T) {
	v := newVault(t)
	if _, err := v.References(); err == nil {
		t.Fatal("References on empty vault = nil error")
	}
	d := "00-System/Utility/skills/daily-review/"
	put(t, v.root, d+"SKILL.md", "skill")
	put(t, v.root, d+"references/label-rules.md", "labels")
	put(t, v.root, d+"references/project-map.md", "map")
	put(t, v.root, d+"references/obsidian-note-template.md", "tmpl")
	got, err := v.References()
	if err != nil {
		t.Fatal(err)
	}
	want := References{Skill: "skill", LabelRules: "labels", ProjectMap: "map", NoteTemplate: "tmpl"}
	if got != want {
		t.Errorf("References = %+v, want %+v", got, want)
	}
	// Edits are picked up on the next call.
	put(t, v.root, d+"SKILL.md", "skill v2")
	got, _ = v.References()
	if got.Skill != "skill v2" {
		t.Errorf("Skill after edit = %q", got.Skill)
	}
}

func TestSearch(t *testing.T) {
	v := newVault(t)
	put(t, v.root, "10-Resources/Infrastructure/Ceph Blip.md", "# Midnight storage event\nbody")
	put(t, v.root, "10-Resources/Infrastructure/Misc.md", "---\ntags: x\n---\n# Ceph cluster upgrade plan\nbody")
	put(t, v.root, "10-Resources/Infrastructure/Ceph Upgrade Plan.md", "# Ceph upgrade plan\nbody")
	put(t, v.root, "10-Resources/Gaming/Zelda.md", "# Zelda notes\nceph ceph ceph in body only")
	put(t, v.root, ".obsidian/ceph upgrade.md", "# ceph upgrade")
	put(t, v.root, "10-Resources/.trash/ceph upgrade old.md", "# ceph upgrade")
	put(t, v.root, "10-Resources/Infrastructure/ceph upgrade.txt", "# ceph upgrade")
	put(t, v.root, "10-Resources/Infrastructure/Stopwords.md", "# The and for with")

	got := v.Search("Ceph upgrade!", 5)
	var paths []string
	for _, c := range got {
		paths = append(paths, c.Path)
	}
	want := []string{
		"10-Resources/Infrastructure/Ceph Upgrade Plan.md", // name: ceph+upgrade
		"10-Resources/Infrastructure/Misc.md",              // heading: ceph+upgrade
		"10-Resources/Infrastructure/Ceph Blip.md",         // name: ceph
		"10-Resources/Gaming/Zelda.md",                     // body only: ceph
	}
	if strings.Join(paths, "|") != strings.Join(want, "|") {
		t.Errorf("Search = %v, want %v", paths, want)
	}

	if got := v.Search("the and for with", 5); len(got) != 0 {
		t.Errorf("stopword-only query = %v, want none", got)
	}
	if got := v.Search("is it ok", 5); len(got) != 0 {
		t.Errorf("short-token query = %v, want none", got)
	}
	if got := v.Search("ceph", 1); len(got) != 1 {
		t.Errorf("limit 1 returned %d", len(got))
	}
	if got := v.Search("ceph", 0); got != nil {
		t.Errorf("limit 0 = %v", got)
	}
}

func TestSearchBodyAndPlurals(t *testing.T) {
	v := newVault(t)
	put(t, v.root, "10-Resources/Personal/Social & Philosophy.md",
		"# Social & Philosophy\n\n- **Quotes:** \"It is possible to commit no mistakes and still lose.\"\n")
	put(t, v.root, "10-Resources/Personal/Unrelated.md", "# Gardening\ntomatoes and beans")
	put(t, v.root, "10-Resources/Reading/Quote Collection.md", "# Collected sayings\nnothing relevant")
	put(t, v.root, "10-Resources/Reading/Heading.md", "# Famous quotes\nnothing relevant")

	var paths []string
	for _, c := range v.Search("a quote about mistakes", 5) {
		paths = append(paths, c.Path)
	}
	want := []string{
		"10-Resources/Reading/Heading.md",              // heading: quote (folded)
		"10-Resources/Reading/Quote Collection.md",     // name: quote
		"10-Resources/Personal/Social & Philosophy.md", // body only: quote+mistakes
	}
	if strings.Join(paths, "|") != strings.Join(want, "|") {
		t.Errorf("Search = %v, want %v", paths, want)
	}
	// Body-only plural: query "quotes" finds the singular and vice versa.
	if got := v.Search("quote", 5); len(got) == 0 || got[len(got)-1].Path != "10-Resources/Personal/Social & Philosophy.md" {
		t.Errorf("body match missing: %v", got)
	}
	// Only the first 8 KiB of a body is searched.
	put(t, v.root, "10-Resources/Big.md", "# Big\n"+strings.Repeat("x", headBytes)+" zebra")
	if got := v.Search("zebra", 5); len(got) != 0 {
		t.Errorf("text beyond the read cap matched: %v", got)
	}
}

func TestSearchIgnoresURLsAndNonWriteRoots(t *testing.T) {
	v := newVault(t)
	put(t, v.root, "00-System/Utility/Reddit tips.md", "# Tips\nreddit piracy comments https://www.reddit.com/r/Piracy/s/kvEhgZjgWX")
	put(t, v.root, "20-Archive/old.md", "# Old\nthe reddit piracy thread")
	put(t, v.root, "10-Resources/Links.md", "# Links\nsee https://www.reddit.com/r/Piracy/s/abc and http://example.com/page")
	got := v.Search("https://www.reddit.com/r/Piracy/s/kvEhgZjgWX", 5)
	if len(got) != 0 {
		t.Errorf("URL-only query found %v", got)
	}
	// Words outside URLs still match, but only in the write roots' bodies.
	var paths []string
	for _, c := range v.Search("reddit piracy thread", 5) {
		paths = append(paths, c.Path)
	}
	if strings.Join(paths, "|") != "00-System/Utility/Reddit tips.md" {
		// name match in 00-System is allowed (name weight), body-only matches in 00-System/20-Archive are not.
		t.Errorf("Search = %v", paths)
	}
	// A URL's words in a body do not match a query word.
	if got := v.Search("example page", 5); len(got) != 0 {
		t.Errorf("URL text in a body matched: %v", got)
	}
}

func TestNoteIndex(t *testing.T) {
	v := newVault(t)
	put(t, v.root, "10-Resources/B.md", "x")
	put(t, v.root, "10-Resources/A/z.md", "x")
	put(t, v.root, "10-Resources/.trash/old.md", "x")
	put(t, v.root, "10-Resources/.hidden.md", "x")
	put(t, v.root, "10-Resources/pic.png", "x")
	put(t, v.root, "Daily Notes/11-30-2026.md", "x")
	put(t, v.root, "Swole/Bench.md", "x")
	put(t, v.root, "20-Archive/old.md", "x")
	put(t, v.root, ".obsidian/x.md", "x")
	got := strings.Join(noteIndex(t, v), "|")
	want := "10-Resources/A/z.md|10-Resources/B.md|Daily Notes/11-30-2026.md|Swole/Bench.md"
	if got != want {
		t.Errorf("NoteIndex = %s, want %s", got, want)
	}
}

func TestSearchTopFive(t *testing.T) {
	v := newVault(t)
	for _, n := range []string{"a", "b", "c", "d", "e", "f", "g"} {
		put(t, v.root, "10-Resources/"+n+" printer.md", "# x")
	}
	got := v.Search("printer", 5)
	if len(got) != 5 || got[0].Path != "10-Resources/a printer.md" || got[4].Path != "10-Resources/e printer.md" {
		t.Errorf("Search = %v", got)
	}
}

func TestSearchExcerpt(t *testing.T) {
	v := newVault(t)
	long := "# Printer\n" + strings.Repeat("é", 400)
	put(t, v.root, "10-Resources/Printer.md", long)
	put(t, v.root, "10-Resources/Printer short.md", "# Printer short\nhi")
	got := v.Search("printer", 5)
	if len(got) != 2 {
		t.Fatalf("got %d candidates", len(got))
	}
	for _, c := range got {
		switch c.Path {
		case "10-Resources/Printer.md":
			if r := []rune(c.Excerpt); len(r) != 300 || string(r) != string([]rune(long)[:300]) {
				t.Errorf("excerpt = %d runes", len(r))
			}
		default:
			if c.Excerpt != "# Printer short\nhi" {
				t.Errorf("short excerpt = %q", c.Excerpt)
			}
		}
	}
}

func TestCheckPath(t *testing.T) {
	good := []string{"Daily Notes/11-30-2026.md", "Swole/Lifts/week 1.md", "10-Resources/a.md", "10-Resources/Development/gtd-review sync check.md", "10-Resources/a/b/c.md", "10-Resources/a..b.md", "10-Resources/Wait... what.md"}
	for _, p := range good {
		if err := CheckPath(p); err != nil {
			t.Errorf("CheckPath(%q) = %v", p, err)
		}
	}
	bad := map[string]string{
		"":                               "empty",
		"/10-Resources/a.md":             "absolute",
		"10-Resources/../00-System/a.md": "dotdot",
		"10-Resources/a/../../x.md":      "dotdot climbing out",
		"Swole/..md":                     "hidden dot name",
		"00-System/a.md":                 "outside",
		"00-System/Utility/a.md":         "system",
		"20-Archive/a.md":                "archive",
		"Utility/a.md":                   "utility",
		"Daily Notes":                    "daily root itself",
		"Swole":                          "swole root itself",
		"Daily Notes/.obsidian/a.md":     "hidden under daily",
		"Swole/../00-System/a.md":        "dotdot under swole",
		"Swole/.hidden.md":               "hidden file under swole",
		"daily notes/a.md":               "daily case",
		"Swole-old/a.md":                 "swole prefix only",
		".obsidian/Swole/a.md":           "obsidian before swole",
		"20-Projects/a.md":               "outside",
		"10-Resources":                   "root itself",
		"10-Resources/a.txt":             "extension",
		"10-Resources/a":                 "no extension",
		"10-Resources/.md":               "no name",
		"10-Resources/.obsidian/a.md":    "obsidian",
		"10-Resources/.x/a.md":           "hidden dir",
		"10-Resources/a/.b/c.md":         "nested hidden dir",
		"10-Resources/.a.md":             "hidden file",
		"10-Resources/.Obsidian/a.md":    "obsidian case",
		".obsidian/10-Resources/a.md":    "obsidian first",
		"10-Resources//a.md":             "unclean",
		"10-Resources/./a.md":            "unclean dot",
		"10-Resources/a\\b.md":           "backslash",
		"10-Resources/a\x00.md":          "nul",
		"10-resources/a.md":              "case",
		"10-Resources-other/a.md":        "prefix only",
	}
	for p, why := range bad {
		if err := CheckPath(p); err == nil {
			t.Errorf("CheckPath(%q) accepted (%s)", p, why)
		}
	}
}

func read(t *testing.T, v *Vault, rel string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(v.root, filepath.FromSlash(rel)))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func noTemps(t *testing.T, dir string) {
	t.Helper()
	ents, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range ents {
		if strings.Contains(e.Name(), ".tmp-") {
			t.Errorf("leftover temp file %s", e.Name())
		}
	}
}

func TestWriteNoteCreate(t *testing.T) {
	v := newVault(t)
	p := "10-Resources/Development/new dir/Note.md"
	if err := v.WriteNote(NoteRequest{Path: p, Mode: ModeCreate, Body: "# Hi\n\ntext\n\n\n"}); err != nil {
		t.Fatal(err)
	}
	if got := read(t, v, p); got != "# Hi\n\ntext\n" {
		t.Errorf("content = %q", got)
	}
	noTemps(t, filepath.Dir(filepath.Join(v.root, p)))
	if ok, err := v.Exists(p); err != nil || !ok {
		t.Errorf("Exists = %v, %v", ok, err)
	}

	err := v.WriteNote(NoteRequest{Path: p, Mode: ModeCreate, Body: "other"})
	if err == nil || !strings.Contains(err.Error(), "exists") {
		t.Errorf("second create err = %v", err)
	}
	if got := read(t, v, p); got != "# Hi\n\ntext\n" {
		t.Errorf("create overwrote the file: %q", got)
	}
}

func TestWriteNoteAppend(t *testing.T) {
	v := newVault(t)
	p := "10-Resources/Note.md"
	if err := v.WriteNote(NoteRequest{Path: p, Mode: ModeAppend, Body: "x"}); err == nil {
		t.Fatal("append to missing file = nil error")
	}
	if ok, _ := v.Exists(p); ok {
		t.Fatal("append created the file")
	}
	put(t, v.root, p, "# Old\n\nbody\n")
	os.Chmod(filepath.Join(v.root, p), 0o600)
	if err := v.WriteNote(NoteRequest{Path: p, Mode: ModeAppend, Title: "Update\n2026", Body: "more\n"}); err != nil {
		t.Fatal(err)
	}
	if got := read(t, v, p); got != "# Old\n\nbody\n\n## Update 2026\n\nmore\n" {
		t.Errorf("content = %q", got)
	}
	fi, _ := os.Stat(filepath.Join(v.root, p))
	if fi.Mode().Perm() != 0o600 {
		t.Errorf("mode = %v, want 0600 kept", fi.Mode().Perm())
	}
	if err := v.WriteNote(NoteRequest{Path: p, Mode: ModeAppend, Body: "bare"}); err != nil {
		t.Fatal(err)
	}
	if got := read(t, v, p); !strings.HasSuffix(got, "more\n\nbare\n") {
		t.Errorf("content = %q", got)
	}
	noTemps(t, filepath.Join(v.root, "10-Resources"))
}

func TestWriteNoteRejects(t *testing.T) {
	v := newVault(t)
	put(t, v.root, "00-System/a.md", "keep")
	cases := []NoteRequest{
		{Path: "00-System/a.md", Mode: ModeAppend, Body: "x"},
		{Path: "10-Resources/../00-System/a.md", Mode: ModeAppend, Body: "x"},
		{Path: "10-Resources/.obsidian/app.md", Mode: ModeCreate, Body: "x"},
		{Path: "10-Resources/a.txt", Mode: ModeCreate, Body: "x"},
		{Path: "10-Resources/a.md", Mode: "overwrite", Body: "x"},
		{Path: "10-Resources/a.md", Mode: "", Body: "x"},
		{Path: "10-Resources/a.md", Mode: ModeCreate, Body: " \n"},
	}
	for _, c := range cases {
		if err := v.WriteNote(c); err == nil {
			t.Errorf("WriteNote(%+v) = nil error", c)
		}
	}
	if got := read(t, v, "00-System/a.md"); got != "keep" {
		t.Errorf("00-System/a.md = %q", got)
	}
	if _, err := os.Stat(filepath.Join(v.root, "10-Resources")); err == nil {
		t.Error("rejected writes created 10-Resources")
	}
	if _, err := v.Exists("../x.md"); err == nil {
		t.Error("Exists accepted a bad path")
	}
}

func TestWriteNoteEachRoot(t *testing.T) {
	v := newVault(t)
	for _, p := range []string{"10-Resources/n.md", "Daily Notes/11-30-2026.md", "Swole/n.md"} {
		if err := v.WriteNote(NoteRequest{Path: p, Mode: ModeCreate, Body: "x"}); err != nil {
			t.Fatalf("create %s: %v", p, err)
		}
		if err := v.WriteNote(NoteRequest{Path: p, Mode: ModeAppend, Title: "T", Body: "y"}); err != nil {
			t.Fatalf("append %s: %v", p, err)
		}
		if got := read(t, v, p); got != "x\n\n## T\n\ny\n" {
			t.Errorf("%s = %q", p, got)
		}
	}
}

func TestWriteNoteRefusedRoots(t *testing.T) {
	v := newVault(t)
	for _, p := range []string{"00-System/a.md", "20-Archive/a.md", "Utility/a.md", "a.md"} {
		if err := v.WriteNote(NoteRequest{Path: p, Mode: ModeCreate, Body: "x"}); err == nil {
			t.Errorf("write to %s accepted", p)
		}
		if _, err := os.Stat(filepath.Join(v.root, filepath.FromSlash(p))); err == nil {
			t.Errorf("%s was created", p)
		}
	}
}

func TestWriteNoteSymlinkEscapeOtherRoot(t *testing.T) {
	v := newVault(t)
	outside := t.TempDir()
	if err := os.MkdirAll(filepath.Join(v.root, "Swole"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(v.root, "Swole", "link")); err != nil {
		t.Fatal(err)
	}
	if err := v.WriteNote(NoteRequest{Path: "Swole/link/x.md", Mode: ModeCreate, Body: "x"}); err == nil {
		t.Fatal("write through symlink = nil error")
	}
	if ents, _ := os.ReadDir(outside); len(ents) != 0 {
		t.Errorf("wrote %d entries outside the vault", len(ents))
	}
}

func TestWriteNoteSymlinkEscape(t *testing.T) {
	v := newVault(t)
	outside := t.TempDir()
	if err := os.MkdirAll(filepath.Join(v.root, "10-Resources"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(v.root, "10-Resources", "link")); err != nil {
		t.Fatal(err)
	}
	err := v.WriteNote(NoteRequest{Path: "10-Resources/link/x.md", Mode: ModeCreate, Body: "x"})
	if err == nil {
		t.Fatal("write through symlink = nil error")
	}
	if ents, _ := os.ReadDir(outside); len(ents) != 0 {
		t.Errorf("wrote %d entries outside the vault", len(ents))
	}
}

func TestWriteNoteAtomic(t *testing.T) {
	v := newVault(t)
	p := "10-Resources/Note.md"
	put(t, v.root, p, "original\n")
	boom := errors.New("boom")
	var tmpSeen string
	v.rename = func(oldpath, newpath string) error {
		tmpSeen = oldpath
		if filepath.Dir(oldpath) != filepath.Dir(newpath) {
			t.Errorf("temp %s not in target dir %s", oldpath, newpath)
		}
		if got := read(t, v, p); got != "original\n" {
			t.Errorf("target changed before rename: %q", got)
		}
		return boom
	}
	err := v.WriteNote(NoteRequest{Path: p, Mode: ModeAppend, Body: "more"})
	if !errors.Is(err, boom) {
		t.Fatalf("err = %v, want boom", err)
	}
	if tmpSeen == "" {
		t.Fatal("rename not used")
	}
	if got := read(t, v, p); got != "original\n" {
		t.Errorf("target after failed rename = %q", got)
	}
	noTemps(t, filepath.Join(v.root, "10-Resources"))
}

func TestWriteNoteReadBackMismatch(t *testing.T) {
	v := newVault(t)
	p := "10-Resources/Note.md"
	v.link = func(oldpath, newpath string) error {
		if err := os.Link(oldpath, newpath); err != nil {
			return err
		}
		return os.WriteFile(newpath, []byte("tampered"), 0o644) // a sync client rewriting the file
	}
	err := v.WriteNote(NoteRequest{Path: p, Mode: ModeCreate, Body: "real"})
	if err == nil || !strings.Contains(err.Error(), "read back") {
		t.Errorf("err = %v, want read-back mismatch", err)
	}
}

func TestRenderNote(t *testing.T) {
	f := NoteFields{
		Title:   "Ceph Blip After Midnight 2026-04-11",
		Created: time.Date(2026, 11, 30, 23, 0, 0, 0, time.UTC),
		Source:  "ceph blip\nafter midnight",
		Project: "Software",
		Notes:   "line one\n\nComment: YYYY-MM-DD [Content here]\n",
	}
	got, err := RenderNote(testTemplate, f)
	if err != nil {
		t.Fatal(err)
	}
	want := "# Ceph Blip After Midnight 2026-04-11\n\n**Created:** 2026-11-30\n" +
		"**Source:** Todoist — ceph blip after midnight\n**Project:** Software\n\n## Notes\n\n" +
		"line one\n\nComment: YYYY-MM-DD [Content here]\n"
	if got != want {
		t.Errorf("RenderNote =\n%q\nwant\n%q", got, want)
	}
}

func TestRenderNoteSourceName(t *testing.T) {
	f := NoteFields{Title: "t", Created: time.Now(), Source: "bench 5x5", Project: "p", Notes: "n", SourceName: "Discord"}
	got, err := RenderNote(testTemplate, f)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got, "**Source:** Discord — bench 5x5\n") || strings.Contains(got, "Todoist") {
		t.Errorf("RenderNote =\n%s", got)
	}
}

func TestNote(t *testing.T) {
	v := newVault(t)
	if _, ok := v.Note("Daily Notes/11-30-2026.md"); ok {
		t.Error("missing note found")
	}
	if err := v.WriteNote(NoteRequest{Path: "Daily Notes/11-30-2026.md", Mode: ModeCreate, Body: "# Day\nfelt ok"}); err != nil {
		t.Fatal(err)
	}
	c, ok := v.Note("Daily Notes/11-30-2026.md")
	if !ok || c.Path != "Daily Notes/11-30-2026.md" || !strings.Contains(c.Excerpt, "felt ok") {
		t.Errorf("Note = %+v %v", c, ok)
	}
	if _, ok := v.Note("../x.md"); ok {
		t.Error("bad path found")
	}
}

func TestRenderNoteTemplateErrors(t *testing.T) {
	f := NoteFields{Title: "t", Created: time.Now(), Source: "s", Project: "p", Notes: "n"}
	for name, tmpl := range map[string]string{
		"no fence":       "# T\nno block",
		"no title":       strings.Replace(testTemplate, "[Descriptive Title]", "Title", 1),
		"no date":        strings.Replace(testTemplate, "YYYY-MM-DD", "today", 1),
		"no source":      strings.Replace(testTemplate, "[original task text]", "src", 1),
		"no project":     strings.Replace(testTemplate, "[Todoist project name]", "proj", 1),
		"no content":     strings.Replace(testTemplate, "[Content here — paste stuff]", "stuff", 1),
		"unclosed fence": "```\n# [Descriptive Title]\n",
	} {
		if _, err := RenderNote(tmpl, f); err == nil {
			t.Errorf("%s: RenderNote = nil error", name)
		}
	}
}

func TestRenderedNoteWrites(t *testing.T) {
	v := newVault(t)
	body, err := RenderNote(testTemplate, NoteFields{Title: "T", Created: time.Now(), Source: "s", Project: "p", Notes: "n"})
	if err != nil {
		t.Fatal(err)
	}
	if err := v.WriteNote(NoteRequest{Path: "10-Resources/T.md", Mode: ModeCreate, Body: body}); err != nil {
		t.Fatal(err)
	}
	if got := read(t, v, "10-Resources/T.md"); got != body {
		t.Errorf("content = %q, want %q", got, body)
	}
}

func TestWriteNoteCreateRace(t *testing.T) {
	v := newVault(t)
	p := "10-Resources/Note.md"
	v.link = func(oldpath, newpath string) error {
		// The sync sidecar creates the note after the existence check and before the commit.
		if err := os.WriteFile(newpath, []byte("from sync\n"), 0o644); err != nil {
			return err
		}
		return os.Link(oldpath, newpath)
	}
	err := v.WriteNote(NoteRequest{Path: p, Mode: ModeCreate, Body: "mine"})
	if err == nil || !strings.Contains(err.Error(), "exists") {
		t.Fatalf("err = %v, want file exists", err)
	}
	if got := read(t, v, p); got != "from sync\n" {
		t.Errorf("create overwrote the concurrent file: %q", got)
	}
	noTemps(t, filepath.Join(v.root, "10-Resources"))
}

func TestRenderNoteValueWithPlaceholder(t *testing.T) {
	f := NoteFields{
		Title:   "Backup naming YYYY-MM-DD",
		Created: time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC),
		Source:  "use [Todoist project name] as prefix",
		Project: "[original task text]",
		Notes:   "n",
	}
	got, err := RenderNote(testTemplate, f)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"# Backup naming YYYY-MM-DD\n",
		"**Created:** 2026-11-30\n",
		"**Source:** Todoist — use [Todoist project name] as prefix\n",
		"**Project:** [original task text]\n",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("RenderNote lacks %q in\n%s", want, got)
		}
	}
}

func TestReadNote(t *testing.T) {
	v := newVault(t)
	put(t, v.root, "Daily Notes/11-30-2026.md", "# Day\nwalk")
	got, err := v.ReadNote("Daily Notes/11-30-2026.md")
	if err != nil || got != "# Day\nwalk" {
		t.Fatalf("ReadNote = %q, %v", got, err)
	}
	if _, err := v.ReadNote("Daily Notes/11-29-2026.md"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("missing note: err = %v, want fs.ErrNotExist", err)
	}
	if _, err := v.ReadNote("../x.md"); err == nil {
		t.Error("bad path accepted")
	}
	if err := os.Symlink(filepath.Join(v.root, "Daily Notes/11-30-2026.md"), filepath.Join(v.root, "Daily Notes/link.md")); err != nil {
		t.Fatal(err)
	}
	if _, err := v.ReadNote("Daily Notes/link.md"); err == nil || !strings.Contains(err.Error(), "not a regular file") {
		t.Errorf("symlink: err = %v", err)
	}
	put(t, v.root, "Daily Notes/big.md", strings.Repeat("x", 100<<10))
	got, err = v.ReadNote("Daily Notes/big.md")
	if err != nil || len(got) != 64<<10 {
		t.Errorf("big note: len %d, err %v; want 64 KiB", len(got), err)
	}
}

func TestNoteEntriesModTimes(t *testing.T) {
	v := newVault(t)
	put(t, v.root, "10-Resources/B.md", "x")
	put(t, v.root, "Swole/Bench.md", "x")
	put(t, v.root, "10-Resources/.hidden.md", "x")
	old := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	recent := time.Date(2026, 11, 20, 8, 0, 0, 0, time.UTC)
	if err := os.Chtimes(filepath.Join(v.root, "10-Resources/B.md"), old, old); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(filepath.Join(v.root, "Swole/Bench.md"), recent, recent); err != nil {
		t.Fatal(err)
	}
	got, err := v.NoteEntries()
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].Path != "10-Resources/B.md" || got[1].Path != "Swole/Bench.md" {
		t.Fatalf("entries = %+v", got)
	}
	if !got[0].ModTime.Equal(old) || !got[1].ModTime.Equal(recent) {
		t.Errorf("mod times = %v, %v", got[0].ModTime, got[1].ModTime)
	}
}

func noteIndex(t *testing.T, v *Vault) []string {
	t.Helper()
	got, err := v.NoteIndex()
	if err != nil {
		t.Fatal(err)
	}
	return got
}
