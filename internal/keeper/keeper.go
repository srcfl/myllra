package keeper

// myllra keeper: the agent that looks after Myllra. It follows CI and the deploys, watches
// /healthz, takes open asks no one took, looks at routing misses and at what waits in the
// partner gate, and reports how the system runs. docs/KEEPER.md says how to start it.
//
// The server holds no intelligence, and neither does this loop: it watches with plain code and
// hands what needs thought to a worker process (Claude Code, agy or a command), one per piece of
// work, in a fresh worktree, the way myllra bridge runs one. Each piece of work is an ask in
// Myllra that the keeper claims and leases, so every agent sees what it does.

import (
	"context"
	"fmt"
	"os"

	"github.com/srcfl/myllra/internal/bridge"
	"github.com/srcfl/myllra/internal/cli/cmdenv"
	"github.com/srcfl/myllra/internal/client"
	"github.com/srcfl/myllra/internal/jsonx"
)

// RunCommand runs myllra keeper <command> (the same subcommands as the bridge).
func RunCommand(ctx context.Context, r *cmdenv.Run, cmd bridge.Command) (cmdenv.Outcome, error) {
	switch cmd.Name {
	case "init":
		return initConfig(r, cmd.Config, cmd.Force)
	case "run":
		return run(ctx, r, cmd.Config, cmd.Once)
	case "status":
		return status(r, cmd.Config)
	case "install-service":
		return installService(r, cmd.Config, cmd.Label, cmd.DryRun, cmd.NoLoad)
	case "uninstall-service":
		return uninstallService(r, cmd.Label, cmd.NoUnload)
	}
	return cmdenv.Done, fmt.Errorf("myllra keeper has no command %q", cmd.Name)
}

// initConfig is myllra keeper init: a starter keeper.toml, readable only by its owner.
func initConfig(r *cmdenv.Run, configFlag *string, force bool) (cmdenv.Outcome, error) {
	path, err := ConfigPath(configFlag, r.Env)
	if err != nil {
		return cmdenv.Done, err
	}
	if _, err := os.Stat(path); err == nil && !force {
		return cmdenv.Done, cmdenv.Failf("%s already exists (pass --force to overwrite)", path)
	}
	if err := client.WritePrivateBytes(path, []byte(starterTOML)); err != nil {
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
	return cmdenv.Done, r.Emit(fmt.Sprintf("wrote a starter keeper config to %s\n", path))
}

// run is myllra keeper run: every watch on its clock until the process is stopped, or with
// --once every watch once and the work it started.
func run(ctx context.Context, r *cmdenv.Run, configFlag *string, once bool) (cmdenv.Outcome, error) {
	path, err := ConfigPath(configFlag, r.Env)
	if err != nil {
		return cmdenv.Done, err
	}
	cfg, err := LoadConfig(path)
	if err != nil {
		return cmdenv.Done, err
	}
	k, err := NewKeeper(r, cfg)
	if err != nil {
		return cmdenv.Done, err
	}
	if err := k.Start(ctx); err != nil {
		return cmdenv.Done, err
	}
	if once {
		k.Once(ctx)
	} else {
		k.Forever(ctx)
	}
	return cmdenv.Done, nil
}

// status is myllra keeper status: what the keeper watches and what it has seen.
func status(r *cmdenv.Run, configFlag *string) (cmdenv.Outcome, error) {
	path, err := ConfigPath(configFlag, r.Env)
	if err != nil {
		return cmdenv.Done, err
	}
	cfg, err := LoadConfig(path)
	if err != nil {
		return cmdenv.Done, err
	}
	statePath, err := cfg.StatePath(r.Env)
	if err != nil {
		return cmdenv.Done, err
	}
	state, err := LoadState(statePath)
	if err != nil {
		return cmdenv.Done, err
	}
	if r.JSON {
		watches := []string{}
		for _, w := range Watches(&cfg) {
			watches = append(watches, string(w.Watch))
		}
		// json! in the Rust build: every object's keys sorted, the state's own too.
		body, err := jsonx.MarshalSorted(struct {
			ConfigPath string   `json:"config_path"`
			StatePath  string   `json:"state_path"`
			Watches    []string `json:"watches"`
			State      *State   `json:"state"`
		}{path, statePath, watches, &state})
		if err != nil {
			return cmdenv.Done, err
		}
		return cmdenv.Done, r.EmitJSON(string(body))
	}
	return cmdenv.Done, r.Emit(fmt.Sprintf("config:  %s\nstate:   %s\n%s", path, statePath, Describe(&cfg, &state)))
}
