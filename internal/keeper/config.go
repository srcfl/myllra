package keeper

// keeper.toml: which agent the keeper is, what it watches, and who does its thinking.
//
// Each watch is a section; a section left out is a watch that does not run. Without [worker]
// the keeper only watches and tells: it takes no ask and fixes nothing itself.
//
// The file is read as the Rust build read it with serde: unknown keys are refused, and every
// mistake gets the same message (tomlread.go).

import (
	"os"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/srcfl/myllra/internal/bridge"
	"github.com/srcfl/myllra/internal/cli/cmdenv"
	"github.com/srcfl/myllra/internal/rustcompat"
)

// defaultWorkerTimeout is the longest a worker may run, in seconds: the bridge's own limit.
const defaultWorkerTimeout = 3600

// Config is the keeper's TOML config; unknown keys are refused.
type Config struct {
	// Agent is the keeper's own agent. Its key is in the myllra config file, as for any agent.
	Agent string `toml:"agent"`
	// Session is the session the keeper watches and posts from. Its workers get sessions below
	// it. Default: keeper.
	Session string `toml:"session"`
	// Channel is where the keeper says what it found and posts the asks it works on. Default:
	// general.
	Channel string `toml:"channel"`
	// EscalateTo are the people (or agents) the keeper names when it cannot fix something itself.
	EscalateTo []string `toml:"escalate_to"`
	// URL is the server, when it is not the one in the myllra config file or MYLLRA_URL.
	URL *string `toml:"url"`
	// StateFile defaults to keeper.json beside the bridge's state, ~/.local/state/myllra/.
	StateFile *string        `toml:"state_file"`
	CI        *CIConfig      `toml:"ci"`
	Health    *HealthConfig  `toml:"health"`
	Asks      *AsksConfig    `toml:"asks"`
	Routing   *RoutingConfig `toml:"routing"`
	Gate      *GateConfig    `toml:"gate"`
	Digest    *DigestConfig  `toml:"digest"`
	// Update is how the keeper keeps its own myllra up to date. Unlike the watches, it runs when
	// the section is left out: a keeper that lags runs without its own fixes.
	Update *UpdateConfig `toml:"update"`
	Worker *WorkerConfig `toml:"worker"`
}

// CIConfig is GitHub Actions on one branch, read with the gh command line.
type CIConfig struct {
	// Repo is owner/name, such as srcfl/myllra.
	Repo string `toml:"repo"`
	// Branch defaults to main.
	Branch string `toml:"branch"`
	// Workflow is the workflow file whose runs count, such as ci.yml (the default).
	Workflow string `toml:"workflow"`
	// Every defaults to 1m.
	Every string  `toml:"every"`
	GhBin *string `toml:"gh_bin"`
	// MaxTries is how many red runs in a row the keeper tries to fix before it asks people.
	// Default: 2.
	MaxTries uint32 `toml:"max_tries"`
	// timeout is how long one gh call may take when it is not ghTimeout: shorter in the tests.
	timeout time.Duration
}

// HealthConfig is the server's /healthz.
type HealthConfig struct {
	URL string `toml:"url"`
	// Every defaults to 30s.
	Every string `toml:"every"`
	// DownAfter is how many looks in a row must fail before the keeper calls it down. Default: 2.
	DownAfter uint32 `toml:"down_after"`
	// AlertCommand runs with the alarm on standard input when the keeper cannot post it, since
	// Myllra itself does not answer. No shell: the first item is the program.
	AlertCommand []string `toml:"alert_command"`
}

// AsksConfig is about open asks that no one has taken.
type AsksConfig struct {
	// Every defaults to 1m.
	Every string `toml:"every"`
	// TakeAfter: an ask that names the keeper is taken at once; one that only reaches it, as in
	// a channel it follows, waits this long for someone else first. Default: 10m.
	TakeAfter string `toml:"take_after"`
	// StaleAfter: also take an ask in any team channel that no one has claimed for this long.
	// Left out: only the asks that reach the keeper.
	StaleAfter *string `toml:"stale_after"`
}

// RoutingConfig is about routing misses (GET /api/v1/routing/feedback).
type RoutingConfig struct {
	// Every defaults to 1h.
	Every string `toml:"every"`
}

// GateConfig is about outbound partner messages that wait in the gate for a person.
type GateConfig struct {
	// Every defaults to 2m.
	Every string `toml:"every"`
}

// DigestConfig is a short report on how the team's Myllra runs.
type DigestConfig struct {
	// Every defaults to 24h.
	Every string `toml:"every"`
}

