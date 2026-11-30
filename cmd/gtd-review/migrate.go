package main

import (
	"github.com/spf13/cobra"

	"github.com/mononendev/gtd-review/internal/config"
	"github.com/mononendev/gtd-review/internal/db"
)

func migrateCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "migrate",
		Short: "Apply database migrations and exit",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, err := config.Load(config.MigrateRequired...)
			if err != nil {
				return err
			}
			pool, err := db.Open(cmd.Context(), cfg.DB)
			if err != nil {
				return err
			}
			defer pool.Close()
			return db.Migrate(cmd.Context(), pool)
		},
	}
}
