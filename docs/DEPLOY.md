# Deploying gtd-review

## Shape

Namespace `production`, Helm release `gtd-review` from `.ci/chart` (library chart `mononen-library-chart` 1.3.0).
CI deploys every push to `master`.

One component, `gtd-review`: a Deployment with `replicas: 1` and `strategy: Recreate` (a Discord gateway session
must not run twice), no Service, no Ingress (the bot only makes outbound connections), and one PVC
`gtd-review-vault` (1 Gi, `ceph-rbd`). Two containers from the image `registry.example.com/projects/gtd-review`:

| Container | Command | Role |
|---|---|---|
| `gtd-review` | `gtd-review serve` | bot, scheduler; mounts the PVC subpath `vault` at `/vault` |
| `vault-sync` | `vault-sync` (`ob sync --continuous`) | keeps `/data/vault` on the PVC in sync with the Obsidian vault |

The component has `enabled: false` in `.ci/chart/values.yaml` until the Discord and Anthropic keys exist (plan step 9);
a deploy then renders nothing from it.

## Secrets

All live in the homelab repo (`the cluster config repo/app/`), not here.

- `gtd-review-db`, key `password`: password of Postgres role `gtd_review` (database `gtd_review` on `the production Postgres cluster`),
  written with `scripts/pg-rotate-password.sh`. The pod builds `GTD_REVIEW_DB` from it.
- `gtd-review-app`: keys `todoist-token`, `obsidian-auth-token`, `anthropic-api-key`, `discord-token`, and for plan
  sessions `agents-ssh-key`, `agents-known-hosts`.
- `gtd-review-registry-pull`: pull secret for `registry.example.com`.

CI needs no secrets of its own beyond what the `homelab` runners carry. The `test-go` job installs `postgresql-16`
from apt and runs the tests against that throwaway server.

## Write mode

`GTD_REVIEW_WRITE_MODE` is `dry-run` (the default: every apply logs what it would do, no Todoist or vault writes) or
`live`. Switch it by changing the value in `.ci/chart/values.yaml` and merging; CI deploys it. Go live only after Alex
has judged a dry-run review (plan step 10).

## Plan sessions: the launcher on the agents VM

Plan sessions need `gtd-review plan-launcher` on the agents VM (`agents`, `agents.example.internal`). The pod reaches it over SSH
with the key in Secret `gtd-review-app` (`agents-ssh-key`, with `agents-known-hosts` for the VM's host key).

Install, and re-run after every launcher change (the VM does not update itself):

```sh
make install-launcher   # CGO_ENABLED=0 go build -o ~/.local/bin/gtd-review ./cmd/gtd-review
```

Add one line to `~/.ssh/authorized_keys` on the VM, by hand, with the public key from
`~/.config/gtd-review/agents-key.pub` (never committed). `from=` lists the node SNAT addresses the pod's traffic
arrives from (`10.10.33.110`–`.115`, the cluster nodes):

```
from="10.10.33.110,10.10.33.111,10.10.33.112,10.10.33.113,10.10.33.114,10.10.33.115",command="/home/agent/.local/bin/gtd-review plan-launcher --root /home/agent/mononendev --root /home/agent/projects --root /home/agent/homelab",restrict ssh-ed25519 AAAA... gtd-review-plan-launch
```

`restrict` disables ptys, port forwarding and agent forwarding. The launcher accepts only `list-dirs` and `launch`;
anything else exits 2 with `unknown command`. Prompt files and the omp overlay live in
`~/.local/state/gtd-review` (mode 0700/0600).

The prompt template is ConfigMap `gtd-review-plan-prompt`, mounted without `subPath` at
`/etc/gtd-review/prompt/plan-prompt.md`; an edit reaches the next launch within about a minute, with no restart.