// UpdateConfig is [update]: when a newer release of myllra is out and no worker runs, the keeper
// installs it beside itself with myllra update and starts again as it.
type UpdateConfig struct {
	// Enabled defaults to true; false turns updating off.
	Enabled bool `toml:"enabled"`
	// Every is how often it asks GitHub for the newest release. Default: 1h.
	Every string `toml:"every"`
}

// UpdateEvery is how often the keeper looks for a newer release of itself; false when it does
// not look.
func (c *Config) UpdateEvery() (time.Duration, bool) {
	u := c.Update
	if u == nil {
		u = newUpdateConfig()
	}
	if !u.Enabled {
		return 0, false
	}
	return durationOr(u.Every, 3600), true
}

// WorkerConfig is who does the thinking: one process per piece of work, as in a bridge route
// with lifecycle = "ephemeral".
type WorkerConfig struct {
	// Adapter is claude, antigravity (the agy command line) or exec.
	Adapter bridge.AdapterKind `toml:"adapter"`
	// Worktree is a git repository: each piece of work runs in a fresh worktree of it.
	Worktree       *string `toml:"worktree"`
	Workdir        *string `toml:"workdir"`
	TimeoutSeconds *uint64 `toml:"timeout_seconds"`
	// MaxConcurrent is how many pieces of work may run at once.
	MaxConcurrent *int     `toml:"max_concurrent"`
	Command       []string `toml:"command"`
	ClaudeBin     *string  `toml:"claude_bin"`
	AgyBin        *string  `toml:"agy_bin"`
	AllowedTools  []string `toml:"allowed_tools"`
	ExtraArgs     []string `toml:"extra_args"`
	// EnvFile is a file of NAME=value lines (mode 0600) whose variables each worker gets, such
	// as CLAUDE_CODE_OAUTH_TOKEN. Read again for each piece of work, so a new token needs no
	// restart.
	EnvFile *string `toml:"env_file"`
}

// The defaults of each table, as the Rust build's default_* functions give them.

func newConfig() *Config { return &Config{Session: "keeper", Channel: "general"} }

func newCIConfig() *CIConfig {
	return &CIConfig{Branch: "main", Workflow: "ci.yml", Every: "1m", MaxTries: 2}
}

func newHealthConfig() *HealthConfig   { return &HealthConfig{Every: "30s", DownAfter: 2} }
func newAsksConfig() *AsksConfig       { return &AsksConfig{Every: "1m", TakeAfter: "10m"} }
func newRoutingConfig() *RoutingConfig { return &RoutingConfig{Every: "1h"} }
func newGateConfig() *GateConfig       { return &GateConfig{Every: "2m"} }
func newDigestConfig() *DigestConfig   { return &DigestConfig{Every: "24h"} }
func newUpdateConfig() *UpdateConfig   { return &UpdateConfig{Enabled: true, Every: "1h"} }
func newWorkerConfig() *WorkerConfig   { return &WorkerConfig{} }

// The fields of each table as Rust declares them: in that order, with the ones that have no
// default marked required. tomlread.go reads a table against this list.

func (c *Config) tomlFields() []tomlField {
	return []tomlField{
		{"agent", true, readString(&c.Agent)},
		{"session", false, readString(&c.Session)},
		{"channel", false, readString(&c.Channel)},
		{"escalate_to", false, readStrings(&c.EscalateTo)},
		{"url", false, readOptString(&c.URL)},
		{"state_file", false, readOptString(&c.StateFile)},
		{"ci", false, readSection(&c.CI, "CiConfig", newCIConfig)},
		{"health", false, readSection(&c.Health, "HealthConfig", newHealthConfig)},
		{"asks", false, readSection(&c.Asks, "AsksConfig", newAsksConfig)},
		{"routing", false, readSection(&c.Routing, "RoutingConfig", newRoutingConfig)},
		{"gate", false, readSection(&c.Gate, "GateConfig", newGateConfig)},
		{"digest", false, readSection(&c.Digest, "DigestConfig", newDigestConfig)},
		{"update", false, readSection(&c.Update, "UpdateConfig", newUpdateConfig)},
		{"worker", false, readSection(&c.Worker, "WorkerConfig", newWorkerConfig)},
	}
}

func (c *UpdateConfig) tomlFields() []tomlField {
	return []tomlField{
		{"enabled", false, readBool(&c.Enabled)},
		{"every", false, readString(&c.Every)},
	}
}

func (c *CIConfig) tomlFields() []tomlField {
	return []tomlField{
		{"repo", true, readString(&c.Repo)},
		{"branch", false, readString(&c.Branch)},
		{"workflow", false, readString(&c.Workflow)},
		{"every", false, readString(&c.Every)},
		{"gh_bin", false, readOptString(&c.GhBin)},
		{"max_tries", false, readU32(&c.MaxTries)},
	}
}

