package bridge

import (
	_ "embed"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/srcfl/myllra/internal/cli/cmdenv"
	"github.com/srcfl/myllra/internal/client"
	"github.com/srcfl/myllra/internal/rustcompat"
	"github.com/srcfl/myllra/internal/tomlx"
)

// The bridge's config (~/.config/myllra/bridge.toml): where it is, how it is read and checked,
// and the starter that myllra bridge init writes.

const (
	defaultIdleTTLSecs         uint64 = 30 * 60
	defaultMaxConcurrent              = 1
	maxConcurrentLimit                = 32
	defaultMaxDispatchesPerMin uint32 = 20
	maxDispatchesPerMinLimit   uint32 = 600
	defaultTimeoutSecs         uint64 = 300
	minTimeoutSecs             uint64 = 5
	maxTimeoutSecs             uint64 = 3600
)

// Config is the bridge's TOML config. Keys it does not know are ignored.
type Config struct {
	// URL overrides the server (otherwise the myllra config file or MYLLRA_URL).
	URL *string `toml:"url,omitempty"`
	// StateFile is where cursors and threads are kept (default ~/.local/state/myllra/bridge.json).
	StateFile *string `toml:"state_file,omitempty"`
	// DefaultIdleTTL is how long a warm thread waits for its next message, such as "30m".
	DefaultIdleTTL *string `toml:"default_idle_ttl,omitempty"`
	// Listeners are the (agent, session) identities whose streams the bridge follows.
	Listeners []Listener `toml:"listeners" serde:"default"`
	// Routes say which messages go to which worker.
	Routes []Route `toml:"routes" serde:"default"`
}

// SerdeName is the name the config's error texts give the type.
func (Config) SerdeName() string { return "BridgeConfig" }

// Listener is one agent session the bridge follows.
type Listener struct {
	Agent   string       `toml:"agent"`
	Session string       `toml:"session"`
	Skills  []SkillEntry `toml:"skills" serde:"default"`
}

// SerdeName is the name the config's error texts give the type.
func (Listener) SerdeName() string { return "ListenerConfig" }

// SkillEntry is a skill the listener's session announces (PUT /api/v1/me/skills/{name}).
type SkillEntry struct {
	Name  string `toml:"name"`
	About string `toml:"about" serde:"default"`
}

// AdapterKind is how a worker runs: exec, claude, herdr or antigravity.
type AdapterKind string

const (
	AdapterExec        AdapterKind = "exec"
	AdapterClaude      AdapterKind = "claude"
	AdapterHerdr       AdapterKind = "herdr"
	AdapterAntigravity AdapterKind = "antigravity"
)

// Variants are the adapters, in the order the config's error texts list them.
func (AdapterKind) Variants() []string { return []string{"exec", "claude", "herdr", "antigravity"} }

// UnmarshalText takes one of the names, with serde's text for any other.
func (k *AdapterKind) UnmarshalText(b []byte) error { return unmarshalEnum(b, k) }

// Lifecycle is how long a worker's thread lives: ephemeral (the default), warm or persistent.
type Lifecycle string

const (
	LifecycleEphemeral  Lifecycle = "ephemeral"
	LifecycleWarm       Lifecycle = "warm"
	LifecyclePersistent Lifecycle = "persistent"
)

// Variants are the lifecycles, in the order the config's error texts list them.
func (Lifecycle) Variants() []string { return []string{"ephemeral", "warm", "persistent"} }

// UnmarshalText takes one of the names, with serde's text for any other.
func (l *Lifecycle) UnmarshalText(b []byte) error { return unmarshalEnum(b, l) }

func unmarshalEnum[T ~string](b []byte, into *T) error {
	name := string(b)
	variants := any(*into).(tomlx.Enum).Variants()
	for _, v := range variants {
		if v == name {
			*into = T(name)
			return nil
		}
	}
	return errors.New(tomlx.UnknownVariant(name, variants))
}

