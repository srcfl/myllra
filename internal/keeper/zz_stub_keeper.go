package keeper

import (
	"context"
	"time"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/bridge"
	"github.com/srcfl/myllra/internal/cli/cmdenv"
	"github.com/srcfl/myllra/internal/client"
	"github.com/srcfl/myllra/internal/envfile"
)

// RunCommand runs myllra keeper <command> (the same subcommands as the bridge).
func RunCommand(ctx context.Context, r *cmdenv.Run, cmd bridge.Command) (cmdenv.Outcome, error) {
	panic("not ported: keeper")
}

// ---- config.rs ----

// Config is the keeper's TOML config; unknown keys are refused.
type Config struct {
	Agent      string         `toml:"agent"`
	Session    string         `toml:"session"`
	Channel    string         `toml:"channel"`
	EscalateTo []string       `toml:"escalate_to"`
	URL        *string        `toml:"url"`
	StateFile  *string        `toml:"state_file"`
	CI         *CIConfig      `toml:"ci"`
	Health     *HealthConfig  `toml:"health"`
	Asks       *AsksConfig    `toml:"asks"`
	Routing    *RoutingConfig `toml:"routing"`
	Gate       *GateConfig    `toml:"gate"`
	Digest     *DigestConfig  `toml:"digest"`
	Worker     *WorkerConfig  `toml:"worker"`
}

type CIConfig struct {
	Repo     string  `toml:"repo"`
	Branch   string  `toml:"branch"`
	Workflow string  `toml:"workflow"`
	Every    string  `toml:"every"`
	GhBin    *string `toml:"gh_bin"`
	MaxTries uint32  `toml:"max_tries"`
}

type HealthConfig struct {
	URL          string   `toml:"url"`
	Every        string   `toml:"every"`
	DownAfter    uint32   `toml:"down_after"`
	AlertCommand []string `toml:"alert_command"`
}

type AsksConfig struct {
	Every      string  `toml:"every"`
	TakeAfter  string  `toml:"take_after"`
	StaleAfter *string `toml:"stale_after"`
}

type RoutingConfig struct {
	Every string `toml:"every"`
}

type GateConfig struct {
	Every string `toml:"every"`
}

type DigestConfig struct {
	Every string `toml:"every"`
}

type WorkerConfig struct {
	Adapter        bridge.AdapterKind `toml:"adapter"`
	Worktree       *string            `toml:"worktree"`
	Workdir        *string            `toml:"workdir"`
	TimeoutSeconds *uint64            `toml:"timeout_seconds"`
	MaxConcurrent  *int               `toml:"max_concurrent"`
	Command        []string           `toml:"command"`
	ClaudeBin      *string            `toml:"claude_bin"`
	AgyBin         *string            `toml:"agy_bin"`
	AllowedTools   []string           `toml:"allowed_tools"`
	ExtraArgs      []string           `toml:"extra_args"`
	EnvFile        *string            `toml:"env_file"`
}

func (c *Config) Validate() error                             { panic("not ported: keeper") }
func (c *Config) WorkerRoute() (bridge.Route, bool)           { panic("not ported: keeper") }
func (c *Config) StatePath(env cmdenv.Env) (string, error)    { panic("not ported: keeper") }
func (c *Config) EnvFilePath(env cmdenv.Env) (string, bool)   { panic("not ported: keeper") }
func (c *Config) Escalation() string                          { panic("not ported: keeper") }
func ConfigPath(flag *string, env cmdenv.Env) (string, error) { panic("not ported: keeper") }
func LoadConfig(path string) (Config, error)                  { panic("not ported: keeper") }
func StarterTOML() string                                     { panic("not ported: keeper") }

// ---- state.rs ----

// State is the keeper's state file.
type State struct {
	Handled       map[string]time.Time `json:"handled" serde:"default"`
	CI            CIState              `json:"ci" serde:"default"`
	Health        HealthState          `json:"health" serde:"default"`
	RoutingCursor *int64               `json:"routing_cursor" serde:"default"`
	LastDigestAt  *time.Time           `json:"last_digest_at" serde:"default"`
	Tally         Tally                `json:"tally" serde:"default"`
}

type CIState struct {
	Red       bool   `json:"red" serde:"default"`
	Tries     uint32 `json:"tries" serde:"default"`
	Escalated bool   `json:"escalated" serde:"default"`
	LastRun   *int64 `json:"last_run" serde:"default"`
}