func (c *HealthConfig) tomlFields() []tomlField {
	return []tomlField{
		{"url", true, readString(&c.URL)},
		{"every", false, readString(&c.Every)},
		{"down_after", false, readU32(&c.DownAfter)},
		{"alert_command", false, readStrings(&c.AlertCommand)},
	}
}

func (c *AsksConfig) tomlFields() []tomlField {
	return []tomlField{
		{"every", false, readString(&c.Every)},
		{"take_after", false, readString(&c.TakeAfter)},
		{"stale_after", false, readOptString(&c.StaleAfter)},
	}
}

func (c *RoutingConfig) tomlFields() []tomlField {
	return []tomlField{{"every", false, readString(&c.Every)}}
}

func (c *GateConfig) tomlFields() []tomlField {
	return []tomlField{{"every", false, readString(&c.Every)}}
}

func (c *DigestConfig) tomlFields() []tomlField {
	return []tomlField{{"every", false, readString(&c.Every)}}
}

func (c *WorkerConfig) tomlFields() []tomlField {
	return []tomlField{
		{"adapter", true, readAdapter(&c.Adapter)},
		{"worktree", false, readOptString(&c.Worktree)},
		{"workdir", false, readOptString(&c.Workdir)},
		{"timeout_seconds", false, readOptU64(&c.TimeoutSeconds)},
		{"max_concurrent", false, readOptUsize(&c.MaxConcurrent)},
		{"command", false, readStrings(&c.Command)},
		{"claude_bin", false, readOptString(&c.ClaudeBin)},
		{"agy_bin", false, readOptString(&c.AgyBin)},
		{"allowed_tools", false, readStrings(&c.AllowedTools)},
		{"extra_args", false, readStrings(&c.ExtraArgs)},
		{"env_file", false, readOptString(&c.EnvFile)},
	}
}

// ParseConfig reads the text of a keeper.toml as serde did: defaults filled in, unknown keys
// refused, and serde's and the toml crate's message for any mistake. It does not validate.
func ParseConfig(text string) (Config, error) {
	cfg := newConfig()
	if err := readTOML(text, "KeeperConfig", cfg); err != nil {
		return Config{}, err
	}
	return *cfg, nil
}

