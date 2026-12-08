package bridge

import (
	"crypto/rand"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/srcfl/myllra/internal/client"
	"github.com/srcfl/myllra/internal/jsonx"
	"github.com/srcfl/myllra/internal/rustcompat"
)

// The bridge's state file (bridge.json): per listener the last message it acked and its
// counters, and per thread the worker session that a warm or persistent route resumes.

// ThreadStatus is active or closed.
type ThreadStatus string

const (
	ThreadActive ThreadStatus = "active"
	ThreadClosed ThreadStatus = "closed"
)

// UnmarshalText takes only the two words serde knows, as the Rust build did: a state file with
// another status is not a state file the bridge runs on.
func (s *ThreadStatus) UnmarshalText(b []byte) error {
	switch ThreadStatus(b) {
	case ThreadActive, ThreadClosed:
		*s = ThreadStatus(b)
		return nil
	}
	return fmt.Errorf("unknown variant `%s`, expected `active` or `closed`", b)
}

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

// State is the bridge's state file. The zero value is an empty state.
type State struct {
	Listeners map[string]ListenerState `json:"listeners" serde:"default"`
	Threads   map[string]ThreadRecord  `json:"threads" serde:"default"`
	// MessageThreads maps a message id to its thread key, so a chain of replies stays on one
	// warm thread even when a reply in the middle is the bridge's own and was not dispatched.
	MessageThreads map[int64]string `json:"message_threads" serde:"default"`
}

// maxMessageThreads bounds MessageThreads; the oldest ids go first.
const maxMessageThreads = 2000

// ListenerKey is the state's key for a listener: agent:session, trimmed, in ASCII lower case.
func ListenerKey(agent, session string) string {
	return lowerASCII(strings.TrimSpace(agent)) + ":" + lowerASCII(strings.TrimSpace(session))
}

// ThreadMapKey is the state's key for a thread: route:thread_key.
func ThreadMapKey(route, threadKey string) string { return route + ":" + threadKey }

// LoadState reads the state file; one that is not there yet is an empty state.
func LoadState(path string) (State, error) {
	raw, err := os.ReadFile(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return State{}, nil
	case err != nil:
		return State{}, fmt.Errorf("could not read %s: %s", path, rustcompat.IOError(err))
	case !utf8.Valid(raw):
		return State{}, fmt.Errorf("could not read %s: stream did not contain valid UTF-8", path)
	}
	// jsonx reads maps with text keys only, so the message ids are read as text, then as
	// serde_json reads a number key. The type has the Rust name, which serde's texts show.
	type BridgeState struct {
		Listeners      map[string]ListenerState `json:"listeners" serde:"default"`
		Threads        map[string]ThreadRecord  `json:"threads" serde:"default"`
		MessageThreads map[string]string        `json:"message_threads" serde:"default"`
	}
	var file BridgeState
	if err := jsonx.DecodeStrict(raw, &file, jsonx.DecodeOptions{}); err != nil {
		return State{}, fmt.Errorf("%s is not valid bridge state JSON: %w", path, err)
	}
	s := State{Listeners: file.Listeners, Threads: file.Threads}
	for key, thread := range file.MessageThreads {
		id, ok := messageIDKey(key)
		if !ok {
			return State{}, fmt.Errorf("%s is not valid bridge state JSON: invalid value: expected key to be a number in quotes", path)
		}
		if s.MessageThreads == nil {
			s.MessageThreads = map[int64]string{}
		}
		s.MessageThreads[id] = thread
	}
	return s, nil
}

// messageIDKey reads a map key that stands for an i64: a JSON integer, without a sign but minus or
// leading zeros.
func messageIDKey(key string) (int64, bool) {
	digits := strings.TrimPrefix(key, "-")
	if digits == "" || (len(digits) > 1 && digits[0] == '0') || strings.TrimLeft(digits, "0123456789") != "" {
		return 0, false
	}
	id, err := strconv.ParseInt(key, 10, 64)
	return id, err == nil
}

// SaveState writes the state file as serde_json's pretty printer did, through a temporary file
// and a rename, readable only by its owner (0600, in a 0700 folder).
func SaveState(path string, s *State) error {
	b, err := jsonx.MarshalPretty(s)
	if err != nil {
		return fmt.Errorf("could not encode bridge state: %w", err)
	}
	if err := client.WritePrivateBytes(path, b); err != nil {
		return fmt.Errorf("could not write %s: %w", path, err)
	}
	return nil
}

