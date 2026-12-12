//go:build unix

// Package installscript_test is tests/install_script.rs: install.sh, run for real against a
// stand-in for gh that serves releases from a folder. The "binaries" in those releases are small
// shell scripts, so they run on any machine, and a stand-in for uname lets one machine play all
// four. No server and no database.
package installscript_test

import (
	"bytes"
	"crypto/sha256"
	"crypto/sha512"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"unicode"

	"github.com/srcfl/myllra/internal/mcp"
)

var targets = []string{
	"aarch64-apple-darwin",
	"x86_64-apple-darwin",
	"x86_64-unknown-linux-musl",
	"aarch64-unknown-linux-musl",
}

// gh stands in for gh: release list prints $RELEASES/tags, and release download TAG copies the
// files that --pattern names from $RELEASES/TAG to --dir. Each call goes to $RELEASES/calls.
const gh = `#!/bin/sh
echo "$*" >> "$RELEASES/calls"
case "$1 $2" in
"release list")
    cat "$RELEASES/tags"
    ;;
"release download")
    tag=$3
    shift 3
    dir=
    files=
    while [ $# -gt 0 ]; do
        case "$1" in
        --dir) dir=$2 ;;
        --pattern) files="$files $2" ;;
        esac
        shift 2
    done
    for file in $files; do
        cp "$RELEASES/$tag/$file" "$dir/" || exit 1
    done
    ;;
"attestation verify")
    if [ "$3" = "--help" ]; then
        if [ "${ATTESTATION_UNSUPPORTED:-0}" = "1" ]; then
            echo "unknown command \"attestation\" for \"gh\"" >&2
            exit 1
        fi
        echo "Verify attestation"
        exit 0
    fi
    if [ "${ATTESTATION_FAIL:-0}" = "1" ]; then
        echo "attestation mismatch" >&2
        exit 1
    fi
    if [ "${ATTESTATION_UNAVAILABLE:-0}" = "1" ]; then
        echo "no attestations found for subject" >&2
        exit 1
    fi
    ;;
*)
    echo "the stand-in gh does not know: $*" >&2
    exit 1
    ;;
esac
`

// repoFile is the path of a file at the root of the checkout, which is two folders up from
// this package's, where go test runs it.
func repoFile(t *testing.T, name string) string {
	t.Helper()
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, "go.mod")); err != nil {
		t.Fatalf("%s is not the root of the checkout: %v", root, err)
	}
	return filepath.Join(root, name)
}

// machine is a home folder, a folder of releases and a folder of stand-ins that goes first on
// PATH, all in a folder of the test's own.
type machine struct {
	t    *testing.T
	root string
	path string
}

// newMachine is a machine that uname reports as os on arch, with the releases tags, newest
// first. Each release of this client holds all four files and their sums.
func newMachine(t *testing.T, os, arch string, tags ...string) *machine {
	t.Helper()
	m := &machine{t: t, root: t.TempDir()}
	m.path = filepath.Join(m.root, "bin") + ":/usr/bin:/bin"
	for _, dir := range []string{"bin", "home", "releases"} {
		m.mkdir(dir)
	}
	m.program("bin/gh", gh)
	m.program("bin/uname",
		fmt.Sprintf("#!/bin/sh\ncase \"$1\" in -s) echo %s ;; -m) echo %s ;; *) exit 1 ;; esac\n", os, arch))
	m.write("releases/tags", strings.Join(tags, "\n")+"\n")
	for _, tag := range tags {
		if version, ok := strings.CutPrefix(tag, "v"); ok {
			m.release(version)
		}
	}
	return m
}

// at is the path of name under the machine's root.
func (m *machine) at(name string) string { return filepath.Join(m.root, name) }

func (m *machine) mkdir(name string) {
	m.t.Helper()
	if err := os.MkdirAll(m.at(name), 0o755); err != nil {
		m.t.Fatal(err)
	}
}

