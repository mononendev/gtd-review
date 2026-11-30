#!/bin/sh
# The vault-sync container: keep /data/vault in sync with the Obsidian Sync vault.
# Inputs: OBSIDIAN_AUTH_TOKEN, XDG_CONFIG_HOME, GTD_REVIEW_OBSIDIAN_VAULT_NAME.
set -eu
mkdir -p "$XDG_CONFIG_HOME/obsidian-headless" /data/vault
umask 077
printf %s "$OBSIDIAN_AUTH_TOKEN" > "$XDG_CONFIG_HOME/obsidian-headless/auth_token"
if ! ob sync-status --path /data/vault >/dev/null 2>&1; then
  ob sync-setup --vault "$GTD_REVIEW_OBSIDIAN_VAULT_NAME" --path /data/vault --device-name gtd-review --json
fi
exec ob sync --continuous --path /data/vault
