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
	EnvAssistPromptPath  = "GTD_REVIEW_ASSIST_PROMPT_PATH"
	EnvTernWebURL        = "GTD_REVIEW_TERN_WEB_URL"
	EnvProposer          = "GTD_REVIEW_PROPOSER"
	EnvLocalBaseURL      = "GTD_REVIEW_LOCAL_BASE_URL"
	EnvLocalModel        = "GTD_REVIEW_LOCAL_MODEL"
	EnvLocalAPIKey       = "GTD_REVIEW_LOCAL_API_KEY"
	EnvLocalTimeout      = "GTD_REVIEW_LOCAL_TIMEOUT"
	EnvLocalThinking     = "GTD_REVIEW_LOCAL_THINKING"
	EnvProposerFallback  = "GTD_REVIEW_PROPOSER_FALLBACK"
	EnvModelRoutes       = "GTD_REVIEW_MODEL_ROUTES"

	EnvCoverageExcludedProjects = "GTD_REVIEW_COVERAGE_EXCLUDED_PROJECTS"
	EnvSweepExcludedPrefixes    = "GTD_REVIEW_SWEEP_EXCLUDED_PREFIXES"
	EnvSubtaskProjects          = "GTD_REVIEW_SUBTASK_PROJECTS"
	EnvOverviewProjects         = "GTD_REVIEW_OVERVIEW_PROJECTS"
	EnvOverviewDir              = "GTD_REVIEW_OVERVIEW_DIR"
)

// Needs says what a command requires. An empty value counts as missing.
type Needs struct {
	// Vars are required outright.
	Vars []string
	// Proposer requires what the chosen proposer needs: the Anthropic key for claude; the base URL and model for
	// local, plus the Anthropic key when the fallback is claude.
	Proposer bool
	// Discord requires the Discord user ID and, in thread mode (the default), the channel ID.
	Discord bool
	// PlanSessions requires the agents SSH address, user, key and known_hosts paths, the plan and assist prompt paths and the
	// Tern web URL. They have no defaults: the chart sets them.
	PlanSessions bool
}

// Per-command needs.
var (
	// ServeNeeds: every secret, the Discord user ID, the database, the proposer's variables and plan sessions.
	ServeNeeds = Needs{Vars: []string{EnvDB, EnvTodoistToken, EnvDiscordToken}, Proposer: true, Discord: true, PlanSessions: true}
	// ReviewNeeds: what `review --dry-run --stdout` reads (no Discord, no database).
	ReviewNeeds = Needs{Vars: []string{EnvTodoistToken}, Proposer: true}
	// EvalNeeds: what `eval` reads (no Discord, no database).
	EvalNeeds = ReviewNeeds
	// MigrateNeeds: the database only.
	MigrateNeeds = Needs{Vars: []string{EnvDB}}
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

// ModelRoute is the proposer for one review kind. An empty Model is the provider's default model:
// GTD_REVIEW_MODEL for claude, GTD_REVIEW_LOCAL_MODEL for local.
type ModelRoute struct {
	Provider ProposerKind
	Model    string
}

// ModelRouteKinds are the review kinds GTD_REVIEW_MODEL_ROUTES may name: the store proposal kinds.
var ModelRouteKinds = []string{"inbox", "overdue", "next_coverage", "next_multiple", "zombie", "someday_list", "someday_activate", "someday_stale", "waiting_for", "notes_candidate", "brain_dump", "link_edit", "dead_link", "orphan_note", "capture", "assist_result"}

// parseModelRoutes parses kind=provider[:model] entries separated by commas.
func parseModelRoutes(raw string) (map[string]ModelRoute, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	routes := map[string]ModelRoute{}
	for _, entry := range strings.Split(raw, ",") {
		entry = strings.TrimSpace(entry)
		kind, route, ok := strings.Cut(entry, "=")
		kind, route = strings.TrimSpace(kind), strings.TrimSpace(route)
		provider, model, hasModel := strings.Cut(route, ":")
		provider, model = strings.TrimSpace(provider), strings.TrimSpace(model)
		if !ok || kind == "" || provider == "" {
			return nil, fmt.Errorf("%s entry %q is not kind=provider[:model]", EnvModelRoutes, entry)
		}
		if !slices.Contains(ModelRouteKinds, kind) {
			return nil, fmt.Errorf("%s: unknown kind %q (known: %s)", EnvModelRoutes, kind, strings.Join(ModelRouteKinds, ", "))
		}
		if _, dup := routes[kind]; dup {
			return nil, fmt.Errorf("%s: kind %q appears twice", EnvModelRoutes, kind)
		}
		switch ProposerKind(provider) {
		case ProposerClaude, ProposerLocal:
		default:
			return nil, fmt.Errorf("%s: provider of %q must be %q or %q, got %q", EnvModelRoutes, kind, ProposerClaude, ProposerLocal, provider)
		}
		if hasModel && model == "" {
			return nil, fmt.Errorf("%s: model of %q is empty", EnvModelRoutes, kind)
		}
		routes[kind] = ModelRoute{Provider: ProposerKind(provider), Model: model}
	}
	return routes, nil
}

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
	AssistPromptPath  string
	TernWebURL        string
	Proposer          ProposerKind
	LocalBaseURL      string // OpenAI-compatible root, ending in /v1, no trailing slash
	LocalModel        string
	LocalAPIKey       string
	LocalTimeout      time.Duration // per HTTP attempt
	LocalThinking     bool
	ModelRoutes       map[string]ModelRoute // per review kind; a kind without a route uses Proposer
	ProposerFallback  FallbackKind          // asked when the local endpoint is unavailable; local proposer only

	// Project rules (comma-separated in the environment; names and prefixes are matched as the bot documents).
	CoverageExcludedProjects []string // projects the coverage check never flags
	SweepExcludedPrefixes    []string // projects whose names start with one of these are left out of the weekly sweep; not trimmed
	SubtaskProjects          []string // projects whose subtasks never hold the project's next
	OverviewProjects         []string // projects with an overview note
	OverviewDir              string   // vault directory of the overview notes, without a trailing slash
}