// write writes a file under the machine's root, and the folders it is in.
func (m *machine) write(name, text string) {
	m.t.Helper()
	m.mkdir(filepath.Dir(name))
	if err := os.WriteFile(m.at(name), []byte(text), 0o644); err != nil {
		m.t.Fatal(err)
	}
}

// program writes an executable file under the machine's root.
func (m *machine) program(name, text string) {
	m.t.Helper()
	m.write(name, text)
	if err := os.Chmod(m.at(name), 0o755); err != nil {
		m.t.Fatal(err)
	}
}

// release is the release v<version>: four files that each print their version and target, plus
// SHA256SUMS and SHA512SUMS.
func (m *machine) release(version string) { m.releaseNamed(version, "myllra") }

// releaseNamed is release with the files named <name>-<version>-<target>: releases from before
// the rename call them myller-.
func (m *machine) releaseNamed(version, program string) {
	m.t.Helper()
	dir := filepath.Join("releases", "v"+version)
	if err := os.RemoveAll(m.at(dir)); err != nil {
		m.t.Fatal(err)
	}
	var sums256, sums512 strings.Builder
	for _, target := range targets {
		name := fmt.Sprintf("%s-%s-%s", program, version, target)
		text := fmt.Sprintf("#!/bin/sh\necho \"%s %s\"\n# %s\n", program, version, target)
		m.write(filepath.Join(dir, name), text)
		fmt.Fprintf(&sums256, "%x  %s\n", sha256.Sum256([]byte(text)), name)
		fmt.Fprintf(&sums512, "%x  %s\n", sha512.Sum512([]byte(text)), name)
	}
	m.write(filepath.Join(dir, "SHA256SUMS"), sums256.String())
	m.write(filepath.Join(dir, "SHA512SUMS"), sums512.String())
}

func (m *machine) home() string { return m.at("home") }

func (m *machine) installed() string { return filepath.Join(m.home(), ".local/bin/myllra") }

func (m *machine) calls() string {
	text, _ := os.ReadFile(m.at("releases/calls"))
	return string(text)
}

