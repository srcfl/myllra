package svcunit

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"

	"github.com/srcfl/myllra/internal/cli/cmdenv"
)

// unlessStubbed runs fn, and skips the test when fn reaches code another unit has not ported yet
// (a "not ported" panic). Once every unit is in, nothing skips.
func unlessStubbed(t *testing.T, fn func()) {
	t.Helper()
	defer func() {
		if p := recover(); p != nil {
			if text, ok := p.(string); ok && strings.HasPrefix(text, "not ported") {
				t.Skip(text)
			}
			panic(p)
		}
	}()
	fn()
}

// gold is testdata/rust_gold.json: what the Rust build's own functions, copied verbatim into a
// small program, gave for the same input.
type gold struct {
	Plist     string       `json:"plist"`
	Unit      string       `json:"unit"`
	PlistBare string       `json:"plist_bare"`
	UnitBare  string       `json:"unit_bare"`
	PathNone  string       `json:"path_none"`
	Labels    [][2]*string `json:"labels"`
}

func readGold(t *testing.T) gold {
	t.Helper()
	raw, err := os.ReadFile("testdata/rust_gold.json")
	if err != nil {
		t.Fatal(err)
	}
	var g gold
	if err := json.Unmarshal(raw, &g); err != nil {
		t.Fatal(err)
	}
	return g
}

func ptr(s string) *string { return &s }

// goldSpec is the spec the oracle rendered.
func goldSpec() Spec {
	return Spec{
		Label:       "dev.sourceful.myllra.bridge",
		Description: "Myllra local bridge daemon",
		BinaryPath:  "/Users/fredde/.local/bin/myllra",
		Args: []string{"bridge", "run", "--config", "/Users/fredde/.config/myllra/bridge&1 \"q\".toml",
			`it's <b>\x</b>`},
		LogDir:       "/Users/fredde/.local/state/myllra/",
		LogName:      "bridge",
		Home:         "/Users/fredde",
		PathEnv:      BuildServicePathEnv("/Users/fredde/", ptr("/usr/local/bin::/custom/bin:/usr/bin:/custom/bin")),
		MyllraConfig: ptr("/Users/fredde/.config/myllra/config.toml"),
	}
}

func TestServiceFilesAreTheRustBuildsByteForByte(t *testing.T) {
	g := readGold(t)
	spec := goldSpec()
	if got := RenderLaunchdPlist(&spec); got != g.Plist {
		t.Errorf("plist:\n%s\nwant:\n%s", got, g.Plist)
	}
	if got := RenderSystemdUnit(&spec); got != g.Unit {
		t.Errorf("unit:\n%s\nwant:\n%s", got, g.Unit)
	}
	spec.MyllraConfig, spec.Args, spec.LogDir = nil, nil, ""
	if got := RenderLaunchdPlist(&spec); got != g.PlistBare {
		t.Errorf("bare plist:\n%s\nwant:\n%s", got, g.PlistBare)
	}
	if got := RenderSystemdUnit(&spec); got != g.UnitBare {
		t.Errorf("bare unit:\n%s\nwant:\n%s", got, g.UnitBare)
	}
	if got := BuildServicePathEnv("/h", nil); got != g.PathNone {
		t.Errorf("PATH %q, want %q", got, g.PathNone)
	}
}

