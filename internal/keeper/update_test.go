package keeper

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/srcfl/myllra/internal/version"
)

// fakeUpdate records what the keeper asked of its updater.
type fakeUpdate struct {
	newest     string
	installErr error
	installed  string // the version the program says it is after the install
	installs   []string
	restarts   []string
}

func (f *fakeUpdate) updater() selfUpdater {
	return selfUpdater{
		newest: func(context.Context) (string, error) { return f.newest, nil },
		install: func(_ context.Context, exe string) error {
			f.installs = append(f.installs, exe)
			return f.installErr
		},
		versionOf: func(context.Context, string) (string, error) { return f.installed, nil },
		restart: func(exe string) error {
			f.restarts = append(f.restarts, exe)
			return nil
		},
	}
}

func updateTest(t *testing.T, f *fakeUpdate) *watchTest {
	t.Helper()
	wt := newWatchTest(t, "")
	wt.k.exe = "/opt/bin/myllra"
	wt.k.updater = f.updater()
	return wt
}

func TestTheKeeperInstallsANewerReleaseAndStartsAgainAsIt(t *testing.T) {
	f := &fakeUpdate{newest: "v99.0.0", installed: "99.0.0"}
	wt := updateTest(t, f)
	wt.k.updateTrouble = "an old trouble"
	if !wt.k.selfUpdate(context.Background()) {
		t.Fatal("did not look")
	}
	if strings.Join(f.installs, ",") != "/opt/bin/myllra" || strings.Join(f.restarts, ",") != "/opt/bin/myllra" {
		t.Fatalf("installs %q restarts %q", f.installs, f.restarts)
	}
	notes := wt.stderr.String()
	for _, want := range []string{
		"myllra keeper: v99.0.0 is out (this is v" + version.Version + "); installing it beside /opt/bin/myllra\n",
		"myllra keeper: starting again as myllra 99.0.0\n",
	} {
		if !strings.Contains(notes, want) {
			t.Errorf("no %q in %q", want, notes)
		}
	}
	// The state is saved before the process becomes the new program.
	if _, err := os.Stat(filepath.Join(wt.dir, "keeper.json")); err != nil {
		t.Fatal(err)
	}
}

func TestTheKeeperWaitsForItsWorkersBeforeItUpdates(t *testing.T) {
	f := &fakeUpdate{newest: "v99.0.0", installed: "99.0.0"}
	wt := updateTest(t, f)
	wt.k.running = 1
	if wt.k.selfUpdate(context.Background()) {
		t.Fatal("looked while a worker ran")
	}
	if len(f.installs) != 0 || len(f.restarts) != 0 {
		t.Fatalf("installs %q restarts %q", f.installs, f.restarts)
	}
}

func TestTheKeeperStaysWhenNoNewerReleaseIsOut(t *testing.T) {
	for _, newest := range []string{"v" + version.Version, "v0.1.0", ""} {
		f := &fakeUpdate{newest: newest}
		wt := updateTest(t, f)
		wt.k.updateTrouble = "an old trouble"
		if !wt.k.selfUpdate(context.Background()) {
			t.Fatal("did not look")
		}
		if len(f.installs) != 0 || len(f.restarts) != 0 || wt.k.updateTrouble != "" || wt.stderr.String() != "" {
			t.Fatalf("%q: installs %q restarts %q trouble %q notes %q", newest, f.installs, f.restarts, wt.k.updateTrouble, wt.stderr.String())
		}
	}
}

func TestAnUpdateThatDidNotInstallIsToldInTheDigest(t *testing.T) {
	for name, f := range map[string]*fakeUpdate{
		"installer failed": {newest: "v99.0.0", installErr: errors.New("fail: attestation failed; nothing was installed")},
		"still the old":    {newest: "v99.0.0", installed: version.Version},
	} {
		t.Run(name, func(t *testing.T) {
			wt := updateTest(t, f)
			wt.k.selfUpdate(context.Background())
			if len(f.restarts) != 0 {
				t.Fatalf("restarted into %q", f.restarts)
			}
			want := map[string]string{
				"installer failed": "v99.0.0 is out, and I could not install it: myllra update failed: fail: attestation failed; nothing was installed",
				"still the old":    "v99.0.0 is out, and I could not install it: after myllra update, /opt/bin/myllra still says it is " + version.Version,
			}[name]
			if wt.k.updateTrouble != want {
				t.Fatalf("got  %q\nwant %q", wt.k.updateTrouble, want)
			}
			p := period{since: at(9, 0), now: at(10, 0), updateTrouble: wt.k.updateTrouble}
			if line := "\n- I run myllra v" + version.Version + "; " + want + ".\n"; !strings.Contains(p.text(), line) {
				t.Fatalf("no %q in\n%s", line, p.text())
			}
		})
	}
	if p := (period{since: at(9, 0), now: at(10, 0)}); strings.Contains(p.text(), "I run myllra") {
		t.Fatal(p.text())
	}
}

