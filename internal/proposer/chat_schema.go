package proposer

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"sort"
)

// chatActionKeys are the JSON keys every action must carry, in schema order.
var chatActionKeys = []string{"type", "task_id", "date", "text", "project", "section", "priority", "labels", "note_path"}

// ParseChatAnswer decodes one chat response. It rejects unknown keys, missing keys, wrong types and trailing data,
// and never repairs anything.
func ParseChatAnswer(raw []byte) (ChatAnswer, error) {
	var keys map[string]json.RawMessage
	if err := json.Unmarshal(raw, &keys); err != nil {
		return ChatAnswer{}, fmt.Errorf("chat answer is not a JSON object: %w", err)
	}
	for _, k := range []string{"reply", "actions"} {
		if _, ok := keys[k]; !ok {
			return ChatAnswer{}, fmt.Errorf("chat answer is missing key %q", k)
		}
	}
	var rawActions []map[string]json.RawMessage
	if err := json.Unmarshal(keys["actions"], &rawActions); err != nil || rawActions == nil {
		return ChatAnswer{}, fmt.Errorf("chat answer actions must be an array of objects")
	}
	for i, a := range rawActions {
		for _, k := range chatActionKeys {
			if _, ok := a[k]; !ok {
				return ChatAnswer{}, fmt.Errorf("chat action %d is missing key %q", i+1, k)
			}
		}
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var a ChatAnswer
	if err := dec.Decode(&a); err != nil {
		return ChatAnswer{}, fmt.Errorf("chat answer does not match the schema: %w", err)
	}
	if _, err := dec.Token(); err != io.EOF {
		return ChatAnswer{}, fmt.Errorf("chat answer has data after the JSON object")
	}
	if a.Actions == nil {
		return ChatAnswer{}, fmt.Errorf("chat answer actions must be an array")
	}
	for i, act := range a.Actions {
		if act.Labels == nil {
			return ChatAnswer{}, fmt.Errorf("chat action %d labels must be an array", i+1)
		}
	}
	return a, nil
}

// ChatLabels returns the labels a chat action may name: the proposal labels plus next, sorted and deduplicated.
func ChatLabels(live []string) []string {
	out := slices.Clone(ProposalLabels(live))
	if !slices.Contains(out, LabelNext) {
		out = append(out, LabelNext)
	}
	sort.Strings(out)
	return slices.Compact(out)
}

// BuildChatSchema returns the JSON schema of one ChatAnswer. Types, task IDs, projects, sections, priorities, labels
// and note paths are enums; every key is required and no extra keys are allowed. Rules a schema cannot express are
// enforced by ValidateChat.
func BuildChatSchema(pc PromptContext, in ChatInput) map[string]any {
	ids := make([]string, len(in.Tasks))
	for i, t := range in.Tasks {
		ids[i] = t.ID
	}
	action := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"type":      map[string]any{"type": "string", "enum": anySlice(in.Ops)},
			"task_id":   nullableEnum(ids),
			"date":      nullableString(),
			"text":      nullableString(),
			"project":   nullableEnum(append(ProposalProjects(pc.Projects), InboxProject)),
			"section":   nullableEnum(proposalSections(pc.Projects)),
			"priority":  nullableEnum(Priorities),
			"labels":    map[string]any{"type": "array", "items": map[string]any{"type": "string", "enum": anySlice(ChatLabels(pc.Labels))}},
			"note_path": nullableEnum(in.NoteOptions),
		},
		"required":             anySlice(chatActionKeys),
		"additionalProperties": false,
	}
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"reply":   map[string]any{"type": "string"},
			"actions": map[string]any{"type": "array", "items": action},
		},
		"required":             []any{"reply", "actions"},
		"additionalProperties": false,
	}
}
