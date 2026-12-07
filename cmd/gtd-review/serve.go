package main

import (
	"log/slog"

	"github.com/spf13/cobra"

	"github.com/mononendev/gtd-review/internal/apply"
	"github.com/mononendev/gtd-review/internal/bot"
	"github.com/mononendev/gtd-review/internal/config"
	"github.com/mononendev/gtd-review/internal/db"
	"github.com/mononendev/gtd-review/internal/plansession"
	"github.com/mononendev/gtd-review/internal/review"
	"github.com/mononendev/gtd-review/internal/scheduler"
	"github.com/mononendev/gtd-review/internal/store"
	"github.com/mononendev/gtd-review/internal/todoist"
	"github.com/mononendev/gtd-review/internal/vault"
)

func serveCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "serve",
		Short: "Run the Discord bot and the scheduler",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, err := config.Load(config.ServeNeeds)
			if err != nil {
				return err
			}
			loc, err := cfg.Location()
			if err != nil {
				return err
			}
			ctx := cmd.Context()
			pool, err := db.Open(ctx, cfg.DB)
			if err != nil {
				return err
			}
			defer pool.Close()
			if err := db.Migrate(ctx, pool); err != nil {
				return err
			}
			v, err := vault.Open(cfg.VaultPath)
			if err != nil {
				return err
			}
			st := store.New(pool)
			applies, launches, err := st.FailInterrupted(ctx)
			if err != nil {
				return err
			}
			if applies > 0 || launches > 0 {
				slog.Info("serve: ended work a restart interrupted", "applies", applies, "launches", launches)
			}
			todo := todoist.New(cfg.TodoistToken)
			// Plan sessions: a bad key, known_hosts file or prompt template fails here, not at the first launch.
			planner, err := plansession.NewClient(plansession.Config{
				Addr: cfg.AgentsSSHAddr, User: cfg.AgentsSSHUser, KeyPath: cfg.AgentsSSHKeyPath, KnownHostsPath: cfg.AgentsKnownHosts,
			})
			if err != nil {
				return err
			}
			if _, err := plansession.LoadTemplate(cfg.PlanPromptPath); err != nil {
				return err
			}
			if _, err := plansession.LoadTemplate(cfg.AssistPromptPath); err != nil {
				return err
			}
			runner := review.New(todo, v, newProposer(cfg), review.Options{Location: loc, SubtaskProjects: cfg.SubtaskProjects})
			applier := apply.New(apply.Deps{
				Store: st, Todoist: todo, Vault: v, Mode: cfg.WriteMode,
				ObsidianVaultName: cfg.ObsidianVaultName, Location: loc, SubtaskProjects: cfg.SubtaskProjects,
			})
			// A bad schedule fails here, before the Discord session opens.
			sched, err := scheduler.New(scheduler.Config{
				Schedule: cfg.Schedule, NudgeSchedule: cfg.NudgeSchedule, WeeklySchedule: cfg.WeeklySchedule, Location: loc,
			}, st)
			if err != nil {
				return err
			}
			defer sched.Stop()
			return bot.Run(ctx, bot.Deps{
				Config: bot.Config{
					UserID: cfg.DiscordUserID, ChannelID: cfg.DiscordChannelID, DM: cfg.DiscordMode == config.DiscordDM, Location: loc,
					MentionUser:    cfg.WriteMode == config.WriteLive,
					Planner:        planner,
					PlanPromptPath: cfg.PlanPromptPath, AssistPromptPath: cfg.AssistPromptPath, TernWebURL: cfg.TernWebURL,
					Projects: bot.ProjectRules{
						CoverageExcluded: cfg.CoverageExcludedProjects, SweepExcludedPrefixes: cfg.SweepExcludedPrefixes,
						SubtaskProjects: cfg.SubtaskProjects, OverviewProjects: cfg.OverviewProjects, OverviewDir: cfg.OverviewDir,
					},
				},
				Token:    cfg.DiscordToken,
				Store:    st,
				Reviewer: runner,
				Todo:     todo,
				Applier:  applier,
				Ready:    func(b *bot.Bot) { sched.Start(ctx, b) },
			})
		},
	}
}
