package bridge

import (
	"runtime"
	"strings"

	"github.com/srcfl/myllra/internal/cli/cmdenv"
	"github.com/srcfl/myllra/internal/svcunit"
)

// myllra bridge install-service and uninstall-service (src/cli/bridge/service.rs): myllra bridge
// run as a user background service, through svcunit.

// DefaultLabel is the service's label on this system.
func DefaultLabel() string {
	if runtime.GOOS == "darwin" {
		return "dev.sourceful.myllra.bridge"
	}
	return "myllra-bridge"
}

// LegacyLabel is DefaultLabel before the rename; a bridge installed then still runs under it.
func LegacyLabel() string {
	if runtime.GOOS == "darwin" {
		return "dev.sourceful.myller.bridge"
	}
	return "myller-bridge"
}

// installService writes and loads the service, or with --dry-run shows it.
func installService(r *cmdenv.Run, cmd Command) (cmdenv.Outcome, error) {
	label, err := svcunit.LabelOr(cmd.Label, DefaultLabel())
	if err != nil {
		return cmdenv.Done, asFail(err)
	}
	rawConfigPath, err := ConfigPath(cmd.Config, r.Env)
	if err != nil {
		return cmdenv.Done, asFail(err)
	}
	cfg, err := LoadConfig(rawConfigPath)
	if err != nil {
		return cmdenv.Done, asFail(err)
	}
	configPath, err := svcunit.Absolutize(rawConfigPath, r.Env)
	if err != nil {
		return cmdenv.Done, asFail(err)
	}
	rawStatePath, err := cfg.StatePath(r.Env)
	if err != nil {
		return cmdenv.Done, asFail(err)
	}
	statePath, err := svcunit.Absolutize(rawStatePath, r.Env)
	if err != nil {
		return cmdenv.Done, asFail(err)
	}
	spec, err := svcunit.ForThisBinary(r.Env, label, "Myllra local bridge daemon", runArgs(configPath), rustParent(statePath), "bridge")
	if err != nil {
		return cmdenv.Done, asFail(err)
	}
	if err := svcunit.Install(r, &spec, cmd.DryRun, cmd.NoLoad); err != nil {
		return cmdenv.Done, asFail(err)
	}

	legacy := LegacyLabel()
	legacyPath := svcunit.ServiceFilePath(spec.Home, legacy)
	if !cmd.DryRun && label != legacy && onDisk(legacyPath) {
		r.Note("a bridge service from before the rename is still installed at " + legacyPath +
			"; stop it so two bridges do not answer the same messages: myllra bridge uninstall-service --label " + legacy)
	}
	return cmdenv.Done, nil
}

// runArgs is what the service runs after the binary.
func runArgs(configPath string) []string {
	return []string{"bridge", "run", "--config", configPath}
}

// uninstallService unloads and removes the service.
func uninstallService(r *cmdenv.Run, cmd Command) (cmdenv.Outcome, error) {
	label, err := svcunit.LabelOr(cmd.Label, DefaultLabel())
	if err != nil {
		return cmdenv.Done, asFail(err)
	}
	if err := svcunit.Uninstall(r, label, cmd.NoUnload); err != nil {
		return cmdenv.Done, asFail(err)
	}
	return cmdenv.Done, nil
}

// rustParent is Rust's Path::parent, with "." where that has none (a root, or an empty path):
// the path without its last component, as it was written. Go's filepath.Dir would also clean
// it, which changes the folder a service file names.
func rustParent(p string) string {
	start := 0 // what comes before the components: a root, or a leading "." of its own
	switch {
	case strings.HasPrefix(p, "/"):
		start = 1
	case p == "." || strings.HasPrefix(p, "./"):
		start = 1
	}
	// trim drops the empty and "." components at the end.
	trim := func(s string) string {
		for len(s) > start {
			cut := strings.LastIndexByte(s[start:], '/')
			last := s[start+cut+1:]
			if last != "" && last != "." {
				return s
			}
			if cut < 0 {
				return s[:start]
			}
			s = s[:start+cut]
		}
		return s
	}
	s := trim(p)
	if len(s) <= start {
		if start == 1 && !strings.HasPrefix(p, "/") {
			return "" // "." alone: its parent is the empty path
		}
		return "."
	}
	cut := strings.LastIndexByte(s[start:], '/')
	if cut < 0 {
		return trim(s[:start])
	}
	return trim(s[:start+cut])
}
