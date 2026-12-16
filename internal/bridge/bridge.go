package bridge

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/srcfl/myllra/internal/cli/cmdenv"
	"github.com/srcfl/myllra/internal/client"
	"github.com/srcfl/myllra/internal/jsonx"
	"github.com/srcfl/myllra/internal/rustcompat"
)

// The command (src/cli/bridge/mod.rs): init, run, status, install-service, uninstall-service.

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
	switch cmd.Name {
	case "init":
		return initConfig(r, cmd.Config, cmd.Force)
	case "run":
		path, err := ConfigPath(cmd.Config, r.Env)
		if err != nil {
			return cmdenv.Done, asFail(err)
		}
		cfg, err := LoadConfig(path)
		if err != nil {
			return cmdenv.Done, asFail(err)
		}
		unlock, err := onlyBridge(r, path)
		if err != nil {
			return cmdenv.Done, err
		}
		defer unlock()
		return runBridge(ctx, r, &cfg, cmd.Once)
	case "status":
		return showStatus(r, cmd.Config)
	case "install-service":
		return installService(r, cmd)
	case "uninstall-service":
		return uninstallService(r, cmd)
	}
	return cmdenv.Done, cmdenv.Failf("myllra bridge has no command %s", cmd.Name)
}

// onlyBridge takes the lock that lets one bridge at a time run on the config file at path, and fails
// when another has it: two would each run every message. unlock lets it go.
//
// The lock is beside the config file, not the state file: where the state goes depends on
// XDG_STATE_HOME, which a service does not get. Where no lock can be taken (a folder the bridge may
// not write to, a file system without locks) the bridge says so and runs without it.
func onlyBridge(r *cmdenv.Run, path string) (unlock func(), err error) {
	unlock, err = client.TryLockConfig(path)
	if errors.Is(err, client.ErrLocked) {
		return nil, cmdenv.Failf("another myllra bridge already runs on %s, maybe as a service; stop it first, or both would run every message", path)
	}
	if err != nil {
		r.Note(fmt.Sprintf("myllra bridge: could not lock %s, so nothing stops a second bridge on it: %s", path, rustcompat.IOError(err)))
		return func() {}, nil
	}
	return unlock, nil
}

// initConfig writes a starter bridge.toml.
func initConfig(r *cmdenv.Run, flag *string, force bool) (cmdenv.Outcome, error) {
	path, err := ConfigPath(flag, r.Env)
	if err != nil {
		return cmdenv.Done, asFail(err)
	}
	if onDisk(path) && !force {
		return cmdenv.Done, cmdenv.Failf("%s already exists (pass --force to overwrite)", path)
	}
	if err := client.WritePrivateBytes(path, []byte(StarterTOML())); err != nil {
		return cmdenv.Done, cmdenv.Failf("could not write %s: %s", path, err)
	}
	if r.JSON {
		body, err := jsonx.Marshal(struct {
			ConfigPath string `json:"config_path"`
		}{path})
		if err != nil {
			return cmdenv.Done, err
		}
		return cmdenv.Done, r.EmitJSON(string(body))
	}
	return cmdenv.Done, r.Emit("wrote starter bridge config to " + path + "\n")
}

// statusReport is myllra bridge status --json.
type statusReport struct {
	ConfigPath string           `json:"config_path"`
	StatePath  string           `json:"state_path"`
	Listeners  []listenerReport `json:"listeners"`
	Threads    []threadReport   `json:"threads"`
}

type listenerReport struct {
	Agent       string     `json:"agent"`
	Session     string     `json:"session"`
	LastAckedID int64      `json:"last_acked_id"`
	LastEventAt *time.Time `json:"last_event_at"`
	Dispatched  uint64     `json:"dispatched"`
	Errors      uint64     `json:"errors"`
}

type threadReport struct {
	Route      string       `json:"route"`
	ThreadKey  string       `json:"thread_key"`
	SessionID  string       `json:"session_id"`
	Status     ThreadStatus `json:"status"`
	Dispatches uint64       `json:"dispatches"`
	LastUsedAt time.Time    `json:"last_used_at"`
}

