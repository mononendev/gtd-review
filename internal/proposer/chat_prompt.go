package proposer

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"strings"
)

//go:embed instructions_chat.md
var instructionsChatTemplate string

// ChatInstructions is the chat-mode text for Claude (with the web_fetch rule).
var ChatInstructions = renderTemplate(instructionsChatTemplate, map[string]string{"web_fetch_rule": instructionsWebFetch})

// LocalChatInstructions is the chat-mode text for the local proposer, which cannot fetch links.
var LocalChatInstructions = renderTemplate(instructionsChatTemplate, map[string]string{"web_fetch_rule": instructionsWebFetchLocal})

// BuildChatSystemPrompt assembles the chat system prompt: instructions, label rules, project map, the live projects
// and labels. It is deterministic, so it caches across a review's chats.
func BuildChatSystemPrompt(pc PromptContext, local bool) string {
	instructions := ChatInstructions
	if local {
		instructions = LocalChatInstructions
	}
	var b strings.Builder
	section(&b, "instructions", instructions)
	section(&b, "label_rules", pc.LabelRules)
	section(&b, "project_map", pc.ProjectMap)
	section(&b, "projects", projectsSection(pc))
	section(&b, "labels", strings.Join(ChatLabels(pc.Labels), ", "))
	return strings.TrimRight(b.String(), "\n")
}

// answerJSON renders an answer as the model produced it (no bookkeeping fields).
func answerJSON(a ChatAnswer) string {
	a.AnsweredBy = ""
	if a.Actions == nil {
		a.Actions = []ChatAction{}
	}
	b, err := json.Marshal(a)
	if err != nil {
		return "{}"
	}
	return string(b)
}

// BuildChatUserMessage renders one reply on an item with its earlier exchanges. All data is escaped and wrapped in
// tags so the model can tell data from instructions.
func BuildChatUserMessage(in ChatInput, history []ChatTurn, userMessage string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "<review_item kind=%q>\n%s\n\n%s\n</review_item>\n\n", in.Kind, esc(in.About), esc(strings.TrimSpace(in.Item)))
	if !in.Today.IsZero() {
		fmt.Fprintf(&b, "<today>%s</today>\n\n", in.Today.Format("2006-01-02 (Monday)"))
	}
	for _, t := range in.Tasks {
		writeChatTask(&b, t, len(in.Tasks) == 1)
	}
	section(&b, "allowed_actions", strings.Join(in.Ops, ", "))
	section(&b, "note_options", esc(strings.Join(in.NoteOptions, "\n")))
	for _, h := range history {
		fmt.Fprintf(&b, "<earlier_exchange status=%q>\n<message>%s</message>\n<answer>%s</answer>\n</earlier_exchange>\n\n",
			h.Status, esc(strings.TrimSpace(h.Message)), esc(answerJSON(h.Answer)))
	}
	section(&b, "message", esc(strings.TrimSpace(userMessage)))
	if r := in.Rejected; r != nil {
		section(&b, "rejected_answer", esc(r.Answer))
		section(&b, "validation_error", esc(r.Problem))
		b.WriteString("Answer again with that error fixed.")
	}
	return strings.TrimRight(b.String(), "\n")
}

func writeChatTask(b *strings.Builder, t ChatTask, own bool) {
	role := "scope"
	if own {
		role = "item"
	}
	line := func(k, v string) {
		if strings.TrimSpace(v) != "" {
			fmt.Fprintf(b, "%s: %s\n", k, esc(v))
		}
	}
	fmt.Fprintf(b, "<task id=%q role=%q>\n", t.ID, role)
	line("title", t.Content)
	line("project", t.Project)
	line("section", t.Section)
	line("labels", strings.Join(t.Labels, ", "))
	line("priority", t.Priority)
	due := t.Due
	if due != "" && t.Recurring {
		due += " (recurring: " + t.DueString + ")"
	}
	line("due", due)
	if !t.AddedAt.IsZero() {
		line("added", t.AddedAt.Format("2006-01-02"))
	}
	line("description", t.Description)
	for _, c := range t.Comments {
		line("comment", c)
	}
	for _, s := range t.Subtasks {
		line("subtask", s)
	}
	b.WriteString("</task>\n\n")
}
