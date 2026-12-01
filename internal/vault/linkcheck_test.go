package vault

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

const newThingText = "Uses Ceph and the photosort gallery database. ceph again. [[Serpentine-Belt Repair]] https://x/Ceph\n"

func linkVault(t *testing.T) *Vault {
	t.Helper()
	v := newVault(t)
	old := []string{
		"10-Resources/Dev/Ceph.md",
		"10-Resources/Dev/Photosort Gallery.md",
		"10-Resources/Dev/Photosort Gallery Database.md",
		"10-Resources/Dev/Dev Overview.md",
		"10-Resources/Car/Serpentine Belt Repair.md",
	}
	for _, p := range old {
		put(t, v.root, p, "# "+filepath.Base(p)+"\n")
		past := time.Now().Add(-30 * 24 * time.Hour)
		if err := os.Chtimes(filepath.Join(v.root, p), past, past); err != nil {
			t.Fatal(err)
		}
	}
	put(t, v.root, "10-Resources/Dev/New Thing.md", newThingText)
	return v
}

func TestCheckLinks(t *testing.T) {
	v := linkVault(t)
	since := time.Now().Add(-7 * 24 * time.Hour)
	rep, err := v.CheckLinks(since)
	if err != nil {
		t.Fatal(err)
	}
	const nt = "10-Resources/Dev/New Thing.md"
	if !reflect.DeepEqual(rep.Scanned, []string{nt}) || rep.More != 0 {
		t.Fatalf("Scanned = %v, More = %d", rep.Scanned, rep.More)
	}
	if len(rep.Edits) != 1 || rep.Edits[0].Path != nt {
		t.Fatalf("Edits = %+v", rep.Edits)
	}
	var news []string
	for _, e := range rep.Edits[0].Edits {
		if newThingText[e.Start:e.End] != e.Old {
			t.Errorf("edit %+v does not match the text", e)
		}
		news = append(news, e.Why+":"+e.New)
	}
	want := []string{
		"mention:[[Ceph]]",
		"mention:[[Photosort Gallery Database|photosort gallery database]]",
		"dead:[[Serpentine Belt Repair|Serpentine-Belt Repair]]",
	}
	if !reflect.DeepEqual(news, want) {
		t.Errorf("edits = %q, want %q", news, want)
	}
	if len(rep.Dead) != 0 {
		t.Errorf("Dead = %+v", rep.Dead)
	}
	if len(rep.Orphans) != 1 || rep.NoHub != 0 {
		t.Fatalf("Orphans = %+v, NoHub = %d", rep.Orphans, rep.NoHub)
	}
	o := rep.Orphans[0]
	if o.Path != nt || o.Name != "New Thing" || !o.Auto ||
		!reflect.DeepEqual(o.Hubs, []LinkOption{{Path: "10-Resources/Dev/Dev Overview.md", Name: "Dev Overview"}}) {
		t.Errorf("orphan = %+v", o)
	}

	// Apply, then a second run finds nothing to edit.
	if err := v.RewriteNote(nt, func(cur string) (string, error) { return ApplyEdits(cur, rep.Edits[0].Edits) }); err != nil {
		t.Fatal(err)
	}
	rep2, err := v.CheckLinks(since)
	if err != nil {
		t.Fatal(err)
	}
	if len(rep2.Edits) != 0 || len(rep2.Dead) != 0 {
		t.Errorf("second run: Edits = %+v, Dead = %+v", rep2.Edits, rep2.Dead)
	}
}

