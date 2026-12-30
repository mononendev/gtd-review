# Deploying gtd-review

## Shape

Namespace `production`, Helm release `gtd-review` from `.ci/chart` (library chart `mononen-library-chart` 1.3.0).
CI deploys every push to `master`.

One component, `gtd-review`: a Deployment with `replicas: 1` and `strategy: Recreate` (a Discord gateway session
must not run twice), no Service, no Ingress (the bot only makes outbound connections), and one PVC
`gtd-review-vault` (1 Gi, the cluster's default storage class). Two containers from your image (`IMAGE_REPOSITORY`):

| Container | Command | Role |
|---|---|---|
| `gtd-review` | `gtd-review serve` | bot, scheduler; mounts the PVC subpath `vault` at `/vault` |
| `vault-sync` | `vault-sync` (`ob sync --continuous`) | keeps `/data/vault` on the PVC in sync with the Obsidian vault |

The component is `enabled: true` in `.ci/chart/values.yaml`; `serve` needs every variable in the chart's `gtd-review`
container env and stops at start, naming each missing one.

## Values and CI secrets

`.ci/chart/values.yaml` is a working example with placeholders (registry, domain, Discord IDs, hosts, project names).
It holds no real deployment data. A real deployment passes its own full values file as an extra file:

```sh
helm upgrade --install gtd-review .ci/chart -f .ci/chart/values-production.yaml ...
```

Helm replaces lists instead of merging them, so the production file is a full copy of `values.yaml` with your values.
`.ci/chart/values-production.yaml` is gitignored. Never commit it.

When you add an env var to the chart, add it to your production values too. Otherwise the deploy keeps the old list.

CI reads three repository secrets (Settings, Secrets and variables, Actions, Secrets). They are secrets, not
variables, because the logs of a public repository are public and GitHub masks secrets in them:

| Secret | Holds |
|---|---|
| `IMAGE_REPOSITORY` | the image repository without a tag, for example `registry.example.com/gtd-review`; CI pushes `<repo>:<version>` and uses `<repo>:buildcache` as the layer cache |
| `BUILDKIT_TLS_SERVER_NAME` | the TLS server name of the BuildKit endpoint |
| `HELM_VALUES_PRODUCTION` | the full production values YAML; the deploy job writes it to `.ci/chart/values-production.yaml` and fails when it is empty |

For example: `gh secret set HELM_VALUES_PRODUCTION < .ci/chart/values-production.yaml`.

`make` uses the same inputs: `make push IMAGE_REPOSITORY=...` (optional `BUILDER=<buildx builder>`) and
`make deploy` (reads `HELM_VALUES`, default `.ci/chart/values-production.yaml`, and fails when the file is missing).

## Secrets

All come from your cluster's secret store, not from this repo.

- `gtd-review-db`, key `password`: password of Postgres role `gtd_review` (database `gtd_review` on your Postgres server).
  Rotate it in the secret store. The pod builds `GTD_REVIEW_DB` from it.
- `gtd-review-app`: keys `todoist-token`, `obsidian-auth-token`, `anthropic-api-key`, `discord-token`, and for plan
  sessions `agents-ssh-key`, `agents-known-hosts`.
- `gtd-review-registry-pull`: pull secret for your image registry.

CI needs no other secrets beyond what the `homelab` runners carry. The `test-go` job installs `postgresql-16`
from apt and runs the tests against that throwaway server.

## Discord mode

`GTD_REVIEW_DISCORD_MODE` (chart env, default `thread`) says where reviews run. Change it in your production values and
merge; CI deploys it, and the pod restarts with the new mode. At start the bot removes the other mode's commands:
thread mode clears the global commands; dm mode clears the commands of the guild of `GTD_REVIEW_DISCORD_CHANNEL_ID`,
so leave that variable set for one deploy after switching to `dm`. Without it, delete the old guild commands once by
hand (`PUT /applications/<APP_ID>/guilds/<GUILD_ID>/commands` with body `[]` and the bot token). A review that is open during the switch keeps its old
channel ID (a thread ID or the DM ID) and cannot be continued from the other mode: close it first with `Done`.

| | `thread` | `dm` |
|---|---|---|
| Where | one thread per review in the channel `GTD_REVIEW_DISCORD_CHANNEL_ID` | the DM with the bot |
| Required variables | `GTD_REVIEW_DISCORD_USER_ID`, `GTD_REVIEW_DISCORD_CHANNEL_ID` | `GTD_REVIEW_DISCORD_USER_ID` |
| Slash commands | guild commands of the channel's server | global commands, usable in the bot's DM only |
| Install link | guild install: `https://discord.com/oauth2/authorize?client_id=<APP_ID>&scope=bot+applications.commands&permissions=<view channel, read message history, send, create public threads, send in threads, add reactions, manage messages>` | the same guild install link into a private server you share with the bot (the supported route: Discord lets a bot DM a user it shares a server with, and DMs from server members must be allowed). A user-install-only link, `https://discord.com/oauth2/authorize?client_id=<APP_ID>&integration_type=1&scope=applications.commands`, is **unverified**: whether the bot may open the DM that way is checked at step 9 |
| Intents | `GUILDS`, `GUILD_MESSAGES`, `MESSAGE_CONTENT` | `GUILDS`, `DIRECT_MESSAGES` (the bot sets them itself) |

`thread` mode needs the **Message Content** intent switched on in the Developer Portal (Bot, Privileged Gateway
Intents); without it the bot sees no reply text in the thread. `dm` mode does not need it. In `dm` mode the install must also allow both install types
(Installation, Install Contexts: Guild Install and User Install), or Discord rejects the global commands. Global
commands can take a while to appear after the first start. A bot that cannot DM you (error 50007 or 50001)
fails the review with "bot cannot DM user <id>: share a server with the bot (guild install) and allow DMs from server
members" and closes it as `superseded`. The user-install-only route is checked at the step 9 manual check. `reviews.discord_thread_id` holds the DM channel ID in `dm` mode.

## Proposer

`GTD_REVIEW_PROPOSER` says which model proposes: `claude` (default, the Anthropic API) or `local` (an OpenAI-compatible
server). The local server needs `/v1/chat/completions` with `json_schema` response format, as llama.cpp's
`llama-server` serves it.

| Variable | Default | Required when |
|---|---|---|
| `GTD_REVIEW_PROPOSER` | `claude` | never (`claude` or `local`) |
| `GTD_REVIEW_ANTHROPIC_API_KEY` | none | `GTD_REVIEW_PROPOSER=claude` (`serve`, `review`) |
| `GTD_REVIEW_LOCAL_BASE_URL` | none | `GTD_REVIEW_PROPOSER=local` (`serve`, `review`); an `http(s)` URL ending in `/v1`; a trailing `/` is dropped |
| `GTD_REVIEW_LOCAL_MODEL` | none | `GTD_REVIEW_PROPOSER=local` (`serve`, `review`) |
| `GTD_REVIEW_LOCAL_API_KEY` | none | never; sent as `Authorization: Bearer` when set |
| `GTD_REVIEW_LOCAL_TIMEOUT` | `10m` | never; positive duration per HTTP attempt |
| `GTD_REVIEW_LOCAL_THINKING` | `false` | never; `true` or `false`, turns model thinking on |
| `GTD_REVIEW_PROPOSER_FALLBACK` | `none` | never; `none` or `claude`. `claude` needs `GTD_REVIEW_PROPOSER=local` and `GTD_REVIEW_ANTHROPIC_API_KEY` |

With fallback `claude`, a call whose local endpoint is unavailable (no connection, a timeout, or 429/5xx after three
attempts) is asked of Claude instead. Other local failures (invalid JSON, a 4xx) are not retried on Claude. Discord
shows `answered by Claude: the local model was unavailable` under the reason of such a proposal. With fallback `none`
the item shows `❓ proposer error: …`.

The local prompt lists the vault's folders and the 200 most recently modified notes, not every note. Set the server's
`--ctx-size` to at least the local system prompt in tokens + 4096 (output) + 2048 (item and conversation), rounded up
to a power of two. On 2026-12-01 the local system prompt was 8744 tokens (the full Claude prompt 9880), so the floor
is 16384; the server runs 32768. With `local`, the service also warms the server's prompt cache 10 minutes before each
daily and weekly review slot, and at the start of every review, so the first item does not wait for a cold prefill
(about 43 s on the current server).

## Slash commands

| Command | Does |
|---|---|
| `/review` | start a review of the Todoist Inbox |
| `/weekly-review` | start a weekly review (seven phases: Inbox, project sweep, Someday/Maybe, waiting-for, daily notes, vault links, brain dump) |
| `/brain-dump` | start a brain dump session: the weekly review's brain dump on its own, open until Done (a scheduled review supersedes it) |
| `/review-status` | show the open review |
| `/plan prompt:<text> dir:<dir>` | start an omp plan session (plan sessions are required in `serve`) |
| `/assist task:<task> request:<text>` | start an omp assist session that does legwork for an open Todoist task (type 3+ characters to search; `request` defaults to the task title) |
| `/note text:<text>` | capture a note for the vault: the bot proposes a note write, `✅ Write` needs a tap (dry-run makes no vault write) |

Free text from the configured user in the review channel and its threads (`thread` mode) or in the DM (`dm` mode) is a
`/note` too, unless it is a reply to an item message, an item waits for its `✏️ Discuss` message, or it starts with `//`. A message that starts with `//` is always ignored, even as a reply to an item or capture message and even while a `✏️ Discuss` is pending (the Discuss stays armed for the next message).
In phase 7 (brain dump) of a weekly review, and in a `/brain-dump` session, free text in that review is not a `/note`: each line becomes a Todoist Inbox task at once, with no tap (dry-run adds nothing).
In phase 6 (vault links), the bot checks the vault notes under the write roots that changed in the last 7 days. It turns
plain-text note titles into `[[wikilinks]]`, re-points a dead link with one clear target, and links an orphan note from
its one hub note, with no tap. Other dead links and orphans get one row each with a select and Skip. Dry-run writes nothing.

## Schedule

`GTD_REVIEW_SCHEDULE` (weekdays 07:30) starts the daily review, `GTD_REVIEW_NUDGE_SCHEDULE` (weekdays 12:00) nudges it,
and `GTD_REVIEW_WEEKLY_SCHEDULE` (default `0 19 * * 0`, Sunday 19:00) starts the weekly review, all in `TZ`. On a day
the weekly job fires, the daily job starts nothing. While a weekly review is open, the daily and nudge slots start no
daily review; they post a reminder in the weekly thread at every slot until Done.

## Status reactions

The bot reacts on each message of the configured user's that it acts on (a reply or Discuss message that revises an item, free text or
a reply that makes or revises a capture): 👀 while it works, then ✅, or ❌ with a short error reply. Adding a new
reaction needs **Add Reactions** (and **Read Message History**) in `thread` mode; the DM needs no permission. A server
that invited the bot with the older permission list must grant **Add Reactions** to the bot's role or channel. Without
it the bot logs `add reaction` warnings and works as before, without reactions.

