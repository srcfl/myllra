package keeper

// myllra keeper install-service and uninstall-service: myllra keeper run as a user background
// service, through svcunit, the way the bridge runs as one.
//
// The service file names keeper.toml and nothing secret. The worker's login comes from the
// env_file that keeper.toml names: a file of mode 0600 the person fills in, which the keeper
// reads for each piece of work and gives to that worker alone.

import (
	"errors"
	"fmt"
	"os"
	"runtime"

	"github.com/srcfl/myllra/internal/bridge"
	"github.com/srcfl/myllra/internal/cli/cmdenv"
	"github.com/srcfl/myllra/internal/client"
	"github.com/srcfl/myllra/internal/envfile"
	"github.com/srcfl/myllra/internal/rustcompat"
	"github.com/srcfl/myllra/internal/svcunit"
)

// ClaudeToken is the variable that gives Claude Code a login no one has to sit at.
const ClaudeToken = "CLAUDE_CODE_OAUTH_TOKEN"

// DefaultLabel is the service label for this OS.
func DefaultLabel() string {
	if runtime.GOOS == "darwin" {
		return "dev.sourceful.myllra.keeper"
	}
	return "myllra-keeper"
}

// EnvFileTemplate is what install-service writes to a new env_file. Every line is a comment, so
// the worker gets nothing from it until the person fills it in.
func EnvFileTemplate() string { return envFileTemplate }

const envFileTemplate = "# Variables for the workers of myllra keeper, one NAME=value per line. Keep this file\n" +
	"# mode 0600, out of every repository, and out of chats. No shell reads it.\n" +
	"#\n" +
	"# A login for Claude Code that needs no one at the keyboard: run `claude setup-token` and\n" +
	"# put what it prints after the = below, without the #.\n" +
	"# " + ClaudeToken + "=\n"

// LoginWarning is what to tell the person before the keeper runs as a service, or false when
// its worker has a login. A service gets none of the shell's environment, so only the env_file
// counts.
func LoginWarning(cfg *Config, env cmdenv.Env) (string, bool) {
	if cfg.Worker == nil {
		return "", false
	}
	needsToken := cfg.Worker.Adapter == bridge.AdapterClaude
	path, ok := cfg.EnvFilePath(env)
	if !ok {
		if !needsToken {
			return "", false
		}
		return "the claude worker has no " + ClaudeToken + " under a service: set [worker] env_file " +
			"in keeper.toml to a file of mode 0600 and put the token from `claude setup-token` there", true
	}
	vars, err := envfile.Read(path)
	if err != nil {
		return fmt.Sprintf("the worker's env_file: %s", err), true
	}
	if needsToken && !vars.Contains(ClaudeToken) {
		return path + " has no " + ClaudeToken + " yet: run `claude setup-token` and put the token there as " +
			ClaudeToken + "=...; the keeper reads the file for each piece of work, so it needs no restart", true
	}
	return "", false
}

// prepareEnvFile writes the starter env_file (mode 0600) when there is none yet. true when it
// did.
func prepareEnvFile(path string) (bool, error) {
	if _, err := os.Stat(path); err == nil {
		return false, nil
	}
	if err := client.WritePrivateBytes(path, []byte(envFileTemplate)); err != nil {
		return false, cmdenv.Failf("could not write %s: %s", path, err)
	}
	return true, nil
}

// serviceSpec is the service for the keeper.toml at configPath: myllra keeper run --config with
// its absolute path, logging beside the keeper's state.
func serviceSpec(env cmdenv.Env, label, configPath string, cfg *Config) (svcunit.Spec, error) {
	configPath, err := svcunit.Absolutize(configPath, env)
	if err != nil {
		return svcunit.Spec{}, err
	}
	statePath, err := cfg.StatePath(env)
	if err != nil {
		return svcunit.Spec{}, err
	}
	statePath, err = svcunit.Absolutize(statePath, env)
	if err != nil {
		return svcunit.Spec{}, err
	}
	logDir, ok := rustcompat.Parent(statePath)
	if !ok {
		logDir = "."
	}
	args := []string{"keeper", "run", "--config", configPath}
	return svcunit.ForThisBinary(env, label, "Myllra keeper", args, logDir, "keeper")
}

// installService installs (or with dryRun previews) the background service for myllra keeper
// run, and writes the env_file the worker's login goes in when there is none.
func installService(r *cmdenv.Run, configFlag, labelFlag *string, dryRun, noLoad bool) (cmdenv.Outcome, error) {
	label, err := svcunit.LabelOr(labelFlag, DefaultLabel())
	if err != nil {
		return cmdenv.Done, asFail(err)
	}
	configPath, err := ConfigPath(configFlag, r.Env)
	if err != nil {
		return cmdenv.Done, err
	}
	cfg, err := LoadConfig(configPath)
	if err != nil {
		return cmdenv.Done, err
	}
	spec, err := serviceSpec(r.Env, label, configPath, &cfg)
	if err != nil {
		return cmdenv.Done, asFail(err)
	}

	wroteEnvFile := ""
	if path, ok := cfg.EnvFilePath(r.Env); ok && !dryRun {
		path, err := svcunit.Absolutize(path, r.Env)
		if err != nil {
			return cmdenv.Done, asFail(err)
		}
		wrote, err := prepareEnvFile(path)
		if err != nil {
			return cmdenv.Done, err
		}
		if wrote {
			wroteEnvFile = path
		}
	}
	if err := svcunit.Install(r, &spec, dryRun, noLoad); err != nil {
		return cmdenv.Done, err
	}

	if wroteEnvFile != "" {
		r.Note(fmt.Sprintf("wrote %s (mode 0600) for the worker's login: run `claude setup-token` and put the "+
			"token there as %s=...", wroteEnvFile, ClaudeToken))
	} else if warning, ok := LoginWarning(&cfg, r.Env); ok {
		r.Note("myllra keeper: " + warning)
	}
	if !dryRun {
		r.Note("the keeper logs to " + rustcompat.JoinPath(spec.LogDir, "keeper.stderr.log"))
	}
	return cmdenv.Done, nil
}

// uninstallService unloads and removes the background service for myllra keeper run.
// keeper.toml, the env_file and the state stay for the next run.
func uninstallService(r *cmdenv.Run, labelFlag *string, noUnload bool) (cmdenv.Outcome, error) {
	label, err := svcunit.LabelOr(labelFlag, DefaultLabel())
	if err != nil {
		return cmdenv.Done, asFail(err)
	}
	if err := svcunit.Uninstall(r, label, noUnload); err != nil {
		return cmdenv.Done, err
	}
	return cmdenv.Done, nil
}

// asFail is err as the one-line failure the command line prints, where the Rust build turned a
// message into a Fail.
func asFail(err error) error {
	var fail *cmdenv.Fail
	if errors.As(err, &fail) {
		return err
	}
	return &cmdenv.Fail{Message: err.Error()}
}