// Route says which messages go to which worker, and how it runs.
type Route struct {
	Name          string  `toml:"name"`
	MatchListener *string `toml:"match_listener"`
	MatchAgent    *string `toml:"match_agent"`
	MatchSkill    *string `toml:"match_skill"`
	MatchChannel  *string `toml:"match_channel"`
	OnlyAsks      bool    `toml:"only_asks" serde:"default"`
	// AllowUntrustedExternal lets messages from partner organisations through; they are
	// blocked unless a route opts in.
	AllowUntrustedExternal bool `toml:"allow_untrusted_external" serde:"default"`
	// AllowRelayed: for a match_channel on an own channel (own or own-<handle>), copies the
	// server relayed there from an agent of another person are skipped unless this is true.
	// Before relaying, only that person's own agents wrote there.
	AllowRelayed bool        `toml:"allow_relayed" serde:"default"`
	Adapter      AdapterKind `toml:"adapter"`
	Lifecycle    Lifecycle   `toml:"lifecycle" serde:"default"`
	IdleTTL      *string     `toml:"idle_ttl"`
	Workdir      *string     `toml:"workdir"`
	// Worktree is a git repository; each dispatch then runs in a fresh detached worktree of
	// its HEAD.
	Worktree                 *string  `toml:"worktree"`
	AutoClaim                bool     `toml:"auto_claim" serde:"default"`
	MaxConcurrent            *int     `toml:"max_concurrent"`
	MaxDispatchesPerMinute   *uint32  `toml:"max_dispatches_per_minute"`
	TimeoutSeconds           *uint64  `toml:"timeout_seconds"`
	Command                  []string `toml:"command" serde:"default"`
	ClaudeBin                *string  `toml:"claude_bin"`
	AllowedTools             []string `toml:"allowed_tools" serde:"default"`
	ExtraArgs                []string `toml:"extra_args" serde:"default"`
	HerdrBin                 *string  `toml:"herdr_bin"`
	PaneTitle                *string  `toml:"pane_title"`
	SpawnCmd                 *string  `toml:"spawn_cmd"`
	AntigravityEndpoint      *string  `toml:"antigravity_endpoint"`
	AntigravityCSRFEnv       *string  `toml:"antigravity_csrf_env"`
	AntigravityProjectID     *string  `toml:"antigravity_project_id"`
	AntigravityEnvironmentID *string  `toml:"antigravity_environment_id"`
	AntigravityModel         *string  `toml:"antigravity_model"`
	AntigravityTags          []string `toml:"antigravity_tags" serde:"default"`
	AgyBin                   *string  `toml:"agy_bin"`
}

// SerdeName is the name the config's error texts give the type.
func (Route) SerdeName() string { return "RouteConfig" }

// SetDefaults gives a route read from a file its default lifecycle, ephemeral.
func (r *Route) SetDefaults() { r.Lifecycle = LifecycleEphemeral }

// lifecycle is the route's lifecycle; a Route built in code without one is ephemeral, as one
// read from a file is.
func (r *Route) lifecycle() Lifecycle {
	if r.Lifecycle == "" {
		return LifecycleEphemeral
	}
	return r.Lifecycle
}

// DefaultIdleTTLSecs is the idle TTL, in seconds, of warm routes that set none.
func (c *Config) DefaultIdleTTLSecs() (uint64, error) {
	if c.DefaultIdleTTL == nil {
		return defaultIdleTTLSecs, nil
	}
	return ParseDurationSecs(*c.DefaultIdleTTL)
}

// StatePath is where the state file is: state_file, else $XDG_STATE_HOME/myllra/bridge.json,
// else ~/.local/state/myllra/bridge.json (or the myller folder of a machine set up before the
// rename).
func (c *Config) StatePath(env cmdenv.Env) (string, error) {
	if c.StateFile != nil {
		return ExpandTilde(*c.StateFile, homeOf(env)), nil
	}
	if dir, ok := cmdenv.Var(env, "XDG_STATE_HOME"); ok {
		return client.OrLegacyFolder(rustcompat.JoinPath(dir, "myllra", "bridge.json")), nil
	}
	home, ok := cmdenv.Var(env, "HOME")
	if !ok {
		return "", cmdenv.Failf("cannot tell where bridge state goes: set state_file, XDG_STATE_HOME, or HOME")
	}
	return client.OrLegacyFolder(rustcompat.JoinPath(home, ".local", "state", "myllra", "bridge.json")), nil
}

