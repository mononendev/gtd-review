// Package plansession is the pod side of plan sessions: the SSH client for the agents VM launcher and the first
// prompt rendered from the ConfigMap template.
package plansession

import (
	"fmt"
	"math"
	"os"
	"strings"
	"text/template"

	"github.com/mononendev/gtd-review/internal/planlauncher"
	"github.com/mononendev/gtd-review/internal/store"
	"github.com/mononendev/gtd-review/internal/todoist"
)

// PlanPromptData is what the prompt template sees.
type PlanPromptData struct {
	Request      string       // /plan text, or the proposal title (else the capture) for an item launch
	Dir          string       // the chosen absolute dir
	Date         string       // YYYY-MM-DD in TZ
	Task         *PlanTask    // nil for /plan
	Conversation []store.Turn // the item's Discuss turns, oldest first
	ProfilePath  string       // vault-relative profile note; read by the assist template
}

// PlanTask describes the Todoist task an item launch starts from.
type PlanTask struct {
	ID, Content, Description, Project, URL string // URL = https://app.todoist.com/app/task/<id>
	Comments                               []todoist.Comment
	ProposalReason                         string
}

// esc makes a value safe to put inside an <untrusted-input> block: it cannot close the block or open another tag.
func esc(s string) string { return escaper.Replace(s) }

var escaper = strings.NewReplacer("<", "&lt;", ">", "&gt;")

// ParseTemplate parses template text (functions: esc); a field or key the data lacks fails the execution, not the
// parse.
func ParseTemplate(text string) (*template.Template, error) {
	return template.New("plan-prompt").Option("missingkey=error").Funcs(template.FuncMap{"esc": esc}).Parse(text)
}

// LoadTemplate reads and parses the template file. Call it for every launch so ConfigMap edits apply without a
// restart, and once at startup to fail fast.
func LoadTemplate(path string) (*template.Template, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("plan prompt template: %w", err)
	}
	t, err := ParseTemplate(string(b))
	if err != nil {
		return nil, fmt.Errorf("plan prompt template %s: %w", path, err)
	}
	return t, nil
}

// Render executes t with data.
func Render(t *template.Template, data PlanPromptData) (string, error) {
	var sb strings.Builder
	if err := t.Execute(&sb, data); err != nil {
		return "", fmt.Errorf("render plan prompt: %w", err)
	}
	return sb.String(), nil
}

// RenderFit renders the prompt so that the launch request {dir, title, prompt, files} fits MaxRequestBytes. While it is
// too big it drops the oldest Conversation turn, then the oldest task comment; data is not modified. It returns
// ErrRequestTooLarge when nothing is left to drop.
func RenderFit(t *template.Template, data PlanPromptData, title string, files []string) (string, error) {
	if data.Task != nil {
		task := *data.Task
		data.Task = &task
	}
	for {
		prompt, err := Render(t, data)
		if err != nil {
			return "", err
		}
		// The longest kind and launch ID stand in for the real ones, so that the real request never comes out bigger.
		body, err := encodeRequest(LaunchRequest{Kind: planlauncher.KindAssist, LaunchID: math.MaxInt64, Dir: data.Dir, Title: title, Prompt: prompt, Files: files})
		if err != nil {
			return "", err
		}
		if len(body) <= planlauncher.MaxRequestBytes {
			return prompt, nil
		}
		switch {
		case len(data.Conversation) > 0:
			data.Conversation = data.Conversation[1:]
		case data.Task != nil && len(data.Task.Comments) > 0:
			data.Task.Comments = data.Task.Comments[1:]
		default:
			return "", ErrRequestTooLarge
		}
	}
}
