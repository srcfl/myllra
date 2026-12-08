package bridge

import (
	"context"
	"time"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/cli/cmdenv"
)

// ClaimRenewEvery is how often a long worker's claim is renewed.
const ClaimRenewEvery = 10 * time.Minute

// Command is one of myllra bridge's (and myllra keeper's) subcommands.
type Command struct {
	// Name is init, run, status, install-service or uninstall-service.
	Name     string
	Config   *string
	Force    bool
	Once     bool
	Label    *string
	DryRun   bool
	NoLoad   bool
	NoUnload bool
}

// RunCommand runs myllra bridge <command>.
func RunCommand(ctx context.Context, r *cmdenv.Run, cmd Command) (cmdenv.Outcome, error) {
	panic("not ported: bridge")
}

// IsBridgeSelf reports whether msg was written by one of the bridge's own listeners.
func IsBridgeSelf(msg *api.Message, current *Listener, all []Listener) bool {
	panic("not ported: bridge")
}

// MatchesRoute reports whether route takes msg for listener.
func MatchesRoute(route *Route, listener *Listener, msg *api.Message) bool {
	panic("not ported: bridge")
}

// ---- state.rs ----

// ThreadStatus is active or closed.
type ThreadStatus string

const (
	ThreadActive ThreadStatus = "active"
	ThreadClosed ThreadStatus = "closed"
)

// ListenerState is where one listener stands.
type ListenerState struct {
	LastAckedID int64      `json:"last_acked_id"`
	LastEventAt *time.Time `json:"last_event_at,omitempty"`
	Dispatched  uint64     `json:"dispatched" serde:"default"`
	Errors      uint64     `json:"errors" serde:"default"`
}

// ThreadRecord is one worker thread.
type ThreadRecord struct {
	Route      string       `json:"route"`
	ThreadKey  string       `json:"thread_key"`
	SessionID  string       `json:"session_id"`
	CreatedAt  time.Time    `json:"created_at"`
	LastUsedAt time.Time    `json:"last_used_at"`
	Dispatches uint64       `json:"dispatches"`
	Status     ThreadStatus `json:"status"`
}

// State is the bridge's state file.
type State struct {
	Listeners      map[string]ListenerState `json:"listeners" serde:"default"`
	Threads        map[string]ThreadRecord  `json:"threads" serde:"default"`
	MessageThreads map[int64]string         `json:"message_threads" serde:"default"`
}

func ListenerKey(agent, session string) string    { panic("not ported: bridge") }
func ThreadMapKey(route, threadKey string) string { panic("not ported: bridge") }
func LoadState(path string) (State, error)        { panic("not ported: bridge") }
func SaveState(path string, s *State) error       { panic("not ported: bridge") }

// NewUUIDv4 is a random UUID, version 4.
func NewUUIDv4() string { panic("not ported: bridge") }
