package config

import (
	"strings"
	"testing"
)

func env(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

func TestLoadMissingListsEveryName(t *testing.T) {
	_, err := load(env(map[string]string{EnvTodoistToken: "x"}), ServeRequired)
	if err == nil {
		t.Fatal("want error")
	}
	want := []string{EnvAnthropicAPIKey, EnvDB, EnvDiscordChannelID, EnvDiscordToken, EnvDiscordUserID}
	for _, n := range want {
		if !strings.Contains(err.Error(), n) {
			t.Errorf("error %q does not name %s", err, n)
		}
	}
	for _, n := range []string{EnvTodoistToken, EnvVaultPath} {
		if strings.Contains(err.Error(), n) {
			t.Errorf("error %q names %s, which is set or defaulted", err, n)
		}
	}
	if strings.Count(err.Error(), "\n") != 0 {
		t.Errorf("want a single-line error, got %q", err)
	}
}

func TestLoadPerCommandRequiredSets(t *testing.T) {
	if _, err := load(env(nil), MigrateRequired); err == nil || !strings.Contains(err.Error(), EnvDB) {
		t.Errorf("migrate without DB: %v", err)
	}
	if _, err := load(env(map[string]string{EnvDB: "postgres://x"}), MigrateRequired); err != nil {
		t.Errorf("migrate with DB: %v", err)
	}
	_, err := load(env(nil), ReviewRequired)
	if err == nil || !strings.Contains(err.Error(), EnvTodoistToken) || !strings.Contains(err.Error(), EnvAnthropicAPIKey) {
		t.Errorf("review without tokens: %v", err)
	}
	if err != nil && strings.Contains(err.Error(), EnvDB) {
		t.Errorf("review must not require the database: %v", err)
	}
	if _, err := load(env(map[string]string{EnvTodoistToken: "t", EnvAnthropicAPIKey: "a"}), ReviewRequired); err != nil {
		t.Errorf("review with tokens: %v", err)
	}
}

func TestLoadDefaults(t *testing.T) {
	c, err := load(env(nil), nil)
	if err != nil {
		t.Fatal(err)
	}
	for name, got := range map[string][2]string{
		EnvModel:             {c.Model, "claude-sonnet-5-5"},
		EnvVaultPath:         {c.VaultPath, "/vault"},
		EnvObsidianVaultName: {c.ObsidianVaultName, "Vault"},
		EnvSchedule:          {c.Schedule, "30 7 * * 1-5"},
		EnvNudgeSchedule:     {c.NudgeSchedule, "0 12 * * 1-5"},
		EnvTZ:                {c.TZ, "America/New_York"},
		EnvWriteMode:         {string(c.WriteMode), "dry-run"},
		EnvAgentsSSHAddr:     {c.AgentsSSHAddr, "agents.example.internal:22"},
		EnvAgentsSSHUser:     {c.AgentsSSHUser, "agent"},
		EnvAgentsSSHKeyPath:  {c.AgentsSSHKeyPath, "/etc/gtd-review/ssh/agents-ssh-key"},
		EnvAgentsKnownHosts:  {c.AgentsKnownHosts, "/etc/gtd-review/ssh/agents-known-hosts"},
		EnvPlanPromptPath:    {c.PlanPromptPath, "/etc/gtd-review/prompt/plan-prompt.md"},
		EnvTernWebURL:        {c.TernWebURL, "https://tern.example.com"},
	} {
		if got[0] != got[1] {
			t.Errorf("%s = %q, want %q", name, got[0], got[1])
		}
	}
}

func TestLoadOverrides(t *testing.T) {
	c, err := load(env(map[string]string{EnvModel: "claude-haiku-5-5", EnvTZ: "UTC", EnvWriteMode: "live", EnvVaultPath: "/x"}), nil)
	if err != nil {
		t.Fatal(err)
	}
	if c.Model != "claude-haiku-5-5" || c.TZ != "UTC" || c.WriteMode != WriteLive || c.VaultPath != "/x" {
		t.Errorf("overrides not applied: %+v", c)
	}
}

func TestLoadWriteMode(t *testing.T) {
	for _, mode := range []string{"dry-run", "live"} {
		if _, err := load(env(map[string]string{EnvWriteMode: mode}), nil); err != nil {
			t.Errorf("%s: %v", mode, err)
		}
	}
	for _, mode := range []string{"Live", "dryrun", "true"} {
		_, err := load(env(map[string]string{EnvWriteMode: mode}), nil)
		if err == nil || !strings.Contains(err.Error(), EnvWriteMode) {
			t.Errorf("%q accepted or unnamed: %v", mode, err)
		}
	}
}

func TestLoadBadTZ(t *testing.T) {
	if _, err := load(env(map[string]string{EnvTZ: "Mars/Olympus"}), nil); err == nil {
		t.Error("want error for unknown TZ")
	}
}