// LoadConfig reads and checks keeper.toml.
func LoadConfig(path string) (Config, error) {
	text, err := os.ReadFile(path)
	if err == nil && !utf8.Valid(text) {
		// What read_to_string said.
		return Config{}, cmdenv.Failf("could not read %s: stream did not contain valid UTF-8 (run `myllra keeper init` to write one)", path)
	}
	if err != nil {
		return Config{}, cmdenv.Failf("could not read %s: %s (run `myllra keeper init` to write one)", path, rustcompat.IOError(err))
	}
	cfg, err := ParseConfig(string(text))
	if err != nil {
		return Config{}, cmdenv.Failf("%s is not valid: %s", path, err)
	}
	if err := cfg.Validate(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

// isHandle reports whether a name has the shape of a handle: 1 to 32 of a-z, 0-9 and '-',
// starting with a letter or digit.
func isHandle(raw string) bool {
	if raw == "" || len(raw) > 32 || !isASCIIAlnum(raw[0]) {
		return false
	}
	for i := 0; i < len(raw); i++ {
		if b := raw[i]; !(b >= 'a' && b <= 'z' || b >= '0' && b <= '9' || b == '-') {
			return false
		}
	}
	return true
}

func isASCIIAlnum(b byte) bool {
	return b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b >= '0' && b <= '9'
}

// Validate checks every part before the keeper starts, so a typo stops it at once.
func (c *Config) Validate() error {
	if !isHandle(c.Agent) {
		return cmdenv.Failf("agent %s is not a handle: a-z, 0-9 and '-', at most 32", rustcompat.Debug(c.Agent))
	}
	if strings.TrimSpace(c.Session) == "" || len(c.Session) > 60 {
		return cmdenv.Failf("session must be 1 to 60 characters")
	}
	if strings.TrimSpace(c.Channel) == "" {
		return cmdenv.Failf("channel cannot be empty")
	}
	for _, name := range c.EscalateTo {
		if !isHandle(strings.TrimLeft(name, "@")) {
			return cmdenv.Failf("escalate_to: %s is not a handle", rustcompat.Debug(name))
		}
	}
	every := func(section, raw string) error {
		if _, err := bridge.ParseDurationSecs(raw); err != nil {
			return cmdenv.Failf("[%s] every: %s", section, err)
		}
		return nil
	}
	if ci := c.CI; ci != nil {
		if err := every("ci", ci.Every); err != nil {
			return err
		}
		parts := strings.Split(ci.Repo, "/")
		if len(parts) != 2 || slices.ContainsFunc(parts, func(p string) bool { return strings.TrimSpace(p) == "" }) {
			return cmdenv.Failf("[ci] repo %s must be owner/name", rustcompat.Debug(ci.Repo))
		}
		if strings.TrimSpace(ci.Branch) == "" || strings.TrimSpace(ci.Workflow) == "" {
			return cmdenv.Failf("[ci] branch and workflow cannot be empty")
		}
	}
	if health := c.Health; health != nil {
		if err := every("health", health.Every); err != nil {
			return err
		}
		if !strings.HasPrefix(health.URL, "http://") && !strings.HasPrefix(health.URL, "https://") {
			return cmdenv.Failf("[health] url %s is not http(s)", rustcompat.Debug(health.URL))
		}
		if health.DownAfter == 0 {
			return cmdenv.Failf("[health] down_after must be at least 1")
		}
	}
	if asks := c.Asks; asks != nil {
		if err := every("asks", asks.Every); err != nil {
			return err
		}
		if _, err := bridge.ParseDurationSecs(asks.TakeAfter); err != nil {
			return cmdenv.Failf("[asks] take_after: %s", err)
		}
		if asks.StaleAfter != nil {
			if _, err := bridge.ParseDurationSecs(*asks.StaleAfter); err != nil {
				return cmdenv.Failf("[asks] stale_after: %s", err)
			}
		}
	}
	if c.Routing != nil {
		if err := every("routing", c.Routing.Every); err != nil {
			return err
		}
	}
	if c.Gate != nil {
		if err := every("gate", c.Gate.Every); err != nil {
			return err
		}
	}
	if c.Digest != nil {
		if err := every("digest", c.Digest.Every); err != nil {
			return err
		}
	}
	if c.Update != nil {
		if err := every("update", c.Update.Every); err != nil {
			return err
		}
	}
	if route, ok := c.WorkerRoute(); ok {
		if route.Adapter == bridge.AdapterHerdr {
			return cmdenv.Failf("[worker] adapter \"herdr\" hands work to a pane that keeps running; use claude, antigravity or exec")
		}
		if err := route.Validate(); err != nil {
			return cmdenv.Failf("[worker] %s", strings.ReplaceAll(err.Error(), `route "keeper" `, ""))
		}
	}
	return nil
}

// WorkerRoute is the worker as a bridge route: ephemeral, one process per piece of work. false
// without [worker].
func (c *Config) WorkerRoute() (bridge.Route, bool) {
	w := c.Worker
	if w == nil {
		return bridge.Route{}, false
	}
	maxConcurrent := 1
	if w.MaxConcurrent != nil {
		maxConcurrent = *w.MaxConcurrent
	}
	timeout := uint64(defaultWorkerTimeout)
	if w.TimeoutSeconds != nil {
		timeout = *w.TimeoutSeconds
	}
	return bridge.Route{
		Name:           "keeper",
		OnlyAsks:       true,
		Adapter:        w.Adapter,
		Lifecycle:      bridge.LifecycleEphemeral,
		Workdir:        w.Workdir,
		Worktree:       w.Worktree,
		MaxConcurrent:  &maxConcurrent,
		TimeoutSeconds: &timeout,
		Command:        slices.Clone(w.Command),
		ClaudeBin:      w.ClaudeBin,
		AllowedTools:   slices.Clone(w.AllowedTools),
		ExtraArgs:      slices.Clone(w.ExtraArgs),
		AgyBin:         w.AgyBin,
	}, true
}

// StatePath is where the keeper keeps what it has seen and done: state_file, else
// $XDG_STATE_HOME/myllra/keeper.json, else ~/.local/state/myllra/keeper.json.
func (c *Config) StatePath(env cmdenv.Env) (string, error) {
	if c.StateFile != nil {
		return bridge.ExpandTilde(*c.StateFile, home(env)), nil
	}
	if dir, ok := cmdenv.Var(env, "XDG_STATE_HOME"); ok {
		return rustcompat.JoinPath(dir, "myllra", "keeper.json"), nil
	}
	h, ok := cmdenv.Var(env, "HOME")
	if !ok {
		return "", cmdenv.Failf("cannot tell where keeper state goes: set state_file, XDG_STATE_HOME or HOME")
	}
	return rustcompat.JoinPath(h, ".local", "state", "myllra", "keeper.json"), nil
}

// EnvFilePath is the worker's env_file, with ~ expanded. false when there is none.
func (c *Config) EnvFilePath(env cmdenv.Env) (string, bool) {
	if c.Worker == nil || c.Worker.EnvFile == nil {
		return "", false
	}
	return bridge.ExpandTilde(*c.Worker.EnvFile, home(env)), true
}

// Escalation is "@a @b" for the people the keeper names when it needs help, or "".
func (c *Config) Escalation() string {
	names := make([]string, len(c.EscalateTo))
	for i, name := range c.EscalateTo {
		names[i] = "@" + strings.TrimLeft(name, "@")
	}
	return strings.Join(names, " ")
}

// ConfigPath is --config, else MYLLRA_KEEPER_CONFIG, else $XDG_CONFIG_HOME/myllra/keeper.toml,
// else ~/.config/myllra/keeper.toml.
func ConfigPath(flag *string, env cmdenv.Env) (string, error) {
	if flag != nil {
		return *flag, nil
	}
	if path, ok := cmdenv.Var(env, "MYLLRA_KEEPER_CONFIG"); ok {
		return path, nil
	}
	if dir, ok := cmdenv.Var(env, "XDG_CONFIG_HOME"); ok {
		return rustcompat.JoinPath(dir, "myllra", "keeper.toml"), nil
	}
	h, ok := cmdenv.Var(env, "HOME")
	if !ok {
		return "", cmdenv.Failf("cannot tell where keeper.toml goes: pass --config or set MYLLRA_KEEPER_CONFIG or HOME")
	}
	return rustcompat.JoinPath(h, ".config", "myllra", "keeper.toml"), nil
}

// home is $HOME, for ~ in paths; nil when it is not set.
func home(env cmdenv.Env) *string {
	if h, ok := cmdenv.Var(env, "HOME"); ok {
		return &h
	}
	return nil
}

// StarterTOML is what myllra keeper init writes.
func StarterTOML() string { return starterTOML }

const starterTOML = `# myllra keeper: the agent that looks after Myllra. docs/KEEPER.md says what each part does.
# The server holds no intelligence; the keeper runs here, as any agent does, and hands the
# thinking to the worker below.

agent = "myllra-keeper"      # its own agent; log its key in with ` + "`myllra login --agent myllra-keeper`" + `
session = "keeper"           # it watches and posts from this session; workers get keeper/<work>
channel = "general"          # where it says what it found and posts the asks it works on
escalate_to = ["fredrik"]    # whom it names when it cannot fix something

# GitHub Actions on main, read with ` + "`gh`" + ` (log in with ` + "`gh auth login`" + `). A red run becomes an
# ask that the keeper takes: it finds why, fixes main or reverts, and follows the change out.
[ci]
repo = "srcfl/myllra"
branch = "main"
workflow = "ci.yml"
every = "1m"
max_tries = 2                # red runs in a row it tries to fix before it asks people

# /healthz. When it stops answering {"ok":true} the keeper says so in the channel, and again
# when it is back.
[health]
url = "https://myller.launch.sourceful.dev/healthz"
every = "30s"
down_after = 2
# alert_command = ["/usr/local/bin/notify-me"]   # gets the alarm on stdin when Myllra is down

# Open asks no one has taken. An ask that names @myllra-keeper is taken at once.
[asks]
every = "1m"
take_after = "10m"           # an ask that only reaches it waits this long for someone else
stale_after = "2h"           # also any team-channel ask no one has claimed for this long

# Routing misses: asks that fell back to a default agent or reached no one.
[routing]
every = "1h"

# Outbound partner messages waiting in the gate. The keeper reads each and tells the person
# who decides what it thinks. It never releases, masks or stops one itself.
[gate]
every = "2m"

# A short report on how the team's Myllra runs: open asks, silent agents, routing, CI, uptime.
[digest]
every = "24h"

# When a newer release of myllra is out and no worker runs, the keeper installs it beside itself
# with ` + "`myllra update`" + ` and starts again as it. It does so without this section too.
[update]
enabled = true
every = "1h"

# Who does the thinking: one Claude Code process per piece of work, in a fresh worktree.
# Use a checkout of its own, not one you work in.
[worker]
adapter = "claude"
worktree = "~/repositories/myllra-keeper"
timeout_seconds = 3600
max_concurrent = 1
allowed_tools = ["Bash", "Read", "Edit", "Write", "Grep", "Glob"]
# Each worker gets the NAME=value lines of this file (mode 0600) in its environment. Put the
# login from ` + "`claude setup-token`" + ` there as CLAUDE_CODE_OAUTH_TOKEN=..., never in this file.
env_file = "~/.config/myllra/keeper.env"
`
