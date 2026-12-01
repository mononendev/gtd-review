// Package config reads the process environment into one validated Config.
package config

import (
	"fmt"
	"net/url"
	"os"
	"slices"
	"sort"
	"strconv"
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
	EnvDiscordMode       = "GTD_REVIEW_DISCORD_MODE"
	EnvVaultPath         = "GTD_REVIEW_VAULT_PATH"
	EnvObsidianVaultName = "GTD_REVIEW_OBSIDIAN_VAULT_NAME"
	EnvSchedule          = "GTD_REVIEW_SCHEDULE"
	EnvNudgeSchedule     = "GTD_REVIEW_NUDGE_SCHEDULE"
	EnvWeeklySchedule    = "GTD_REVIEW_WEEKLY_SCHEDULE"
	EnvTZ                = "TZ"
	EnvWriteMode         = "GTD_REVIEW_WRITE_MODE"
	EnvAgentsSSHAddr     = "GTD_REVIEW_AGENTS_SSH_ADDR"
	EnvAgentsSSHUser     = "GTD_REVIEW_AGENTS_SSH_USER"
	EnvAgentsSSHKeyPath  = "GTD_REVIEW_AGENTS_SSH_KEY_PATH"
	EnvAgentsKnownHosts  = "GTD_REVIEW_AGENTS_KNOWN_HOSTS_PATH"
	EnvPlanPromptPath    = "GTD_REVIEW_PLAN_PROMPT_PATH"
	EnvTernWebURL        = "GTD_REVIEW_TERN_WEB_URL"
	EnvProposer          = "GTD_REVIEW_PROPOSER"
	EnvLocalBaseURL      = "GTD_REVIEW_LOCAL_BASE_URL"
	EnvLocalModel        = "GTD_REVIEW_LOCAL_MODEL"
	EnvLocalAPIKey       = "GTD_REVIEW_LOCAL_API_KEY"
	EnvLocalTimeout      = "GTD_REVIEW_LOCAL_TIMEOUT"
	EnvLocalThinking     = "GTD_REVIEW_LOCAL_THINKING"
	EnvProposerFallback  = "GTD_REVIEW_PROPOSER_FALLBACK"
)

// Per-command required variables. An empty value counts as missing.
var (
	// ServeRequired: every secret, the Discord user ID and the database. The proposer decides its own variables: the
	// Anthropic key for claude, the base URL and model for local. In thread mode (the default) the channel ID
	// is required too: load adds it for any command that requires the Discord user ID.
	ServeRequired = []string{EnvDB, EnvTodoistToken, EnvProposer, EnvDiscordToken, EnvDiscordUserID, EnvVaultPath}
	// ReviewRequired: what `review --dry-run --stdout` reads (no Discord, no database). The proposer decides its own
	// variables, as in ServeRequired.
	ReviewRequired = []string{EnvTodoistToken, EnvProposer, EnvVaultPath}
	// EvalRequired: what `eval` reads (no Discord, no database). The proposer decides its own variables, as in
	// ServeRequired.
	EvalRequired = []string{EnvTodoistToken, EnvVaultPath, EnvProposer}
	// MigrateRequired: the database only.
	MigrateRequired = []string{EnvDB}
)

// WriteMode says whether apply steps change Todoist and the vault.
type WriteMode string

const (
	WriteDryRun WriteMode = "dry-run"
	WriteLive   WriteMode = "live"
)

// DiscordMode says where reviews run: one thread per review in a server channel, or the DM with the bot.
type DiscordMode string

const (
	DiscordThread DiscordMode = "thread"
	DiscordDM     DiscordMode = "dm"
)

// ProposerKind says which proposer answers: Claude through the Anthropic API, or a local OpenAI-compatible server.
type ProposerKind string

const (
	ProposerClaude ProposerKind = "claude"
	ProposerLocal  ProposerKind = "local"
)

// FallbackKind says what answers when the local proposer's endpoint is down.
type FallbackKind string

const (
	FallbackNone   FallbackKind = "none"
	FallbackClaude FallbackKind = "claude"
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
	DiscordMode       DiscordMode
	VaultPath         string
	ObsidianVaultName string
	Schedule          string
	NudgeSchedule     string
	WeeklySchedule    string
	TZ                string
	WriteMode         WriteMode
	AgentsSSHAddr     string
	AgentsSSHUser     string
	AgentsSSHKeyPath  string
	AgentsKnownHosts  string
	PlanPromptPath    string
	TernWebURL        string
	Proposer          ProposerKind
	LocalBaseURL      string // OpenAI-compatible root, ending in /v1, no trailing slash
	LocalModel        string
	LocalAPIKey       string
	LocalTimeout      time.Duration // per HTTP attempt
	LocalThinking     bool
	ProposerFallback  FallbackKind // asked when the local endpoint is unavailable; local proposer only
}

// Location returns the time zone named by TZ.
func (c Config) Location() (*time.Location, error) { return time.LoadLocation(c.TZ) }

// Load reads the process environment, applies defaults, and fails with one error that names every missing
// variable in required, or the first invalid value.
func Load(required ...string) (Config, error) { return load(os.Getenv, required) }

