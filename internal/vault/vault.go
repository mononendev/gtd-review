// Package vault reads the daily-review skill files from the Obsidian vault copy, searches it for candidate notes, and
// writes notes under the WriteRoots with a temp file, a rename and a read-back.
package vault

import (
	"fmt"
	"os"
	"path/filepath"
)

const skillDir = "00-System/Utility/skills/daily-review"

// Vault is a local copy of the Obsidian vault.
type Vault struct {
	root string
	// rename and link are os.Rename and os.Link; tests replace them to inject failures and races.
	rename func(oldpath, newpath string) error
	link   func(oldpath, newpath string) error
	// beforeCommit runs just before an append or rewrite renames its temp file over the target; tests use it to
	// change the target at that moment.
	beforeCommit func()
}

// Open returns the vault rooted at root. The directory must exist.
func Open(root string) (*Vault, error) {
	fi, err := os.Stat(root)
	if err != nil {
		return nil, fmt.Errorf("vault: open %q: %w", root, err)
	}
	if !fi.IsDir() {
		return nil, fmt.Errorf("vault: open %q: not a directory", root)
	}
	return &Vault{root: root, rename: os.Rename, link: os.Link, beforeCommit: func() {}}, nil
}

// References holds the contents of the daily-review skill files. The vault is read on every call, so edits made in
// Obsidian take effect without a restart.
type References struct {
	Skill        string // SKILL.md
	LabelRules   string // references/label-rules.md
	ProjectMap   string // references/project-map.md
	NoteTemplate string // references/obsidian-note-template.md
}

// References reads the four skill files.
func (v *Vault) References() (References, error) {
	var r References
	for _, f := range []struct {
		dst  *string
		name string
	}{
		{&r.Skill, "SKILL.md"},
		{&r.LabelRules, "references/label-rules.md"},
		{&r.ProjectMap, "references/project-map.md"},
		{&r.NoteTemplate, "references/obsidian-note-template.md"},
	} {
		b, err := os.ReadFile(filepath.Join(v.root, filepath.FromSlash(skillDir), filepath.FromSlash(f.name)))
		if err != nil {
			return References{}, fmt.Errorf("vault: read reference: %w", err)
		}
		*f.dst = string(b)
	}
	return r, nil
}