// launchd_plist_and_systemd_unit_render_cleanly_with_escaping
func TestLaunchdPlistAndSystemdUnitRenderCleanlyWithEscaping(t *testing.T) {
	spec := Spec{
		Label:        "dev.sourceful.myllra.bridge",
		Description:  "Myllra local bridge daemon",
		BinaryPath:   "/Users/fredde/.local/bin/myllra",
		Args:         []string{"bridge", "run", "--config", "/Users/fredde/.config/myllra/bridge&1 \"q\".toml"},
		LogDir:       "/Users/fredde/.local/state/myllra",
		LogName:      "bridge",
		Home:         "/Users/fredde",
		PathEnv:      BuildServicePathEnv("/Users/fredde", ptr("/usr/local/bin:/custom/bin")),
		MyllraConfig: ptr("/Users/fredde/.config/myllra/config.toml"),
	}

	plist := RenderLaunchdPlist(&spec)
	for _, want := range []string{
		"<string>dev.sourceful.myllra.bridge</string>",
		"    <string>/Users/fredde/.local/bin/myllra</string>\n    <string>bridge</string>\n    <string>run</string>\n    <string>--config</string>\n",
		"bridge&amp;1 &quot;q&quot;.toml",
		"<key>KeepAlive</key>",
		"<key>MYLLRA_CONFIG</key>",
		"/Users/fredde/.local/state/myllra/bridge.stdout.log",
		"/opt/homebrew/bin",
		"/custom/bin",
	} {
		if !strings.Contains(plist, want) {
			t.Errorf("the plist has no %q:\n%s", want, plist)
		}
	}

	unit := RenderSystemdUnit(&spec)
	for _, want := range []string{
		"ExecStart=\"/Users/fredde/.local/bin/myllra\" \"bridge\" \"run\" \"--config\" \"/Users/fredde/.config/myllra/bridge&1 \\\"q\\\".toml\"\n",
		"Description=Myllra local bridge daemon (dev.sourceful.myllra.bridge)",
		"Restart=on-failure",
		"Environment=\"MYLLRA_CONFIG=/Users/fredde/.config/myllra/config.toml\"",
	} {
		if !strings.Contains(unit, want) {
			t.Errorf("the unit has no %q:\n%s", want, unit)
		}
	}
}

