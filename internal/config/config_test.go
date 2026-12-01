package config

import (
	"strings"
	"testing"
	"time"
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
		EnvWeeklySchedule:    {c.WeeklySchedule, "0 19 * * 0"},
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
	c, err := load(env(map[string]string{EnvModel: "claude-haiku-5-5", EnvTZ: "UTC", EnvWriteMode: "live", EnvVaultPath: "/x", EnvWeeklySchedule: "0 18 * * 6"}), nil)
	if err != nil {
		t.Fatal(err)
	}
	if c.Model != "claude-haiku-5-5" || c.TZ != "UTC" || c.WriteMode != WriteLive || c.VaultPath != "/x" || c.WeeklySchedule != "0 18 * * 6" {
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

func TestDiscordModeDecidesWhetherTheChannelIsRequired(t *testing.T) {
	base := map[string]string{EnvDB: "d", EnvTodoistToken: "t", EnvAnthropicAPIKey: "a", EnvDiscordToken: "x", EnvDiscordUserID: "u"}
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
	c, err := load(env(base), ServeRequired)
	if err == nil || !strings.Contains(err.Error(), EnvDiscordChannelID) {
		t.Fatalf("default mode without channel: %v", err)
	}
	if _, err = load(env(with(EnvDiscordMode, "thread")), ServeRequired); err == nil || !strings.Contains(err.Error(), EnvDiscordChannelID) {
		t.Fatalf("thread without channel: %v", err)
	}
	if c, err = load(env(with(EnvDiscordChannelID, "c1")), ServeRequired); err != nil || c.DiscordMode != DiscordThread {
		t.Fatalf("default with channel: %+v, %v", c, err)
	}
	// dm: only the user ID
	if c, err = load(env(with(EnvDiscordMode, "dm")), ServeRequired); err != nil || c.DiscordMode != DiscordDM {
		t.Fatalf("dm without channel: %+v, %v", c, err)
	}
	if _, err = load(env(with(EnvDiscordMode, "dm", EnvDiscordUserID, "")), ServeRequired); err == nil || !strings.Contains(err.Error(), EnvDiscordUserID) {
		t.Fatalf("dm without user: %v", err)
	}
	if _, err = load(env(with(EnvDiscordMode, "dm", EnvDiscordChannelID, "c1")), ServeRequired); err != nil {
		t.Fatalf("dm with a channel set: %v", err)
	}
	// anything else is an error that names the variable and the allowed values
	_, err = load(env(with(EnvDiscordMode, "guild", EnvDiscordChannelID, "c1")), ServeRequired)
	if err == nil || !strings.Contains(err.Error(), EnvDiscordMode) || !strings.Contains(err.Error(), `"dm"`) {
		t.Fatalf("bad mode: %v", err)
	}
	// commands without Discord do not need the channel
	if _, err = load(env(map[string]string{EnvTodoistToken: "t", EnvAnthropicAPIKey: "a"}), ReviewRequired); err != nil {
		t.Fatalf("review: %v", err)
	}
}

func TestProposerDefaults(t *testing.T) {
	c, err := load(env(nil), nil)
	if err != nil {
		t.Fatal(err)
	}
	if c.Proposer != ProposerClaude || c.LocalTimeout != 10*time.Minute || c.LocalThinking {
		t.Errorf("defaults = %q, %s, %v", c.Proposer, c.LocalTimeout, c.LocalThinking)
	}
}

func TestProposerDecidesRequiredVariables(t *testing.T) {
	base := map[string]string{EnvTodoistToken: "t"}
	_, err := load(env(base), ReviewRequired)
	if err == nil || !strings.Contains(err.Error(), EnvAnthropicAPIKey) {
		t.Errorf("claude default must require the Anthropic key: %v", err)
	}
	local := map[string]string{EnvTodoistToken: "t", EnvProposer: "local"}
	_, err = load(env(local), ReviewRequired)
	if err == nil || err.Error() != "missing required environment variables: "+EnvLocalBaseURL+", "+EnvLocalModel {
		t.Errorf("local without endpoint: %v", err)
	}
	local[EnvLocalBaseURL] = "http://llama:8080/v1/"
	local[EnvLocalModel] = "qwen"
	local[EnvLocalAPIKey] = "k"
	c, err := load(env(local), ReviewRequired)
	if err != nil {
		t.Fatalf("local must not need the Anthropic key: %v", err)
	}
	if c.LocalBaseURL != "http://llama:8080/v1" || c.LocalModel != "qwen" || c.LocalAPIKey != "k" {
		t.Errorf("local config = %+v", c)
	}
	// Commands that do not ask for the proposer do not require its variables.
	if _, err := load(env(map[string]string{EnvProposer: "local"}), MigrateRequired); err == nil || strings.Contains(err.Error(), EnvLocalModel) {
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
		if _, err := load(env(m), nil); err == nil || err.Error() != tc.want {
			t.Errorf("%s: got %v, want %q", name, err, tc.want)
		}
	}
	m := map[string]string{EnvLocalTimeout: "90s", EnvLocalThinking: "true"}
	c, err := load(env(m), nil)
	if err != nil || c.LocalTimeout != 90*time.Second || !c.LocalThinking {
		t.Errorf("valid timeout/thinking: %+v, %v", c, err)
	}
}

func TestProposerFallback(t *testing.T) {
	local := map[string]string{EnvProposer: "local", EnvLocalBaseURL: "http://h/v1", EnvLocalModel: "m", EnvTodoistToken: "t", EnvVaultPath: "/v"}
	c, err := load(env(local), ReviewRequired)
	if err != nil || c.ProposerFallback != FallbackNone {
		t.Fatalf("default fallback = %q, %v", c.ProposerFallback, err)
	}
	local[EnvProposerFallback] = "claude"
	_, err = load(env(local), ReviewRequired)
	if err == nil || err.Error() != "missing required environment variables: "+EnvAnthropicAPIKey {
		t.Errorf("local+claude without key: %v", err)
	}
	local[EnvAnthropicAPIKey] = "k"
	c, err = load(env(local), ReviewRequired)
	if err != nil || c.ProposerFallback != FallbackClaude {
		t.Errorf("local+claude with key: %q, %v", c.ProposerFallback, err)
	}
	_, err = load(env(map[string]string{EnvProposerFallback: "claude", EnvAnthropicAPIKey: "k"}), nil)
	if err == nil || err.Error() != "GTD_REVIEW_PROPOSER_FALLBACK=claude needs GTD_REVIEW_PROPOSER=local" {
		t.Errorf("claude+claude: %v", err)
	}
	_, err = load(env(map[string]string{EnvProposerFallback: "gpt"}), nil)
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
	if _, err := LoadWithOverrides(nil, EvalRequired...); err == nil || !strings.Contains(err.Error(), EnvAnthropicAPIKey) {
		t.Errorf("claude from env without key: %v", err)
	}
	c, err := LoadWithOverrides(map[string]string{EnvProposer: "local"}, EvalRequired...)
	if err != nil || c.Proposer != ProposerLocal {
		t.Errorf("override local: %+v %v", c.Proposer, err)
	}
	if _, err := LoadWithOverrides(map[string]string{EnvProposer: "x"}, EvalRequired...); err == nil {
		t.Error("bad override accepted")
	}
}
