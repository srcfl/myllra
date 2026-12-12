package cli

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// myllra update with a gh of the test's own making: no test reaches GitHub, a real server or the
// installer.

func TestCheckSaysWhatToDo(t *testing.T) {
	server, release := ptr("0.12.0"), ptr("v0.12.0")
	if got := checkText("0.11.1", server, release, true, true); got !=
		"local CLI: v0.11.1\nserver:    0.12.0\nrelease:   v0.12.0\nRun 'myllra update' to install release v0.12.0.\n" {
		t.Errorf("%q", got)
	}
	if got := checkText("0.11.1", server, nil, true, false); got != "local CLI: v0.11.1\nserver:    0.12.0\nrelease:   none/unknown\n"+
		"Server is ahead of your CLI. Run 'myllra update' once the release is published, or 'go install ./cmd/myllra' from a checkout of the repo.\n" {
		t.Errorf("%q", got)
	}
	if got := checkText("0.11.1", nil, nil, false, false); !strings.Contains(got, "Could not determine") || strings.Contains(got, "up to date") {
		t.Errorf("%q", got)
	}
	if got := checkText("0.12.0", nil, release, false, false); !strings.HasSuffix(got, "CLI is up to date.\n") {
		t.Errorf("%q", got)
	}
	// The keys in the order json! sorts them, and null for what is not known.
	if got := checkJSON("0.11.1", server, nil, true, false); got !=
		`{"latest_release":null,"local":"0.11.1","release_newer":false,"server":"0.12.0","server_newer":true}` {
		t.Errorf("%q", got)
	}
}

func TestProbeReadsTheServersVersionFromHealthz(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/base/healthz" {
			w.Header().Set("Myllra-Version", "0.12.0")
		}
	}))
	defer srv.Close()
	if got := probeServerVersion(t.Context(), srv.URL+"/base/"); got == nil || *got != "0.12.0" {
		t.Errorf("%v", got)
	}
	if got := probeServerVersion(t.Context(), srv.URL); got != nil {
		t.Errorf("no header, no version: %q", *got)
	}
	srv.Close()
	if got := probeServerVersion(t.Context(), srv.URL); got != nil {
		t.Errorf("no server, no version: %q", *got)
	}
	if !visibleASCII("0.12.0\t+build") || visibleASCII("0.12\x7f") || visibleASCII("0.12é") {
		t.Error("visibleASCII")
	}
}

// fakeGH is a gh that runs script, a shell script, and records the arguments of each call in
// args, one line per call.
func fakeGH(t *testing.T, script string) (gh, args string) {
	t.Helper()
	dir := t.TempDir()
	gh, args = filepath.Join(dir, "gh"), filepath.Join(dir, "args")
	text := "#!/bin/sh\nprintf '%s\\n' \"$*\" >> '" + args + "'\n" + script + "\n"
	if err := os.WriteFile(gh, []byte(text), 0o700); err != nil {
		t.Fatal(err)
	}
	return gh, args
}

func readGHArgs(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSuffix(string(b), "\n")
}

// releasedGH is a gh whose newest release is v0.13.0 and whose install.sh, at any ref, is
// installer.
func releasedGH(t *testing.T, installer string) (gh, args string) {
	t.Helper()
	return fakeGH(t, `case "$1" in
release) printf 'v0.13.0\n' ;;
api) `+installer+` ;;
esac`)
}

func TestTheLatestReleaseComesFromGH(t *testing.T) {
	gh, args := fakeGH(t, "printf '  v0.12.0\\n'")
	if got := (updater{gh: gh}).latestRelease(t.Context()); got == nil || *got != "v0.12.0" {
		t.Errorf("%v", got)
	}
	if got := readGHArgs(t, args); got != "release list --repo srcfl/myllra --limit 1 --exclude-drafts --exclude-pre-releases --json tagName --jq .[0].tagName" {
		t.Error(got)
	}
	for _, script := range []string{"printf '\\n'", "echo v0.12.0; exit 1", "echo null", "echo vunknown", "echo v1.2.3-bad/path"} {
		gh, _ := fakeGH(t, script)
		if got := (updater{gh: gh}).latestRelease(t.Context()); got != nil {
			t.Errorf("%s: %q", script, *got)
		}
	}
	if got := (updater{gh: filepath.Join(t.TempDir(), "gh")}).latestRelease(t.Context()); got != nil {
		t.Errorf("no gh: %q", *got)
	}
}

func TestUpdateCheckWithNoRelease(t *testing.T) {
	gh, _ := fakeGH(t, "echo null")
	for _, asJSON := range []bool{false, true} {
		r, out, errOut := testRun(nil, asJSON)
		_, err := (updater{gh: gh}).check(t.Context(), r)
		want := "Could not determine"
		if asJSON {
			want = "\"latest_release\":null"
		}
		if err != nil || errOut.Len() > 0 || !strings.Contains(out.String(), want) {
			t.Errorf("check: %q, %q, %v", out, errOut, err)
		}
	}
}

func TestReleaseLookupHonorsDeadline(t *testing.T) {
	gh, _ := fakeGH(t, "exec sleep 10")
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	_, err := (updater{gh: gh}).newestTag(ctx)
	if msg := failText(t, err); !strings.Contains(msg, "deadline exceeded") {
		t.Error(msg)
	}
}

