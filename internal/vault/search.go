package vault

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	excerptRunes = 300
	// headBytes bounds how much of each file is read to find the first heading and the excerpt.
	headBytes = 8192
)

// Candidate is a note that may relate to a query.
type Candidate struct {
	Path    string // slash-separated, relative to the vault root
	Excerpt string // first 300 characters of the file
}

var stopwords = map[string]bool{}

// urlRe matches links so that the words inside them (host, path, share ids) never count as search tokens.
var urlRe = regexp.MustCompile(`(?i)(?:https?://|www\.)\S+`)

func init() {
	for _, w := range strings.Fields(`a about above after again all also am an and any are aren as at be because been before
		being below between both but by can cannot could did do does doing down during each few for from further had has have
		having her here hers him his how into its itself just more most my nor not off once only other our out over own same
		she should so some such than that the their theirs them then there these they this those through too under until
		upon very was were what when where which while who whom why will with would you your yours http https www com`) {
		stopwords[w] = true
	}
}

// Search weights: a token in the file name or first heading counts nameWeight, a token only in the body counts 1.
// Body matches therefore break ties and find notes with no name overlap, but never outrank a name or heading match.
const nameWeight = 100

// fold strips one trailing "s" from tokens longer than 3 characters so "quotes" and "quote" meet.
func fold(t string) string {
	if utf8.RuneCountInString(t) > 3 && strings.HasSuffix(t, "s") {
		return t[:len(t)-1]
	}
	return t
}

// tokens lowercases s, splits it on anything that is not a letter or digit, and drops stopwords and tokens shorter
// than 3 characters. Tokens are plural-folded (see fold).
func tokens(s string) map[string]bool {
	out := map[string]bool{}
	for _, t := range strings.FieldsFunc(strings.ToLower(urlRe.ReplaceAllString(s, " ")), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	}) {
		if utf8.RuneCountInString(t) < 3 || stopwords[t] {
			continue
		}
		out[fold(t)] = true
	}
	return out
}

// Search returns up to limit Markdown notes ranked by how many distinct query tokens appear in the file name or the
// first "# " heading (weight nameWeight each) and in the first 8 KiB of the body (weight 1 each). Plurals fold
// ("quotes" matches "quote"). Notes with no overlap are dropped; ties sort by path. Directories that start with "." (such as
// .obsidian) are skipped.
func (v *Vault) Search(query string, limit int) []Candidate {
	q := tokens(query)
	if len(q) == 0 || limit <= 0 {
		return nil
	}
	type scored struct {
		c     Candidate
		score int
	}
	var hits []scored
	err := walkNotes(v.root, func(rel string, err error) error {
		slog.Warn("vault: search skipped a note", "path", rel, "err", err)
		return nil
	}, func(rel string, d fs.DirEntry) error {
		head, err := readHead(filepath.Join(v.root, filepath.FromSlash(rel)))
		if err != nil {
			slog.Warn("vault: search skipped a note", "path", rel, "err", err)
			return nil
		}
		words := tokens(strings.TrimSuffix(d.Name(), ".md"))
		for t := range tokens(firstHeading(head)) {
			words[t] = true
		}
		// Body text only counts in the notes the user can write to, not in 00-System or 20-Archive.
		bodyOK := writeRoot(rel) != ""
		var body map[string]bool
		score := 0
		for t := range q {
			switch {
			case words[t]:
				score += nameWeight
			case bodyOK:
				if body == nil {
					body = tokens(head)
				}
				if body[t] {
					score++
				}
			}
		}
		if score == 0 {
			return nil
		}
		hits = append(hits, scored{Candidate{Path: rel, Excerpt: excerpt(head)}, score})
		return nil
	})
	if err != nil {
		slog.Warn("vault search walk failed", "error", err)
	}
	sort.Slice(hits, func(i, j int) bool {
		if hits[i].score != hits[j].score {
			return hits[i].score > hits[j].score
		}
		return hits[i].c.Path < hits[j].c.Path
	})
	if len(hits) > limit {
		hits = hits[:limit]
	}
	out := make([]Candidate, len(hits))
	for i, h := range hits {
		out[i] = h.c
	}
	return out
}

