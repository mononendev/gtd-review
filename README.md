# gtd-review

A Discord bot that does the GTD *clarify and organize* step for a Todoist Inbox. Every weekday morning it reads the
Inbox, asks an LLM for one proposal per item (project, context labels, `next` or not, a note for the Obsidian vault),
and posts the proposals in Discord with buttons. One tap applies a proposal; a reply in plain language corrects it.

The model only proposes. Code writes to Todoist and the vault, and only after a tap and a stale-proposal check: the
bot fetches the task again and refuses the write when the task changed after the proposal.

> **Status:** a personal tool, published as a reference. It runs in production for one user, but it encodes that
> user's GTD rules and vault layout (see [Assumptions](#assumptions)). Expect to fork it, not to install it as is.

## Features

- **Daily review** (`/review`, scheduled on weekdays): one message per Inbox item with *Apply*, *Complete*, *Discuss*,
  *Someday* and *Trash* buttons. A second batch covers overdue tasks and projects without a `next` action. A midday nudge
  reminds you of an open review; `/review-status` shows it.
- **Weekly review** (`/weekly-review`, scheduled on Sundays): Inbox, next actions and projects, Someday/Maybe older
  than 90 days, waiting-for items, untracked actions in recent daily notes, vault link repair (mentions, dead links,
  orphans), and a brain dump.
- **Brain dump** (`/brain-dump`): every line you send becomes an Inbox task.
- **Vault captures** (`/note`, or free text outside a review): the proposer files the text into an existing or new
  note, with `[[wikilinks]]` to existing notes.
- **Project breakout:** a proposal of kind `project` creates the project's first actions as Todoist subtasks.
- **Agent sessions:** `/plan` starts an omp plan session in a project directory on a separate agents
  machine over SSH, in a Tern terminal session; `/assist` starts a research session for a task. The session talks
  back through Discord with `gtd-review relay`.

## Architecture

```mermaid
flowchart LR
  S[scheduler / slash command] --> R[review run]
  R -->|read| TD[(Todoist API)]
  R -->|read rules, search notes| V[(Obsidian vault)]
  R --> P[proposer: Claude or local LLM]
  P -->|JSON proposal| R
  R --> DB[(Postgres)]
  R --> D[Discord]
  D -->|button / reply| H[interaction handler]
  H -->|fetch again, fingerprint check, apply| TD
  H -->|write note, read back| V
  H -->|revise| P
```