func TestInstallPipesTheScriptToShWithItsFolderAndVersion(t *testing.T) {
	gh, args := releasedGH(t, `printf '%s\n' 'echo "dir=$MYLLRA_INSTALL_DIR version=${MYLLRA_VERSION-none}"' 'echo to-stderr >&2'`)
	u := updater{gh: gh, sh: "sh", executable: func() (string, error) { return "/opt/myllra/bin/myllra", nil }}
	r, out, errOut := testRun(nil, false)
	if _, err := u.install(t.Context(), r, ptr("v0.12.0")); err != nil {
		t.Fatal(err)
	}
	if out.String() != "dir=/opt/myllra/bin version=v0.12.0\n" || errOut.String() != "to-stderr\n" {
		t.Errorf("%q %q", out.String(), errOut.String())
	}
	// The script as the newest release has it, not as main has it now, whichever release is
	// installed.
	if got := readGHArgs(t, args); got != "release list --repo srcfl/myllra --limit 1 --exclude-drafts --exclude-pre-releases --json tagName --jq .[0].tagName\n"+
		"api repos/srcfl/myllra/contents/install.sh?ref=v0.13.0 -H Accept: application/vnd.github.raw" {
		t.Error(got)
	}

	// Without a version the installer picks the latest; without this program's path, the
	// folder is ~/.local/bin.
	u.executable = func() (string, error) { return "", os.ErrNotExist }
	r, out, _ = testRun(nil, false)
	r.Env = func(name string) (string, bool) { return map[string]string{"HOME": "/home/x"}[name], name == "HOME" }
	if _, err := u.install(t.Context(), r, nil); err != nil {
		t.Fatal(err)
	}
	if out.String() != "dir=/home/x/.local/bin version=none\n" {
		t.Errorf("%q", out.String())
	}
}

func TestInstallValidatesVersionBeforeGHAndEscapesBuildMetadata(t *testing.T) {
	gh, args := fakeGH(t, `case "$1" in
release) echo 'v1.2.3+build' ;;
api) echo 'exit 0' ;;
esac`)
	u := updater{gh: gh, sh: "sh", executable: os.Executable}
	r, _, _ := testRun(nil, false)
	for _, invalid := range []string{"", "1.2.*", "v1.2.3/other"} {
		if _, err := u.install(t.Context(), r, &invalid); err == nil || !strings.Contains(failText(t, err), "--version") {
			t.Errorf("version %q: %v", invalid, err)
		}
	}
	if _, err := os.Stat(args); !os.IsNotExist(err) {
		t.Fatal("looked up an invalid version")
	}
	if _, err := u.install(t.Context(), r, ptr("1.2.3")); err != nil {
		t.Fatal(err)
	}
	if got := readGHArgs(t, args); !strings.Contains(got, "install.sh?ref=v1.2.3%2Bbuild ") {
		t.Error(got)
	}
}

func TestInstallSaysWhatFailed(t *testing.T) {
	exe := func() (string, error) { return "/opt/myllra/myllra", nil }
	failing, _ := releasedGH(t, "echo '  HTTP 404: Not Found  ' >&2; exit 1")
	unlisted, _ := fakeGH(t, "echo '  HTTP 401: Bad credentials  ' >&2; exit 1")
	none, _ := fakeGH(t, "printf '\\n'")
	odd, _ := fakeGH(t, "printf 'v1?ref=main\\n'")
	exits, _ := releasedGH(t, "echo 'exit 3'")
	empty, _ := releasedGH(t, "echo ' '")
	missing := filepath.Join(t.TempDir(), "gh")
	for _, c := range []struct {
		u    updater
		want string
	}{
		{updater{gh: failing, sh: "sh", executable: exe}, "gh failed to fetch install.sh: HTTP 404: Not Found"},
		{updater{gh: unlisted, sh: "sh", executable: exe}, "gh failed to list the releases: HTTP 401: Bad credentials"},
		{updater{gh: empty, sh: "sh", executable: exe}, "gh returned an empty install.sh"},
		{updater{gh: none, sh: "sh", executable: exe}, `srcfl/myllra has no release to install from (gh gave the newest as "")`},
		{updater{gh: odd, sh: "sh", executable: exe}, `srcfl/myllra has no release to install from (gh gave the newest as "v1?ref=main")`},
		{updater{gh: missing, sh: "sh", executable: exe},
			"could not run gh to list the releases (No such file or directory (os error 2)); ensure GitHub CLI is installed"},
		{updater{gh: "myllra-test-no-such-gh", sh: "sh", executable: exe},
			"could not run gh to list the releases (No such file or directory (os error 2)); ensure GitHub CLI is installed"},
		{updater{gh: exits, sh: "sh", executable: exe}, "installer exited with exit status: 3"},
		{updater{gh: exits, sh: missing, executable: exe}, "could not start sh installer: No such file or directory (os error 2)"},
	} {
		r, out, _ := testRun(nil, false)
		_, err := c.u.install(t.Context(), r, nil)
		if got := failText(t, err); got != c.want || out.Len() > 0 {
			t.Errorf("%q, want %q (output %q)", got, c.want, out.String())
		}
	}
}

func TestExitTextIsRusts(t *testing.T) {
	for script, want := range map[string]string{
		"exit 0":         "exit status: 0",
		"exit 3":         "exit status: 3",
		"kill -KILL $$":  "signal: 9 (SIGKILL)",
		"kill -TERM $$":  "signal: 15 (SIGTERM)",
		"kill -USR1 $$":  "signal: 10 (SIGUSR1)",
		"exit 255":       "exit status: 255",
		"kill -WINCH $$": "exit status: 0", // ignored, so the shell ends as usual
	} {
		cmd := exec.Command("sh", "-c", script)
		_ = cmd.Run()
		got := exitText(cmd.ProcessState)
		if script == "kill -USR1 $$" && strings.HasPrefix(got, "signal: 30") {
			want = "signal: 30 (SIGUSR1)" // the number differs on macOS
		}
		if got != want {
			t.Errorf("%s: %q, want %q", script, got, want)
		}
	}
}
