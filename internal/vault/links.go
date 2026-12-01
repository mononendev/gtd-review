package vault

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

// WikiLink is one Obsidian [[wikilink]] (or ![[embed]]) in a note's text.
type WikiLink struct {
	Start   int    `json:"start"` // byte offset of the whole [[…]] or ![[…]]
	End     int    `json:"end"`
	Target  string `json:"target"`  // the note part, trimmed
	Heading string `json:"heading"` // "#…" or "#^…", including '#', or ""
	Alias   string `json:"alias"`   // the text after '|', or ""
	Embed   bool   `json:"embed"`
}

// LinkEdit replaces text[Start:End], which must equal Old, with New. Why is "mention", "dead", "relink" or "unlink".
type LinkEdit struct {
	Start int    `json:"start"`
	End   int    `json:"end"`
	Old   string `json:"old"`
	New   string `json:"new"`
	Why   string `json:"why"`
}

// Graph is the wikilink graph of the whole vault.
type Graph struct {
	paths  []string
	byName map[string][]string
	out    map[string][]string
	in     map[string][]string
	mod    map[string]time.Time
}

var wikiLinkRe = regexp.MustCompile(`!?\[\[([^\]\|#\^\n]*)((?:#[^\]\|\n]*)?)(?:\|([^\]\n]*))?\]\]`)

// span is a half-open byte range [start, end).
type span struct{ start, end int }

// codeSpans returns the ranges in which markup is not live: a leading YAML frontmatter, fenced code blocks and inline
// code spans.
func codeSpans(text string) []span {
	var spans []span
	pos := 0
	if strings.HasPrefix(text, "---\n") {
		if i := strings.Index(text[3:], "\n---\n"); i >= 0 {
			pos = 3 + i + len("\n---\n")
		} else if strings.HasSuffix(text, "\n---") {
			pos = len(text)
		}
		if pos > 0 {
			spans = append(spans, span{0, pos})
		}
	}
	fenceStart := -1
	for pos < len(text) {
		end := strings.IndexByte(text[pos:], '\n')
		next := len(text)
		line := text[pos:]
		if end >= 0 {
			next = pos + end + 1
			line = text[pos : pos+end]
		}
		switch {
		case strings.HasPrefix(strings.TrimLeft(line, " \t"), "```"): // list items indent their fences
			if fenceStart < 0 {
				fenceStart = pos
			} else {
				spans = append(spans, span{fenceStart, next})
				fenceStart = -1
			}
		case fenceStart < 0:
			for off := 0; ; {
				a := strings.IndexByte(line[off:], '`')
				if a < 0 {
					break
				}
				b := strings.IndexByte(line[off+a+1:], '`')
				if b < 0 {
					break
				}
				spans = append(spans, span{pos + off + a, pos + off + a + 1 + b + 1})
				off += a + 1 + b + 1
			}
		}
		pos = next
	}
	if fenceStart >= 0 {
		spans = append(spans, span{fenceStart, len(text)})
	}
	return spans
}

func inSpans(spans []span, off int) bool {
	for _, s := range spans {
		if off >= s.start && off < s.end {
			return true
		}
	}
	return false
}

// ParseWikiLinks returns the wikilinks and embeds in text, in order. Links inside frontmatter, fenced code and inline
// code are skipped, and so are links with an empty target.
func ParseWikiLinks(text string) []WikiLink {
	if !strings.Contains(text, "[[") {
		return nil
	}
	spans := codeSpans(text)
	var links []WikiLink
	for _, m := range wikiLinkRe.FindAllStringSubmatchIndex(text, -1) {
		if inSpans(spans, m[0]) {
			continue
		}
		target := strings.TrimSpace(text[m[2]:m[3]])
		if target == "" {
			continue
		}
		l := WikiLink{
			Start:   m[0],
			End:     m[1],
			Target:  target,
			Heading: text[m[4]:m[5]],
			Embed:   text[m[0]] == '!',
		}
		if m[6] >= 0 {
			l.Alias = text[m[6]:m[7]]
		}
		links = append(links, l)
	}
	return links
}

// Display is the text a reader sees: the alias when set, else the target.
func (l WikiLink) Display() string {
	if l.Alias != "" {
		return l.Alias
	}
	return l.Target
}

// FormatWikiLink builds [[target#heading|alias]]; empty parts are left out and embed adds a "!" prefix.
func FormatWikiLink(target, heading, alias string, embed bool) string {
	s := "[[" + target + heading
	if alias != "" {
		s += "|" + alias
	}
	s += "]]"
	if embed {
		s = "!" + s
	}
	return s
}

var attachmentExts = map[string]bool{
	".png": true, ".jpg": true, ".jpeg": true, ".gif": true, ".svg": true, ".webp": true, ".pdf": true,
	".canvas": true, ".base": true, ".mp3": true, ".mp4": true, ".webm": true, ".mov": true, ".excalidraw": true,
}

// IsAttachment reports whether a link target names a non-note file (image, pdf, canvas, ...). Such a link that
// resolves to no note is not dead.
func IsAttachment(target string) bool {
	return attachmentExts[strings.ToLower(path.Ext(target))]
}

