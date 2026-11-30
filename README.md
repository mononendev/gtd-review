# gtd-review

A daily GTD Inbox review over Discord. Every weekday morning (and on `/review`) the service reads the Todoist Inbox,
asks Claude for one proposal per item, and posts them in a Discord thread with buttons. One tap applies a proposal;
a reply in the thread corrects it. Code, not the model, writes to Todoist and the Obsidian vault, and only after the
task passes a stale-proposal check. Overdue tasks and projects without a `next` action follow as a second batch.

Go (cobra, pgx, `log/slog`) on Postgres. One image, two containers in one pod: `gtd-review` (the bot) and
`vault-sync` (`obsidian-headless` on a shared PVC). The spec is [docs/PLAN.md](docs/PLAN.md); the execution plan,
which wins on conflicts, is [docs/EXECUTION.md](docs/EXECUTION.md).

## Run locally

```sh
make db     # Postgres on :5434 (Docker)
make dev    # gtd-review serve against it
```

Commands: `serve` (bot and scheduler), `review --dry-run --stdout` (one review printed to the terminal, no writes),
`migrate`. Configuration is environment variables, listed in the spec ("Configuration"); a command stops at start and
names every required variable that is missing. Run the tests with
`GTD_REVIEW_TEST_PG='postgres://postgres:postgres@localhost:5434/gtd_review?sslmode=disable' make test`; database
tests skip when `GTD_REVIEW_TEST_PG` is unset.

## Docs

- [docs/PLAN.md](docs/PLAN.md): the spec
- [docs/EXECUTION.md](docs/EXECUTION.md): decisions and the step-by-step execution plan
- [docs/DEPLOY.md](docs/DEPLOY.md): deployment, secrets, write mode
- [docs/DEVLOG.md](docs/DEVLOG.md): decisions and measurements

License: AGPL-3.0.
