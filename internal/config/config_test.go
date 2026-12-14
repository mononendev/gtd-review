package config

import (
	"slices"
	"strings"
	"testing"
	"time"
)

func env(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

func TestLoadMissingListsEveryName(t *testing.T) {
	_, err := load(env(map[string]string{EnvTodoistToken: "x"}), ServeNeeds)
	if err == nil {
		t.Fatal("want error")
	}
	want := []string{EnvAnthropicAPIKey, EnvDB, EnvDiscordChannelID, EnvDiscordToken, EnvDiscordUserID}
	for _, n := range want {
		if !strings.Contains(err.Error(), n) {
			t.Errorf("error %q does not name %s", err, n)
		}
	}
	if strings.Contains(err.Error(), EnvTodoistToken) {
		t.Errorf("error %q names %s, which is set", err, EnvTodoistToken)
	}
	if strings.Count(err.Error(), "\n") != 0 {
		t.Errorf("want a single-line error, got %q", err)
	}
}

func TestLoadPerCommandRequiredSets(t *testing.T) {
	if _, err := load(env(nil), MigrateNeeds); err == nil || !strings.Contains(err.Error(), EnvDB) {
		t.Errorf("migrate without DB: %v", err)
	}
	if _, err := load(env(map[string]string{EnvDB: "postgres://x"}), MigrateNeeds); err != nil {
		t.Errorf("migrate with DB: %v", err)
	}
	_, err := load(env(nil), ReviewNeeds)
	if err == nil || !strings.Contains(err.Error(), EnvTodoistToken) || !strings.Contains(err.Error(), EnvAnthropicAPIKey) {
		t.Errorf("review without tokens: %v", err)
	}
	if err != nil && strings.Contains(err.Error(), EnvDB) {
		t.Errorf("review must not require the database: %v", err)
	}
	if _, err := load(env(map[string]string{EnvTodoistToken: "t", EnvAnthropicAPIKey: "a"}), ReviewNeeds); err != nil {
		t.Errorf("review with tokens: %v", err)
	}
}

func TestLoadDefaults(t *testing.T) {
	c, err := load(env(nil), Needs{})
	if err != nil {
		t.Fatal(err)
	}
	for name, got := range map[string][2]string{
		EnvModel:             {c.Model, "claude-sonnet-5-5"},
		EnvVaultPath:         {c.VaultPath, "/vault"},
		EnvObsidianVaultName: {c.ObsidianVaultName, "Vault"},
		EnvSchedule:          {c.Schedule, "30 7 * * 1-5"},
		EnvNudgeSchedule:     {c.NudgeSchedule, "0 12 * * 1-5"},
		EnvWeeklySchedule:    {c.WeeklySchedule, "0 19 * * 0"},
		EnvTZ:                {c.TZ, "America/New_York"},
		EnvWriteMode:         {string(c.WriteMode), "dry-run"},
	} {
		if got[0] != got[1] {
			t.Errorf("%s = %q, want %q", name, got[0], got[1])
		}
	}
}

func TestLoadOverrides(t *testing.T) {
	c, err := load(env(map[string]string{EnvModel: "claude-haiku-5-5", EnvTZ: "UTC", EnvWriteMode: "live", EnvVaultPath: "/x", EnvWeeklySchedule: "0 18 * * 6"}), Needs{})
	if err != nil {
		t.Fatal(err)
	}
	if c.Model != "claude-haiku-5-5" || c.TZ != "UTC" || c.WriteMode != WriteLive || c.VaultPath != "/x" || c.WeeklySchedule != "0 18 * * 6" {
		t.Errorf("overrides not applied: %+v", c)
	}
}

func TestLoadWriteMode(t *testing.T) {
	for _, mode := range []string{"dry-run", "live"} {
		if _, err := load(env(map[string]string{EnvWriteMode: mode}), Needs{}); err != nil {
			t.Errorf("%s: %v", mode, err)
		}
	}
	for _, mode := range []string{"Live", "dryrun", "true"} {
		_, err := load(env(map[string]string{EnvWriteMode: mode}), Needs{})
		if err == nil || !strings.Contains(err.Error(), EnvWriteMode) {
			t.Errorf("%q accepted or unnamed: %v", mode, err)
		}
	}
}

func TestLoadBadTZ(t *testing.T) {
	if _, err := load(env(map[string]string{EnvTZ: "Mars/Olympus"}), Needs{}); err == nil {
		t.Error("want error for unknown TZ")
	}
}

func TestDiscordModeDecidesWhetherTheChannelIsRequired(t *testing.T) {
	base := map[string]string{EnvDB: "d", EnvTodoistToken: "t", EnvAnthropicAPIKey: "a", EnvDiscordToken: "x", EnvDiscordUserID: "u"}
	for _, n := range planSessionVars {
		base[n] = "v"
	}
	with := func(kv ...string) map[string]string {
		m := map[string]string{}
		for k, v := range base {
			m[k] = v
		}
		for i := 0; i < len(kv); i += 2 {
			m[kv[i]] = kv[i+1]
		}
		return m
	}
	// default is thread: the channel is required
	c, err := load(env(base), ServeNeeds)
	if err == nil || !strings.Contains(err.Error(), EnvDiscordChannelID) {
		t.Fatalf("default mode without channel: %v", err)
	}
	if _, err = load(env(with(EnvDiscordMode, "thread")), ServeNeeds); err == nil || !strings.Contains(err.Error(), EnvDiscordChannelID) {
		t.Fatalf("thread without channel: %v", err)
	}
	if c, err = load(env(with(EnvDiscordChannelID, "c1")), ServeNeeds); err != nil || c.DiscordMode != DiscordThread {
		t.Fatalf("default with channel: %+v, %v", c, err)
	}
	// dm: only the user ID
	if c, err = load(env(with(EnvDiscordMode, "dm")), ServeNeeds); err != nil || c.DiscordMode != DiscordDM {
		t.Fatalf("dm without channel: %+v, %v", c, err)
	}
	if _, err = load(env(with(EnvDiscordMode, "dm", EnvDiscordUserID, "")), ServeNeeds); err == nil || !strings.Contains(err.Error(), EnvDiscordUserID) {
		t.Fatalf("dm without user: %v", err)
	}
	if _, err = load(env(with(EnvDiscordMode, "dm", EnvDiscordChannelID, "c1")), ServeNeeds); err != nil {
		t.Fatalf("dm with a channel set: %v", err)
	}
	// anything else is an error that names the variable and the allowed values
	_, err = load(env(with(EnvDiscordMode, "guild", EnvDiscordChannelID, "c1")), ServeNeeds)
	if err == nil || !strings.Contains(err.Error(), EnvDiscordMode) || !strings.Contains(err.Error(), `"dm"`) {
		t.Fatalf("bad mode: %v", err)
	}
	// commands without Discord do not need the channel
	if _, err = load(env(map[string]string{EnvTodoistToken: "t", EnvAnthropicAPIKey: "a"}), ReviewNeeds); err != nil {
		t.Fatalf("review: %v", err)
	}
}

func TestProposerDefaults(t *testing.T) {
	c, err := load(env(nil), Needs{})
	if err != nil {
		t.Fatal(err)
	}
	if c.Proposer != ProposerClaude || c.LocalTimeout != 10*time.Minute || c.LocalThinking {
		t.Errorf("defaults = %q, %s, %v", c.Proposer, c.LocalTimeout, c.LocalThinking)
	}
}

func TestProposerDecidesRequiredVariables(t *testing.T) {
	base := map[string]string{EnvTodoistToken: "t"}
	_, err := load(env(base), ReviewNeeds)
	if err == nil || !strings.Contains(err.Error(), EnvAnthropicAPIKey) {
		t.Errorf("claude default must require the Anthropic key: %v", err)
	}
	local := map[string]string{EnvTodoistToken: "t", EnvProposer: "local"}
	_, err = load(env(local), ReviewNeeds)
	if err == nil || err.Error() != "missing required environment variables: "+EnvLocalBaseURL+", "+EnvLocalModel {
		t.Errorf("local without endpoint: %v", err)
	}
	local[EnvLocalBaseURL] = "http://llama:8080/v1/"
	local[EnvLocalModel] = "qwen"
	local[EnvLocalAPIKey] = "k"
	c, err := load(env(local), ReviewNeeds)
	if err != nil {
		t.Fatalf("local must not need the Anthropic key: %v", err)
	}
	if c.LocalBaseURL != "http://llama:8080/v1" || c.LocalModel != "qwen" || c.LocalAPIKey != "k" {
		t.Errorf("local config = %+v", c)
	}
	// Commands that do not ask for the proposer do not require its variables.
	if _, err := load(env(map[string]string{EnvProposer: "local"}), MigrateNeeds); err == nil || strings.Contains(err.Error(), EnvLocalModel) {
		t.Errorf("migrate: %v", err)
	}
}

func TestProposerInvalidValues(t *testing.T) {
	ok := map[string]string{EnvProposer: "local", EnvLocalBaseURL: "http://h/v1", EnvLocalModel: "m"}
	for name, tc := range map[string]struct {
		key, val, want string
	}{
		"proposer":    {EnvProposer, "gpt", `GTD_REVIEW_PROPOSER must be "claude" or "local", got "gpt"`},
		"timeout 0":   {EnvLocalTimeout, "0s", `GTD_REVIEW_LOCAL_TIMEOUT must be a positive duration, got "0s"`},
		"timeout x":   {EnvLocalTimeout, "x", `GTD_REVIEW_LOCAL_TIMEOUT must be a positive duration, got "x"`},
		"timeout neg": {EnvLocalTimeout, "-1m", `GTD_REVIEW_LOCAL_TIMEOUT must be a positive duration, got "-1m"`},
		"thinking":    {EnvLocalThinking, "maybe", `GTD_REVIEW_LOCAL_THINKING must be true or false, got "maybe"`},
		"url":         {EnvLocalBaseURL, "localhost:8080", `GTD_REVIEW_LOCAL_BASE_URL must be an http(s) URL, got "localhost:8080"`},
		"url scheme":  {EnvLocalBaseURL, "ftp://h/v1", `GTD_REVIEW_LOCAL_BASE_URL must be an http(s) URL, got "ftp://h/v1"`},
	} {
		m := map[string]string{}
		for k, v := range ok {
			m[k] = v
		}
		m[tc.key] = tc.val
		if _, err := load(env(m), Needs{}); err == nil || err.Error() != tc.want {
			t.Errorf("%s: got %v, want %q", name, err, tc.want)
		}
	}
	m := map[string]string{EnvLocalTimeout: "90s", EnvLocalThinking: "true"}
	c, err := load(env(m), Needs{})
	if err != nil || c.LocalTimeout != 90*time.Second || !c.LocalThinking {
		t.Errorf("valid timeout/thinking: %+v, %v", c, err)
	}
}

func TestProposerFallback(t *testing.T) {
	local := map[string]string{EnvProposer: "local", EnvLocalBaseURL: "http://h/v1", EnvLocalModel: "m", EnvTodoistToken: "t", EnvVaultPath: "/v"}
	c, err := load(env(local), ReviewNeeds)
	if err != nil || c.ProposerFallback != FallbackNone {
		t.Fatalf("default fallback = %q, %v", c.ProposerFallback, err)
	}
	local[EnvProposerFallback] = "claude"
	_, err = load(env(local), ReviewNeeds)
	if err == nil || err.Error() != "missing required environment variables: "+EnvAnthropicAPIKey {
		t.Errorf("local+claude without key: %v", err)
	}
	local[EnvAnthropicAPIKey] = "k"
	c, err = load(env(local), ReviewNeeds)
	if err != nil || c.ProposerFallback != FallbackClaude {
		t.Errorf("local+claude with key: %q, %v", c.ProposerFallback, err)
	}
	_, err = load(env(map[string]string{EnvProposerFallback: "claude", EnvAnthropicAPIKey: "k"}), Needs{})
	if err == nil || err.Error() != "GTD_REVIEW_PROPOSER_FALLBACK=claude needs GTD_REVIEW_PROPOSER=local or a local route in GTD_REVIEW_MODEL_ROUTES" {
		t.Errorf("claude+claude: %v", err)
	}
	_, err = load(env(map[string]string{EnvProposerFallback: "gpt"}), Needs{})
	if err == nil || err.Error() != `GTD_REVIEW_PROPOSER_FALLBACK must be "none" or "claude", got "gpt"` {
		t.Errorf("bad value: %v", err)
	}
}

func TestLoadWithOverrides(t *testing.T) {
	t.Setenv(EnvTodoistToken, "t")
	t.Setenv(EnvVaultPath, "/v")
	t.Setenv(EnvProposer, "claude")
	t.Setenv(EnvAnthropicAPIKey, "")
	t.Setenv(EnvProposerFallback, "")
	t.Setenv(EnvLocalBaseURL, "http://x/v1")
	t.Setenv(EnvLocalModel, "m")
	if _, err := LoadWithOverrides(nil, EvalNeeds); err == nil || !strings.Contains(err.Error(), EnvAnthropicAPIKey) {
		t.Errorf("claude from env without key: %v", err)
	}
	c, err := LoadWithOverrides(map[string]string{EnvProposer: "local"}, EvalNeeds)
	if err != nil || c.Proposer != ProposerLocal {
		t.Errorf("override local: %+v %v", c.Proposer, err)
	}
	if _, err := LoadWithOverrides(map[string]string{EnvProposer: "x"}, EvalNeeds); err == nil {
		t.Error("bad override accepted")
	}
}

var planSessionVars = []string{EnvAgentsSSHAddr, EnvAgentsSSHUser, EnvAgentsSSHKeyPath, EnvAgentsKnownHosts, EnvPlanPromptPath, EnvAssistPromptPath, EnvTernWebURL}

func TestNeedsVarsHaveNoDefault(t *testing.T) {
	for name, n := range map[string]Needs{"serve": ServeNeeds, "review": ReviewNeeds, "eval": EvalNeeds, "migrate": MigrateNeeds} {
		_, err := load(env(nil), Needs{Vars: n.Vars})
		if err == nil {
			t.Fatalf("%s: want error", name)
		}
		for _, v := range n.Vars {
			if !strings.Contains(err.Error(), v) {
				t.Errorf("%s: unset %s is not reported: %v", name, v, err)
			}
		}
	}
}

func TestServeNeedsPlanSessionVars(t *testing.T) {
	_, err := load(env(nil), ServeNeeds)
	if err == nil {
		t.Fatal("want error")
	}
	for _, v := range planSessionVars {
		if !strings.Contains(err.Error(), v) {
			t.Errorf("error %q does not name %s", err, v)
		}
	}
	if _, err := load(env(nil), ReviewNeeds); err != nil && strings.Contains(err.Error(), EnvAgentsSSHAddr) {
		t.Errorf("review must not need plan sessions: %v", err)
	}
}

func TestLocalBaseURLErrorHidesCredentials(t *testing.T) {
	_, err := load(env(map[string]string{EnvLocalBaseURL: "ftp://u:secret@h/v1"}), Needs{})
	if err == nil || !strings.Contains(err.Error(), EnvLocalBaseURL) || strings.Contains(err.Error(), "secret") {
		t.Fatalf("got %v", err)
	}
}

func TestProjectListsParse(t *testing.T) {
	c, err := load(env(map[string]string{
		EnvCoverageExcludedProjects: " a , ,b ",
		EnvSweepExcludedPrefixes:    "Focus - ,, X",
		EnvSubtaskProjects:          "Clients",
		EnvOverviewProjects:         "Clients,Side Project,",
		EnvOverviewDir:              "10-Resources/Work/",
	}), Needs{})
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"a", "b"}; !slices.Equal(c.CoverageExcludedProjects, want) {
		t.Errorf("coverage = %q, want %q", c.CoverageExcludedProjects, want)
	}
	if want := []string{"Focus - ", " X"}; !slices.Equal(c.SweepExcludedPrefixes, want) {
		t.Errorf("prefixes = %q, want %q", c.SweepExcludedPrefixes, want)
	}
	if want := []string{"Clients"}; !slices.Equal(c.SubtaskProjects, want) {
		t.Errorf("subtask = %q", c.SubtaskProjects)
	}
	if want := []string{"Clients", "Side Project"}; !slices.Equal(c.OverviewProjects, want) {
		t.Errorf("overview = %q", c.OverviewProjects)
	}
	if c.OverviewDir != "10-Resources/Work" {
		t.Errorf("dir = %q", c.OverviewDir)
	}
	d, err := load(env(nil), Needs{})
	if err != nil || len(d.CoverageExcludedProjects)+len(d.SweepExcludedPrefixes)+len(d.SubtaskProjects)+len(d.OverviewProjects) != 0 || d.OverviewDir != "" {
		t.Errorf("defaults not empty: %+v, %v", d, err)
	}
}

