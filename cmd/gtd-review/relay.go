package main

import (
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/mononendev/gtd-review/internal/planlauncher"
)

// relayCmd is what a session on the agents VM runs to reach the user through Discord. It runs no config loading.
func relayCmd() *cobra.Command {
	var launch int64
	root := &cobra.Command{
		Use:   "relay",
		Short: "Message the user from a plan or assist session on the agents VM",
	}
	root.PersistentFlags().Int64Var(&launch, "launch", 0, "launch ID from the session prompt")
	cobra.CheckErr(root.MarkPersistentFlagRequired("launch"))

	newRelay := func() (*planlauncher.Relay, error) {
		home, err := os.UserHomeDir()
		if err != nil {
			return nil, err
		}
		return &planlauncher.Relay{
			StateDir: filepath.Join(home, ".local", "state", "gtd-review"),
			VaultDir: filepath.Join(home, "obsidian", "vault"),
			Now:      time.Now,
			Rand:     rand.Reader,
		}, nil
	}
	// text returns the flag value, or stdin when the flag is empty.
	text := func(cmd *cobra.Command, flag string) (string, error) {
		if flag != "" {
			return flag, nil
		}
		b, err := io.ReadAll(io.LimitReader(cmd.InOrStdin(), planlauncher.MaxRequestBytes))
		return string(b), err
	}

	var postText string
	post := &cobra.Command{
		Use:   "post",
		Short: "Send a progress note (text from --text or stdin)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			r, err := newRelay()
			if err != nil {
				return err
			}
			t, err := text(cmd, postText)
			if err != nil {
				return err
			}
			id, err := r.Post(launch, t)
			if err != nil {
				return err
			}
			fmt.Fprintln(cmd.OutOrStdout(), id)
			return nil
		},
	}
	post.Flags().StringVar(&postText, "text", "", "message text (default: stdin)")

	var askText string
	timeout := 30 * time.Minute
	ask := &cobra.Command{
		Use:   "ask",
		Short: "Send a question and print the user's answer (text from --text or stdin)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if timeout < time.Minute || timeout > 24*time.Hour {
				return errors.New("--timeout must be between 1m and 24h")
			}
			r, err := newRelay()
			if err != nil {
				return err
			}
			t, err := text(cmd, askText)
			if err != nil {
				return err
			}
			answer, err := r.Ask(cmd.Context(), launch, t, timeout)
			if err != nil {
				return err
			}
			fmt.Fprintln(cmd.OutOrStdout(), answer)
			return nil
		},
	}
	ask.Flags().StringVar(&askText, "text", "", "question text (default: stdin)")
	ask.Flags().DurationVar(&timeout, "timeout", timeout, "how long to wait for the answer (1m to 24h)")

	var file string
	result := &cobra.Command{
		Use:   "result",
		Short: "Submit the final assist result JSON (from --file or stdin)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			r, err := newRelay()
			if err != nil {
				return err
			}
			var raw []byte
			if file != "" {
				raw, err = os.ReadFile(file)
			} else {
				raw, err = io.ReadAll(io.LimitReader(cmd.InOrStdin(), planlauncher.MaxRequestBytes+1))
			}
			if err != nil {
				return err
			}
			if err := r.Result(launch, raw); err != nil {
				return err
			}
			fmt.Fprintln(cmd.OutOrStdout(), "result sent; the user confirms it in Discord")
			return nil
		},
	}
	result.Flags().StringVar(&file, "file", "", "result JSON file (default: stdin)")

	var doneText string
	done := &cobra.Command{
		Use:   "done",
		Short: "Say the work is finished and close the relay",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			r, err := newRelay()
			if err != nil {
				return err
			}
			return r.Done(launch, strings.TrimSpace(doneText))
		},
	}
	done.Flags().StringVar(&doneText, "text", "", "one-line summary")

	root.AddCommand(post, ask, result, done)
	return root
}