// install runs install.sh with a clean environment, plus vars, each NAME=value.
func (m *machine) install(vars ...string) run {
	m.t.Helper()
	cmd := exec.Command("/bin/sh", repoFile(m.t, "install.sh"))
	cmd.Env = append([]string{"PATH=" + m.path, "HOME=" + m.home(), "RELEASES=" + m.at("releases")}, vars...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	var exit *exec.ExitError
	if err != nil && !errors.As(err, &exit) {
		m.t.Fatalf("run install.sh: %v", err)
	}
	return run{code: cmd.ProcessState.ExitCode(), stdout: stdout.String(), stderr: stderr.String()}
}

// run is what a run of install.sh left behind.
type run struct {
	code           int
	stdout, stderr string
}

func (r run) ok(t *testing.T) run {
	t.Helper()
	if r.code != 0 {
		t.Fatalf("install.sh failed\nstdout: %s\nstderr: %s", r.stdout, r.stderr)
	}
	return r
}

// failure is the one line a failure writes, without the "install: " it starts with.
func (r run) failure(t *testing.T) string {
	t.Helper()
	if r.code != 1 {
		t.Fatalf("install.sh exited %d, want 1\nstdout: %s", r.code, r.stdout)
	}
	line, ok := strings.CutPrefix(r.stderr, "install: ")
	if !ok {
		t.Fatalf("stderr does not start with \"install: \": %s", r.stderr)
	}
	return strings.TrimRightFunc(line, unicode.IsSpace)
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func isFile(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular()
}

// install_script.rs each_machine_gets_the_file_built_for_it
func TestEachMachineGetsTheFileBuiltForIt(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ os, arch, target string }{
		{"Darwin", "arm64", "aarch64-apple-darwin"},
		{"Darwin", "x86_64", "x86_64-apple-darwin"},
		{"Linux", "x86_64", "x86_64-unknown-linux-musl"},
		{"Linux", "aarch64", "aarch64-unknown-linux-musl"},
	} {
		m := newMachine(t, c.os, c.arch, "v0.3.0")
		m.install().ok(t)
		text, err := os.ReadFile(m.installed())
		if err != nil {
			t.Fatal(err)
		}
		if !strings.HasSuffix(string(text), "# "+c.target+"\n") {
			t.Errorf("%s %s: %s", c.os, c.arch, text)
		}
		info, err := os.Stat(m.installed())
		if err != nil {
			t.Fatal(err)
		}
		if mode := info.Mode().Perm(); mode != 0o755 {
			t.Errorf("%s %s: mode %o", c.os, c.arch, mode)
		}
	}
}

// install_script.rs the_newest_release_is_installed
func TestTheNewestReleaseIsInstalled(t *testing.T) {
	t.Parallel()
	m := newMachine(t, "Linux", "x86_64", "v0.3.0", "v0.2.0")
	out := m.install().ok(t).stdout
	if !strings.HasPrefix(out, "Installed myllra 0.3.0 at ") || !strings.Contains(out, "from the release v0.3.0.") {
		t.Fatal(out)
	}
	if calls := m.calls(); !strings.Contains(calls, "release download v0.3.0 --repo srcfl/myllra ") {
		t.Fatal(calls)
	}
}

// install_script.rs myllra_version_picks_a_release_with_or_without_the_v
func TestMyllraVersionPicksAReleaseWithOrWithoutTheV(t *testing.T) {
	t.Parallel()
	for _, version := range []string{"0.2.0", "v0.2.0"} {
		m := newMachine(t, "Darwin", "arm64", "v0.3.0", "v0.2.0")
		out := m.install("MYLLRA_VERSION=" + version).ok(t).stdout
		if !strings.HasPrefix(out, "Installed myllra 0.2.0 at ") {
			t.Fatal(out)
		}
		if calls := m.calls(); strings.Contains(calls, "release list") {
			t.Fatal(calls)
		}
	}
}

// install_script.rs myllra_install_dir_picks_the_folder
func TestMyllraInstallDirPicksTheFolder(t *testing.T) {
	t.Parallel()
	m := newMachine(t, "Darwin", "arm64", "v0.3.0")
	dir := m.at("elsewhere/bin")
	m.install("MYLLRA_INSTALL_DIR=" + dir).ok(t)
	if !isFile(filepath.Join(dir, "myllra")) {
		t.Fatal("nothing in MYLLRA_INSTALL_DIR")
	}
	if exists(m.installed()) {
		t.Fatal("it installed in ~/.local/bin as well")
	}
}

func TestBrokenReleaseKeepsTheInstalledCommands(t *testing.T) {
	t.Parallel()
	m := newMachine(t, "Linux", "x86_64", "v0.4.0")
	m.install().ok(t)
	name := "myllra-0.4.0-x86_64-unknown-linux-musl"
	broken := "#!/bin/sh\nexit 1\n"
	m.write("releases/v0.4.0/"+name, broken)
	m.write("releases/v0.4.0/SHA256SUMS", fmt.Sprintf("%x  %s\n", sha256.Sum256([]byte(broken)), name))
	m.write("releases/v0.4.0/SHA512SUMS", fmt.Sprintf("%x  %s\n", sha512.Sum512([]byte(broken)), name))
	if msg := m.install().failure(t); !strings.Contains(msg, "does not run") {
		t.Fatal(msg)
	}
	dir := filepath.Dir(m.installed())
	for _, cmd := range []string{"myllra", "myller"} {
		out, err := exec.Command(filepath.Join(dir, cmd), "--version").Output()
		if err != nil || string(out) != "myllra 0.4.0\n" {
			t.Errorf("%s after failed update: %q, %v", cmd, out, err)
		}
	}
	if files, err := os.ReadDir(dir); err != nil || len(files) != 2 {
		t.Errorf("install folder after failure: %v, %v", files, err)
	}
}

func TestInstallLeavesUnrelatedFilesAlone(t *testing.T) {
	t.Parallel()
	m := newMachine(t, "Linux", "x86_64", "v0.4.0")
	m.write("home/.local/bin/myller.new", "keep")
	if err := os.Symlink("myller.new", m.installed()+".new"); err != nil {
		t.Fatal(err)
	}
	m.install().ok(t)
	if link, err := os.Readlink(m.installed() + ".new"); err != nil || link != "myller.new" {
		t.Errorf("myllra.new: %q, %v", link, err)
	}
	if b, err := os.ReadFile(m.at("home/.local/bin/myller.new")); err != nil || string(b) != "keep" {
		t.Errorf("myller.new: %q, %v", b, err)
	}
}

func TestInstallRefusesDirectoryTargets(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"myllra", "myller"} {
		m := newMachine(t, "Linux", "x86_64", "v0.4.0")
		m.mkdir("home/.local/bin/" + name)
		if msg := m.install().failure(t); !strings.Contains(msg, "directory") {
			t.Fatal(msg)
		}
		if files, err := os.ReadDir(filepath.Dir(m.installed())); err != nil || len(files) != 1 {
			t.Errorf("install folder after failure: %v, %v", files, err)
		}
	}
}