func TestThePathHasTheDefaultsFirstAndEachEntryOnce(t *testing.T) {
	got := BuildServicePathEnv("/home/a", ptr("/usr/bin:/home/a/.local/bin::/x:/x:/y"))
	want := "/home/a/.local/bin:/opt/homebrew/bin:/usr/local/bin:/usr/bin:/bin:/x:/y"
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

// label_validation_rejects_traversal_and_spaces
func TestLabelValidationRejectsTraversalAndSpaces(t *testing.T) {
	for _, ok := range []string{"dev.sourceful.myllra.bridge", "myllra-bridge_1"} {
		if err := ValidateLabel(ok); err != nil {
			t.Errorf("%q: %v", ok, err)
		}
	}
	if label, err := LabelOr(ptr(" my-label "), "x"); err != nil || label != "my-label" {
		t.Errorf("a label is trimmed: %q, %v", label, err)
	}
	if label, err := LabelOr(nil, "dflt"); err != nil || label != "dflt" {
		t.Errorf("the default: %q, %v", label, err)
	}
	if err := ValidateLabel(""); err == nil {
		t.Error("an empty label passed")
	}
	unlessStubbed(t, func() {
		for _, bad := range []string{"../escape", ".hidden", "-dash", "has space"} {
			if err := ValidateLabel(bad); err == nil {
				t.Errorf("%q passed", bad)
			}
		}
		if _, err := LabelOr(ptr("a b"), "x"); err == nil {
			t.Error(`"a b" passed`)
		}
	})
}

func TestLabelErrorsAreTheRustBuilds(t *testing.T) {
	g := readGold(t)
	unlessStubbed(t, func() {
		for _, c := range g.Labels {
			err := ValidateLabel(*c[0])
			switch {
			case c[1] == nil && err != nil:
				t.Errorf("%q: %v", *c[0], err)
			case c[1] != nil && (err == nil || err.Error() != *c[1]):
				t.Errorf("%q: %v, want %q", *c[0], err, *c[1])
			}
			if _, ok := err.(*cmdenv.Fail); err != nil && !ok {
				t.Errorf("%q: %T is no Fail", *c[0], err)
			}
		}
	})
}

func TestJoinIsRustsPathJoin(t *testing.T) {
	for _, c := range [][3]string{
		{"/a", "b", "/a/b"},
		{"/a/", "b", "/a/b"},
		{"", "b", "b"},
		{"/a", "./b", "/a/./b"},
		{"/a", "../b", "/a/../b"},
		{"/a", "/b", "/b"},
		{"/a", "", "/a/"},
	} {
		if got := join(c[0], c[1]); got != c[2] {
			t.Errorf("join(%q, %q) = %q, want %q", c[0], c[1], got, c[2])
		}
	}
}

func TestAbsolutizeKeepsAPathAsWrittenAgainstTheWorkingFolder(t *testing.T) {
	env := func(string) (string, bool) { return "", false }
	if got, err := Absolutize("/etc/x.toml", env); err != nil || got != "/etc/x.toml" {
		t.Fatalf("%q, %v", got, err)
	}
	dir := t.TempDir()
	real, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	// Through a link, as a shell's PWD would have it: the path names the folder as the system
	// does, not as $PWD spells it.
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	t.Chdir(link)
	t.Setenv("PWD", link)
	got, err := Absolutize("./keeper.toml", env)
	if err != nil {
		t.Fatal(err)
	}
	if want := real + "/./keeper.toml"; got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestForThisBinaryTakesHomePathAndConfigFromTheEnvironment(t *testing.T) {
	t.Chdir(t.TempDir())
	cwd, err := syscall.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	vars := map[string]string{"HOME": "/home/a", "PATH": "/custom:/usr/bin", "MYLLER_CONFIG": "cfg/config.toml"}
	env := func(name string) (string, bool) { v, ok := vars[name]; return v, ok }
	spec, err := ForThisBinary(env, "myllra-keeper", "Myllra keeper", []string{"keeper", "run"}, "/home/a/.local/state/myllra", "keeper")
	if err != nil {
		t.Fatal(err)
	}
	exe, _ := os.Executable()
	want := Spec{
		Label:        "myllra-keeper",
		Description:  "Myllra keeper",
		BinaryPath:   exe,
		Args:         []string{"keeper", "run"},
		LogDir:       "/home/a/.local/state/myllra",
		LogName:      "keeper",
		Home:         "/home/a",
		PathEnv:      "/home/a/.local/bin:/opt/homebrew/bin:/usr/local/bin:/usr/bin:/bin:/custom",
		MyllraConfig: ptr(cwd + "/cfg/config.toml"),
	}
	if !reflect.DeepEqual(spec, want) {
		t.Fatalf("got %+v\nwant %+v", spec, want)
	}

	vars = map[string]string{"HOME": ""}
	_, err = ForThisBinary(env, "x", "x", nil, "/l", "x")
	if err == nil || err.Error() != "HOME must be set to install a user service" {
		t.Fatalf("%v", err)
	}
}

// ---- install and uninstall, with the service manager replaced ----

// call is one program a manager ran.
type call []string

// fakePrograms answers each program with the next of its outcomes, and records what ran.
type fakePrograms struct {
	calls    []call
	outcomes map[string][]ran
}

func (f *fakePrograms) run(name string, args ...string) (ran, error) {
	f.calls = append(f.calls, append(call{name}, args...))
	key := name + " " + strings.Join(args, " ")
	for prefix, list := range f.outcomes {
		if strings.HasPrefix(key, prefix) && len(list) > 0 {
			f.outcomes[prefix] = list[1:]
			return list[0], nil
		}
	}
	return ran{ok: true, status: "exit status: 0"}, nil
}

func testRun(vars map[string]string, json bool) (*cmdenv.Run, *bytes.Buffer, *bytes.Buffer) {
	var out, errOut bytes.Buffer
	return &cmdenv.Run{
		Global: cmdenv.Global{JSON: json},
		Env:    func(name string) (string, bool) { v, ok := vars[name]; return v, ok },
		Stdout: &out,
		Stderr: &errOut,
	}, &out, &errOut
}

func TestADryRunPrintsTheFileAndTouchesNothing(t *testing.T) {
	home := t.TempDir()
	spec := goldSpec()
	spec.Home = home
	fake := &fakePrograms{}
	m := systemd{run: fake.run}

	r, out, _ := testRun(nil, false)
	if err := install(r, m, &spec, true, false); err != nil {
		t.Fatal(err)
	}
	path := home + "/.config/systemd/user/dev.sourceful.myllra.bridge.service"
	if want := "# " + path + "\n" + RenderSystemdUnit(&spec); out.String() != want {
		t.Fatalf("got %q, want %q", out.String(), want)
	}

	r, out, _ = testRun(nil, true)
	if err := install(r, m, &spec, true, false); err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal(out.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	keys := `{"content":` // serde_json's json! sorts the keys
	if !strings.HasPrefix(out.String(), keys) || !strings.Contains(out.String(), `,"label":"dev.sourceful.myllra.bridge","loaded":false,"service_path":"`+path+`"}`+"\n") {
		t.Fatalf("%s", out)
	}
	if got["content"] != RenderSystemdUnit(&spec) {
		t.Fatalf("content %q", got["content"])
	}
	if len(fake.calls) != 0 {
		t.Fatalf("ran %v", fake.calls)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("a dry run wrote %s: %v", path, err)
	}
}

func TestInstallWritesThePrivateFileMakesTheLogFolderAndLoads(t *testing.T) {
	home := t.TempDir()
	spec := goldSpec()
	spec.Home = home
	spec.LogDir = home + "/.local/state/myllra"
	fake := &fakePrograms{}
	m := systemd{run: fake.run}
	r, out, _ := testRun(nil, false)
	unlessStubbed(t, func() {
		if err := install(r, m, &spec, false, false); err != nil {
			t.Fatal(err)
		}
	})
	path := home + "/.config/systemd/user/dev.sourceful.myllra.bridge.service"
	if want := "installed and started service dev.sourceful.myllra.bridge at " + path + "\n"; out.String() != want {
		t.Fatalf("got %q, want %q", out.String(), want)
	}
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("%v %v", info, err)
	}
	written, _ := os.ReadFile(path)
	if string(written) != RenderSystemdUnit(&spec) {
		t.Fatalf("%s", written)
	}
	if info, err := os.Stat(spec.LogDir); err != nil || !info.IsDir() || info.Mode().Perm() != 0o700 {
		t.Fatalf("log folder: %v %v", info, err)
	}
	if entries, _ := os.ReadDir(spec.LogDir); len(entries) != 0 {
		t.Fatalf("the sentinel stayed: %v", entries)
	}
	want := []call{{"systemctl", "--user", "daemon-reload"}, {"systemctl", "--user", "enable", "--now", "dev.sourceful.myllra.bridge.service"}}
	if !reflect.DeepEqual(fake.calls, want) {
		t.Fatalf("ran %v", fake.calls)
	}

	// --no-load writes and says so, and runs nothing; --json says loaded false.
	fake.calls = nil
	r, out, _ = testRun(nil, true)
	if err := install(r, m, &spec, false, true); err != nil {
		t.Fatal(err)
	}
	if want := `{"label":"dev.sourceful.myllra.bridge","loaded":false,"service_path":"` + path + "\"}\n"; out.String() != want {
		t.Fatalf("got %q, want %q", out.String(), want)
	}
	r, out, _ = testRun(nil, false)
	if err := install(r, m, &spec, false, true); err != nil {
		t.Fatal(err)
	}
	if want := "wrote service file dev.sourceful.myllra.bridge at " + path + " (--no-load)\n"; out.String() != want {
		t.Fatalf("got %q, want %q", out.String(), want)
	}
	if len(fake.calls) != 0 {
		t.Fatalf("ran %v", fake.calls)
	}
}

func TestUninstallUnloadsRemovesAndSaysWhetherItWasThere(t *testing.T) {
	home := t.TempDir()
	fake := &fakePrograms{}
	m := launchd{run: fake.run, uid: func() int { return 501 }}
	path := home + "/Library/LaunchAgents/dev.sourceful.myllra.keeper.plist"
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	vars := map[string]string{"HOME": home}

	r, out, _ := testRun(vars, false)
	if err := uninstall(r, m, "dev.sourceful.myllra.keeper", false); err != nil {
		t.Fatal(err)
	}
	if want := "uninstalled service dev.sourceful.myllra.keeper from " + path + "\n"; out.String() != want {
		t.Fatalf("got %q, want %q", out.String(), want)
	}
	if want := []call{{"launchctl", "bootout", "gui/501", path}}; !reflect.DeepEqual(fake.calls, want) {
		t.Fatalf("ran %v", fake.calls)
	}

	fake.calls = nil
	r, out, _ = testRun(vars, false)
	if err := uninstall(r, m, "dev.sourceful.myllra.keeper", true); err != nil {
		t.Fatal(err)
	}
	if want := "service dev.sourceful.myllra.keeper was not present at " + path + "\n"; out.String() != want {
		t.Fatalf("got %q, want %q", out.String(), want)
	}
	if len(fake.calls) != 0 {
		t.Fatalf("--no-unload ran %v", fake.calls)
	}

	r, out, _ = testRun(vars, true)
	if err := uninstall(r, m, "dev.sourceful.myllra.keeper", true); err != nil {
		t.Fatal(err)
	}
	if want := `{"label":"dev.sourceful.myllra.keeper","removed":false,"service_path":"` + path + "\"}\n"; out.String() != want {
		t.Fatalf("got %q, want %q", out.String(), want)
	}

	r, _, _ = testRun(map[string]string{}, false)
	if err := uninstall(r, m, "x", true); err == nil || err.Error() != "HOME must be set to uninstall a user service" {
		t.Fatalf("%v", err)
	}
}

func TestUninstallLeavesAFolderOfThatName(t *testing.T) {
	home := t.TempDir()
	m := systemd{run: (&fakePrograms{}).run}
	path := home + "/.config/systemd/user/x.service"
	if err := os.MkdirAll(path, 0o700); err != nil {
		t.Fatal(err)
	}
	r, _, _ := testRun(map[string]string{"HOME": home}, false)
	unlessStubbed(t, func() {
		err := uninstall(r, m, "x", true)
		if err == nil || !strings.HasPrefix(err.Error(), "could not remove service file "+path+": ") ||
			!strings.Contains(err.Error(), "(os error ") {
			t.Fatalf("%v", err)
		}
	})
	if _, err := os.Stat(path); err != nil {
		t.Fatal(err)
	}
}

func TestLaunchdReplacesTheServiceInTheUsersDomain(t *testing.T) {
	fake := &fakePrograms{}
	m := launchd{run: fake.run, uid: func() int { return 501 }}
	if err := m.load("l", "/h/l.plist"); err != nil {
		t.Fatal(err)
	}
	want := []call{{"launchctl", "bootout", "gui/501", "/h/l.plist"}, {"launchctl", "bootstrap", "gui/501", "/h/l.plist"}}
	if !reflect.DeepEqual(fake.calls, want) {
		t.Fatalf("ran %v", fake.calls)
	}

	fake = &fakePrograms{outcomes: map[string][]ran{
		"launchctl bootstrap": {{stderr: "Bootstrap failed: 5: Input/output error"}, {status: "exit status: 5"}},
	}}
	m.run = fake.run
	for _, want := range []string{
		"launchctl bootstrap gui/501 failed: Bootstrap failed: 5: Input/output error",
		"launchctl bootstrap gui/501 failed: exit status: 5",
	} {
		err := m.load("l", "/h/l.plist")
		if err == nil || err.Error() != want {
			t.Errorf("%v, want %q", err, want)
		}
	}
}

func TestSystemdSaysWhichStepFailed(t *testing.T) {
	fake := &fakePrograms{outcomes: map[string][]ran{
		"systemctl --user daemon-reload": {{status: "exit status: 1"}},
	}}
	m := systemd{run: fake.run}
	if err := m.load("k", "/p"); err == nil || err.Error() != "systemctl --user daemon-reload failed: " {
		t.Fatalf("%v", err)
	}
	fake.outcomes = map[string][]ran{"systemctl --user enable": {{stderr: "Unit k.service has a bad setting."}}}
	if err := m.load("k", "/p"); err == nil || err.Error() != "systemctl --user enable --now k.service failed: Unit k.service has a bad setting." {
		t.Fatalf("%v", err)
	}

	fake.calls = nil
	m.unload("k", "/p")
	want := []call{{"systemctl", "--user", "disable", "--now", "k.service"}, {"systemctl", "--user", "daemon-reload"}}
	if !reflect.DeepEqual(fake.calls, want) {
		t.Fatalf("ran %v", fake.calls)
	}
}

func TestAProgramEndsAsRustPrintsIt(t *testing.T) {
	got, err := runProgram("sh", "-c", "echo '  it broke  ' >&2; echo out; exit 3")
	if err != nil {
		t.Fatal(err)
	}
	if want := (ran{ok: false, stderr: "it broke", status: "exit status: 3"}); got != want {
		t.Fatalf("got %+v, want %+v", got, want)
	}
	got, err = runProgram("sh", "-c", "kill -TERM $$")
	if err != nil {
		t.Fatal(err)
	}
	if got.ok || got.status != "signal: 15 (SIGTERM)" {
		t.Fatalf("%+v", got)
	}
	if got, err := runProgram("true"); err != nil || !got.ok || got.status != "exit status: 0" {
		t.Fatalf("%+v %v", got, err)
	}
	unlessStubbed(t, func() {
		_, err := runProgram("myllra-no-such-program")
		if err == nil || err.Error() != "No such file or directory (os error 2)" {
			t.Fatalf("%v", err)
		}
	})
}

func TestTheServiceFileLivesWhereEachManagerLooks(t *testing.T) {
	if got := (launchd{}).file("/Users/a", "dev.x"); got != "/Users/a/Library/LaunchAgents/dev.x.plist" {
		t.Error(got)
	}
	if got := (systemd{}).file("/home/a/", "x"); got != "/home/a/.config/systemd/user/x.service" {
		t.Error(got)
	}
}