func TestCheckLinksDeadAndOrphanOptions(t *testing.T) {
	v := newVault(t)
	put(t, v.root, "10-Resources/Cars/Belt One.md", "old")
	put(t, v.root, "10-Resources/Cars/Belt Two.md", "old")
	put(t, v.root, "10-Resources/Cars/Belt Note.md", "see [[Belt Missing]]")
	past := time.Now().Add(-30 * 24 * time.Hour)
	for _, p := range []string{"Belt One", "Belt Two"} {
		os.Chtimes(filepath.Join(v.root, "10-Resources/Cars", p+".md"), past, past)
	}
	rep, err := v.CheckLinks(time.Now().Add(-time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Edits) != 0 || len(rep.Dead) != 1 {
		t.Fatalf("Edits = %+v, Dead = %+v", rep.Edits, rep.Dead)
	}
	d := rep.Dead[0]
	if d.Path != "10-Resources/Cars/Belt Note.md" || d.Old != "[[Belt Missing]]" || len(d.Options) != 2 {
		t.Errorf("dead = %+v", d)
	}
	// No hub in the folder: orphan options come from search, not Auto.
	if len(rep.Orphans) != 1 || rep.Orphans[0].Auto || len(rep.Orphans[0].Hubs) == 0 {
		t.Errorf("Orphans = %+v, NoHub = %d", rep.Orphans, rep.NoHub)
	}
}

func TestCheckLinksNoHub(t *testing.T) {
	v := newVault(t)
	put(t, v.root, "10-Resources/Zzyzx.md", "alone")
	rep, err := v.CheckLinks(time.Now().Add(-time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Orphans) != 0 || rep.NoHub != 1 {
		t.Errorf("Orphans = %+v, NoHub = %d", rep.Orphans, rep.NoHub)
	}
}

func TestCheckLinksScanCap(t *testing.T) {
	v := newVault(t)
	for i := range maxLinkScan + 3 {
		put(t, v.root, "10-Resources/N"+string(rune('a'+i/26))+string(rune('a'+i%26))+".md", "x")
	}
	rep, err := v.CheckLinks(time.Now().Add(-time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Scanned) != maxLinkScan || rep.More != 3 {
		t.Errorf("Scanned = %d, More = %d", len(rep.Scanned), rep.More)
	}
}

func TestMentionsSkipCodeLinksAndHeadings(t *testing.T) {
	v := newVault(t)
	put(t, v.root, "10-Resources/Ceph.md", "x")
	put(t, v.root, "10-Resources/Personal/README.md", "x")
	past := time.Now().Add(-30 * 24 * time.Hour)
	os.Chtimes(filepath.Join(v.root, "10-Resources/Ceph.md"), past, past)
	os.Chtimes(filepath.Join(v.root, "10-Resources/Personal/README.md"), past, past)
	put(t, v.root, "10-Resources/Other.md", "# Ceph heading\n`Ceph`\n[Ceph](http://a/b)\n```\nCeph\n```\nCephalopod\nxCeph\nSee the README.\n"+
		"- step\n  ```bash\n  Ceph\n  ```\ntag #Ceph here\n")
	rep, err := v.CheckLinks(time.Now().Add(-time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Edits) != 0 {
		t.Errorf("Edits = %+v, want none", rep.Edits)
	}
}

func TestCheckLinksFailsOnUnreadableNote(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads every file")
	}
	v := newVault(t)
	put(t, v.root, "10-Resources/Locked.md", "text")
	put(t, v.root, "10-Resources/Open.md", "text")
	if err := os.Chmod(filepath.Join(v.root, "10-Resources/Locked.md"), 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(filepath.Join(v.root, "10-Resources/Locked.md"), 0o644) })
	if _, err := v.CheckLinks(time.Now().Add(-time.Hour)); err == nil {
		t.Error("CheckLinks = nil error with an unreadable note")
	}
}

func TestGraphReadsWholeFile(t *testing.T) {
	v := newVault(t)
	put(t, v.root, "10-Resources/A.md", strings.Repeat("x", 66000)+" [[B]] "+strings.Repeat("y", 5000))
	put(t, v.root, "10-Resources/B.md", "# B\n")
	g, err := v.Graph()
	if err != nil {
		t.Fatal(err)
	}
	if got := g.Inbound("10-Resources/B.md"); !reflect.DeepEqual(got, []string{"10-Resources/A.md"}) {
		t.Errorf("Inbound(B) = %v, want [A.md]", got)
	}
}
