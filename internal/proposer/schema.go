package proposer

import "slices"

// DefaultLabels are the context labels a proposal may carry. next and en are never proposal labels.
var DefaultLabels = []string{"calls", "email", "home", "garage", "errands", "work", LabelWaitingFor}

// ProposalLabels returns the labels a proposal may use: the live labels minus next and en, or
// DefaultLabels when the live list has none left.
func ProposalLabels(live []string) []string {
	var out []string
	for _, l := range live {
		if l == LabelNext || l == LabelEn || slices.Contains(out, l) {
			continue
		}
		out = append(out, l)
	}
	if len(out) == 0 {
		return DefaultLabels
	}
	return out
}

// ProposalProjects returns the project names a proposal may name: every live project except Inbox.
func ProposalProjects(projects []ProjectInfo) []string {
	var out []string
	for _, p := range projects {
		if p.Name != InboxProject && !slices.Contains(out, p.Name) {
			out = append(out, p.Name)
		}
	}
	return out
}

// proposalSections returns the section names of all projects except Inbox, deduplicated, in project order.
func proposalSections(projects []ProjectInfo) []string {
	var out []string
	for _, p := range projects {
		if p.Name == InboxProject {
			continue
		}
		for _, s := range p.Sections {
			if !slices.Contains(out, s) {
				out = append(out, s)
			}
		}
	}
	return out
}

// nullableEnum is a string-or-null schema restricted to values; with no values only null is allowed. The Claude
// structured-output validator rejects an enum on a type array ("Enum value 'p1' does not match declared type
// '['string', 'null']'"), so the string enum and null are separate anyOf branches.
func nullableEnum(values []string) map[string]any {
	if len(values) == 0 {
		return map[string]any{"type": "null"}
	}
	return map[string]any{"anyOf": []any{
		map[string]any{"type": "string", "enum": anySlice(values)},
		map[string]any{"type": "null"},
	}}
}

// anySlice converts a string slice to the []any a JSON schema holds.
func anySlice(s []string) []any {
	out := make([]any, len(s))
	for i, v := range s {
		out[i] = v
	}
	return out
}

func nullableString() map[string]any { return map[string]any{"type": []any{"string", "null"}} }

// BuildSchema returns the JSON schema of one Proposal, with project, section, label, and plan_dir enums taken from
// pc. Every key is required, nullable fields allow null, and no extra keys are allowed. Rules a schema cannot
// express (item counts, cross-field rules, related_note membership) are enforced by Validate.
//
// For SourceCapture the action enum is note and unsure, and project, section, priority, due, related_note,
// plan_dir and assist allow only null. Labels, next and first_actions keep their types; Validate requires them empty.
func BuildSchema(pc PromptContext, source string) map[string]any {
	capture := source == SourceCapture
	acts := Actions
	switch source {
	case SourceCapture:
		acts = CaptureActions
	case SourceActivate:
		acts = ActivateActions
	}
	actions := anySlice(acts)
	labelEnum := anySlice(ProposalLabels(pc.Labels))
	priorities := nullableEnum(Priorities)
	props := map[string]any{
		"action":  map[string]any{"type": "string", "enum": actions},
		"title":   nullableString(),
		"project": nullableEnum(ProposalProjects(pc.Projects)),
		"section": nullableEnum(proposalSections(pc.Projects)),
		"labels": map[string]any{
			"type":  "array",
			"items": map[string]any{"type": "string", "enum": labelEnum},
		},
		"next":     map[string]any{"type": "boolean"},
		"priority": priorities,
		"due":      nullableString(),
		"note": map[string]any{
			"type": []any{"object", "null"},
			"properties": map[string]any{
				"path":  map[string]any{"type": "string"},
				"mode":  map[string]any{"type": "string", "enum": []any{NoteCreate, NoteAppend}},
				"title": map[string]any{"type": "string"},
				"body":  map[string]any{"type": "string"},

				"link_from": nullableString(),
			},
			"required":             []any{"path", "mode", "title", "body", "link_from"},
			"additionalProperties": false,
		},
		"first_actions": map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
		"question":      nullableString(),
		"reason":        map[string]any{"type": "string"},
		"related_note":  nullableString(),
		"plan_dir":      nullableEnum(pc.PlanDirs),
		"reply":         nullableString(),
		"assist":        nullableString(),
	}
	required := anySlice(proposalKeys)
	if capture {
		null := map[string]any{"type": "null"}
		for _, k := range []string{"project", "section", "priority", "due", "related_note", "plan_dir", "assist"} {
			props[k] = null
		}
	}
	if source == SourceActivate {
		props["assist"] = map[string]any{"type": "null"}
	}
	return map[string]any{
		"type":                 "object",
		"properties":           props,
		"required":             required,
		"additionalProperties": false,
	}
}
