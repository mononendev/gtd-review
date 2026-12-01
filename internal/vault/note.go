package vault

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"
)

// WriteRoots are the only vault folders a note may be written into.
var WriteRoots = []string{"10-Resources", DailyDir, "Swole"}

// DailyDir is the vault folder of the daily notes.
const DailyDir = "Daily Notes"

// DailyPath returns the vault-relative path of the daily note of day.
func DailyPath(day time.Time) string { return DailyDir + "/" + day.Format("01-02-2006") + ".md" }

// IsDaily reports whether p is under the daily-notes folder.
func IsDaily(p string) bool { return strings.HasPrefix(p, DailyDir+"/") }

// writeRoot returns the write root that contains p (a vault-relative path), or "".
func writeRoot(p string) string {
	for _, r := range WriteRoots {
		if strings.HasPrefix(p, r+"/") {
			return r
		}
	}
	return ""
}

// Note modes.
const (
	ModeCreate = "create"
	ModeAppend = "append"
)

// NoteRequest describes one note write. Path is relative to the vault root.
//
// Create writes Body verbatim as the whole file (build it with RenderNote); Title is not used. Append adds
// "## <Title>" and Body after the existing text; with an empty Title only Body is added.
type NoteRequest struct {
	Path  string
	Mode  string
	Title string
	Body  string
}

// CheckPath reports whether p is a path the writer accepts: relative and clean, under one of WriteRoots, no ".."
// segment, no hidden (dot-prefixed) file or directory such as .obsidian, ending in .md.
func CheckPath(p string) error {
	switch {
	case p == "":
		return errors.New("path is empty")
	case strings.ContainsAny(p, "\x00\\"):
		return errors.New("path contains a NUL or backslash")
	case path.IsAbs(p) || path.Clean(p) != p:
		return errors.New("path must be relative and clean")
	case writeRoot(p) == "":
		return errors.New("path must be under " + strings.Join(WriteRoots, "/, ") + "/")
	case !strings.HasSuffix(p, ".md") || path.Base(p) == ".md":
		return errors.New("path must end in .md")
	}
	// Obsidian Sync skips hidden files and folders (.obsidian included): a note there would never reach the vault.
	for _, seg := range strings.Split(p, "/") {
		if strings.HasPrefix(seg, ".") {
			return errors.New("path has a hidden segment (" + seg + ")")
		}
	}
	return nil
}

// maxReadBytes caps what ReadNote returns.
const maxReadBytes = 64 << 10

// ReadNote returns the text of the note at p (at most 64 KiB). p must pass CheckPath. A missing note gives an error
// that matches fs.ErrNotExist; a symlink or other non-regular file is refused.
func (v *Vault) ReadNote(p string) (string, error) {
	if err := CheckPath(p); err != nil {
		return "", fmt.Errorf("vault: %w", err)
	}
	full := filepath.Join(v.root, filepath.FromSlash(p))
	fi, err := os.Lstat(full)
	if err != nil {
		return "", fmt.Errorf("vault: %w", err)
	}
	if !fi.Mode().IsRegular() {
		return "", fmt.Errorf("vault: %s is not a regular file", p)
	}
	f, err := os.Open(full)
	if err != nil {
		return "", fmt.Errorf("vault: %w", err)
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, maxReadBytes))
	if err != nil {
		return "", fmt.Errorf("vault: read %s: %w", p, err)
	}
	return string(b), nil
}

// Exists reports whether the note at p exists. p must pass CheckPath.
func (v *Vault) Exists(p string) (bool, error) {
	if err := CheckPath(p); err != nil {
		return false, fmt.Errorf("vault: %w", err)
	}
	_, err := os.Lstat(filepath.Join(v.root, filepath.FromSlash(p)))
	switch {
	case err == nil:
		return true, nil
	case errors.Is(err, os.ErrNotExist):
		return false, nil
	}
	return false, fmt.Errorf("vault: stat %s: %w", p, err)
}