func TestInvalidVersionIsRejectedBeforeDownload(t *testing.T) {
	t.Parallel()
	for _, version := range []string{"v", "v0.4.*", "0.4.0/subdir", "0.4.0\n"} {
		m := newMachine(t, "Linux", "x86_64", "v0.4.0")
		if msg := m.install("MYLLRA_VERSION=" + version).failure(t); !strings.Contains(msg, "version") || m.calls() != "" {
			t.Errorf("version %q: %s, calls %q", version, msg, m.calls())
		}
	}
}

// install_script.rs the_old_name_links_to_the_new_file
func TestTheOldNameLinksToTheNewFile(t *testing.T) {
	t.Parallel()
	m := newMachine(t, "Linux", "x86_64", "v0.4.0")
	old := filepath.Join(m.home(), ".local/bin/myller")
	m.write("home/.local/bin/myller", "#!/bin/sh\necho \"myller 0.3.1\"\n")
	m.install().ok(t)
	if link, err := os.Readlink(old); err != nil || link != "myllra" {
		t.Fatalf("myller links to %q (%v), want myllra", link, err)
	}
	said, err := exec.Command(old, "--version").Output()
	if err != nil {
		t.Fatal(err)
	}
	if string(said) != "myllra 0.4.0\n" {
		t.Fatalf("myller --version says %q", said)
	}
}

// install_script.rs myller_update_from_before_the_rename_still_installs
func TestMyllerUpdateFromBeforeTheRenameStillInstalls(t *testing.T) {
	t.Parallel()
	// myller update in v0.3.x sets MYLLER_INSTALL_DIR and MYLLER_VERSION.
	m := newMachine(t, "Darwin", "arm64", "v0.4.0", "v0.3.1")
	dir := m.at("old/bin")
	out := m.install("MYLLER_INSTALL_DIR="+dir, "MYLLER_VERSION=0.4.0").ok(t).stdout
	if !isFile(filepath.Join(dir, "myllra")) {
		t.Fatal(out)
	}
	if !exists(filepath.Join(dir, "myller")) {
		t.Fatal("no myller beside it")
	}
	if !strings.HasPrefix(out, "Installed myllra 0.4.0 at ") {
		t.Fatal(out)
	}
}

// install_script.rs a_release_from_before_the_rename_still_installs
func TestAReleaseFromBeforeTheRenameStillInstalls(t *testing.T) {
	t.Parallel()
	m := newMachine(t, "Linux", "aarch64", "v0.3.1")
	m.releaseNamed("0.3.1", "myller")
	out := m.install().ok(t).stdout
	if !strings.HasPrefix(out, "Installed myller 0.3.1 at ") {
		t.Fatal(out)
	}
	if !isFile(m.installed()) {
		t.Fatal("nothing installed")
	}
}

