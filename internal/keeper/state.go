package keeper

// keeper.json: what the keeper has seen and done, so that a restart neither repeats a post nor
// starts the same work twice.

import (
	"errors"
	"io/fs"
	"os"
	"time"

	"github.com/srcfl/myllra/internal/cli/cmdenv"
	"github.com/srcfl/myllra/internal/client"
	"github.com/srcfl/myllra/internal/jsonx"
	"github.com/srcfl/myllra/internal/rustcompat"
)

// rememberFor is how long the keeper remembers that it handled something.
const rememberFor = 30 * 24 * time.Hour

// State is the keeper's state file.
type State struct {
	// Handled are the things handled, by key (ci:123, ask:42, gate:7), with when.
	Handled map[string]time.Time `json:"handled" serde:"default"`
	CI      CIState              `json:"ci" serde:"default"`
	Health  HealthState          `json:"health" serde:"default"`
	// RoutingCursor is the newest routing event the keeper has looked at.
	RoutingCursor *int64     `json:"routing_cursor,omitempty"`
	LastDigestAt  *time.Time `json:"last_digest_at,omitempty"`
	// Tally counts since the last digest.
	Tally Tally `json:"tally" serde:"default"`
}

// CIState is where CI stands.
type CIState struct {
	// Red: the newest finished run on the branch failed.
	Red bool `json:"red" serde:"default"`
	// Tries are the red runs in a row the keeper took on.
	Tries uint32 `json:"tries" serde:"default"`
	// Escalated: it has asked people, since its tries ran out.
	Escalated bool `json:"escalated" serde:"default"`
	// LastRun is the run the keeper last looked at the result of.
	LastRun *int64 `json:"last_run,omitempty"`
}

// HealthState is where /healthz stands.
type HealthState struct {
	// Fails are the failed looks in a row.
	Fails       uint32     `json:"fails" serde:"default"`
	FirstFailAt *time.Time `json:"first_fail_at,omitempty"`
	// DownSince is set once Fails reached down_after: the server is down since then.
	DownSince *time.Time `json:"down_since,omitempty"`
	// Reason is what the last failed look saw, such as HTTP 503.
	Reason string `json:"reason,omitempty" serde:"default"`
	// AlarmID is the alarm, once it got out.
	AlarmID *int64 `json:"alarm_id,omitempty"`
	// Alerted: the alarm could not be posted in this outage, and the keeper said so and ran its
	// alert_command.
	Alerted bool `json:"alerted" serde:"default"`
	// DownSecs are the seconds down since the last digest.
	DownSecs int64 `json:"down_secs" serde:"default"`
}

// Tally counts what the keeper did since the last digest.
type Tally struct {
	// Found are the things it found: red runs, outages, routing misses, gate items.
	Found uint64 `json:"found" serde:"default"`
	// Took are the pieces of work it started.
	Took uint64 `json:"took" serde:"default"`
	// Done is the work that ended with the ask done.
	Done uint64 `json:"done" serde:"default"`
	// HandedBack is the work that ended with the ask still open, released for someone else.
	HandedBack uint64 `json:"handed_back" serde:"default"`
}

// WasHandled reports whether the keeper handled key.
func (s *State) WasHandled(key string) bool {
	_, ok := s.Handled[key]
	return ok
}

// MarkHandled remembers that the keeper handled key at now.
func (s *State) MarkHandled(key string, now time.Time) {
	if s.Handled == nil {
		s.Handled = map[string]time.Time{}
	}
	s.Handled[key] = now
}

// Prune forgets what was handled more than a month before now.
func (s *State) Prune(now time.Time) {
	cutoff := now.Add(-rememberFor)
	for key, at := range s.Handled {
		if at.Before(cutoff) {
			delete(s.Handled, key)
		}
	}
}

// LoadState reads keeper.json. A file that is not there is the empty state.
func LoadState(path string) (State, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return State{}, nil
	}
	if err != nil {
		return State{}, cmdenv.Failf("could not read %s: %s", path, rustcompat.IOError(err))
	}
	var s State
	if err := jsonx.DecodeStrict(data, &s, jsonx.DecodeOptions{}); err != nil {
		return State{}, cmdenv.Failf("%s is not valid keeper state: %s", path, err)
	}
	return s, nil
}

// SaveState writes keeper.json, pretty as serde_json wrote it, readable only by its owner.
func SaveState(path string, s *State) error {
	data, err := jsonx.MarshalPretty(s)
	if err != nil {
		return cmdenv.Failf("could not encode keeper state: %s", err)
	}
	if err := client.WritePrivateBytes(path, data); err != nil {
		return cmdenv.Failf("could not write %s: %s", path, err)
	}
	return nil
}
