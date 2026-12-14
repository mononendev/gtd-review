package proposer

import "sort"

// Routes picks the proposer that answers for each review kind (a store proposal kind such as "inbox").
type Routes struct {
	Default Proposer
	ByKind  map[string]Proposer
}

// Single routes every kind to p.
func Single(p Proposer) Routes { return Routes{Default: p} }

// For returns the proposer for kind: its own route, else Default.
func (r Routes) For(kind string) Proposer {
	if p, ok := r.ByKind[kind]; ok {
		return p
	}
	return r.Default
}

// Distinct returns each proposer once: Default first, then ByKind in sorted kind order.
func (r Routes) Distinct() []Proposer {
	var out []Proposer
	add := func(p Proposer) {
		for _, q := range out {
			if q == p {
				return
			}
		}
		out = append(out, p)
	}
	add(r.Default)
	kinds := make([]string, 0, len(r.ByKind))
	for k := range r.ByKind {
		kinds = append(kinds, k)
	}
	sort.Strings(kinds)
	for _, k := range kinds {
		add(r.ByKind[k])
	}
	return out
}