// install_script.rs a_file_with_the_wrong_sum_is_not_installed
func TestAFileWithTheWrongSumIsNotInstalled(t *testing.T) {
	t.Parallel()
	m := newMachine(t, "Linux", "aarch64", "v0.3.0")
	m.write("releases/v0.3.0/myllra-0.3.0-aarch64-unknown-linux-musl", "#!/bin/sh\necho tampered\n")
	got := m.install().failure(t)
	want := "myllra-0.3.0-aarch64-unknown-linux-musl does not have the SHA-256 sum that SHA256SUMS " +
		"gives it; nothing was installed"
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
	if exists(m.installed()) {
		t.Fatal("it was installed")
	}
}

// install_script.rs a_file_that_the_sums_do_not_list_is_not_installed
func TestAFileThatTheSumsDoNotListIsNotInstalled(t *testing.T) {
	t.Parallel()
	m := newMachine(t, "Linux", "x86_64", "v0.3.0")
	m.write("releases/v0.3.0/SHA256SUMS", "")
	r := m.install()
	if !strings.Contains(r.failure(t), "does not list") {
		t.Fatal(r.stderr)
	}
	if exists(m.installed()) {
		t.Fatal("it was installed")
	}
}

// install_script.rs it_says_so_when_there_is_no_release_yet
func TestItSaysSoWhenThereIsNoReleaseYet(t *testing.T) {
	t.Parallel()
	m := newMachine(t, "Darwin", "arm64")
	if got, want := m.install().failure(t), "srcfl/myllra has no release of this myllra yet (no tag v*)"; got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

// install_script.rs it_says_so_when_there_is_no_file_for_the_machine
func TestItSaysSoWhenThereIsNoFileForTheMachine(t *testing.T) {
	t.Parallel()
	m := newMachine(t, "FreeBSD", "amd64", "v0.3.0")
	if got := m.install().failure(t); !strings.HasPrefix(got, "there is no myllra for FreeBSD;") {
		t.Fatal(got)
	}
	m = newMachine(t, "Linux", "riscv64", "v0.3.0")
	if got := m.install().failure(t); !strings.HasPrefix(got, "there is no myllra for riscv64;") {
		t.Fatal(got)
	}
	if calls := m.calls(); calls != "" {
		t.Fatalf("it asked gh before it knew the machine: %s", calls)
	}
}

// install_script.rs it_says_how_to_sign_in_until_there_is_a_config_file
func TestItSaysHowToSignInUntilThereIsAConfigFile(t *testing.T) {
	t.Parallel()
	m := newMachine(t, "Darwin", "arm64", "v0.3.0")
	if out := m.install().ok(t).stdout; !strings.Contains(out, "pbpaste | myllra login --url https://sourceful.myllra.io") {
		t.Fatal(out)
	}

	m.write("home/.config/myllra/config.toml", "url = \"https://sourceful.myllra.io\"\n")
	if out := m.install().ok(t).stdout; strings.Contains(out, "myllra login") {
		t.Fatal(out)
	}
}

// install_script.rs it_says_when_the_folder_is_not_on_the_path
func TestItSaysWhenTheFolderIsNotOnThePath(t *testing.T) {
	t.Parallel()
	m := newMachine(t, "Darwin", "arm64", "v0.3.0")
	if out := m.install().ok(t).stdout; !strings.Contains(out, "is not on your PATH") {
		t.Fatal(out)
	}

	path := filepath.Join(m.home(), ".local/bin") + ":" + m.path
	out := m.install("PATH=" + path).ok(t).stdout
	if strings.Contains(out, "PATH") || strings.Contains(out, "another myllra") {
		t.Fatal(out)
	}
}

// install_script.rs it_says_when_another_myllra_comes_first
func TestItSaysWhenAnotherMyllraComesFirst(t *testing.T) {
	t.Parallel()
	m := newMachine(t, "Darwin", "arm64", "v0.3.0")
	m.program("old/bin/myllra", "#!/bin/sh\n[ \"$1\" = --version ] && echo \"myllra 0.1.0\"\n")
	old := m.at("old/bin")
	out := m.install("PATH=" + old + ":" + m.path).ok(t).stdout
	if !strings.Contains(out, "another myllra first: "+old+"/myllra\n") {
		t.Fatal(out)
	}
	if !strings.Contains(out, "Delete that one, or put "+m.home()+"/.local/bin\nbefore its folder on your PATH.\n") {
		t.Fatal(out)
	}
}

// install_script.rs the_readme_the_script_and_the_mcp_instructions_give_the_same_line
func TestTheReadmeTheScriptAndTheMCPInstructionsGiveTheSameLine(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"README.md", "install.sh"} {
		text, err := os.ReadFile(repoFile(t, name))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(text), mcp.InstallLine) {
			t.Errorf("%s does not give the line %s", name, mcp.InstallLine)
		}
	}
	if !strings.Contains(mcp.Instructions, "`"+mcp.InstallLine+"`") {
		t.Errorf("the MCP instructions do not give the line %s", mcp.InstallLine)
	}
}