func TestModelRoutes(t *testing.T) {
	base := map[string]string{EnvAnthropicAPIKey: "a", EnvLocalBaseURL: "http://h/v1", EnvLocalModel: "m", EnvTodoistToken: "t"}
	with := func(routes string, kv ...string) map[string]string {
		m := map[string]string{EnvModelRoutes: routes}
		for k, v := range base {
			m[k] = v
		}
		for i := 0; i < len(kv); i += 2 {
			m[kv[i]] = kv[i+1]
		}
		return m
	}
	known := strings.Join(ModelRouteKinds, ", ")
	for routes, want := range map[string]string{
		"overdue":                      `GTD_REVIEW_MODEL_ROUTES entry "overdue" is not kind=provider[:model]`,
		"=local":                       `GTD_REVIEW_MODEL_ROUTES entry "=local" is not kind=provider[:model]`,
		"overdue=":                     `GTD_REVIEW_MODEL_ROUTES entry "overdue=" is not kind=provider[:model]`,
		"overdue=:m":                   `GTD_REVIEW_MODEL_ROUTES entry "overdue=:m" is not kind=provider[:model]`,
		"nope=local":                   `GTD_REVIEW_MODEL_ROUTES: unknown kind "nope" (known: ` + known + `)`,
		"overdue=local,overdue=claude": `GTD_REVIEW_MODEL_ROUTES: kind "overdue" appears twice`,
		"overdue=lokal":                `GTD_REVIEW_MODEL_ROUTES: provider of "overdue" must be "claude" or "local", got "lokal"`,
		"overdue=local:":               `GTD_REVIEW_MODEL_ROUTES: model of "overdue" is empty`,
	} {
		if _, err := load(env(with(routes)), ReviewNeeds); err == nil || err.Error() != want {
			t.Errorf("%q: got %v, want %q", routes, err, want)
		}
	}
	c, err := load(env(with(" overdue = local:qwen3:30b , zombie=claude ")), ReviewNeeds)
	if err != nil || c.ModelRoutes["overdue"] != (ModelRoute{ProposerLocal, "qwen3:30b"}) || c.ModelRoutes["zombie"] != (ModelRoute{Provider: ProposerClaude}) {
		t.Errorf("routes = %+v, %v", c.ModelRoutes, err)
	}
	if c, err = load(env(with("  ")), ReviewNeeds); err != nil || c.ModelRoutes != nil {
		t.Errorf("empty routes = %+v, %v", c.ModelRoutes, err)
	}
}