## Write mode

`GTD_REVIEW_WRITE_MODE` is `dry-run` (the default: every apply logs what it would do, no Todoist or vault writes) or
`live`. Switch it by changing the value in your production values and merging; CI deploys it.

In `live` mode the bot @mentions the user on the review header when a review starts and on reminders (the nudge and
the weekly-review reminder). Item messages, phase headings and replies never mention. In `dry-run` nothing mentions.

## Project rules

Five variables name the projects the review treats specially. They default to empty (no rules); the chart sets them (example values below).
Lists are comma-separated, names trimmed.

| Variable | Chart value | Effect |
|---|---|---|
| `GTD_REVIEW_COVERAGE_EXCLUDED_PROJECTS` | `Clients,One-off tasks,Focus - Personal,Focus - Professional` | the next-action coverage check never reports these (exact name, any case); Inbox and Someday/Maybe are always left out |
| `GTD_REVIEW_SWEEP_EXCLUDED_PREFIXES` | `Focus - ` | the weekly project sweep skips projects whose name starts with one of these (case-sensitive; quote a prefix that ends in a space, it is not trimmed) |
| `GTD_REVIEW_SUBTASK_PROJECTS` | `Clients` | subtasks in these projects never hold the project's `next` (in the review prompt, the apply rules and the sweep) |
| `GTD_REVIEW_OVERVIEW_PROJECTS` | `Clients,Side Project` | the sweep warns when the project has no `*overview*` note under `GTD_REVIEW_OVERVIEW_DIR/<project>/` |
| `GTD_REVIEW_OVERVIEW_DIR` | `10-Resources/Work` | vault directory of the overview notes |

