package main

import (
	"bytes"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/cobra"
)

func run(t *testing.T, args ...string) error {
	t.Helper()
	root := &cobra.Command{Use: "gtd-review", SilenceUsage: true, SilenceErrors: true}
	root.AddCommand(serveCmd(), reviewCmd(), migrateCmd())
	root.SetArgs(args)
	root.SetOut(&bytes.Buffer{})
	root.SetErr(&bytes.Buffer{})
	return root.Execute()
}

func TestReviewRequiresBothFlags(t *testing.T) {
	for _, args := range [][]string{{"review"}, {"review", "--dry-run"}, {"review", "--stdout"}} {
		err := run(t, args...)
		if err == nil || err.Error() != "review: only --dry-run --stdout is supported" {
			t.Errorf("%v: %v", args, err)
		}
	}
}

func TestReviewValidatesConfig(t *testing.T) {
	t.Setenv("GTD_REVIEW_TODOIST_TOKEN", "")
	t.Setenv("GTD_REVIEW_ANTHROPIC_API_KEY", "")
	err := run(t, "review", "--dry-run", "--stdout")
	if err == nil || !strings.Contains(err.Error(), "GTD_REVIEW_TODOIST_TOKEN") {
		t.Errorf("want missing-config error, got %v", err)
	}
	t.Setenv("GTD_REVIEW_TODOIST_TOKEN", "t")
	t.Setenv("GTD_REVIEW_ANTHROPIC_API_KEY", "a")
	t.Setenv("GTD_REVIEW_VAULT_PATH", filepath.Join(t.TempDir(), "missing"))
	err = run(t, "review", "--dry-run", "--stdout")
	if err == nil || !strings.Contains(err.Error(), "vault: open") {
		t.Errorf("want vault error after config passes, got %v", err)
	}
}

func TestServeAndMigrateRequireDB(t *testing.T) {
	t.Setenv("GTD_REVIEW_DB", "")
	for _, c := range []string{"serve", "migrate"} {
		err := run(t, c)
		if err == nil || !strings.Contains(err.Error(), "GTD_REVIEW_DB") {
			t.Errorf("%s: %v", c, err)
		}
	}
}
