package cli

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/cli/cmdenv"
	"github.com/srcfl/myllra/internal/client"
	"github.com/srcfl/myllra/internal/jsonx"
	"github.com/srcfl/myllra/internal/rustcompat"
	"github.com/srcfl/myllra/internal/tlsx"
	"github.com/srcfl/myllra/internal/version"
)

// myllra update (update in src/cli/commands.rs): with --check it compares this build with the
// server's version and the latest release; without, it fetches install.sh at the newest release's
// tag through the GitHub CLI and runs it with sh, which verifies what it downloads.

// Update is myllra update.
func Update(ctx context.Context, r *cmdenv.Run, a UpdateArgs) (cmdenv.Outcome, error) {
	if a.Check {
		return system.check(ctx, r)
	}
	return system.install(ctx, r, a.Version)
}

// updater is what myllra update reaches outside this process: the GitHub CLI, sh, and where
// this program lies. Tests give gh a script of their own, so no test reaches GitHub.
type updater struct {
	gh, sh     string
	executable func() (string, error)
}

var system = updater{gh: "gh", sh: "sh", executable: os.Executable}

func (u updater) check(ctx context.Context, r *cmdenv.Run) (cmdenv.Outcome, error) {
	local := version.Version
	var server *string
	if base, err := client.LoginURL(r.URL, r.Env); err == nil {
		server = probeServerVersion(ctx, base)
	}
	release := u.latestRelease(ctx)
	newer := func(v *string) bool { return v != nil && client.IsNewerVersion(*v, local) }
	if r.JSON {
		return cmdenv.Done, r.EmitJSON(checkJSON(local, server, release, newer(server), newer(release)))
	}
	return cmdenv.Done, r.Emit(checkText(local, server, release, newer(server), newer(release)))
}

// checkJSON is the --json answer of update --check, its keys sorted as json! wrote them.
func checkJSON(local string, server, release *string, serverNewer, releaseNewer bool) string {
	opt := func(v *string) jsonx.Value {
		if v == nil {
			return jsonx.Null()
		}
		return jsonx.Str(*v)
	}
	return jsonx.Object(map[string]jsonx.Value{
		"local":          jsonx.Str(local),
		"server":         opt(server),
		"latest_release": opt(release),
		"server_newer":   jsonx.Bool(serverNewer),
		"release_newer":  jsonx.Bool(releaseNewer),
	}).String()
}

// checkText is what update --check prints.
func checkText(local string, server, release *string, serverNewer, releaseNewer bool) string {
	serverText, releaseText := "unknown", "none/unknown"
	if server != nil {
		serverText = *server
	}
	if release != nil {
		releaseText = *release
	}
	out := "local CLI: v" + local + "\nserver:    " + serverText + "\nrelease:   " + releaseText + "\n"
	switch {
	case releaseNewer:
		return out + "Run 'myllra update' to install release " + releaseText + ".\n"
	case serverNewer:
		return out + "Server is ahead of your CLI. Run 'myllra update' once the release is published, " +
			"or 'go install ./cmd/myllra' from a checkout of the repo.\n"
	case release == nil:
		return out + "Could not determine the latest release. Check 'gh auth status' and try again.\n"
	}
	return out + "CLI is up to date.\n"
}

// probeServerVersion is the version the server at base says it runs on /healthz, if it answers
// within 5 seconds and says one. Its client trusts Mozilla's roots alone (tlsx.Transport), as
// the Rust build's did.
func probeServerVersion(ctx context.Context, base string) *string {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(base, "/")+"/healthz", nil)
	if err != nil {
		return nil
	}
	hc := &http.Client{Transport: tlsx.Transport(0)}
	defer hc.CloseIdleConnections()
	resp, err := hc.Do(req)
	if err != nil {
		return nil
	}
	_ = resp.Body.Close()
	values := resp.Header.Values(api.ServerVersionHeader)
	if len(values) == 0 || !visibleASCII(values[0]) {
		return nil
	}
	return &values[0]
}

// visibleASCII is what a header value must hold for Rust's HeaderValue::to_str to read it.
func visibleASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if b := s[i]; b != '\t' && (b < 0x20 || b >= 0x7f) {
			return false
		}
	}
	return true
}