## Plan sessions: the launcher on the agents VM

Plan sessions need `gtd-review plan-launcher` on the agents VM. The pod reaches it over SSH
with the key in Secret `gtd-review-app` (`agents-ssh-key`, with `agents-known-hosts` for the VM's host key).

`serve` has no defaults for the plan-session variables and stops at start when one is unset. The example chart sets all seven:

| Variable | Chart value |
|---|---|
| `GTD_REVIEW_AGENTS_SSH_ADDR` | `agents.example.internal:22` |
| `GTD_REVIEW_AGENTS_SSH_USER` | `agent` |
| `GTD_REVIEW_AGENTS_SSH_KEY_PATH` | `/etc/gtd-review/ssh/agents-ssh-key` |
| `GTD_REVIEW_AGENTS_KNOWN_HOSTS_PATH` | `/etc/gtd-review/ssh/agents-known-hosts` |
| `GTD_REVIEW_PLAN_PROMPT_PATH` | `/etc/gtd-review/prompt/plan-prompt.md` |
| `GTD_REVIEW_ASSIST_PROMPT_PATH` | `/etc/gtd-review/prompt/assist-prompt.md` |
| `GTD_REVIEW_TERN_WEB_URL` | `https://tern.example.com` |

Install, and re-run after every launcher change (the VM does not update itself). When a release changes the launch
request (as the assist release did with `kind` and `launch_id`), run it right after CI deploys the pod: until then
the old launcher refuses the new requests with `bad request JSON: unknown field ...`.

```sh
make install-launcher   # CGO_ENABLED=0 go build -o ~/.local/bin/gtd-review ./cmd/gtd-review
```

Add one line to `~/.ssh/authorized_keys` on the VM, by hand, with the public key from
`~/.config/gtd-review/agents-key.pub` (never committed). `from=` lists the node SNAT addresses the pod's traffic
arrives from (your cluster nodes):

```
from="<node IP>,<node IP>,...",command="/home/<user>/.local/bin/gtd-review plan-launcher --root /home/<user>/projects --root /home/<user>/work",restrict ssh-ed25519 AAAA... gtd-review-plan-launch
```

`restrict` disables ptys, port forwarding and agent forwarding. The launcher accepts only `list-dirs`, `launch`,
`relay-poll`, `relay-answer`, `relay-close` and `file-put`; anything else exits 2 with `unknown command`. Prompt files, the omp
overlays, the relay files and the assist sessions' working dir live in `~/.local/state/gtd-review` (mode 0700/0600).

The prompt templates are ConfigMap `gtd-review-plan-prompt`, mounted without `subPath` at
`/etc/gtd-review/prompt/` (`plan-prompt.md`, `assist-prompt.md`); an edit reaches the next launch within about a
minute, with no restart.

## Assist sessions and the relay

Inbox `task` and `project` items whose proposal has an `assist` offer show `🤖 Assist`; a tap (or `/assist`) files the
item like the Plan button and launches an omp assist session (normal mode) in a Tern tab, in
`~/.local/state/gtd-review/assist-work`. The session reads `~/obsidian/vault`, searches the web, and submits a result
with `gtd-review relay result`; the bot posts it with `✅ Apply` / `🗑 Discard`. Apply writes the vault note (and links
it in the task description), appends profile facts to `10-Resources/Personal/Profile.md`, creates subtasks and adds a
comment, through the normal stale guard and dry-run. Discard writes nothing. One assist session per task runs at a time.

Review items about one task (overdue, zombie, stale Someday/Maybe and waiting-for) have a separate row: `🧭 Plan in omp`
and `🤖 Assist` while plan directories are available, and an `Open in Todoist` link to the task. Plan and Assist
launch on the task's title and leave the item open: tap Keep, Reschedule or another button to close it.

`✔ Complete` closes the item's task in Todoist. Inbox, overdue, zombie, stale Someday/Maybe and Someday activation items
have it. An Inbox item with `✅ Done it` and a waiting-for item with `✅ Resolved` do not: those buttons do the same. On a
recurring task Todoist moves the due date to the next occurrence.

Every assist and plan launch gets a relay: the session runs `gtd-review relay post|ask|result|done --launch <id>` on
the VM. While any relay is open, the bot polls the VM every 10 s over the same SSH forced command and posts the
messages in the launch's channel. A Discord reply to a `❓ … asks:` message goes back to the waiting `relay ask`. A
relay closes on `result` or `done`, or after 24 h with no message.

You can send files to a session: attach them to a reply to a `❓ … asks:` message (text optional), or give the `file`
option of `/assist` or `/plan`. Each file is at most 25 MB; a reply or command takes at most 10. The bot downloads the
attachment and sends it over the forced command `file-put`, which stores it in `/tmp/gtd-review-files-*/<name>`: one
fresh top-level directory per file (0700, file 0600). Nothing in gtd-review deletes these files: clean `/tmp` on the
agents VM daily, for example with a timer that removes top-level entries older than 24 h. A session that must keep a
file copies it elsewhere. The session sees the paths in the answer that `relay ask` prints, or in a `Files from Alex`
block of its prompt; a Retry of a launch whose files were removed fails with `file ... is gone`.