// install_script.rs sha512_tamper_and_attestation_failures_abort_install
func TestSHA512TamperAndAttestationFailuresAbortInstall(t *testing.T) {
	t.Parallel()
	m := newMachine(t, "Linux", "x86_64", "v0.3.0")
	m.write("releases/v0.3.0/SHA512SUMS", "0000  myllra-0.3.0-x86_64-unknown-linux-musl\n")
	r := m.install()
	if !strings.Contains(r.failure(t), "does not have the SHA-512 sum") {
		t.Fatal(r.stderr)
	}
	if exists(m.installed()) {
		t.Fatal("it was installed")
	}

	m = newMachine(t, "Linux", "x86_64", "v0.3.0")
	r = m.install("ATTESTATION_FAIL=1")
	if !strings.Contains(r.failure(t), "build provenance attestation failed") {
		t.Fatal(r.stderr)
	}
	if exists(m.installed()) {
		t.Fatal("it was installed")
	}

	m.install("ATTESTATION_FAIL=1", "MYLLRA_SKIP_ATTESTATION=1").ok(t)
	if !isFile(m.installed()) {
		t.Fatal("nothing installed")
	}
}

// install_script.rs releases_without_sha512sums_still_install_via_sha256_and_attestation
func TestReleasesWithoutSHA512SumsStillInstallViaSHA256AndAttestation(t *testing.T) {
	t.Parallel()
	m := newMachine(t, "Darwin", "arm64", "v0.3.0")
	if err := os.Remove(m.at("releases/v0.3.0/SHA512SUMS")); err != nil {
		t.Fatal(err)
	}
	m.install().ok(t)
	if !isFile(m.installed()) {
		t.Fatal("nothing installed")
	}
}

// A file without a build attestation, or a gh that cannot check one, is not installed: the
// checksums come from the same release as the file, so only the attestation tells a release
// GitHub built from one swapped by hand. MYLLRA_SKIP_ATTESTATION=1 installs it anyway, and says so.
func TestMissingAttestationFailsUnlessSkipped(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ env, says string }{
		{"ATTESTATION_UNAVAILABLE=1", "build provenance attestation failed"},
		{"ATTESTATION_UNSUPPORTED=1", "this gh cannot check build attestations"},
	} {
		m := newMachine(t, "Linux", "x86_64", "v0.3.0")
		r := m.install(c.env)
		if !strings.Contains(r.failure(t), c.says) || !strings.Contains(r.stderr, "MYLLRA_SKIP_ATTESTATION=1") {
			t.Fatalf("%s: %s", c.env, r.stderr)
		}
		if exists(m.installed()) {
			t.Fatalf("%s: it was installed", c.env)
		}

		r = m.install(c.env, "MYLLRA_SKIP_ATTESTATION=1").ok(t)
		if !strings.Contains(r.stderr, "without the build provenance check") {
			t.Fatalf("%s skipped: %s", c.env, r.stderr)
		}
		if !isFile(m.installed()) {
			t.Fatalf("%s skipped: nothing installed", c.env)
		}
	}
}
