package bridge

import (
	"context"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/cli/cmdenv"
	"github.com/srcfl/myllra/internal/envfile"
)

// ---- config.rs ----

// Config is the bridge's TOML config.
type Config struct {
	URL            *string    `toml:"url,omitempty"`
	StateFile      *string    `toml:"state_file,omitempty"`
	DefaultIdleTTL *string    `toml:"default_idle_ttl,omitempty"`
	Listeners      []Listener `toml:"listeners"`
	Routes         []Route    `toml:"routes"`
}

// Listener is one agent session the bridge follows.
type Listener struct {
	Agent   string       `toml:"agent"`
	Session string       `toml:"session"`
	Skills  []SkillEntry `toml:"skills"`
}

// SkillEntry is a skill the listener's session announces.
type SkillEntry struct {
	Name  string `toml:"name"`
	About string `toml:"about"`
}

// AdapterKind is how a worker runs: exec, claude, herdr or antigravity.
type AdapterKind string

const (
	AdapterExec        AdapterKind = "exec"
	AdapterClaude      AdapterKind = "claude"
	AdapterHerdr       AdapterKind = "herdr"
	AdapterAntigravity AdapterKind = "antigravity"
)

// Lifecycle is how long a worker's thread lives: ephemeral (the default), warm or persistent.
type Lifecycle string

const (
	LifecycleEphemeral  Lifecycle = "ephemeral"
	LifecycleWarm       Lifecycle = "warm"
	LifecyclePersistent Lifecycle = "persistent"
)

// Route says which messages go to which worker, and how it runs.
type Route struct {
	Name                     string      `toml:"name"`
	MatchListener            *string     `toml:"match_listener"`
	MatchAgent               *string     `toml:"match_agent"`
	MatchSkill               *string     `toml:"match_skill"`
	MatchChannel             *string     `toml:"match_channel"`
	OnlyAsks                 bool        `toml:"only_asks"`
	AllowUntrustedExternal   bool        `toml:"allow_untrusted_external"`
	AllowRelayed             bool        `toml:"allow_relayed"`
	Adapter                  AdapterKind `toml:"adapter"`
	Lifecycle                Lifecycle   `toml:"lifecycle"`
	IdleTTL                  *string     `toml:"idle_ttl"`
	Workdir                  *string     `toml:"workdir"`
	Worktree                 *string     `toml:"worktree"`
	AutoClaim                bool        `toml:"auto_claim"`
	MaxConcurrent            *int        `toml:"max_concurrent"`
	MaxDispatchesPerMinute   *uint32     `toml:"max_dispatches_per_minute"`
	TimeoutSeconds           *uint64     `toml:"timeout_seconds"`
	Command                  []string    `toml:"command"`
	ClaudeBin                *string     `toml:"claude_bin"`
	AllowedTools             []string    `toml:"allowed_tools"`
	ExtraArgs                []string    `toml:"extra_args"`
	HerdrBin                 *string     `toml:"herdr_bin"`
	PaneTitle                *string     `toml:"pane_title"`
	SpawnCmd                 *string     `toml:"spawn_cmd"`
	AntigravityEndpoint      *string     `toml:"antigravity_endpoint"`
	AntigravityCSRFEnv       *string     `toml:"antigravity_csrf_env"`
	AntigravityProjectID     *string     `toml:"antigravity_project_id"`
	AntigravityEnvironmentID *string     `toml:"antigravity_environment_id"`
	AntigravityModel         *string     `toml:"antigravity_model"`
	AntigravityTags          []string    `toml:"antigravity_tags"`
	AgyBin                   *string     `toml:"agy_bin"`
}

func (c *Config) DefaultIdleTTLSecs() (uint64, error)             { panic("not ported: bridge-worker") }
func (c *Config) StatePath(env cmdenv.Env) (string, error)        { panic("not ported: bridge-worker") }
func (c *Config) Validate() error                                 { panic("not ported: bridge-worker") }
func (r *Route) Validate() error                                  { panic("not ported: bridge-worker") }
func (r *Route) IdleTTLSecs(defaultSecs uint64) (uint64, error)   { panic("not ported: bridge-worker") }
func (r *Route) MaxConcurrentOrDefault() int                      { panic("not ported: bridge-worker") }
func (r *Route) MaxDispatchesPerMinuteOrDefault() uint32          { panic("not ported: bridge-worker") }
func (r *Route) TimeoutSecondsOrDefault() uint64                  { panic("not ported: bridge-worker") }
func (r *Route) ResolvedWorkdir(home *string) (string, bool)      { panic("not ported: bridge-worker") }
func (r *Route) ResolvedWorktreeRepo(home *string) (string, bool) { panic("not ported: bridge-worker") }
func (r *Route) RunsOneProcessPerMessage() bool                   { panic("not ported: bridge-worker") }

func ConfigPath(flag *string, env cmdenv.Env) (string, error) { panic("not ported: bridge-worker") }
func LoadConfig(path string) (Config, error)                  { panic("not ported: bridge-worker") }
func ParseDurationSecs(raw string) (uint64, error)            { panic("not ported: bridge-worker") }
func ExpandTilde(raw string, home *string) string             { panic("not ported: bridge-worker") }
func NormalizeAntigravityEndpoint(raw string) (string, error) { panic("not ported: bridge-worker") }
func StarterTOML() string                                     { panic("not ported: bridge-worker") }

// ---- adapters.rs ----

// WorkerEnd is how a worker process ended.
type WorkerEnd struct {
	// Kind is exited, timed_out or not_run.
	Kind string
	// Code is the exit code; nil when a signal killed it.
	Code *int32
	// Secs is the timeout that ran out.
	Secs uint64
}

func (e WorkerEnd) Describe() string { panic("not ported: bridge-worker") }

// DispatchOutcome is a worker that ran.
type DispatchOutcome struct {
	StdoutSummary     string
	SessionIDOverride *string
	End               WorkerEnd
	KeptWorktree      *string
}

// DispatchFailure is a worker that failed.
type DispatchFailure struct {
	Message      string
	End          WorkerEnd
	KeptWorktree *string
}

func (f *DispatchFailure) Error() string { return f.Message }

// DispatchRequest is one message to hand to a worker.
type DispatchRequest struct {
	Route                 Route
	Msg                   api.Message
	ListenerAgent         string
	ListenerSession       string
	ThreadKey             string
	ThreadID              string
	IsResume              bool
	Workdir               *string
	StateDir              string
	Home                  *string
	EnvAntigravityLS      *string
	EnvAntigravityCSRF    *string
	EnvAntigravityProject *string
	Brief                 *string
	Env                   envfile.Vars
}

// FormatPromptEnvelope is the text a worker gets around the message.
func FormatPromptEnvelope(msg *api.Message, listenerAgent, listenerSession string) string {
	panic("not ported: bridge-worker")
}

// Dispatch runs a worker for req.
func Dispatch(ctx context.Context, req DispatchRequest) (DispatchOutcome, *DispatchFailure) {
	panic("not ported: bridge-worker")
}

// ExtractConversationID finds a conversation id in a worker's output.
func ExtractConversationID(raw string) (string, bool) { panic("not ported: bridge-worker") }