// homeOf is $HOME when it is set and not empty.
func homeOf(env cmdenv.Env) *string {
	if home, ok := cmdenv.Var(env, "HOME"); ok {
		return &home
	}
	return nil
}

// Validate checks the listeners, the routes, the durations and the bounds before the bridge
// starts, so a typo stops it at once.
func (c *Config) Validate() error {
	if _, err := c.DefaultIdleTTLSecs(); err != nil {
		return err
	}
	if len(c.Listeners) == 0 {
		return cmdenv.Failf("bridge config needs at least one [[listeners]] entry")
	}
	if len(c.Routes) == 0 {
		return cmdenv.Failf("bridge config needs at least one [[routes]] entry")
	}
	listeners := map[string]bool{}
	for _, l := range c.Listeners {
		agent, session := strings.TrimSpace(l.Agent), strings.TrimSpace(l.Session)
		if agent == "" || session == "" {
			return cmdenv.Failf("every [[listeners]] entry needs non-empty agent and session")
		}
		key := asciiLower(agent) + ":" + asciiLower(session)
		if listeners[key] {
			return cmdenv.Failf("duplicate listener for agent %s and session %s",
				rustcompat.Debug(agent), rustcompat.Debug(session))
		}
		listeners[key] = true
		for _, skill := range l.Skills {
			if strings.TrimSpace(skill.Name) == "" {
				return cmdenv.Failf("listener %s/%s has a skill with an empty name", agent, session)
			}
		}
	}
	routes := map[string]bool{}
	for i := range c.Routes {
		name := strings.TrimSpace(c.Routes[i].Name)
		if name == "" {
			return cmdenv.Failf("every [[routes]] entry needs a non-empty name")
		}
		if routes[name] {
			return cmdenv.Failf("duplicate route name %s", rustcompat.Debug(name))
		}
		routes[name] = true
		if err := c.Routes[i].Validate(); err != nil {
			return err
		}
	}
	return nil
}

// Validate checks one route on its own: durations, bounds, and what its adapter needs.
func (r *Route) Validate() error {
	name := strings.TrimSpace(r.Name)
	if name == "" {
		return cmdenv.Failf("every [[routes]] entry needs a non-empty name")
	}
	quoted := rustcompat.Debug(name)
	if r.IdleTTL != nil {
		if _, err := ParseDurationSecs(*r.IdleTTL); err != nil {
			return cmdenv.Failf("route %s idle_ttl: %v", quoted, err)
		}
	}
	if mc := r.MaxConcurrentOrDefault(); mc < 1 || mc > maxConcurrentLimit {
		return cmdenv.Failf("route %s max_concurrent must be 1..=%d (got %d)", quoted, maxConcurrentLimit, mc)
	}
	if rpm := r.MaxDispatchesPerMinuteOrDefault(); rpm < 1 || rpm > maxDispatchesPerMinLimit {
		return cmdenv.Failf("route %s max_dispatches_per_minute must be 1..=%d (got %d)", quoted, maxDispatchesPerMinLimit, rpm)
	}
	if timeout := r.TimeoutSecondsOrDefault(); timeout < minTimeoutSecs || timeout > maxTimeoutSecs {
		return cmdenv.Failf("route %s timeout_seconds must be %d..=%d (got %d)", quoted, minTimeoutSecs, maxTimeoutSecs, timeout)
	}
	if r.Adapter == AdapterExec && len(r.Command) == 0 {
		return cmdenv.Failf("route %s uses adapter = \"exec\" and needs a non-empty command array", quoted)
	}
	if r.AntigravityEnvironmentID != nil && r.AntigravityProjectID == nil {
		return cmdenv.Failf("route %s sets antigravity_environment_id without antigravity_project_id", quoted)
	}
	if r.AntigravityEndpoint != nil {
		if _, err := NormalizeAntigravityEndpoint(*r.AntigravityEndpoint); err != nil {
			return cmdenv.Failf("route %s antigravity_endpoint: %v", quoted, err)
		}
	}
	if r.Worktree != nil {
		return r.checkWorktree(quoted, *r.Worktree)
	}
	return nil
}

