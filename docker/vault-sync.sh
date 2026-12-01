#!/bin/sh
# The vault-sync container: keep /data/vault in sync with the Obsidian Sync vault.
# Inputs: OBSIDIAN_AUTH_TOKEN (ob reads it from the environment; no token file is written),
# XDG_CONFIG_HOME, GTD_REVIEW_OBSIDIAN_VAULT_NAME.
set -eu
mkdir -p /data/vault
# sync-status exits 0 when the vault is configured and 3 when it is not; any other code is a real failure.
rc=0
ob sync-status --path /data/vault >/dev/null 2>&1 || rc=$?
case $rc in
  0) ;;
  3) ob sync-setup --vault "$GTD_REVIEW_OBSIDIAN_VAULT_NAME" --path /data/vault --device-name gtd-review --json ;;
  *) echo "ob sync-status exited $rc" >&2; exit "$rc" ;;
esac
exec ob sync --continuous --path /data/vault