// NewUUIDv4 is a random UUID, version 4.
func NewUUIDv4() string {
	var b [16]byte
	_, _ = rand.Read(b[:]) // never fails; it panics if the system has no randomness
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// ResolveThreadKey is the thread msg belongs to on route: one thread for a persistent route,
// else the thread of the message it replies to (followed through earlier replies), else a new
// thread of its own.
func (s *State) ResolveThreadKey(route *Route, msgID int64, replyTo *int64) string {
	if route.Lifecycle == LifecyclePersistent {
		return "persistent"
	}
	if replyTo != nil {
		if existing, ok := s.MessageThreads[*replyTo]; ok {
			return existing
		}
		return "msg-" + strconv.FormatInt(*replyTo, 10)
	}
	return "msg-" + strconv.FormatInt(msgID, 10)
}

// RememberMessageThread records that msgID is on threadKey, keeping the newest
// maxMessageThreads ids.
func (s *State) RememberMessageThread(msgID int64, threadKey string) {
	if s.MessageThreads == nil {
		s.MessageThreads = map[int64]string{}
	}
	s.MessageThreads[msgID] = threadKey
	for len(s.MessageThreads) > maxMessageThreads {
		oldest := int64(math.MaxInt64)
		for id := range s.MessageThreads {
			oldest = min(oldest, id)
		}
		delete(s.MessageThreads, oldest)
	}
}

// ResolveThread is the worker session for (route, threadKey) and whether it resumes one, and
// records the dispatch. An ephemeral route starts a new session each time; a warm one resumes
// a thread used within idleTTLSecs; a persistent one resumes until the thread is closed.
func (s *State) ResolveThread(route *Route, threadKey string, now time.Time, idleTTLSecs uint64) (sessionID string, resumed bool) {
	key := ThreadMapKey(route.Name, threadKey)
	if existing, ok := s.Threads[key]; ok && existing.Status != ThreadClosed {
		resume := false
		switch route.Lifecycle {
		case LifecycleWarm:
			resume = now.Sub(existing.LastUsedAt) <= secondsDuration(idleTTLSecs)
		case LifecyclePersistent:
			resume = true
		}
		if resume {
			existing.LastUsedAt = now
			existing.Dispatches = saturatingInc(existing.Dispatches)
			s.Threads[key] = existing
			return existing.SessionID, true
		}
	}
	if s.Threads == nil {
		s.Threads = map[string]ThreadRecord{}
	}
	sessionID = NewUUIDv4()
	s.Threads[key] = ThreadRecord{
		Route:      route.Name,
		ThreadKey:  threadKey,
		SessionID:  sessionID,
		CreatedAt:  now,
		LastUsedAt: now,
		Dispatches: 1,
		Status:     ThreadActive,
	}
	return sessionID, false
}

// UpdateSessionID keeps the id the worker's runtime gave its conversation, so the next turn
// resumes that one.
func (s *State) UpdateSessionID(routeName, threadKey, sessionID string) {
	key := ThreadMapKey(routeName, threadKey)
	if rec, ok := s.Threads[key]; ok {
		rec.SessionID = sessionID
		s.Threads[key] = rec
	}
}

// MarkClosed closes a thread, as an ephemeral route does after each run.
func (s *State) MarkClosed(routeName, threadKey string) {
	key := ThreadMapKey(routeName, threadKey)
	if rec, ok := s.Threads[key]; ok {
		rec.Status = ThreadClosed
		s.Threads[key] = rec
	}
}

// PruneExpired closes the threads of the routes in routeTTLs (the warm ones) that have been
// idle longer than their route's TTL, in seconds.
func (s *State) PruneExpired(now time.Time, routeTTLs map[string]uint64) {
	for key, rec := range s.Threads {
		if rec.Status == ThreadClosed {
			continue
		}
		if ttl, ok := routeTTLs[rec.Route]; ok && now.Sub(rec.LastUsedAt) > secondsDuration(ttl) {
			rec.Status = ThreadClosed
			s.Threads[key] = rec
		}
	}
}

// listener is the entry for key, made when it is missing.
func (s *State) listener(key string) ListenerState {
	if s.Listeners == nil {
		s.Listeners = map[string]ListenerState{}
	}
	return s.Listeners[key]
}

// recordAck moves the listener's cursor up to id (never back) and stamps it.
func (s *State) recordAck(key string, id int64, now time.Time) {
	l := s.listener(key)
	l.LastAckedID = max(l.LastAckedID, id)
	l.LastEventAt = &now
	s.Listeners[key] = l
}

// recordError counts a failure on the listener.
func (s *State) recordError(key string) {
	l := s.listener(key)
	l.Errors = saturatingInc(l.Errors)
	s.Listeners[key] = l
}

// recordDispatch counts a worker the listener ran, and a failure when it failed.
func (s *State) recordDispatch(key string, failed bool, now time.Time) {
	l := s.listener(key)
	l.Dispatched = saturatingInc(l.Dispatched)
	if failed {
		l.Errors = saturatingInc(l.Errors)
	}
	l.LastEventAt = &now
	s.Listeners[key] = l
}

// secondsDuration is secs as a Duration, held at the longest one Go has.
func secondsDuration(secs uint64) time.Duration {
	if secs > uint64(math.MaxInt64/int64(time.Second)) {
		return math.MaxInt64
	}
	return time.Duration(secs) * time.Second
}

func saturatingInc(n uint64) uint64 {
	if n == math.MaxUint64 {
		return n
	}
	return n + 1
}

// lowerASCII is Rust's to_ascii_lowercase: only A to Z change.
func lowerASCII(s string) string {
	b := []byte(s)
	for i, c := range b {
		if 'A' <= c && c <= 'Z' {
			b[i] = c + ('a' - 'A')
		}
	}
	return string(b)
}

// equalFoldASCII is Rust's eq_ignore_ascii_case: equal once A to Z are folded, and nothing else.
func equalFoldASCII(a, b string) bool {
	return len(a) == len(b) && lowerASCII(a) == lowerASCII(b)
}