func (r *Route) checkWorktree(quoted, repo string) error {
	switch {
	case strings.TrimSpace(repo) == "":
		return cmdenv.Failf("route %s worktree must name a git repository", quoted)
	case r.Workdir != nil:
		return cmdenv.Failf("route %s sets both worktree and workdir; the worktree is the working folder, so drop workdir", quoted)
	case r.lifecycle() != LifecycleEphemeral:
		return cmdenv.Failf("route %s worktree needs lifecycle = \"ephemeral\": each message gets a fresh worktree", quoted)
	case r.Adapter == AdapterHerdr:
		return cmdenv.Failf("route %s worktree does not work with adapter = \"herdr\": the pane keeps its own folder", quoted)
	case r.Adapter == AdapterAntigravity && r.AntigravityEndpoint != nil:
		return cmdenv.Failf("route %s worktree needs the agy CLI; drop antigravity_endpoint", quoted)
	}
	return nil
}

// IdleTTLSecs is the route's idle TTL in seconds, or defaultSecs when it sets none.
func (r *Route) IdleTTLSecs(defaultSecs uint64) (uint64, error) {
	if r.IdleTTL == nil {
		return defaultSecs, nil
	}
	return ParseDurationSecs(*r.IdleTTL)
}

// MaxConcurrentOrDefault is how many workers the route runs at once (default 1).
func (r *Route) MaxConcurrentOrDefault() int {
	if r.MaxConcurrent == nil {
		return defaultMaxConcurrent
	}
	return *r.MaxConcurrent
}

// MaxDispatchesPerMinuteOrDefault is how many messages a minute the route hands out (default
// 20).
func (r *Route) MaxDispatchesPerMinuteOrDefault() uint32 {
	if r.MaxDispatchesPerMinute == nil {
		return defaultMaxDispatchesPerMin
	}
	return *r.MaxDispatchesPerMinute
}

// TimeoutSecondsOrDefault is how long a worker may run before its process group is killed
// (default 300 s).
func (r *Route) TimeoutSecondsOrDefault() uint64 {
	if r.TimeoutSeconds == nil {
		return defaultTimeoutSecs
	}
	return *r.TimeoutSeconds
}

// ResolvedWorkdir is workdir with ~ expanded; false when the route sets none.
func (r *Route) ResolvedWorkdir(home *string) (string, bool) {
	if r.Workdir == nil {
		return "", false
	}
	return ExpandTilde(*r.Workdir, home), true
}

// ResolvedWorktreeRepo is the repository worktree names, with ~ expanded; false when the route
// sets none.
func (r *Route) ResolvedWorktreeRepo(home *string) (string, bool) {
	if r.Worktree == nil {
		return "", false
	}
	return ExpandTilde(*r.Worktree, home), true
}

// RunsOneProcessPerMessage is true when each dispatch starts one process that is the whole
// worker: the process ends, the work ends. That is ephemeral with exec, claude, or antigravity
// through the agy CLI. herdr and Antigravity over HTTP hand the message to something that keeps
// running.
func (r *Route) RunsOneProcessPerMessage() bool {
	if r.lifecycle() != LifecycleEphemeral {
		return false
	}
	switch r.Adapter {
	case AdapterExec, AdapterClaude:
		return true
	case AdapterAntigravity:
		return r.AntigravityEndpoint == nil
	}
	return false
}

// ConfigPath is the config file: --config, else MYLLRA_BRIDGE_CONFIG, else
// $XDG_CONFIG_HOME/myllra/bridge.toml, else ~/.config/myllra/bridge.toml.
func ConfigPath(flag *string, env cmdenv.Env) (string, error) {
	if flag != nil {
		return *flag, nil
	}
	if path, ok := cmdenv.Var(env, "MYLLRA_BRIDGE_CONFIG"); ok {
		return path, nil
	}
	if dir, ok := cmdenv.Var(env, "XDG_CONFIG_HOME"); ok {
		return client.OrLegacyFolder(rustcompat.JoinPath(dir, "myllra", "bridge.toml")), nil
	}
	home, ok := cmdenv.Var(env, "HOME")
	if !ok {
		return "", cmdenv.Failf("cannot tell where bridge.toml goes: pass --config or set MYLLRA_BRIDGE_CONFIG or HOME")
	}
	return client.OrLegacyFolder(rustcompat.JoinPath(home, ".config", "myllra", "bridge.toml")), nil
}