Go (`cobra`, `pgx`, `discordgo`, `log/slog`) on Postgres. Migrations are embedded and run at start. The container
image holds the bot and [`obsidian-headless`](https://www.npmjs.com/package/obsidian-headless); in Kubernetes they run
as two containers in one pod, `gtd-review` and `vault-sync`, on a shared volume that holds a synced copy of the vault.

| Package | Role |
|---|---|
| `cmd/gtd-review` | CLI: `serve`, `review`, `eval`, `migrate`, `relay`, `plan-launcher` |
| `internal/bot` | Discord interactions, review phases, rendering |
| `internal/review` | one review run: read Todoist and the vault, build proposer input |
| `internal/proposer` | prompts, JSON schema, validation; Claude and OpenAI-compatible clients |
| `internal/apply` | the only code that writes to Todoist and the vault |
| `internal/todoist`, `internal/vault` | API client; vault search, note writes, link graph |
| `internal/store`, `internal/db` | Postgres state and migrations |
| `internal/scheduler` | cron schedules for the daily, nudge and weekly jobs |
| `internal/plansession`, `internal/planlauncher` | SSH launch of agent sessions and the Discord relay |

## Assumptions

The code expects these things. Change them in the code if your setup is different.

- The vault contains the review rules at `00-System/Utility/skills/daily-review/SKILL.md` and
  `references/label-rules.md`, `references/project-map.md`, `references/obsidian-note-template.md`. They go into the
  prompt; the project map and label rules decide where items go.
- Notes are written only under `10-Resources/`, `Daily Notes/` (named `MM-DD-YYYY.md`) and `Swole/`
  (`internal/vault/note.go`).
- Todoist uses the context labels from the label rules and a `next` label for next actions; `waiting_for` marks
  waiting-for items.
- `serve` requires the agent-session settings (`GTD_REVIEW_AGENTS_*`, prompt paths, Tern URL). The prompts address
  the owner by name.
- One user: the bot answers only `GTD_REVIEW_DISCORD_USER_ID`.

## Run locally

Requirements: Go 1.27, Docker (for Postgres), a Todoist API token, an Anthropic API key (or a local
OpenAI-compatible server), and a local copy of the vault.

```sh
make db     # Postgres 16 on localhost:5434 in a container named gtd-review-pg
make dev    # gtd-review serve against it
```

Look at proposals without Discord, without a database and without writes:

```sh
GTD_REVIEW_TODOIST_TOKEN=... GTD_REVIEW_ANTHROPIC_API_KEY=... GTD_REVIEW_VAULT_PATH=~/vault \
  go run ./cmd/gtd-review review --dry-run --stdout
```

Score the production prompt against a fixed item list (reads Todoist and the vault, writes nothing):

```sh
go run ./cmd/gtd-review eval --items cmd/gtd-review/testdata/eval-items.json --proposer claude
```

### Tests

```sh
make db
GTD_REVIEW_TEST_PG='postgres://postgres:postgres@localhost:5434/gtd_review?sslmode=disable' make test
```

Database tests skip when `GTD_REVIEW_TEST_PG` is unset. Each test gets its own schema. The live test of a local
model server runs only when `GTD_REVIEW_TEST_LOCAL_URL` and `GTD_REVIEW_TEST_LOCAL_MODEL` are set.

## Configuration

All configuration is environment variables. A command stops at start and names every required variable that is
missing.

| Variable | Default | Purpose |
|---|---|---|
| `GTD_REVIEW_DB` | — | Postgres URL (`serve`, `migrate`) |
| `GTD_REVIEW_TODOIST_TOKEN` | — | Todoist API token |
| `GTD_REVIEW_DISCORD_TOKEN` | — | Discord bot token (`serve`) |
| `GTD_REVIEW_DISCORD_USER_ID` | — | the one Discord user the bot serves |
| `GTD_REVIEW_DISCORD_MODE` | `thread` | `thread` (one thread per review in a channel) or `dm` |
| `GTD_REVIEW_DISCORD_CHANNEL_ID` | — | review channel; required in `thread` mode |
| `GTD_REVIEW_WRITE_MODE` | `dry-run` | `dry-run` or `live` |
| `GTD_REVIEW_VAULT_PATH` | `/vault` | local path of the vault |
| `GTD_REVIEW_OBSIDIAN_VAULT_NAME` | `Vault` | vault name in `obsidian://` links |
| `TZ` | `America/New_York` | time zone of the schedules |
| `GTD_REVIEW_SCHEDULE` | `30 7 * * 1-5` | daily review (cron) |
| `GTD_REVIEW_NUDGE_SCHEDULE` | `0 12 * * 1-5` | reminder for an open review |
| `GTD_REVIEW_WEEKLY_SCHEDULE` | `0 19 * * 0` | weekly review |
| `GTD_REVIEW_PROPOSER` | `claude` | `claude` or `local` |
| `GTD_REVIEW_ANTHROPIC_API_KEY` | — | required for `claude`, and for `local` with the Claude fallback |
| `GTD_REVIEW_MODEL` | `claude-sonnet-5-5` | Claude model |
| `GTD_REVIEW_LOCAL_BASE_URL` | — | OpenAI-compatible root ending in `/v1`; required for `local` |
| `GTD_REVIEW_LOCAL_MODEL` | — | model name; required for `local` |
| `GTD_REVIEW_LOCAL_API_KEY` | — | bearer token for the local server, if it needs one |
| `GTD_REVIEW_LOCAL_TIMEOUT` | `10m` | timeout of one local request |
| `GTD_REVIEW_LOCAL_THINKING` | `false` | enable the model's thinking mode |
| `GTD_REVIEW_PROPOSER_FALLBACK` | `none` | `claude`: answer with Claude when the local endpoint is down |
| `GTD_REVIEW_COVERAGE_EXCLUDED_PROJECTS` | — | comma list of projects that need no `next` action |
| `GTD_REVIEW_SWEEP_EXCLUDED_PREFIXES` | — | project name prefixes the weekly sweep skips |
| `GTD_REVIEW_SUBTASK_PROJECTS` | — | projects whose subtasks the weekly sweep does not count |
| `GTD_REVIEW_OVERVIEW_PROJECTS` | — | projects that must have an overview note |
| `GTD_REVIEW_OVERVIEW_DIR` | — | vault folder of the overview notes |
| `GTD_REVIEW_AGENTS_SSH_ADDR` | — | `host:port` of the agents machine (`serve`) |
| `GTD_REVIEW_AGENTS_SSH_USER` | — | SSH user on the agents machine |
| `GTD_REVIEW_AGENTS_SSH_KEY_PATH` | — | private key file |
| `GTD_REVIEW_AGENTS_KNOWN_HOSTS_PATH` | — | `known_hosts` file |
| `GTD_REVIEW_PLAN_PROMPT_PATH` | — | template of the first plan-session prompt |
| `GTD_REVIEW_ASSIST_PROMPT_PATH` | — | template of the first assist-session prompt |
| `GTD_REVIEW_TERN_WEB_URL` | — | web URL of the terminal that shows agent sessions |

## Deploy

The repo deploys to Kubernetes with Helm. `.ci/chart/values.yaml` is an example with placeholders; a real deployment
passes its own values file. See [docs/DEPLOY.md](docs/DEPLOY.md) for the pod layout, secrets, Discord setup and the
proposer settings.

## License

[AGPL-3.0](LICENSE).
