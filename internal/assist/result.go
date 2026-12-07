// Package assist holds the result an omp assist session submits through the relay. The agents-VM CLI checks it
// before it leaves the VM, and the bot checks it again before it applies it.
package assist

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"unicode/utf8"

	"github.com/mononendev/gtd-review/internal/proposer"
	"github.com/mononendev/gtd-review/internal/vault"
)

// ProfileNotePath is the vault note that collects facts the user gave to assist sessions.
const ProfileNotePath = "10-Resources/Personal/Profile.md"

// Limits of a result, in runes (MaxResultBytes in bytes of raw JSON).
const (
	MaxSummary      = 1500
	MaxComment      = 2000
	MaxSubtasks     = 10
	MaxProfileFacts = 10
	MaxProfileFact  = 300
	MaxNoteBody     = 20000
	MaxResultBytes  = 64 << 10
)

// Result is what an assist session submits: a summary for the user and the writes they can apply with one tap.
type Result struct {
	Summary      string                 `json:"summary"`
	Note         *proposer.NoteProposal `json:"note"`
	Comment      *string                `json:"comment"`
	Subtasks     []string               `json:"subtasks"`
	ProfileFacts []string               `json:"profile_facts"`
}

// Parse decodes raw strictly: unknown keys, trailing data and len(raw) > MaxResultBytes are errors.
// Missing keys decode to zero values. It does not validate.
func Parse(raw []byte) (Result, error) {
	if len(raw) > MaxResultBytes {
		return Result{}, fmt.Errorf("result is larger than %d bytes", MaxResultBytes)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var r Result
	if err := dec.Decode(&r); err != nil {
		return Result{}, fmt.Errorf("result is not valid JSON for the result schema: %w", err)
	}
	if _, err := dec.Token(); err != io.EOF {
		return Result{}, errors.New("result has data after the JSON object")
	}
	return r, nil
}

// Validate returns the first rule the result breaks, as text a model can act on.
func (r Result) Validate() error {
	if strings.TrimSpace(r.Summary) == "" {
		return errors.New("summary is empty")
	}
	if utf8.RuneCountInString(r.Summary) > MaxSummary {
		return fmt.Errorf("summary is longer than %d characters", MaxSummary)
	}
	if n := r.Note; n != nil {
		if err := vault.CheckPath(n.Path); err != nil {
			return fmt.Errorf("note path: %w", err)
		}
		if n.Mode != proposer.NoteCreate && n.Mode != proposer.NoteAppend {
			return fmt.Errorf("note mode %q is not create or append", n.Mode)
		}
		if n.Mode == proposer.NoteCreate && strings.TrimSpace(n.Title) == "" {
			return errors.New("note title is empty")
		}
		if strings.TrimSpace(n.Body) == "" {
			return errors.New("note body is empty")
		}
		if utf8.RuneCountInString(n.Body) > MaxNoteBody {
			return fmt.Errorf("note body is longer than %d characters", MaxNoteBody)
		}
		if n.LinkFrom != nil {
			return errors.New("note link_from must be null")
		}
		if n.Path == ProfileNotePath {
			return fmt.Errorf("use profile_facts for %s, not note", ProfileNotePath)
		}
	}
	if r.Comment != nil {
		if strings.TrimSpace(*r.Comment) == "" {
			return errors.New("comment is empty; use null")
		}
		if utf8.RuneCountInString(*r.Comment) > MaxComment {
			return fmt.Errorf("comment is longer than %d characters", MaxComment)
		}
	}
	if err := checkLines(r.Subtasks, "subtask", "subtasks", MaxSubtasks, proposer.MaxTitle); err != nil {
		return err
	}
	return checkLines(r.ProfileFacts, "profile fact", "profile facts", MaxProfileFacts, MaxProfileFact)
}

// checkLines checks a list of one-line items: at most maxItems, each non-empty, one line, at most maxRunes.
func checkLines(items []string, name, plural string, maxItems, maxRunes int) error {
	if len(items) > maxItems {
		return fmt.Errorf("more than %d %s", maxItems, plural)
	}
	for i, it := range items {
		switch {
		case strings.TrimSpace(it) == "":
			return fmt.Errorf("%s %d is empty", name, i+1)
		case utf8.RuneCountInString(it) > maxRunes:
			return fmt.Errorf("%s %d is longer than %d characters", name, i+1, maxRunes)
		case strings.Contains(it, "\n"):
			return fmt.Errorf("%s %d has a line break", name, i+1)
		}
	}
	return nil
}
