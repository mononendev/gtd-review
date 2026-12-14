package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/mononendev/gtd-review/internal/config"
	"github.com/mononendev/gtd-review/internal/proposer"
	"github.com/mononendev/gtd-review/internal/review"
	"github.com/mononendev/gtd-review/internal/todoist"
	"github.com/mononendev/gtd-review/internal/vault"
)

// Item kinds of an eval file.
const (
	evalInbox   = "inbox"
	evalRevise  = "revise"
	evalCapture = "capture"
)

// Outcomes of one eval item.
const (
	outcomeError   = "error"
	outcomeInvalid = "invalid"
	outcomeAsked   = "asked"
	outcomeCorrect = "correct"
	outcomeWrong   = "wrong"
)

type evalFile struct {
	Items []evalItem `json:"items"`
}

type evalItem struct {
	ID              string    `json:"id"`
	Kind            string    `json:"kind"` // inbox | revise | capture
	Text            string    `json:"text"`
	AddedAt         time.Time `json:"added_at"`
	Correction      string    `json:"correction,omitempty"`       // revise only, required there
	ExpectedProject string    `json:"expected_project,omitempty"` // inbox and revise, required there
	ExpectedAction  string    `json:"expected_action,omitempty"`  // capture, required there
}

// evalResult is the scored result of one item; it is also the --out line.
type evalResult struct {
	ID         string `json:"id"`
	Kind       string `json:"kind"`
	Outcome    string `json:"outcome"`
	Action     string `json:"action"`
	Project    string `json:"project"`
	Question   string `json:"question"`
	Problem    string `json:"problem"`
	AnsweredBy string `json:"answered_by"`
	LatencyMS  int64  `json:"latency_ms"`
	Retried    bool   `json:"retried"`

	line string // proposalLine of the answer; stdout only
}

func evalCmd() *cobra.Command {
	var itemsPath, proposerName, outPath string
	cmd := &cobra.Command{
		Use:   "eval --items <file> --proposer claude|local [--out <file.jsonl>]",
		Short: "Run the production prompt over a fixed item list and score the answers; no writes",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if proposerName != string(config.ProposerClaude) && proposerName != string(config.ProposerLocal) {
				return fmt.Errorf("eval: --proposer must be %q or %q, got %q", config.ProposerClaude, config.ProposerLocal, proposerName)
			}
			items, err := loadEvalItems(itemsPath)
			if err != nil {
				return err
			}
			cfg, err := config.LoadWithOverrides(map[string]string{config.EnvProposer: proposerName, config.EnvModelRoutes: ""}, config.EvalNeeds)
			if err != nil {
				return err
			}
			v, err := vault.Open(cfg.VaultPath)
			if err != nil {
				return err
			}
			loc, err := cfg.Location()
			if err != nil {
				return err
			}
			ids := make([]string, len(items))
			for i, it := range items {
				ids[i] = it.ID
			}
			model := cfg.Model
			if cfg.Proposer == config.ProposerLocal {
				model = cfg.LocalModel
			}
			r := review.New(todoist.New(cfg.TodoistToken), v, newRoutes(cfg), review.Options{Location: loc, ExcludeTaskIDs: ids, SubtaskProjects: cfg.SubtaskProjects})
			var jsonl io.Writer
			if outPath != "" {
				f, err := os.Create(outPath)
				if err != nil {
					return err
				}
				defer f.Close()
				jsonl = f
			}
			return runEval(cmd.Context(), r, items, string(cfg.Proposer), model, cmd.OutOrStdout(), jsonl)
		},
	}
	cmd.Flags().StringVar(&itemsPath, "items", "", "items file (JSON)")
	cmd.Flags().StringVar(&proposerName, "proposer", "", "proposer to run: claude or local")
	cmd.Flags().StringVar(&outPath, "out", "", "write one JSON line per item to this file")
	cobra.CheckErr(cmd.MarkFlagRequired("items"))
	cobra.CheckErr(cmd.MarkFlagRequired("proposer"))
	return cmd
}

func loadEvalItems(path string) ([]evalItem, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return parseEvalItems(b)
}

// parseEvalItems decodes and checks an items file. Errors name the item ID.
func parseEvalItems(b []byte) ([]evalItem, error) {
	var f evalFile
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&f); err != nil {
		return nil, fmt.Errorf("eval: items file: %w", err)
	}
	if len(f.Items) == 0 {
		return nil, errors.New("eval: items file has no items")
	}
	seen := map[string]bool{}
	for i, it := range f.Items {
		if it.ID == "" {
			return nil, fmt.Errorf("eval: item %d has no id", i+1)
		}
		if seen[it.ID] {
			return nil, fmt.Errorf("eval: duplicate item id %q", it.ID)
		}
		seen[it.ID] = true
		if strings.TrimSpace(it.Text) == "" {
			return nil, fmt.Errorf("eval: item %q has empty text", it.ID)
		}
		switch it.Kind {
		case evalInbox:
			if it.ExpectedProject == "" {
				return nil, fmt.Errorf("eval: item %q (inbox) needs expected_project", it.ID)
			}
		case evalRevise:
			if it.ExpectedProject == "" {
				return nil, fmt.Errorf("eval: item %q (revise) needs expected_project", it.ID)
			}
			if it.Correction == "" {
				return nil, fmt.Errorf("eval: item %q (revise) needs correction", it.ID)
			}
		case evalCapture:
			if it.ExpectedAction == "" {
				return nil, fmt.Errorf("eval: item %q (capture) needs expected_action", it.ID)
			}
		default:
			return nil, fmt.Errorf("eval: item %q has unknown kind %q (inbox, revise or capture)", it.ID, it.Kind)
		}
	}
	return f.Items, nil
}