// Location returns the time zone named by TZ.
func (c Config) Location() (*time.Location, error) { return time.LoadLocation(c.TZ) }

// Load reads the process environment, applies defaults, and fails with one error that names every missing
// variable in n, or the first invalid value.
func Load(n Needs) (Config, error) { return load(os.Getenv, n) }

// LoadWithOverrides is Load where a key in overrides replaces the process environment value of that name.
func LoadWithOverrides(overrides map[string]string, n Needs) (Config, error) {
	return load(func(k string) string {
		if v, ok := overrides[k]; ok {
			return v
		}
		return os.Getenv(k)
	}, n)
}

func load(getenv func(string) string, n Needs) (Config, error) {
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
		AgentsSSHAddr:     getenv(EnvAgentsSSHAddr),
		AgentsSSHUser:     getenv(EnvAgentsSSHUser),
		AgentsSSHKeyPath:  getenv(EnvAgentsSSHKeyPath),
		AgentsKnownHosts:  getenv(EnvAgentsKnownHosts),
		PlanPromptPath:    getenv(EnvPlanPromptPath),
		AssistPromptPath:  getenv(EnvAssistPromptPath),
		TernWebURL:        getenv(EnvTernWebURL),
		Proposer:          ProposerKind(get(EnvProposer, string(ProposerClaude))),
		LocalBaseURL:      strings.TrimRight(getenv(EnvLocalBaseURL), "/"),
		LocalModel:        getenv(EnvLocalModel),
		LocalAPIKey:       getenv(EnvLocalAPIKey),
		LocalTimeout:      10 * time.Minute,
		ProposerFallback:  FallbackKind(get(EnvProposerFallback, string(FallbackNone))),

		CoverageExcludedProjects: splitList(getenv(EnvCoverageExcludedProjects)),
		SweepExcludedPrefixes:    splitPrefixes(getenv(EnvSweepExcludedPrefixes)),
		SubtaskProjects:          splitList(getenv(EnvSubtaskProjects)),
		OverviewProjects:         splitList(getenv(EnvOverviewProjects)),
		OverviewDir:              strings.TrimRight(getenv(EnvOverviewDir), "/"),
	}

	values := map[string]string{
		EnvProposer: string(c.Proposer), EnvLocalBaseURL: c.LocalBaseURL, EnvLocalModel: c.LocalModel,
		EnvDB: c.DB, EnvTodoistToken: c.TodoistToken, EnvAnthropicAPIKey: c.AnthropicAPIKey,
		EnvDiscordMode: string(c.DiscordMode), EnvDiscordToken: c.DiscordToken, EnvDiscordUserID: c.DiscordUserID, EnvDiscordChannelID: c.DiscordChannelID,
		EnvVaultPath: c.VaultPath, EnvModel: c.Model, EnvObsidianVaultName: c.ObsidianVaultName,
		EnvSchedule: c.Schedule, EnvNudgeSchedule: c.NudgeSchedule, EnvWeeklySchedule: c.WeeklySchedule, EnvTZ: c.TZ, EnvWriteMode: string(c.WriteMode),
		EnvAgentsSSHAddr: c.AgentsSSHAddr, EnvAgentsSSHUser: c.AgentsSSHUser, EnvAgentsSSHKeyPath: c.AgentsSSHKeyPath,
		EnvAgentsKnownHosts: c.AgentsKnownHosts, EnvPlanPromptPath: c.PlanPromptPath, EnvAssistPromptPath: c.AssistPromptPath, EnvTernWebURL: c.TernWebURL,
	}
	switch c.Proposer {
	case ProposerClaude, ProposerLocal:
	default:
		return Config{}, fmt.Errorf("%s must be %q or %q, got %q", EnvProposer, ProposerClaude, ProposerLocal, c.Proposer)
	}
	routes, err := parseModelRoutes(getenv(EnvModelRoutes))
	if err != nil {
		return Config{}, err
	}
	c.ModelRoutes = routes
	claudeUsed, localUsed, localDefaultModel := c.Proposer == ProposerClaude, c.Proposer == ProposerLocal, c.Proposer == ProposerLocal
	for _, r := range routes {
		switch r.Provider {
		case ProposerClaude:
			claudeUsed = true
		case ProposerLocal:
			localUsed = true
			if r.Model == "" {
				localDefaultModel = true
			}
		}
	}
	switch c.ProposerFallback {
	case FallbackNone:
	case FallbackClaude:
		if !localUsed {
			return Config{}, fmt.Errorf("%s=%s needs %s=%s or a local route in %s", EnvProposerFallback, FallbackClaude, EnvProposer, ProposerLocal, EnvModelRoutes)
		}
	default:
		return Config{}, fmt.Errorf("%s must be %q or %q, got %q", EnvProposerFallback, FallbackNone, FallbackClaude, c.ProposerFallback)
	}
	names := slices.Clone(n.Vars)
	if n.Proposer {
		if claudeUsed || c.ProposerFallback == FallbackClaude {
			names = append(names, EnvAnthropicAPIKey)
		}
		if localUsed {
			names = append(names, EnvLocalBaseURL)
		}
		if localDefaultModel {
			names = append(names, EnvLocalModel)
		}
	}
	if n.Discord {
		names = append(names, EnvDiscordUserID)
		if c.DiscordMode == DiscordThread {
			names = append(names, EnvDiscordChannelID)
		}
	}
	if n.PlanSessions {
		names = append(names, EnvAgentsSSHAddr, EnvAgentsSSHUser, EnvAgentsSSHKeyPath, EnvAgentsKnownHosts, EnvPlanPromptPath, EnvAssistPromptPath, EnvTernWebURL)
	}
	var missing []string
	for _, name := range names {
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
			return Config{}, fmt.Errorf("%s must be an http(s) URL, got %q", EnvLocalBaseURL, echoURL(getenv(EnvLocalBaseURL)))
		}
	}
	if _, err := c.Location(); err != nil {
		return Config{}, fmt.Errorf("%s: %w", EnvTZ, err)
	}
	return c, nil
}

// splitList splits a comma-separated list, trimming each element and dropping empty ones.
func splitList(raw string) []string {
	var out []string
	for _, p := range strings.Split(raw, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// splitPrefixes is splitList without trimming: a prefix may end in a space ("Focus - "). Blank elements are dropped.
func splitPrefixes(raw string) []string {
	var out []string
	for _, p := range strings.Split(raw, ",") {
		if strings.TrimSpace(p) != "" {
			out = append(out, p)
		}
	}
	return out
}

// echoURL returns raw for an error message, or a placeholder when it may carry credentials.
func echoURL(raw string) string {
	if strings.Contains(raw, "@") {
		return "<redacted: contains credentials>"
	}
	return raw
}