// showStatus shows the listeners, the routes and the threads the state holds, with the warm threads
// that have been idle too long shown closed.
func showStatus(r *cmdenv.Run, flag *string) (cmdenv.Outcome, error) {
	path, err := ConfigPath(flag, r.Env)
	if err != nil {
		return cmdenv.Done, asFail(err)
	}
	cfg, err := LoadConfig(path)
	if err != nil {
		return cmdenv.Done, asFail(err)
	}
	statePath, err := cfg.StatePath(r.Env)
	if err != nil {
		return cmdenv.Done, asFail(err)
	}
	state, err := LoadState(statePath)
	if err != nil {
		return cmdenv.Done, asFail(err)
	}
	defaultTTL, err := cfg.DefaultIdleTTLSecs()
	if err != nil {
		return cmdenv.Done, asFail(err)
	}
	routeTTLs := map[string]uint64{}
	for i := range cfg.Routes {
		route := &cfg.Routes[i]
		if lifecycleOf(route) == LifecycleWarm {
			ttl, err := route.IdleTTLSecs(defaultTTL)
			if err != nil {
				return cmdenv.Done, asFail(err)
			}
			routeTTLs[route.Name] = ttl
		}
	}
	state.PruneExpired(time.Now(), routeTTLs)

	report := statusReport{ConfigPath: path, StatePath: statePath}
	for _, l := range cfg.Listeners {
		st := state.Listeners[ListenerKey(l.Agent, l.Session)]
		report.Listeners = append(report.Listeners, listenerReport{
			Agent:       l.Agent,
			Session:     l.Session,
			LastAckedID: st.LastAckedID,
			LastEventAt: st.LastEventAt,
			Dispatched:  st.Dispatched,
			Errors:      st.Errors,
		})
	}
	keys := make([]string, 0, len(state.Threads))
	for key := range state.Threads {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	for _, key := range keys {
		t := state.Threads[key]
		report.Threads = append(report.Threads, threadReport{
			Route:      t.Route,
			ThreadKey:  t.ThreadKey,
			SessionID:  t.SessionID,
			Status:     t.Status,
			Dispatches: t.Dispatches,
			LastUsedAt: t.LastUsedAt,
		})
	}

	if r.JSON {
		body, err := jsonx.Marshal(report)
		if err != nil {
			return cmdenv.Done, cmdenv.Failf("could not encode status JSON: %s", err)
		}
		return cmdenv.Done, r.EmitJSON(string(body))
	}
	return cmdenv.Done, r.Emit(statusText(&report, &cfg, onDisk(statePath)))
}

// statusText is myllra bridge status without --json.
func statusText(report *statusReport, cfg *Config, statePresent bool) string {
	present := "not created yet"
	if statePresent {
		present = "present"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "config: %s\nstate:  %s (%s)\nlisteners (%d):\n", report.ConfigPath, report.StatePath, present, len(report.Listeners))
	for _, l := range report.Listeners {
		fmt.Fprintf(&b, "  %s / %s — last_acked_id: %d, dispatched: %d, errors: %d\n", l.Agent, l.Session, l.LastAckedID, l.Dispatched, l.Errors)
	}
	fmt.Fprintf(&b, "routes (%d):\n", len(cfg.Routes))
	for i := range cfg.Routes {
		route := &cfg.Routes[i]
		fmt.Fprintf(&b, "  %s — adapter: %s, lifecycle: %s\n", route.Name, variantName(string(route.Adapter)), variantName(string(lifecycleOf(route))))
	}
	fmt.Fprintf(&b, "threads (%d):\n", len(report.Threads))
	for _, t := range report.Threads {
		fmt.Fprintf(&b, "  %s [%s] — session: %s, status: %s, dispatches: %d\n", t.Route, t.ThreadKey, t.SessionID, variantName(string(t.Status)), t.Dispatches)
	}
	return b.String()
}

// lifecycleOf is the route's lifecycle; one the config left out is ephemeral.
func lifecycleOf(route *Route) Lifecycle {
	if route.Lifecycle == "" {
		return LifecycleEphemeral
	}
	return route.Lifecycle
}

// variantName is how Rust's {:?} prints a unit enum variant whose serde name is word: claude
// is Claude, warm is Warm.
func variantName(word string) string {
	if word != "" && 'a' <= word[0] && word[0] <= 'z' {
		return string(word[0]-'a'+'A') + word[1:]
	}
	return word
}

// asFail is err as the command line reports it, one line and exit 1: the Rust bridge made every
// error a Fail where it arose.
func asFail(err error) error {
	if err == nil {
		return nil
	}
	if f, ok := err.(*cmdenv.Fail); ok {
		return f
	}
	return &cmdenv.Fail{Message: err.Error()}
}

// optVar is cmdenv.Var as a pointer: nil when unset or empty.
func optVar(env cmdenv.Env, name string) *string {
	if v, ok := cmdenv.Var(env, name); ok {
		return &v
	}
	return nil
}

// onDisk is Rust's Path::exists: the path names something, following symbolic links.
func onDisk(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}
