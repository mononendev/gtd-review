package vault

import (
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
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

func init() {
	for _, w := range strings.Fields(`a about above after again all also am an and any are aren as at be because been before
		being below between both but by can cannot could did do does doing down during each few for from further had has have
		having her here hers him his how into its itself just more most my nor not off once only other our out over own same
		she should so some such than that the their theirs them then there these they this those through too under until
		upon very was were what when where which while who whom why will with would you your yours`) {
		stopwords[w] = true
	}
}

// tokens lowercases s, splits it on anything that is not a letter or digit, and drops stopwords and tokens shorter
// than 3 characters.
func tokens(s string) map[string]bool {
	out := map[string]bool{}
	for _, t := range strings.FieldsFunc(strings.ToLower(s), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	}) {
		if utf8.RuneCountInString(t) < 3 || stopwords[t] {
			continue
		}
		out[t] = true
	}
	return out
}

// Search returns up to limit Markdown notes ranked by how many distinct query tokens appear in the file name or the
// first "# " heading. Notes with no overlap are dropped; ties sort by path. Directories that start with "." (such as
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
	err := filepath.WalkDir(v.root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			if d != nil && d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if d.IsDir() {
			if p != v.root && strings.HasPrefix(d.Name(), ".") {
				return fs.SkipDir
			}
			return nil
		}
		if !d.Type().IsRegular() || !strings.HasSuffix(d.Name(), ".md") {
			return nil
		}
		head, err := readHead(p)
		if err != nil {
			return nil
		}
		words := tokens(strings.TrimSuffix(d.Name(), ".md"))
		for t := range tokens(firstHeading(head)) {
			words[t] = true
		}
		score := 0
		for t := range q {
			if words[t] {
				score++
			}
		}
		if score == 0 {
			return nil
		}
		rel, err := filepath.Rel(v.root, p)
		if err != nil {
			return nil
		}
		hits = append(hits, scored{Candidate{Path: filepath.ToSlash(rel), Excerpt: excerpt(head)}, score})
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
