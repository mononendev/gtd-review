package main

import (
	"errors"

	"github.com/spf13/cobra"

	"github.com/mononendev/gtd-review/internal/config"
)

func reviewCmd() *cobra.Command {
	var dryRun, stdout bool
	cmd := &cobra.Command{
		Use:   "review --dry-run --stdout",
		Short: "Run one review and print the proposals; no Discord, no writes",
		Args:  cobra.NoArgs,
		RunE: func(_ *cobra.Command, _ []string) error {
			if !dryRun || !stdout {
				return errors.New("review: only --dry-run --stdout is supported")
			}
			if _, err := config.Load(config.ReviewRequired...); err != nil {
				return err
			}
			// Step 5 replaces this with the proposer run.
			return errors.New("review: proposer not built yet (step 5)")
		},
	}
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "propose only; never write to Todoist or the vault")
	cmd.Flags().BoolVar(&stdout, "stdout", false, "print the proposals to the terminal")
	return cmd
}
