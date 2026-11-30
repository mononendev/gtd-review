// Package config reads the process environment into one validated Config.
package config

import (
	"fmt"
	"os"
	"sort"
	"strings"
	"time"
	_ "time/tzdata" // so TZ resolves in the minimal production image
)

// Environment variable names.
const (
	EnvDB                = "GTD_REVIEW_DB"
	EnvTodoistToken      = "GTD_REVIEW_TODOIST_TOKEN"
	EnvAnthropicAPIKey   = "GTD_REVIEW_ANTHROPIC_API_KEY"
	EnvModel             = "GTD_REVIEW_MODEL"
	EnvDiscordToken      = "GTD_REVIEW_DISCORD_TOKEN"
	EnvDiscordUserID     = "GTD_REVIEW_DISCORD_USER_ID"
	EnvDiscordChannelID  = "GTD_REVIEW_DISCORD_CHANNEL_ID"
	EnvVaultPath         = "GTD_REVIEW_VAULT_PATH"
	EnvObsidianVaultName = "GTD_REVIEW_OBSIDIAN_VAULT_NAME"
	EnvSchedule          = "GTD_REVIEW_SCHEDULE"
	EnvNudgeSchedule     = "GTD_REVIEW_NUDGE_SCHEDULE"
	EnvTZ                = "TZ"
	EnvWriteMode         = "GTD_REVIEW_WRITE_MODE"
	EnvAgentsSSHAddr     = "GTD_REVIEW_AGENTS_SSH_ADDR"
	EnvAgentsSSHUser     = "GTD_REVIEW_AGENTS_SSH_USER"
	EnvAgentsSSHKeyPath  = "GTD_REVIEW_AGENTS_SSH_KEY_PATH"
	EnvAgentsKnownHosts  = "GTD_REVIEW_AGENTS_KNOWN_HOSTS_PATH"
	EnvPlanPromptPath    = "GTD_REVIEW_PLAN_PROMPT_PATH"
	EnvTernWebURL        = "GTD_REVIEW_TERN_WEB_URL"
)

// Per-command required variables. An empty value counts as missing.
var (
	// ServeRequired: every secret, both Discord IDs and the database.
	ServeRequired = []string{EnvDB, EnvTodoistToken, EnvAnthropicAPIKey, EnvDiscordToken, EnvDiscordUserID, EnvDiscordChannelID, EnvVaultPath}
	// ReviewRequired: what `review --dry-run --stdout` reads (no Discord, no database).
	ReviewRequired = []string{EnvTodoistToken, EnvAnthropicAPIKey, EnvVaultPath}
	// MigrateRequired: the database only.
	MigrateRequired = []string{EnvDB}
)

// WriteMode says whether apply steps change Todoist and the vault.
type WriteMode string

const (
	WriteDryRun WriteMode = "dry-run"
	WriteLive   WriteMode = "live"
)

// Config holds every setting. Secrets are plain strings: never log a Config.
type Config struct {
	DB                string
	TodoistToken      string
	AnthropicAPIKey   string
	Model             string
	DiscordToken      string
	DiscordUserID     string
	DiscordChannelID  string
	VaultPath         string
	ObsidianVaultName string
	Schedule          string
	NudgeSchedule     string
	TZ                string
	WriteMode         WriteMode
	AgentsSSHAddr     string
	AgentsSSHUser     string
	AgentsSSHKeyPath  string
	AgentsKnownHosts  string
	PlanPromptPath    string
	TernWebURL        string
}

// Location returns the time zone named by TZ.
func (c Config) Location() (*time.Location, error) { return time.LoadLocation(c.TZ) }

// Load reads the process environment, applies defaults, and fails with one error that names every missing
// variable in required, or the first invalid value.
func Load(required ...string) (Config, error) { return load(os.Getenv, required) }

func load(getenv func(string) string, required []string) (Config, error) {
	get := func(k, def string) string {
		if v := getenv(k); v != "" {
			return v
		}
		return def
	}
	c := Config{
		DB:                getenv(EnvDB),
		TodoistToken:      getenv(EnvTodoistToken),
		AnthropicAPIKey:   getenv(EnvAnthropicAPIKey),
		Model:             get(EnvModel, "claude-sonnet-5-5"),
		DiscordToken:      getenv(EnvDiscordToken),
		DiscordUserID:     getenv(EnvDiscordUserID),
		DiscordChannelID:  getenv(EnvDiscordChannelID),
		VaultPath:         get(EnvVaultPath, "/vault"),
		ObsidianVaultName: get(EnvObsidianVaultName, "Vault"),
		Schedule:          get(EnvSchedule, "30 7 * * 1-5"),
		NudgeSchedule:     get(EnvNudgeSchedule, "0 12 * * 1-5"),
		TZ:                get(EnvTZ, "America/New_York"),
		WriteMode:         WriteMode(get(EnvWriteMode, string(WriteDryRun))),
		AgentsSSHAddr:     get(EnvAgentsSSHAddr, "agents.example.internal:22"),
		AgentsSSHUser:     get(EnvAgentsSSHUser, "agent"),
		AgentsSSHKeyPath:  get(EnvAgentsSSHKeyPath, "/etc/gtd-review/ssh/agents-ssh-key"),
		AgentsKnownHosts:  get(EnvAgentsKnownHosts, "/etc/gtd-review/ssh/agents-known-hosts"),
		PlanPromptPath:    get(EnvPlanPromptPath, "/etc/gtd-review/prompt/plan-prompt.md"),
		TernWebURL:        get(EnvTernWebURL, "https://tern.example.com"),
	}

	values := map[string]string{
		EnvDB: c.DB, EnvTodoistToken: c.TodoistToken, EnvAnthropicAPIKey: c.AnthropicAPIKey,
		EnvDiscordToken: c.DiscordToken, EnvDiscordUserID: c.DiscordUserID, EnvDiscordChannelID: c.DiscordChannelID,
		EnvVaultPath: c.VaultPath, EnvModel: c.Model, EnvObsidianVaultName: c.ObsidianVaultName,
		EnvSchedule: c.Schedule, EnvNudgeSchedule: c.NudgeSchedule, EnvTZ: c.TZ, EnvWriteMode: string(c.WriteMode),
		EnvAgentsSSHAddr: c.AgentsSSHAddr, EnvAgentsSSHUser: c.AgentsSSHUser, EnvAgentsSSHKeyPath: c.AgentsSSHKeyPath,
		EnvAgentsKnownHosts: c.AgentsKnownHosts, EnvPlanPromptPath: c.PlanPromptPath, EnvTernWebURL: c.TernWebURL,
	}
	var missing []string
	for _, name := range required {
		if values[name] == "" {
			missing = append(missing, name)
		}
	}
	if len(missing) > 0 {
		sort.Strings(missing)
		return Config{}, fmt.Errorf("missing required environment variables: %s", strings.Join(missing, ", "))
	}

	switch c.WriteMode {
	case WriteDryRun, WriteLive:
	default:
		return Config{}, fmt.Errorf("%s must be %q or %q, got %q", EnvWriteMode, WriteDryRun, WriteLive, c.WriteMode)
	}
	if _, err := c.Location(); err != nil {
		return Config{}, fmt.Errorf("%s: %w", EnvTZ, err)
	}
	return c, nil
}