type HealthState struct {
	Fails       uint32     `json:"fails" serde:"default"`
	FirstFailAt *time.Time `json:"first_fail_at" serde:"default"`
	DownSince   *time.Time `json:"down_since" serde:"default"`
	Reason      string     `json:"reason" serde:"default"`
	AlarmID     *int64     `json:"alarm_id" serde:"default"`
	Alerted     bool       `json:"alerted" serde:"default"`
	DownSecs    int64      `json:"down_secs" serde:"default"`
}

type Tally struct {
	Found      uint64 `json:"found" serde:"default"`
	Took       uint64 `json:"took" serde:"default"`
	Done       uint64 `json:"done" serde:"default"`
	HandedBack uint64 `json:"handed_back" serde:"default"`
}

func (s *State) WasHandled(key string) bool            { panic("not ported: keeper") }
func (s *State) MarkHandled(key string, now time.Time) { panic("not ported: keeper") }
func (s *State) Prune(now time.Time)                   { panic("not ported: keeper") }
func LoadState(path string) (State, error)             { panic("not ported: keeper") }
func SaveState(path string, s *State) error            { panic("not ported: keeper") }

// ---- brief.rs ----

// Who is what every brief needs.
type Who struct {
	Agent   string
	Channel string
	AskID   int64
	// Escalation is @fredrik and the like, or empty.
	Escalation string
}

func BriefCI(who *Who, repo string, runID int64, url, sha, failed string) string {
	panic("not ported: keeper")
}
func BriefDeploy(who *Who, repo string, runID int64, url, sha, healthz string) string {
	panic("not ported: keeper")
}
func BriefAsk(who *Who, why string) string        { panic("not ported: keeper") }
func BriefRouting(who *Who, events string) string { panic("not ported: keeper") }
func BriefGate(who *Who, itemID int64, partner, author, verdict, reasons, text string) string {
	panic("not ported: keeper")
}

// ---- gh.rs ----

// GhRun is one GitHub Actions run, as gh run list shows it.
type GhRun struct {
	ID         int64  `json:"databaseId"`
	SHA        string `json:"headSha"`
	Status     string `json:"status"`
	Conclusion string `json:"conclusion"`
	Event      string `json:"event"`
	URL        string `json:"url"`
	Title      string `json:"displayTitle"`
}

func (r *GhRun) ShortSHA() string                               { panic("not ported: keeper") }
func (r *GhRun) Finished() bool                                 { panic("not ported: keeper") }
func (r *GhRun) Failed() bool                                   { panic("not ported: keeper") }
func GhRuns(ctx context.Context, ci *CIConfig) ([]GhRun, error) { panic("not ported: keeper") }
func GhFailedJobs(ctx context.Context, ci *CIConfig, run int64) ([]string, error) {
	panic("not ported: keeper")
}
func GhNewest(runs []GhRun) (*GhRun, bool) { panic("not ported: keeper") }

// ---- work.rs ----

// Job is one piece of work for a worker.
type Job struct {
	Kind      string
	Ask       api.Message
	Lease     string
	LeaseNote string
	Brief     string
}

// Skip is why a job did not start: leased (Text names the holder), taken, or failed.
type Skip struct {
	Kind string
	Text string
}

func (s *Skip) Error() string { return s.Text }

// Begun is a job whose lease and claim the keeper holds.
type Begun struct {
	job     Job
	client  *client.Client
	session string
	leaseID int64
}

// Report is how a job ended.
type Report struct {
	Kind  string
	AskID int64
	Done  bool
	End   bridge.WorkerEnd
}

// Place is where a worker runs.
type Place struct {
	Route    bridge.Route
	Agent    string
	StateDir string
	Home     *string
	EnvFile  *string
}

func SessionFor(base string, job *Job) string { panic("not ported: keeper") }
func Begin(ctx context.Context, c *client.Client, baseSession string, job Job) (*Begun, *Skip) {
	panic("not ported: keeper")
}
func WorkerEnv(envFile *string) (envfile.Vars, error)      { panic("not ported: keeper") }
func RunJob(ctx context.Context, b *Begun, p Place) Report { panic("not ported: keeper") }
func HandedBack(end *bridge.WorkerEnd, kept *string, session string) string {
	panic("not ported: keeper")
}
