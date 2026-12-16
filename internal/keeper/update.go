package keeper

// The keeper keeps its own myllra up to date. A fix to the keeper helps only once the keeper runs
// the release that carries it, and a person had to update and restart it by hand: on 10 December
// 2026 the team's keeper still ran 0.12.2, five releases behind, without the fixes its own
// workers had made. So when a newer release is out and no worker runs, the keeper runs
// `myllra update` beside itself, which installs the release where this program lies and checks
// its checksums and build attestation, and then starts again as the new program: the same
// process, with the same arguments.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"time"

	"github.com/srcfl/myllra/internal/client"
	"github.com/srcfl/myllra/internal/render"
	"github.com/srcfl/myllra/internal/rustcompat"
	"github.com/srcfl/myllra/internal/version"
)

// installTimeout is how long myllra update may take: a download of some MB and a check by gh.
const installTimeout = 10 * time.Minute

// selfUpdater is how the keeper finds, installs and starts a newer release of itself. Tests give
// their own; newSelfUpdater gives the real one.
type selfUpdater struct {
	// newest is the tag of the newest release, such as v0.18.0.
	newest func(ctx context.Context) (string, error)
	// install runs myllra update with the program at exe, which puts the newest release there.
	install func(ctx context.Context, exe string) error
	// versionOf is the version the program at exe says it is, such as 0.18.0.
	versionOf func(ctx context.Context, exe string) (string, error)
	// restart replaces this process with the program at exe, with the same arguments. It does not
	// come back when it works.
	restart func(exe string) error
}

// newSelfUpdater asks GitHub through gh, as myllra update does, with gh_bin from [ci] when set.
func newSelfUpdater(cfg *Config) selfUpdater {
	ghCfg := &CIConfig{}
	if cfg.CI != nil {
		ghCfg.GhBin = cfg.CI.GhBin
	}
	return selfUpdater{
		newest: func(ctx context.Context) (string, error) {
			out, err := gh(ctx, ghCfg, "release", "list", "--repo", "srcfl/myllra", "--limit", "1",
				"--exclude-drafts", "--exclude-pre-releases", "--json", "tagName", "--jq", ".[0].tagName")
			return strings.TrimSpace(out), err
		},
		install:   installRelease,
		versionOf: programVersion,
		restart: func(exe string) error {
			return syscall.Exec(exe, os.Args, os.Environ())
		},
	}
}

// installRelease runs `exe update`. On a failure the error is the last line it printed, which
// is where install.sh says what went wrong.
func installRelease(ctx context.Context, exe string) error {
	ctx, cancel := context.WithTimeout(ctx, installTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, exe, "update")
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	// The limit kills myllra update alone. The sh and gh it started hold its output, and without
	// this the keeper's loop would wait for them, for as long as a download hangs.
	cmd.WaitDelay = ghWaitDelay
	err := cmd.Run()
	if err == nil || errors.Is(err, exec.ErrWaitDelay) {
		// With ErrWaitDelay it exited 0, and only a process it left still holds its output.
		return nil
	}
	if exit := (*exec.ExitError)(nil); errors.As(err, &exit) {
		lines := strings.Split(strings.TrimSpace(rustcompat.Lossy(out.Bytes())), "\n")
		if last := strings.TrimSpace(lines[len(lines)-1]); last != "" {
			return errors.New(render.CleanLine(last))
		}
		return fmt.Errorf("myllra update exited with %s", exit.ProcessState)
	}
	return fmt.Errorf("could not run %s update: %s", exe, rustcompat.IOError(err))
}

// programVersion is what `exe --version` says after the program's name: 0.18.0.
func programVersion(ctx context.Context, exe string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, exe, "--version").Output()
	if err != nil {
		return "", fmt.Errorf("could not run %s --version: %s", exe, rustcompat.IOError(err))
	}
	fields := strings.Fields(rustcompat.Lossy(out))
	if len(fields) == 0 {
		return "", fmt.Errorf("%s --version said nothing", exe)
	}
	return fields[len(fields)-1], nil
}

// selfUpdate looks for a newer release of myllra, and when there is one installs it and starts
// again as it. It waits while a worker runs, since the new process would lose track of it:
// false then, and the loop asks again at its next turn. True when it looked.
func (k *Keeper) selfUpdate(ctx context.Context) bool {
	if k.running > 0 {
		return false
	}
	if k.exe == "" {
		return true
	}
	tag, err := k.updater.newest(ctx)
	if err != nil {
		k.note("myllra keeper: could not ask for the newest release: %s", render.CleanLine(err.Error()))
		return true
	}
	if !client.IsNewerVersion(tag, version.Version) {
		k.updateTrouble = ""
		return true
	}
	tag = render.CleanLine(tag)
	k.note("myllra keeper: %s is out (this is v%s); installing it beside %s", tag, version.Version, k.exe)
	fail := func(format string, args ...any) bool {
		why := fmt.Sprintf(format, args...)
		k.note("myllra keeper: %s", why)
		k.updateTrouble = fmt.Sprintf("%s is out, and I could not install it: %s", tag, why)
		return true
	}
	if err := k.updater.install(ctx, k.exe); err != nil {
		return fail("myllra update failed: %s", render.CleanLine(err.Error()))
	}
	got, err := k.updater.versionOf(ctx, k.exe)
	if err != nil {
		return fail("%s", render.CleanLine(err.Error()))
	}
	if !client.IsNewerVersion(got, version.Version) {
		return fail("after myllra update, %s still says it is %s", k.exe, render.CleanLine(got))
	}
	k.note("myllra keeper: starting again as myllra %s", render.CleanLine(got))
	k.Save()
	if err := k.updater.restart(k.exe); err != nil {
		return fail("could not start %s: %s", k.exe, rustcompat.IOError(err))
	}
	return true
}