// ApplyEdits applies edits to text. Each edit's Old must equal text[Start:End]; otherwise the note changed since the
// edits were computed. Overlapping edits are refused.
func ApplyEdits(text string, edits []LinkEdit) (string, error) {
	if len(edits) == 0 {
		return text, nil
	}
	es := append([]LinkEdit(nil), edits...)
	for _, e := range es {
		if e.Start < 0 || e.End < e.Start || e.End > len(text) || text[e.Start:e.End] != e.Old {
			return "", errors.New("note changed since the review read it")
		}
	}
	sort.SliceStable(es, func(i, j int) bool { return es[i].Start < es[j].Start })
	for i := 1; i < len(es); i++ {
		if es[i].Start < es[i-1].End {
			return "", errors.New("edits overlap")
		}
	}
	var b strings.Builder
	b.Grow(len(text))
	last := 0
	for _, e := range es {
		b.WriteString(text[last:e.Start])
		b.WriteString(e.New)
		last = e.End
	}
	b.WriteString(text[last:])
	return b.String(), nil
}

// Graph reads every Markdown note of the vault (outside hidden directories) and builds its wikilink graph. Files that
// cannot be read are skipped; only a failing root walk is an error.
func (v *Vault) Graph() (*Graph, error) {
	g := &Graph{
		byName: map[string][]string{},
		out:    map[string][]string{},
		in:     map[string][]string{},
		mod:    map[string]time.Time{},
	}
	links := map[string][]WikiLink{}
	err := filepath.WalkDir(v.root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			if p == v.root {
				return err
			}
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
		text, mod, err := readCapped(p)
		if err != nil {
			return nil
		}
		rel, err := filepath.Rel(v.root, p)
		if err != nil {
			return nil
		}
		rel = filepath.ToSlash(rel)
		g.paths = append(g.paths, rel)
		g.mod[rel] = mod
		links[rel] = ParseWikiLinks(text)
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("vault: link graph: %w", err)
	}
	sort.Strings(g.paths)
	for _, p := range g.paths {
		k := strings.ToLower(strings.TrimSuffix(path.Base(p), ".md"))
		g.byName[k] = append(g.byName[k], p)
	}
	for _, p := range g.paths {
		seen := map[string]bool{}
		for _, l := range links[p] {
			for _, q := range g.Resolve(l.Target) {
				if !seen[q] {
					seen[q] = true
					g.out[p] = append(g.out[p], q)
					g.in[q] = append(g.in[q], p)
				}
			}
		}
		sort.Strings(g.out[p])
	}
	return g, nil
}

// deadLinks returns the links in text that name no note and are not attachments. The offsets refer to text, so callers
// pass the text they will cut from.
func (g *Graph) deadLinks(text string) []WikiLink {
	var dead []WikiLink
	for _, l := range ParseWikiLinks(text) {
		if len(g.Resolve(l.Target)) == 0 && !IsAttachment(l.Target) {
			dead = append(dead, l)
		}
	}
	return dead
}

func readCapped(p string) (string, time.Time, error) {
	f, err := os.Open(p)
	if err != nil {
		return "", time.Time{}, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return "", time.Time{}, err
	}
	b, err := io.ReadAll(io.LimitReader(f, maxReadBytes))
	if err != nil {
		return "", time.Time{}, err
	}
	return string(b), fi.ModTime(), nil
}

// Resolve returns the notes a link target names: by file name (case-insensitive), or by trailing path when the target
// contains a "/".
func (g *Graph) Resolve(target string) []string {
	target = strings.TrimSuffix(strings.TrimSpace(target), ".md")
	if target == "" {
		return nil
	}
	lt := strings.ToLower(strings.TrimPrefix(target, "/"))
	if !strings.Contains(lt, "/") {
		return g.byName[lt]
	}
	var res []string
	for _, p := range g.paths {
		lp := strings.ToLower(strings.TrimSuffix(p, ".md"))
		if lp == lt || strings.HasSuffix(lp, "/"+lt) {
			res = append(res, p)
		}
	}
	return res
}

// Inbound returns the notes that link to p.
func (g *Graph) Inbound(p string) []string { return g.in[p] }

// Outbound returns the notes p links to.
func (g *Graph) Outbound(p string) []string { return g.out[p] }

// Neighbors returns Outbound and Inbound of p, deduplicated, without p.
func (g *Graph) Neighbors(p string) []string {
	var res []string
	seen := map[string]bool{p: true}
	for _, list := range [][]string{g.out[p], g.in[p]} {
		for _, q := range list {
			if !seen[q] {
				seen[q] = true
				res = append(res, q)
			}
		}
	}
	return res
}

// Paths returns every note path, sorted.
func (g *Graph) Paths() []string { return g.paths }

// ModTime returns the modification time of the note at p.
func (g *Graph) ModTime(p string) time.Time { return g.mod[p] }

// LinkName is the name generated links use for p: the file name without ".md" when no other note has it, else the
// path without ".md".
func (g *Graph) LinkName(p string) string {
	base := strings.TrimSuffix(path.Base(p), ".md")
	if len(g.byName[strings.ToLower(base)]) == 1 {
		return base
	}
	return strings.TrimSuffix(p, ".md")
}