// runEval runs every item in order, prints one line per item and a summary, and writes the results as JSON lines to
// jsonl when it is not nil. It reads Todoist and the vault and writes neither.
func runEval(ctx context.Context, r *review.Runner, items []evalItem, proposerName, model string, out, jsonl io.Writer) error {
	rc, err := r.LoadContext(ctx)
	if err != nil {
		return err
	}
	warm, warmed := time.Duration(0), r.Warms()
	if warmed {
		start := time.Now()
		if err := r.Warm(ctx, rc); err != nil {
			slog.Warn("proposer warm-up", "err", err)
		}
		warm = time.Since(start)
	}
	var enc *json.Encoder
	if jsonl != nil {
		enc = json.NewEncoder(jsonl)
	}
	results := make([]evalResult, 0, len(items))
	for i, it := range items {
		if err := ctx.Err(); err != nil {
			return err
		}
		res := evalOne(ctx, r, rc, it)
		results = append(results, res)
		fmt.Fprintf(out, "[%d/%d] %s %s %s %.1fs  %s\n", i+1, len(items), it.Kind, it.ID, res.Outcome,
			float64(res.LatencyMS)/1000, res.line)
		if enc != nil {
			if err := enc.Encode(res); err != nil {
				return err
			}
		}
	}
	fmt.Fprint(out, "\n", evalSummary(results, proposerName, model, r.ValidationRetries(), warm, warmed, r.Usage()))
	return nil
}

// evalOne runs and scores one item.
func evalOne(ctx context.Context, r *review.Runner, rc *review.Context, it evalItem) evalResult {
	res := evalResult{ID: it.ID, Kind: it.Kind}
	retriesBefore := r.ValidationRetries()
	start := time.Now()
	var (
		p       proposer.Proposal
		problem string
		err     error
	)
	switch it.Kind {
	case evalInbox:
		p, problem, err = r.ProposeItem(ctx, rc, r.ReplayItem(it.ID, it.Text, it.AddedAt), rc.NewRuleState())
	case evalRevise:
		item := r.ReplayItem(it.ID, it.Text, it.AddedAt)
		var first proposer.Proposal
		first, _, err = r.ProposeItem(ctx, rc, item, rc.NewRuleState())
		if err == nil {
			var turn proposer.Turn
			if turn, err = proposer.AssistantTurn(first); err == nil {
				p, problem, err = r.ReviseItem(ctx, rc, item, []proposer.Turn{turn}, it.Correction, rc.NewRuleState())
			}
		}
	case evalCapture:
		var item review.Item
		if item, err = r.Capture(ctx, it.Text); err == nil {
			p, problem, err = r.ProposeItem(ctx, rc, item, nil)
		}
	}
	res.LatencyMS = time.Since(start).Milliseconds()
	res.Retried = r.ValidationRetries() > retriesBefore
	if err != nil {
		res.Outcome = outcomeError
		res.Problem = err.Error()
		res.line = "proposer error: " + err.Error()
		return res
	}
	res.Action, res.Project, res.Question = p.Action, deref(p.Project), deref(p.Question)
	res.Problem, res.AnsweredBy, res.line = problem, p.AnsweredBy, proposalLine(p)
	res.Outcome = scoreEval(it, p, problem)
	return res
}

// scoreEval classifies an answer; the first match wins. A rule problem (not "invalid: ") does not change the outcome.
func scoreEval(it evalItem, p proposer.Proposal, problem string) string {
	switch {
	case strings.HasPrefix(problem, review.InvalidPrefix):
		return outcomeInvalid
	case p.Action == proposer.ActionUnsure:
		return outcomeAsked
	}
	if it.Kind == evalCapture {
		if p.Action == it.ExpectedAction {
			return outcomeCorrect
		}
		return outcomeWrong
	}
	switch {
	case it.ExpectedProject == "Someday/Maybe" && p.Action == proposer.ActionSomeday,
		(p.Action == proposer.ActionTask || p.Action == proposer.ActionProject) && deref(p.Project) == it.ExpectedProject:
		return outcomeCorrect
	}
	return outcomeWrong
}

func evalSummary(results []evalResult, proposerName, model string, retries int64, warm time.Duration, warmed bool, u proposer.Usage) string {
	counts := map[string]int{}
	retried := 0
	lat := make([]int64, 0, len(results))
	for _, r := range results {
		counts[r.Outcome]++
		if r.Retried {
			retried++
		}
		lat = append(lat, r.LatencyMS)
	}
	n := len(results)
	sorted := slices.Clone(lat)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })
	sec := func(ms int64) float64 { return float64(ms) / 1000 }
	median := float64(sorted[n/2])
	if n%2 == 0 {
		median = float64(sorted[n/2-1]+sorted[n/2]) / 2
	}
	p90 := sorted[min(n-1, (n*9+9)/10-1)]
	warmText := "n/a"
	if warmed {
		warmText = fmt.Sprintf("%.1fs", warm.Seconds())
	}
	return fmt.Sprintf("proposer: %s (%s)  items: %d\n"+
		"correct %d  wrong %d  asked %d  invalid %d  error %d\n"+
		"validation retries: %d (%.0f%% of items)\n"+
		"latency: first %.1fs, median %.1fs, p90 %.1fs, max %.1fs; warm-up %s\n%s\n",
		proposerName, model, n,
		counts[outcomeCorrect], counts[outcomeWrong], counts[outcomeAsked], counts[outcomeInvalid], counts[outcomeError],
		retries, 100*float64(retried)/float64(n),
		sec(lat[0]), median/1000, sec(p90), sec(sorted[n-1]), warmText, tokensLine(u))
}