// NoteEntry is one note of the index: its vault-relative path and modification time.
type NoteEntry struct {
	Path    string
	ModTime time.Time
}

// NoteIndex returns the vault-relative path of every Markdown note under the WriteRoots, sorted. Hidden files and
// directories (such as .obsidian or .trash) are skipped. A missing root contributes nothing.
func (v *Vault) NoteIndex() ([]string, error) {
	entries, err := v.NoteEntries()
	if err != nil {
		return nil, err
	}
	out := make([]string, len(entries))
	for i, e := range entries {
		out[i] = e.Path
	}
	return out, nil
}

// NoteEntries is NoteIndex with each note's modification time, sorted by path. A read error fails the call.
func (v *Vault) NoteEntries() ([]NoteEntry, error) {
	var out []NoteEntry
	fail := func(rel string, err error) error { return fmt.Errorf("vault: index %s: %w", rel, err) }
	for _, root := range WriteRoots {
		base := filepath.Join(v.root, root)
		if _, err := os.Lstat(base); errors.Is(err, os.ErrNotExist) {
			continue
		}
		err := walkNotes(base, fail, func(rel string, d fs.DirEntry) error {
			info, err := d.Info()
			if err != nil {
				return fail(rel, err)
			}
			out = append(out, NoteEntry{Path: root + "/" + rel, ModTime: info.ModTime()})
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out, nil
}

// walkNotes calls fn for every regular Markdown file under root outside hidden (dot-prefixed) files and directories.
// rel is the slash-separated path relative to root. A walk error is passed to onErr with the path it concerns
// (relative to root, "" for root itself); onErr returns nil to skip it or an error to stop the walk. An error from fn
// stops the walk.
func walkNotes(root string, onErr func(rel string, err error) error, fn func(rel string, d fs.DirEntry) error) error {
	return filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		rel, rerr := filepath.Rel(root, p)
		if rerr != nil {
			return rerr
		}
		rel = filepath.ToSlash(rel)
		if rel == "." {
			rel = ""
		}
		if err != nil {
			if oerr := onErr(rel, err); oerr != nil {
				return oerr
			}
			if d != nil && d.IsDir() && rel != "" {
				return fs.SkipDir
			}
			return nil
		}
		if rel != "" && strings.HasPrefix(d.Name(), ".") {
			if d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if d.IsDir() || !d.Type().IsRegular() || !strings.HasSuffix(d.Name(), ".md") {
			return nil
		}
		return fn(rel, d)
	})
}

// Note returns the note at vault-relative path p as a candidate (path and excerpt); ok is false when it is not a
// readable regular file. p must pass CheckPath.
func (v *Vault) Note(p string) (c Candidate, ok bool) {
	if CheckPath(p) != nil {
		return Candidate{}, false
	}
	full := filepath.Join(v.root, filepath.FromSlash(p))
	if fi, err := os.Lstat(full); err != nil || !fi.Mode().IsRegular() {
		return Candidate{}, false
	}
	head, err := readHead(full)
	if err != nil {
		return Candidate{}, false
	}
	return Candidate{Path: p, Excerpt: excerpt(head)}, true
}

func readHead(p string) (string, error) {
	f, err := os.Open(p)
	if err != nil {
		return "", err
	}
	defer f.Close()
	buf := make([]byte, headBytes)
	n, err := io.ReadFull(f, buf)
	if err != nil && err != io.ErrUnexpectedEOF && err != io.EOF {
		return "", err
	}
	return strings.ToValidUTF8(string(buf[:n]), ""), nil
}

func firstHeading(s string) string {
	for _, line := range strings.Split(s, "\n") {
		if strings.HasPrefix(line, "# ") {
			return strings.TrimSpace(line[2:])
		}
	}
	return ""
}

func excerpt(s string) string {
	if utf8.RuneCountInString(s) <= excerptRunes {
		return s
	}
	return string([]rune(s)[:excerptRunes])
}
