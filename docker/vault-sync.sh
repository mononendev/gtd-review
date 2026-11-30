#!/bin/sh
# The vault-sync container: keep /data/vault in sync with the Obsidian Sync vault.
# Inputs: OBSIDIAN_AUTH_TOKEN (ob reads it from the environment; no token file is written),
# XDG_CONFIG_HOME, GTD_REVIEW_OBSIDIAN_VAULT_NAME.
set -eu
mkdir -p /data/vault
if ! ob sync-status --path /data/vault >/dev/null 2>&1; then
  ob sync-setup --vault "$GTD_REVIEW_OBSIDIAN_VAULT_NAME" --path /data/vault --device-name gtd-review --json
fi
exec ob sync --continuous --path /data/vault