// WriteNote creates or appends to a note. It writes a temp file in the target directory and commits it: append
// renames it over the target, create hard-links it to the target so a file that appeared meanwhile (the sync sidecar
// also writes here) is never overwritten. It then syncs the directory, reads the target back and compares it with what
// it meant to write. Create fails if the file exists; append fails if it is missing.
func (v *Vault) WriteNote(req NoteRequest) error {
	if err := CheckPath(req.Path); err != nil {
		return fmt.Errorf("vault: write note: %w", err)
	}
	if strings.TrimSpace(req.Body) == "" {
		return errors.New("vault: write note: body is empty")
	}
	target := filepath.Join(v.root, filepath.FromSlash(req.Path))
	dir := filepath.Dir(target)
	if err := v.checkInside(dir, writeRoot(req.Path)); err != nil {
		return fmt.Errorf("vault: write note: %w", err)
	}

	var content string
	var oldBytes []byte
	mode := os.FileMode(0o644)
	switch req.Mode {
	case ModeCreate:
		content = strings.TrimRight(req.Body, "\n") + "\n"
		if fi, err := os.Lstat(target); err == nil {
			// A retry after a failure past the commit finds its own content; that is success.
			if fi.Mode().IsRegular() {
				if have, err := os.ReadFile(target); err == nil && string(have) == content {
					return nil
				}
			}
			return fmt.Errorf("vault: create %s: file exists", req.Path)
		} else if !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("vault: create %s: %w", req.Path, err)
		}
	case ModeAppend:
		fi, err := os.Lstat(target)
		if err != nil {
			return fmt.Errorf("vault: append %s: %w", req.Path, err)
		}
		if !fi.Mode().IsRegular() {
			return fmt.Errorf("vault: append %s: not a regular file", req.Path)
		}
		old, err := os.ReadFile(target)
		if err != nil {
			return fmt.Errorf("vault: append %s: %w", req.Path, err)
		}
		mode = fi.Mode().Perm()
		add := strings.TrimRight(req.Body, "\n") + "\n"
		if t := strings.TrimSpace(req.Title); t != "" {
			add = "## " + oneLine(t) + "\n\n" + add
		}
		if strings.HasSuffix(strings.TrimRight(string(old), "\n")+"\n", add) {
			return nil // a retry after a failure past the commit: the section is already there
		}
		content = strings.TrimRight(string(old), "\n") + "\n\n" + add
		oldBytes = old
	default:
		return fmt.Errorf("vault: write note: unknown mode %q", req.Mode)
	}

	return v.commitFile(req.Path, target, dir, content, mode, oldBytes)
}

// RewriteNote replaces the text of an existing note in place with what edit returns for the whole current file (not
// the 64 KiB ReadNote view). It fails when edit does; an unchanged result writes nothing. The file keeps its mode.
func (v *Vault) RewriteNote(p string, edit func(old string) (string, error)) error {
	if err := CheckPath(p); err != nil {
		return fmt.Errorf("vault: rewrite note: %w", err)
	}
	target := filepath.Join(v.root, filepath.FromSlash(p))
	dir := filepath.Dir(target)
	if err := v.checkInside(dir, writeRoot(p)); err != nil {
		return fmt.Errorf("vault: rewrite note: %w", err)
	}
	fi, err := os.Lstat(target)
	if err != nil {
		return fmt.Errorf("vault: rewrite %s: %w", p, err)
	}
	if !fi.Mode().IsRegular() {
		return fmt.Errorf("vault: rewrite %s: not a regular file", p)
	}
	old, err := os.ReadFile(target)
	if err != nil {
		return fmt.Errorf("vault: rewrite %s: %w", p, err)
	}
	next, err := edit(string(old))
	if err != nil {
		return fmt.Errorf("vault: rewrite %s: %w", p, err)
	}
	if next == string(old) {
		return nil
	}
	return v.commitFile(p, target, dir, next, fi.Mode().Perm(), old)
}

// commitFile writes content next to target in a temp file and commits it: with old nil (create) it hard-links the
// temp file to target (never overwriting a file that appeared meanwhile). Otherwise old is the text content was built
// from; commitFile refuses when target no longer holds it, then renames the temp file over target. It then syncs the
// directory and reads the target back.
func (v *Vault) commitFile(relPath, target, dir, content string, mode os.FileMode, old []byte) error {
	create := old == nil
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("vault: mkdir %s: %w", path.Dir(relPath), err)
	}
	// Re-check after MkdirAll: a symlinked directory must not lead out of the notes tree.
	if err := v.checkInside(dir, writeRoot(relPath)); err != nil {
		return fmt.Errorf("vault: write note: %w", err)
	}
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(target)+".tmp-*")
	if err != nil {
		return fmt.Errorf("vault: temp file for %s: %w", relPath, err)
	}
	tmpName := tmp.Name()
	committed := false
	defer func() {
		if !committed {
			os.Remove(tmpName)
		}
	}()
	if _, err := tmp.WriteString(content); err != nil {
		tmp.Close()
		return fmt.Errorf("vault: write temp for %s: %w", relPath, err)
	}
	if err := tmp.Chmod(mode); err != nil {
		tmp.Close()
		return fmt.Errorf("vault: chmod temp for %s: %w", relPath, err)
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return fmt.Errorf("vault: sync temp for %s: %w", relPath, err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("vault: close temp for %s: %w", relPath, err)
	}
	if create {
		if err := v.link(tmpName, target); err != nil {
			if errors.Is(err, os.ErrExist) {
				return fmt.Errorf("vault: create %s: file exists", relPath)
			}
			return fmt.Errorf("vault: link into %s: %w", relPath, err)
		}
		if err := os.Remove(tmpName); err != nil && !errors.Is(err, os.ErrNotExist) {
			committed = true // the deferred cleanup would fail the same way
			return fmt.Errorf("vault: remove temp for %s: %w", relPath, err)
		}
		committed = true
	} else {
		v.beforeCommit()
		if now, err := os.ReadFile(target); err != nil {
			return fmt.Errorf("vault: %s: re-read before commit: %w", relPath, err)
		} else if !bytes.Equal(now, old) {
			return fmt.Errorf("vault: %s: changed while writing", relPath)
		}
		if err := v.rename(tmpName, target); err != nil {
			return fmt.Errorf("vault: rename into %s: %w", relPath, err)
		}
		committed = true
	}
	if err := syncDir(dir); err != nil {
		return fmt.Errorf("vault: sync dir for %s: %w", relPath, err)
	}

	got, err := os.ReadFile(target)
	if err != nil {
		return fmt.Errorf("vault: read back %s: %w", relPath, err)
	}
	if string(got) != content {
		return fmt.Errorf("vault: read back %s: content differs from what was written", relPath)
	}
	return nil
}

