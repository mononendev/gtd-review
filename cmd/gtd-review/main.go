// Command gtd-review runs a daily GTD Inbox review over Discord: Claude proposes, code applies after a tap.
package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	_ "time/tzdata"

	"github.com/spf13/cobra"
)

// Set at build time (-ldflags "-X main.version=...").
var version = "dev"

func main() {
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stderr, nil)))
	root := &cobra.Command{
		Use:           "gtd-review",
		Short:         "Daily GTD Inbox review over Discord",
		Version:       version,
		SilenceUsage:  true,
		SilenceErrors: true,
	}
	root.AddCommand(serveCmd())
	root.AddCommand(reviewCmd())
	root.AddCommand(evalCmd())
	root.AddCommand(migrateCmd())
	root.AddCommand(planLauncherCmd())
	root.AddCommand(relayCmd())
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	if err := root.ExecuteContext(ctx); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		stop()
		os.Exit(1)
	}
}
