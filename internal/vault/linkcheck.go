package vault

import (
	"path"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// maxLinkScan caps how many changed notes one CheckLinks scans.
const maxLinkScan = 50

// NoteEdits are the link edits of one note that need no choice.
type NoteEdits struct {
	Path  string     `json:"path"`
	Edits []LinkEdit `json:"edits"`
}

// LinkOption is a note a link can point to. Name is Graph.LinkName(Path).
type LinkOption struct {
	Path string `json:"path"`
	Name string `json:"name"`
}

// DeadLink is a link in Path that resolves to no note and has no single replacement.
type DeadLink struct {
	Path    string       `json:"path"`
	Link    WikiLink     `json:"link"`
	Old     string       `json:"old"`
	Options []LinkOption `json:"options"`
}

// Orphan is a note with no inbound link. Auto orphans have exactly one hub and are linked with no tap.
type Orphan struct {
	Path string       `json:"path"`
	Name string       `json:"name"`
	Hubs []LinkOption `json:"hubs"`
	Auto bool         `json:"auto"`
}

// LinkReport is the result of CheckLinks.
type LinkReport struct {
	Scanned []string    // write-root notes changed since `since`, newest first
	More    int         // changed notes past maxLinkScan, not scanned
	Edits   []NoteEdits // fixes that need no choice, one entry per note, in Scanned order
	Dead    []DeadLink  // dead links with no single replacement
	Orphans []Orphan    // Auto ones are applied by the bot; others become rows
	NoHub   int         // orphans with no hub option at all
}

var (
	mdLinkRe   = regexp.MustCompile(`\[[^\]\n]*\]\([^)\n]*\)`)
	bareURLRe  = regexp.MustCompile(`https?://\S+`)
	headingRe  = regexp.MustCompile(`(?m)^#.*$`)
	wikiAnyRe  = regexp.MustCompile(`!?\[\[[^\]\n]*\]\]`)
	mentionDir = []string{"00-System/", "20-Archive/", "Daily Notes/"}
)

// mentionTitle is a note title that plain text may mention.
type mentionTitle struct {
	name  string
	path  string
	runes int
	re    *regexp.Regexp // case-insensitive matcher for multi-word titles; nil for a case-sensitive single word
}

// norm lowercases s and keeps only letters and digits.
func norm(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func isWordRune(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) }

func hasPrefixAny(p string, prefixes []string) bool {
	for _, x := range prefixes {
		if strings.HasPrefix(p, x) {
			return true
		}
	}
	return false
}

func aliasFor(l WikiLink, name string) string {
	if l.Alias != "" {
		return l.Alias
	}
	if l.Target != name {
		return l.Target
	}
	return ""
}

// CheckLinks inspects the write-root notes modified at or after since (at most maxLinkScan, newest first): plain-text
// mentions of other note titles become wikilinks, dead links are re-pointed, and notes with no inbound link get a hub.
// Fixes that need no choice are returned as edits; the rest as dead links and orphans with options. It writes nothing.
func (v *Vault) CheckLinks(since time.Time) (LinkReport, error) {
	var rep LinkReport
	g, err := v.Graph()
	if err != nil {
		return rep, err
	}
	var changed []string
	for _, p := range g.paths {
		if writeRoot(p) != "" && !g.mod[p].Before(since) {
			changed = append(changed, p)
		}
	}
	sort.Slice(changed, func(i, j int) bool {
		if !g.mod[changed[i]].Equal(g.mod[changed[j]]) {
			return g.mod[changed[i]].After(g.mod[changed[j]])
		}
		return changed[i] < changed[j]
	})
	if len(changed) > maxLinkScan {
		rep.More = len(changed) - maxLinkScan
		changed = changed[:maxLinkScan]
	}
	rep.Scanned = changed

	// Titles a mention may link to.
	var titles []mentionTitle
	for _, p := range g.paths {
		if hasPrefixAny(p, mentionDir) {
			continue
		}
		name := strings.TrimSuffix(path.Base(p), ".md")
		// A README is a folder's own doc; "README" in prose almost always means some repository's README.
		if len(g.byName[strings.ToLower(name)]) != 1 || utf8.RuneCountInString(name) < 4 || strings.HasPrefix(name, "Untitled") ||
			strings.EqualFold(name, "README") {
			continue
		}
		t := mentionTitle{name: name, path: p, runes: utf8.RuneCountInString(name)}
		if strings.Contains(name, " ") {
			t.re = regexp.MustCompile(`(?i)` + regexp.QuoteMeta(name))
		}
		titles = append(titles, t)
	}
	sort.SliceStable(titles, func(i, j int) bool {
		if titles[i].runes != titles[j].runes {
			return titles[i].runes > titles[j].runes
		}
		return titles[i].path < titles[j].path
	})

	extra := map[string]bool{} // notes that the new links point to
	for _, p := range changed {
		text, err := v.ReadNote(p)
		if err != nil {
			continue
		}
		var edits []LinkEdit
		occupied := mentionSpans(text)

		for _, l := range g.deadLinks(text) {
			old := text[l.Start:l.End]
			var match []string
			want := norm(path.Base(l.Target))
			if want != "" {
				for _, q := range g.paths {
					if norm(strings.TrimSuffix(path.Base(q), ".md")) == want {
						match = append(match, q)
					}
				}
			}
			if len(match) == 1 {
				name := g.LinkName(match[0])
				edits = append(edits, LinkEdit{
					Start: l.Start, End: l.End, Old: old, Why: "dead",
					New: FormatWikiLink(name, l.Heading, aliasFor(l, name), l.Embed),
				})
				if match[0] != p {
					extra[match[0]] = true
				}
				continue
			}
			dl := DeadLink{Path: p, Link: l, Old: old}
			for _, c := range v.Search(l.Target, 6) {
				if c.Path == p || len(dl.Options) == 5 {
					continue
				}
				dl.Options = append(dl.Options, LinkOption{Path: c.Path, Name: g.LinkName(c.Path)})
			}
			rep.Dead = append(rep.Dead, dl)
		}

		skip := map[string]bool{p: true}
		for _, q := range g.Outbound(p) {
			skip[q] = true
		}
		for _, t := range titles {
			if skip[t.path] {
				continue
			}
			s, e, ok := findMention(text, t, occupied)
			if !ok {
				continue
			}
			occupied = append(occupied, span{s, e})
			matched := text[s:e]
			nw := "[[" + t.name + "]]"
			if matched != t.name {
				nw = "[[" + t.name + "|" + matched + "]]"
			}
			edits = append(edits, LinkEdit{Start: s, End: e, Old: matched, New: nw, Why: "mention"})
			extra[t.path] = true
		}
		if len(edits) > 0 {
			sort.Slice(edits, func(i, j int) bool { return edits[i].Start < edits[j].Start })
			rep.Edits = append(rep.Edits, NoteEdits{Path: p, Edits: edits})
		}
	}

	for _, p := range changed {
		if strings.HasPrefix(p, "Daily Notes/") {
			continue
		}
		inbound := extra[p]
		for _, q := range g.Inbound(p) {
			if q != p {
				inbound = true
			}
		}
		if inbound {
			continue
		}
		o := Orphan{Path: p, Name: g.LinkName(p)}
		hubs := hubCandidates(g, p)
		switch {
		case len(hubs) == 1:
			o.Auto = true
			o.Hubs = []LinkOption{{Path: hubs[0], Name: g.LinkName(hubs[0])}}
		case len(hubs) > 1:
			for _, h := range hubs {
				if len(o.Hubs) == 5 {
					break
				}
				o.Hubs = append(o.Hubs, LinkOption{Path: h, Name: g.LinkName(h)})
			}
		default:
			for _, c := range v.Search(strings.TrimSuffix(path.Base(p), ".md"), 8) {
				if len(o.Hubs) == 5 {
					break
				}
				if c.Path == p || CheckPath(c.Path) != nil || strings.HasPrefix(c.Path, "Daily Notes/") {
					continue
				}
				o.Hubs = append(o.Hubs, LinkOption{Path: c.Path, Name: g.LinkName(c.Path)})
			}
			if len(o.Hubs) == 0 {
				rep.NoHub++
				continue
			}
		}
		rep.Orphans = append(rep.Orphans, o)
	}
	return rep, nil
}

// mentionSpans returns the regions of text that a mention must not be linked in: frontmatter, code, existing links,
// markdown links, bare URLs and heading lines.
func mentionSpans(text string) []span {
	spans := codeSpans(text)
	for _, re := range []*regexp.Regexp{wikiAnyRe, mdLinkRe, bareURLRe, headingRe} {
		for _, m := range re.FindAllStringIndex(text, -1) {
			spans = append(spans, span{m[0], m[1]})
		}
	}
	return spans
}

func overlaps(spans []span, s, e int) bool {
	for _, x := range spans {
		if s < x.end && x.start < e {
			return true
		}
	}
	return false
}

// findMention returns the first occurrence of t in text that is on word boundaries and clear of occupied spans. A
// title with no space matches case-sensitively; a multi-word title matches case-insensitively.
func findMention(text string, t mentionTitle, occupied []span) (int, int, bool) {
	ok := func(s, e int) bool {
		// A '#' before the match makes it a tag (#Kubernetes), not a mention.
		if r, _ := utf8.DecodeLastRuneInString(text[:s]); s > 0 && (isWordRune(r) || r == '#') {
			return false
		}
		if r, _ := utf8.DecodeRuneInString(text[e:]); e < len(text) && isWordRune(r) {
			return false
		}
		return !overlaps(occupied, s, e)
	}
	if t.re != nil {
		for _, m := range t.re.FindAllStringIndex(text, -1) {
			if ok(m[0], m[1]) {
				return m[0], m[1], true
			}
		}
		return 0, 0, false
	}
	for off := 0; off < len(text); {
		i := strings.Index(text[off:], t.name)
		if i < 0 {
			break
		}
		s := off + i
		if ok(s, s+len(t.name)) {
			return s, s + len(t.name), true
		}
		off = s + 1
	}
	return 0, 0, false
}

// hubCandidates returns the notes that may link to the orphan p: an overview, index or MOC note, or a note named like
// the folder, in p's folder or its parent. The result is sorted by path.
func hubCandidates(g *Graph, p string) []string {
	dir := path.Dir(p)
	parent := path.Dir(dir)
	var res []string
	for _, q := range g.paths {
		if q == p || writeRoot(q) == "" || strings.HasPrefix(q, "Daily Notes/") {
			continue
		}
		qd := path.Dir(q)
		if qd != dir && qd != parent {
			continue
		}
		base := strings.TrimSuffix(path.Base(q), ".md")
		hub := base == path.Base(dir)
		for _, tok := range strings.FieldsFunc(strings.ToLower(base), func(r rune) bool { return !isWordRune(r) }) {
			if tok == "overview" || tok == "index" || tok == "moc" {
				hub = true
			}
		}
		if hub {
			res = append(res, q)
		}
	}
	return res
}