func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	if err := d.Sync(); err != nil {
		d.Close()
		return err
	}
	return d.Close()
}

// checkInside fails when dir, after resolving symlinks in its existing prefix, is not under <vault>/<notesRoot>.
func (v *Vault) checkInside(dir, notesRoot string) error {
	root, err := filepath.EvalSymlinks(filepath.Join(v.root, filepath.FromSlash(notesRoot)))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil // nothing to follow yet; MkdirAll creates real directories
		}
		return err
	}
	// Resolve the longest existing prefix of dir.
	p := dir
	for {
		r, err := filepath.EvalSymlinks(p)
		if err == nil {
			p = r
			break
		}
		if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		parent := filepath.Dir(p)
		if parent == p {
			return err
		}
		p = parent
	}
	if p != root && !strings.HasPrefix(p, root+string(filepath.Separator)) {
		return fmt.Errorf("directory resolves outside %s/", notesRoot)
	}
	return nil
}

// NoteFields are the values RenderNote puts into the note template.
type NoteFields struct {
	Title   string
	Created time.Time
	Source  string // original task or capture text
	// SourceName replaces "Todoist" on the template's Source line (for example "Discord"); empty keeps the template.
	SourceName string
	Project    string // Todoist project name
	Notes      string // task description, comments and review context
}

// RenderNote fills the first fenced block of obsidian-note-template.md: the "# [Descriptive Title]" heading, the
// YYYY-MM-DD in "**Created:**", "[original task text]" in "**Source:**", "[Todoist project name]" in "**Project:**",
// and the "[Content here ...]" line under "## Notes". It fails if the template lacks any of them, so an edited
// template cannot silently produce a note with leftover placeholders.
func RenderNote(template string, f NoteFields) (string, error) {
	block, ok := fencedBlock(template)
	if !ok {
		return "", errors.New("vault: note template has no fenced block")
	}
	repl := []struct {
		placeholder, value string
		seen               bool
	}{
		{"[Descriptive Title]", oneLine(f.Title), false},
		{"YYYY-MM-DD", f.Created.Format("2006-01-02"), false},
		{"[original task text]", oneLine(f.Source), false},
		{"[Todoist project name]", oneLine(f.Project), false},
	}
	// One pass per line, so a value that contains a placeholder is never replaced again.
	var pairs []string
	for _, r := range repl {
		pairs = append(pairs, r.placeholder, r.value)
	}
	replacer := strings.NewReplacer(pairs...)
	bodySeen := false
	lines := strings.Split(block, "\n")
	for i, line := range lines {
		if strings.HasPrefix(line, "[Content here") {
			lines[i] = strings.TrimRight(f.Notes, "\n")
			bodySeen = true
			continue
		}
		for j := range repl {
			if strings.Contains(line, repl[j].placeholder) {
				repl[j].seen = true
			}
		}
		if f.SourceName != "" && strings.Contains(line, "[original task text]") {
			line = strings.Replace(line, "Todoist", oneLine(f.SourceName), 1)
		}
		lines[i] = replacer.Replace(line)
	}
	for _, r := range repl {
		if !r.seen {
			return "", fmt.Errorf("vault: note template lacks %q", r.placeholder)
		}
	}
	if !bodySeen {
		return "", errors.New(`vault: note template lacks the "[Content here" line`)
	}
	return strings.Join(lines, "\n") + "\n", nil
}

// fencedBlock returns the text between the first pair of ``` fences.
func fencedBlock(s string) (string, bool) {
	lines := strings.Split(s, "\n")
	start := -1
	for i, l := range lines {
		if strings.HasPrefix(strings.TrimSpace(l), "```") {
			if start < 0 {
				start = i + 1
				continue
			}
			return strings.Join(lines[start:i], "\n"), true
		}
	}
	return "", false
}

func oneLine(s string) string {
	return strings.Join(strings.Fields(s), " ")
}