// LoadConfig reads and checks the config file at path.
func LoadConfig(path string) (Config, error) {
	text, err := rustcompat.ReadToString(path)
	if err != nil {
		return Config{}, cmdenv.Failf("could not read %s: %v (run `myllra bridge init` to create a starter config)", path, err)
	}
	var cfg Config
	if err := tomlx.Decode(text, &cfg, tomlx.Options{}); err != nil {
		return Config{}, cmdenv.Failf("%s is not valid TOML: %v", path, err)
	}
	if err := cfg.Validate(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

// ParseDurationSecs reads a duration such as "45s", "30m", "2h", "1d", or plain seconds. Its
// error texts are its own; the command line's --ttl parser words them differently.
func ParseDurationSecs(raw string) (uint64, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return 0, errors.New("duration cannot be empty")
	}
	digits, mult := trimmed, uint64(1)
	switch trimmed[len(trimmed)-1] {
	case 's':
		digits = trimmed[:len(trimmed)-1]
	case 'm':
		digits, mult = trimmed[:len(trimmed)-1], 60
	case 'h':
		digits, mult = trimmed[:len(trimmed)-1], 3600
	case 'd':
		digits, mult = trimmed[:len(trimmed)-1], 86_400
	}
	n, ok := parseU64(strings.TrimSpace(digits))
	if !ok {
		return 0, fmt.Errorf("invalid duration %s; use e.g. 30s, 30m, 2h, 1d", rustcompat.Debug(raw))
	}
	if n > ^uint64(0)/mult {
		return 0, fmt.Errorf("duration %s is too large", rustcompat.Debug(raw))
	}
	if n == 0 {
		return 0, errors.New("duration must be at least 1s")
	}
	return n * mult, nil
}

// parseU64 is str::parse::<u64>: ASCII digits with an optional leading +, nothing else.
func parseU64(s string) (uint64, bool) {
	s = strings.TrimPrefix(s, "+")
	if s == "" || strings.IndexFunc(s, func(r rune) bool { return r < '0' || r > '9' }) >= 0 {
		return 0, false
	}
	n, err := strconv.ParseUint(s, 10, 64)
	return n, err == nil
}

// ExpandTilde expands a leading ~/ (or a bare ~) with home, when there is one.
func ExpandTilde(raw string, home *string) string {
	trimmed := strings.TrimSpace(raw)
	if home != nil {
		if trimmed == "~" {
			return *home
		}
		if rest, ok := strings.CutPrefix(trimmed, "~/"); ok {
			return rustcompat.JoinPath(*home, rest)
		}
	}
	return trimmed
}

// NormalizeAntigravityEndpoint checks an Antigravity ConversationService endpoint (host:port or
// http://...) and returns it as a base URL with a scheme and no trailing slash.
func NormalizeAntigravityEndpoint(raw string) (string, error) {
	trimmed := strings.TrimRight(strings.TrimSpace(raw), "/")
	if trimmed == "" {
		return "", errors.New("endpoint cannot be empty")
	}
	withScheme := trimmed
	if !strings.Contains(trimmed, "://") {
		withScheme = "http://" + trimmed
	}
	parsed, err := rustcompat.ParseURL(withScheme)
	if err != nil {
		return "", fmt.Errorf("invalid endpoint URL %s: %v", rustcompat.Debug(raw), err)
	}
	if (parsed.Scheme != "http" && parsed.Scheme != "https") || !parsed.HasHost {
		return "", fmt.Errorf("endpoint %s must be an http or https host[:port]", rustcompat.Debug(raw))
	}
	return withScheme, nil
}

//go:embed starter.toml
var starterTOML string

// StarterTOML is the bridge.toml that myllra bridge init writes.
func StarterTOML() string { return starterTOML }

// asciiLower is str::to_ascii_lowercase: only A-Z change.
func asciiLower(s string) string {
	return strings.Map(func(r rune) rune {
		if r >= 'A' && r <= 'Z' {
			return r + 'a' - 'A'
		}
		return r
	}, s)
}