func TestUpdatingIsOnWithoutASection(t *testing.T) {
	for text, want := range map[string]time.Duration{
		"agent = \"k\"\n": time.Hour,
		"agent = \"k\"\n[update]\nevery = \"2h\"\n":                  2 * time.Hour,
		"agent = \"k\"\n[update]\nenabled = false\n":                 0,
		"agent = \"k\"\n[update]\nenabled = true\n":                  time.Hour,
		"agent = \"k\"\n[update]\nenabled = false\nevery = \"5m\"\n": 0,
	} {
		cfg := loadTOML(t, text)
		every, ok := cfg.UpdateEvery()
		if every != want || ok != (want != 0) {
			t.Errorf("%q: %v %v", text, every, ok)
		}
		if got := newTiming(&cfg).updateEvery; got != want {
			t.Errorf("%q: timing %v", text, got)
		}
	}
	starter := loadTOML(t, StarterTOML())
	if every, ok := starter.UpdateEvery(); !ok || every != time.Hour {
		t.Fatal(every, ok)
	}
	for text, want := range map[string]string{
		"agent = \"k\"\n[update]\nenabled = \"yes\"\n": "invalid type: string \"yes\", expected a boolean",
		"agent = \"k\"\n[update]\nevery = \"soon\"\n":  "[update] every: ",
		"agent = \"k\"\n[update]\nwhen = 1\n":          "unknown field `when`, expected `enabled` or `every`",
	} {
		path := filepath.Join(t.TempDir(), "keeper.toml")
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadConfig(path); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: %v, want %q", text, err, want)
		}
	}
}

// A program that answers as myllra does: --version, and update failing as install.sh fails.
func TestTheRealUpdaterReadsTheProgramsVersionAndWhyAnInstallFailed(t *testing.T) {
	exe := filepath.Join(t.TempDir(), "myllra")
	script := "#!/bin/sh\ncase \"$1\" in\n" +
		"--version) echo 'myllra 1.2.3' ;;\n" +
		"update) echo 'downloading v1.2.4'; echo 'myllra install: attestation failed; nothing was installed' >&2; exit 1 ;;\n" +
		"esac\n"
	if err := os.WriteFile(exe, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	got, err := programVersion(context.Background(), exe)
	if err != nil || got != "1.2.3" {
		t.Fatalf("%q %v", got, err)
	}
	err = installRelease(context.Background(), exe)
	if err == nil || err.Error() != "myllra install: attestation failed; nothing was installed" {
		t.Fatal(err)
	}
	if _, err := programVersion(context.Background(), filepath.Join(t.TempDir(), "none")); err == nil ||
		!strings.Contains(err.Error(), "could not run ") {
		t.Fatal(err)
	}
}

// leavesChild writes a program that starts a process which holds its output for 30 seconds, and then
// goes on with the line then. The process is killed when the test ends.
func leavesChild(t *testing.T, then string) string {
	t.Helper()
	dir := t.TempDir()
	exe, childFile := filepath.Join(dir, "myllra"), filepath.Join(dir, "child")
	script := "#!/bin/sh\n/bin/sleep 30 &\necho $! > \"" + childFile + "\"\n" + then + "\n"
	if err := os.WriteFile(exe, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if b, err := os.ReadFile(childFile); err == nil {
			_ = exec.Command("kill", strings.TrimSpace(string(b))).Run()
		}
	})
	return exe
}

// myllra update runs sh, which runs gh. When a download hangs, the limit kills myllra update alone,
// and the keeper must not wait for what it left.
func TestAnUpdateThatHangsIsStoppedAtItsLimit(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	started := time.Now()
	err := installRelease(ctx, leavesChild(t, "wait"))
	if err == nil || err.Error() != "myllra update exited with signal: killed" {
		t.Errorf("%v", err)
	}
	if took := time.Since(started); took > ghWaitDelay+10*time.Second {
		t.Errorf("took %s", took)
	}
}

// An update that went well stays so when a process it left still holds its output.
func TestAnUpdateThatLeavesAProcessIsInstalled(t *testing.T) {
	started := time.Now()
	if err := installRelease(context.Background(), leavesChild(t, "exit 0")); err != nil {
		t.Errorf("%v", err)
	}
	if took := time.Since(started); took > ghWaitDelay+10*time.Second {
		t.Errorf("took %s", took)
	}
}