// LoadWithOverrides is Load where a key in overrides replaces the process environment value of that name.
func LoadWithOverrides(overrides map[string]string, required ...string) (Config, error) {
	return load(func(k string) string {
		if v, ok := overrides[k]; ok {
			return v
		}
		return os.Getenv(k)
	}, required)
}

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
		DiscordMode:       DiscordMode(get(EnvDiscordMode, string(DiscordThread))),
		VaultPath:         get(EnvVaultPath, "/vault"),
		ObsidianVaultName: get(EnvObsidianVaultName, "Vault"),
		Schedule:          get(EnvSchedule, "30 7 * * 1-5"),
		NudgeSchedule:     get(EnvNudgeSchedule, "0 12 * * 1-5"),
		WeeklySchedule:    get(EnvWeeklySchedule, "0 19 * * 0"),
		TZ:                get(EnvTZ, "America/New_York"),
		WriteMode:         WriteMode(get(EnvWriteMode, string(WriteDryRun))),
		AgentsSSHAddr:     get(EnvAgentsSSHAddr, "agents.example.internal:22"),
		AgentsSSHUser:     get(EnvAgentsSSHUser, "agent"),
		AgentsSSHKeyPath:  get(EnvAgentsSSHKeyPath, "/etc/gtd-review/ssh/agents-ssh-key"),
		AgentsKnownHosts:  get(EnvAgentsKnownHosts, "/etc/gtd-review/ssh/agents-known-hosts"),
		PlanPromptPath:    get(EnvPlanPromptPath, "/etc/gtd-review/prompt/plan-prompt.md"),
		TernWebURL:        get(EnvTernWebURL, "https://tern.example.com"),
		Proposer:          ProposerKind(get(EnvProposer, string(ProposerClaude))),
		LocalBaseURL:      strings.TrimRight(getenv(EnvLocalBaseURL), "/"),
		LocalModel:        getenv(EnvLocalModel),
		LocalAPIKey:       getenv(EnvLocalAPIKey),
		LocalTimeout:      10 * time.Minute,
		ProposerFallback:  FallbackKind(get(EnvProposerFallback, string(FallbackNone))),
	}

	values := map[string]string{
		EnvProposer: string(c.Proposer), EnvLocalBaseURL: c.LocalBaseURL, EnvLocalModel: c.LocalModel,
		EnvDB: c.DB, EnvTodoistToken: c.TodoistToken, EnvAnthropicAPIKey: c.AnthropicAPIKey,
		EnvDiscordMode: string(c.DiscordMode), EnvDiscordToken: c.DiscordToken, EnvDiscordUserID: c.DiscordUserID, EnvDiscordChannelID: c.DiscordChannelID,
		EnvVaultPath: c.VaultPath, EnvModel: c.Model, EnvObsidianVaultName: c.ObsidianVaultName,
		EnvSchedule: c.Schedule, EnvNudgeSchedule: c.NudgeSchedule, EnvWeeklySchedule: c.WeeklySchedule, EnvTZ: c.TZ, EnvWriteMode: string(c.WriteMode),
		EnvAgentsSSHAddr: c.AgentsSSHAddr, EnvAgentsSSHUser: c.AgentsSSHUser, EnvAgentsSSHKeyPath: c.AgentsSSHKeyPath,
		EnvAgentsKnownHosts: c.AgentsKnownHosts, EnvPlanPromptPath: c.PlanPromptPath, EnvTernWebURL: c.TernWebURL,
	}
	switch c.Proposer {
	case ProposerClaude, ProposerLocal:
	default:
		return Config{}, fmt.Errorf("%s must be %q or %q, got %q", EnvProposer, ProposerClaude, ProposerLocal, c.Proposer)
	}
	switch c.ProposerFallback {
	case FallbackNone:
	case FallbackClaude:
		if c.Proposer != ProposerLocal {
			return Config{}, fmt.Errorf("%s=%s needs %s=%s", EnvProposerFallback, FallbackClaude, EnvProposer, ProposerLocal)
		}
	default:
		return Config{}, fmt.Errorf("%s must be %q or %q, got %q", EnvProposerFallback, FallbackNone, FallbackClaude, c.ProposerFallback)
	}
	var missing []string
	names := required
	if slices.Contains(required, EnvProposer) {
		if c.Proposer == ProposerLocal {
			names = append(slices.Clone(required), EnvLocalBaseURL, EnvLocalModel)
			if c.ProposerFallback == FallbackClaude {
				names = append(names, EnvAnthropicAPIKey)
			}
		} else {
			names = append(slices.Clone(required), EnvAnthropicAPIKey)
		}
	}
	for _, name := range names {
		if values[name] == "" {
			missing = append(missing, name)
		}
	}
	if c.DiscordMode == DiscordThread && slices.Contains(required, EnvDiscordUserID) && c.DiscordChannelID == "" {
		missing = append(missing, EnvDiscordChannelID)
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
	switch c.DiscordMode {
	case DiscordThread, DiscordDM:
	default:
		return Config{}, fmt.Errorf("%s must be %q or %q, got %q", EnvDiscordMode, DiscordThread, DiscordDM, c.DiscordMode)
	}
	if v := getenv(EnvLocalTimeout); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil || d <= 0 {
			return Config{}, fmt.Errorf("%s must be a positive duration, got %q", EnvLocalTimeout, v)
		}
		c.LocalTimeout = d
	}
	if v := getenv(EnvLocalThinking); v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			return Config{}, fmt.Errorf("%s must be true or false, got %q", EnvLocalThinking, v)
		}
		c.LocalThinking = b
	}
	if c.LocalBaseURL != "" {
		u, err := url.Parse(c.LocalBaseURL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return Config{}, fmt.Errorf("%s must be an http(s) URL, got %q", EnvLocalBaseURL, getenv(EnvLocalBaseURL))
		}
	}
	if _, err := c.Location(); err != nil {
		return Config{}, fmt.Errorf("%s: %w", EnvTZ, err)
	}
	return c, nil
}