func TestModelRoutesNeeds(t *testing.T) {
	// A local route under a claude default needs the base URL, and the model unless the route names one.
	m := map[string]string{EnvAnthropicAPIKey: "a", EnvTodoistToken: "t", EnvModelRoutes: "overdue=local"}
	_, err := load(env(m), ReviewNeeds)
	if err == nil || err.Error() != "missing required environment variables: "+EnvLocalBaseURL+", "+EnvLocalModel {
		t.Errorf("got %v", err)
	}
	m[EnvModelRoutes] = "overdue=local:q"
	_, err = load(env(m), ReviewNeeds)
	if err == nil || err.Error() != "missing required environment variables: "+EnvLocalBaseURL {
		t.Errorf("got %v", err)
	}
	m[EnvLocalBaseURL] = "http://h/v1"
	if _, err = load(env(m), ReviewNeeds); err != nil {
		t.Error(err)
	}
	// A local default with only claude routes needs the key.
	m = map[string]string{EnvProposer: "local", EnvLocalBaseURL: "http://h/v1", EnvLocalModel: "m", EnvTodoistToken: "t", EnvModelRoutes: "overdue=claude"}
	if _, err = load(env(m), ReviewNeeds); err == nil || !strings.Contains(err.Error(), EnvAnthropicAPIKey) {
		t.Errorf("got %v", err)
	}
	// Fallback claude: valid with only a local route, invalid with none.
	m = map[string]string{EnvAnthropicAPIKey: "a", EnvTodoistToken: "t", EnvLocalBaseURL: "http://h/v1", EnvLocalModel: "m", EnvProposerFallback: "claude"}
	want := "GTD_REVIEW_PROPOSER_FALLBACK=claude needs GTD_REVIEW_PROPOSER=local or a local route in GTD_REVIEW_MODEL_ROUTES"
	if _, err = load(env(m), ReviewNeeds); err == nil || err.Error() != want {
		t.Errorf("got %v", err)
	}
	m[EnvModelRoutes] = "overdue=local"
	if _, err = load(env(m), ReviewNeeds); err != nil {
		t.Errorf("fallback with local route: %v", err)
	}
}