// latestRelease is the tag of the newest published release, if gh can tell.
func (u updater) latestRelease(ctx context.Context) *string {
	tag, err := u.newestTag(ctx)
	if err != nil || !isTag(tag) {
		return nil
	}
	return &tag
}

// newestTag is the tag of the newest published release.
func (u updater) newestTag(ctx context.Context) (string, error) {
	out, err := u.ghOutput(ctx, "list the releases", "release", "list", "--repo", "srcfl/myllra", "--limit", "1",
		"--exclude-drafts", "--exclude-pre-releases", "--json", "tagName", "--jq", ".[0].tagName")
	return strings.TrimSpace(string(out)), err
}

func (u updater) ghOutput(ctx context.Context, action string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, client.RequestTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, u.gh, args...)
	cmd.WaitDelay = time.Second
	out, err := cmd.Output()
	if err == nil {
		return out, nil
	}
	if ctx.Err() != nil {
		return nil, cmdenv.Failf("gh failed to %s: %s", action, ctx.Err())
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return nil, cmdenv.Failf("gh failed to %s: %s", action, strings.TrimSpace(rustcompat.Lossy(exit.Stderr)))
	}
	return nil, cmdenv.Failf("could not run gh to %s (%s); ensure GitHub CLI is installed", action, rustcompat.IOError(err))
}

// isTag is a release tag as release.yml makes them, v and then a version: nothing that would
// change the address it goes into.
func isTag(s string) bool {
	if _, _, _, ok := client.ParseSemver(s); !ok || !strings.HasPrefix(s, "v") {
		return false
	}
	for i := 1; i < len(s); i++ {
		c := s[i]
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c == '.' || c == '-' || c == '+') {
			return false
		}
	}
	return true
}

// install fetches install.sh as the newest release has it and pipes it to sh, which puts the
// release (the newest, or the one asked for) next to this program. The script comes from the
// release's tag, not from main: a push to main reaches every agent's machine only once a release
// that passed CI carries it, as the program itself does.
func (u updater) install(ctx context.Context, r *cmdenv.Run, release *string) (cmdenv.Outcome, error) {
	if release != nil && !isTag("v"+strings.TrimPrefix(*release, "v")) {
		return cmdenv.Done, cmdenv.Failf("invalid --version, expected a release such as 0.23.0")
	}
	dir := u.installDir(r)
	tag, err := u.newestTag(ctx)
	if err != nil {
		return cmdenv.Done, err
	}
	if !isTag(tag) {
		return cmdenv.Done, cmdenv.Failf("srcfl/myllra has no release to install from (gh gave the newest as %q)", tag)
	}
	script, err := u.ghOutput(ctx, "fetch install.sh", "api", "repos/srcfl/myllra/contents/install.sh?ref="+url.QueryEscape(tag),
		"-H", "Accept: application/vnd.github.raw")
	if err != nil {
		return cmdenv.Done, err
	}
	if len(bytes.TrimSpace(script)) == 0 {
		return cmdenv.Done, cmdenv.Failf("gh returned an empty install.sh")
	}

	sh := exec.CommandContext(ctx, u.sh)
	sh.Env = append(os.Environ(), "MYLLRA_INSTALL_DIR="+dir)
	if release != nil {
		sh.Env = append(sh.Env, "MYLLRA_VERSION="+*release)
	}
	sh.Stdout, sh.Stderr = r.Stdout, r.Stderr
	sh.Stdin = bytes.NewReader(script)
	if err := sh.Run(); err != nil {
		if exit := (*exec.ExitError)(nil); errors.As(err, &exit) {
			return cmdenv.Done, cmdenv.Failf("installer exited with %s", exitText(exit.ProcessState))
		}
		return cmdenv.Done, cmdenv.Failf("could not start sh installer: %s", rustcompat.IOError(err))
	}
	return cmdenv.Done, nil
}

// installDir is the folder this program lies in, else ~/.local/bin.
func (u updater) installDir(r *cmdenv.Run) string {
	if exe, err := u.executable(); err == nil && exe != "" {
		return filepath.Dir(exe)
	}
	home, _ := r.Env("HOME")
	return filepath.Join(home, ".local/bin")
}
