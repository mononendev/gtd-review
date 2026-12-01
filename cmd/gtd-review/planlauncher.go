package main

import (
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/spf13/cobra"

	"github.com/mononendev/gtd-review/internal/planlauncher"
)

// planLauncherCmd is the SSH forced command on the agents VM; the pod never runs it.
func planLauncherCmd() *cobra.Command {
	var roots []string
	cmd := &cobra.Command{
		Use:    "plan-launcher",
		Short:  "Forced SSH command on the agents VM: list-dirs and launch",
		Hidden: true,
		Args:   cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			home, err := os.UserHomeDir()
			if err != nil {
				return err
			}
			l := &planlauncher.Launcher{
				Roots:    roots,
				StateDir: filepath.Join(home, ".local", "state", "gtd-review"),
				Tern:     planlauncher.ExecTern{},
				Now:      time.Now,
				Rand:     rand.Reader,
			}
			err = l.Run(cmd.Context(), os.Getenv("SSH_ORIGINAL_COMMAND"), cmd.InOrStdin(), cmd.OutOrStdout())
			if errors.Is(err, planlauncher.ErrUnknownCommand) {
				fmt.Fprintln(os.Stderr, "unknown command")
				os.Exit(2)
			}
			return err
		},
	}
	cmd.Flags().StringArrayVar(&roots, "root", nil, "allowed root directory (repeatable)")
	cobra.CheckErr(cmd.MarkFlagRequired("root"))
	return cmd
}
