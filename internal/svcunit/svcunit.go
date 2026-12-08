package svcunit

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"unicode"
	"unicode/utf8"

	"github.com/srcfl/myllra/internal/cli/cmdenv"
	"github.com/srcfl/myllra/internal/client"
	"github.com/srcfl/myllra/internal/jsonx"
	"github.com/srcfl/myllra/internal/rustcompat"
)

// A user background service (launchd on macOS, systemd --user on Linux) that keeps a myllra
// command running: myllra bridge run and myllra keeper run.
//
// The service file holds the command, HOME, PATH and MYLLRA_CONFIG, and nothing else: no key and
// no token. A worker's secrets come from a file of their own (package envfile).
//
// Refactor: the Rust build asked cfg!(target_os) in five places. Here the two service managers
// are two values of one interface, chosen once, and each runs its programs through a function a
// test can replace, so both are tested on any system.

// Spec is one service to install.
type Spec struct {
	Label string
	// Description is what runs, such as "Myllra keeper".
	Description string
	BinaryPath  string
	// Args are the arguments after the binary, such as keeper run --config /abs/keeper.toml.
	Args []string
	// LogDir is where launchd writes <LogName>.stdout.log and <LogName>.stderr.log.
	LogDir       string
	LogName      string
	Home         string
	PathEnv      string
	MyllraConfig *string
}

// ValidateLabel checks a service label: ASCII letters, digits, '.', '_' and '-', 1 to 120 bytes
// once trimmed, with no leading dot or dash and no "..". The label names a file, so it must not
// climb out of the folder.
func ValidateLabel(label string) error {
	trimmed := strings.TrimSpace(label)
	switch {
	case trimmed == "" || len(trimmed) > 120:
		return cmdenv.Failf("service label must be 1 to 120 characters")
	case strings.HasPrefix(trimmed, ".") || strings.HasPrefix(trimmed, "-") || strings.Contains(trimmed, ".."):
		return cmdenv.Failf("invalid service label %s", rustcompat.Debug(label))
	case !labelBytes(trimmed):
		return cmdenv.Failf("service label %s may only use ASCII letters, digits, '.', '_' and '-'", rustcompat.Debug(label))
	}
	return nil
}

func labelBytes(s string) bool {
	for i := 0; i < len(s); i++ {
		switch b := s[i]; {
		case b >= 'a' && b <= 'z', b >= 'A' && b <= 'Z', b >= '0' && b <= '9', b == '.', b == '_', b == '-':
		default:
			return false
		}
	}
	return true
}

// LabelOr is --label, else def, trimmed and checked.
func LabelOr(flag *string, def string) (string, error) {
	label := def
	if flag != nil {
		label = *flag
	}
	label = strings.TrimSpace(label)
	if err := ValidateLabel(label); err != nil {
		return "", err
	}
	return label, nil
}

// ForThisBinary is a spec that runs this myllra binary with args, with HOME, a PATH that finds
// claude, agy, gh and herdr, and MYLLRA_CONFIG when it is set.
func ForThisBinary(env cmdenv.Env, label, description string, args []string, logDir, logName string) (Spec, error) {
	home, ok := cmdenv.Var(env, "HOME")
	if !ok {
		return Spec{}, cmdenv.Failf("HOME must be set to install a user service")
	}
	binary, err := os.Executable()
	if err != nil {
		return Spec{}, cmdenv.Failf("could not locate current myllra binary: %s", client.IOText(err))
	}
	var config *string
	if raw, ok := cmdenv.Var(env, "MYLLRA_CONFIG"); ok {
		abs, err := Absolutize(raw, env)
		if err != nil {
			return Spec{}, err
		}
		config = &abs
	}
	var existing *string
	if path, ok := cmdenv.Var(env, "PATH"); ok {
		existing = &path
	}
	return Spec{
		Label:        label,
		Description:  description,
		BinaryPath:   binary,
		Args:         args,
		LogDir:       logDir,
		LogName:      logName,
		Home:         home,
		PathEnv:      BuildServicePathEnv(home, existing),
		MyllraConfig: config,
	}, nil
}

// Render is the plist or the unit, for this system.
func (s *Spec) Render() string { return native().render(s) }

// BuildServicePathEnv is a PATH that always holds ~/.local/bin, /opt/homebrew/bin,
// /usr/local/bin, /usr/bin and /bin, so claude, agy and herdr work under launchd and systemd,
// then the entries of existing, each entry once.
func BuildServicePathEnv(home string, existing *string) string {
	entries := []string{join(join(home, ".local"), "bin"), "/opt/homebrew/bin", "/usr/local/bin", "/usr/bin", "/bin"}
	if existing != nil {
		entries = append(entries, strings.Split(*existing, ":")...)
	}
	seen := map[string]bool{}
	var parts []string
	for _, entry := range entries {
		if entry != "" && !seen[entry] {
			seen[entry] = true
			parts = append(parts, entry)
		}
	}
	return strings.Join(parts, ":")
}

// ServiceFilePath is where the service file for label lives on this system.
func ServiceFilePath(home, label string) string { return native().file(home, label) }

// RenderLaunchdPlist is a macOS launchd LaunchAgent property list.
func RenderLaunchdPlist(s *Spec) string {
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>Label</key>
  <string>` + xmlEscape(s.Label) + `</string>
  <key>ProgramArguments</key>
  <array>
`)
	for _, arg := range s.command() {
		b.WriteString("    <string>" + xmlEscape(arg) + "</string>\n")
	}
	b.WriteString(`  </array>
  <key>RunAtLoad</key>
  <true/>
  <key>KeepAlive</key>
  <dict>
    <key>SuccessfulExit</key>
    <false/>
  </dict>
  <key>StandardOutPath</key>
  <string>` + xmlEscape(join(s.LogDir, s.LogName+".stdout.log")) + `</string>
  <key>StandardErrorPath</key>
  <string>` + xmlEscape(join(s.LogDir, s.LogName+".stderr.log")) + `</string>
  <key>EnvironmentVariables</key>
  <dict>
`)
	for _, v := range s.environment() {
		b.WriteString("    <key>" + v.name + "</key>\n    <string>" + xmlEscape(v.value) + "</string>\n")
	}
	b.WriteString(`  </dict>
</dict>
</plist>
`)
	return b.String()
}

// RenderSystemdUnit is a Linux systemd --user unit.
func RenderSystemdUnit(s *Spec) string {
	quoted := make([]string, 0, len(s.Args)+1)
	for _, arg := range s.command() {
		quoted = append(quoted, systemdQuote(arg))
	}
	var b strings.Builder
	b.WriteString("[Unit]\n")
	b.WriteString("Description=" + s.Description + " (" + s.Label + ")\n")
	b.WriteString("After=network-online.target\nWants=network-online.target\n\n")
	b.WriteString("[Service]\nType=simple\n")
	b.WriteString("ExecStart=" + strings.Join(quoted, " ") + "\n")
	b.WriteString("Restart=on-failure\nRestartSec=5\n")
	for _, v := range s.environment() {
		b.WriteString("Environment=" + systemdQuote(v.name+"="+v.value) + "\n")
	}
	b.WriteString("\n[Install]\nWantedBy=default.target\n")
	return b.String()
}

// command is the binary and its arguments.
func (s *Spec) command() []string { return append([]string{s.BinaryPath}, s.Args...) }

type variable struct{ name, value string }

// environment is what the service runs with: HOME, PATH, and MYLLRA_CONFIG when it is set.
func (s *Spec) environment() []variable {
	vars := []variable{{"HOME", s.Home}, {"PATH", s.PathEnv}}
	if s.MyllraConfig != nil {
		vars = append(vars, variable{"MYLLRA_CONFIG", *s.MyllraConfig})
	}
	return vars
}

var xmlEscaper = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", `"`, "&quot;", "'", "&apos;")

func xmlEscape(raw string) string { return xmlEscaper.Replace(raw) }

var systemdEscaper = strings.NewReplacer(`\`, `\\`, `"`, `\"`)

func systemdQuote(raw string) string { return `"` + systemdEscaper.Replace(raw) + `"` }

// Absolutize is path as an absolute path, against the working folder (else HOME).
func Absolutize(path string, env cmdenv.Env) (string, error) {
	if strings.HasPrefix(path, "/") {
		return path, nil
	}
	// The working folder as the system has it, as Rust's current_dir gives it: os.Getwd would
	// prefer $PWD, which may go through a link, and the service file would name another path.
	cwd, err := syscall.Getwd()
	if err != nil {
		home, ok := cmdenv.Var(env, "HOME")
		if !ok {
			return "", cmdenv.Failf("could not resolve absolute path: no current directory")
		}
		cwd = home
	}
	return join(cwd, path), nil
}

// join is Rust's Path::join of a relative name: a separator between, unless dir is empty or
// already ends in one. Nothing is cleaned, so the path stays as it was written. An absolute name
// replaces dir.
func join(dir, name string) string {
	switch {
	case strings.HasPrefix(name, "/"):
		return name
	case dir == "" || strings.HasSuffix(dir, "/"):
		return dir + name
	}
	return dir + "/" + name
}

// Install writes the service file for s and loads it, or with dryRun prints it and does nothing
// else.
func Install(r *cmdenv.Run, s *Spec, dryRun, noLoad bool) error {
	return install(r, native(), s, dryRun, noLoad)
}

func install(r *cmdenv.Run, m manager, s *Spec, dryRun, noLoad bool) error {
	content := m.render(s)
	path := m.file(s.Home, s.Label)

	if dryRun {
		if r.JSON {
			return r.EmitJSON(answer(map[string]any{
				"service_path": path,
				"label":        s.Label,
				"content":      content,
				"loaded":       false,
			}))
		}
		return r.Emit("# " + path + "\n" + content)
	}

	if err := client.WritePrivateBytes(path, []byte(content)); err != nil {
		return cmdenv.Failf("could not write service file %s: %s", path, err)
	}
	// launchd does not make the folder for the log files.
	if _, err := os.Stat(s.LogDir); err != nil {
		sentinel := join(s.LogDir, ".keep")
		if err := client.WritePrivateBytes(sentinel, nil); err != nil {
			return cmdenv.Failf("could not prepare state directory %s: %s", s.LogDir, err)
		}
		_ = os.Remove(sentinel)
	}

	loaded := false
	if !noLoad {
		if err := m.load(s.Label, path); err != nil {
			return err
		}
		loaded = true
	}

	switch {
	case r.JSON:
		return r.EmitJSON(answer(map[string]any{"service_path": path, "label": s.Label, "loaded": loaded}))
	case loaded:
		return r.Emit(fmt.Sprintf("installed and started service %s at %s\n", s.Label, path))
	default:
		return r.Emit(fmt.Sprintf("wrote service file %s at %s (--no-load)\n", s.Label, path))
	}
}

// Uninstall unloads and removes the service label.
func Uninstall(r *cmdenv.Run, label string, noUnload bool) error {
	return uninstall(r, native(), label, noUnload)
}

func uninstall(r *cmdenv.Run, m manager, label string, noUnload bool) error {
	home, ok := cmdenv.Var(r.Env, "HOME")
	if !ok {
		return cmdenv.Failf("HOME must be set to uninstall a user service")
	}
	path := m.file(home, label)

	if !noUnload {
		m.unload(label, path)
	}

	// unlink, as Rust's remove_file: os.Remove would also take an empty folder of that name.
	removed := true
	if err := syscall.Unlink(path); err != nil {
		if !errors.Is(err, syscall.ENOENT) {
			return cmdenv.Failf("could not remove service file %s: %s", path, client.IOText(err))
		}
		removed = false
	}

	switch {
	case r.JSON:
		return r.EmitJSON(answer(map[string]any{"service_path": path, "label": label, "removed": removed}))
	case removed:
		return r.Emit(fmt.Sprintf("uninstalled service %s from %s\n", label, path))
	default:
		return r.Emit(fmt.Sprintf("service %s was not present at %s\n", label, path))
	}
}

// answer is the --json answer: the keys sorted, as serde_json's json! wrote them.
func answer(fields map[string]any) string { return string(jsonx.MustMarshal(fields)) }

// ---- the service managers ----

// manager is the user service manager of a system.
type manager interface {
	// file is where the service file for label lives under home.
	file(home, label string) string
	render(s *Spec) string
	// load starts the service from its file, and from then on at each login.
	load(label, path string) error
	// unload stops the service and forgets it. Whatever fails, the file goes next anyway.
	unload(label, path string)
}

// native is launchd on macOS and systemd everywhere else, as the Rust build chose.
func native() manager {
	if runtime.GOOS == "darwin" {
		return launchd{run: runProgram, uid: os.Getuid}
	}
	return systemd{run: runProgram}
}

// launchd keeps LaunchAgents in the GUI domain of the user.
type launchd struct {
	run program
	// uid is the user whose domain gets the service. The Rust build ran `id -u` for it.
	uid func() int
}

func (launchd) file(home, label string) string {
	return join(join(join(home, "Library"), "LaunchAgents"), label+".plist")
}

func (launchd) render(s *Spec) string { return RenderLaunchdPlist(s) }

func (l launchd) load(_, path string) error {
	domain := "gui/" + strconv.Itoa(l.uid())
	// A service already there under this file is replaced.
	_, _ = l.run("launchctl", "bootout", domain, path)
	ran, err := l.run("launchctl", "bootstrap", domain, path)
	if err != nil {
		return cmdenv.Failf("could not run `launchctl bootstrap`: %s", err)
	}
	if !ran.ok {
		why := ran.stderr
		if why == "" {
			why = ran.status
		}
		return cmdenv.Failf("launchctl bootstrap %s failed: %s", domain, why)
	}
	return nil
}

func (l launchd) unload(_, path string) {
	_, _ = l.run("launchctl", "bootout", "gui/"+strconv.Itoa(l.uid()), path)
}

// systemd keeps user units in ~/.config/systemd/user.
type systemd struct{ run program }

func (systemd) file(home, label string) string {
	return join(join(join(join(home, ".config"), "systemd"), "user"), label+".service")
}

func (systemd) render(s *Spec) string { return RenderSystemdUnit(s) }

func (d systemd) load(label, _ string) error {
	ran, err := d.run("systemctl", "--user", "daemon-reload")
	if err != nil {
		return cmdenv.Failf("could not run `systemctl --user daemon-reload`: %s", err)
	}
	if !ran.ok {
		return cmdenv.Failf("systemctl --user daemon-reload failed: %s", ran.stderr)
	}
	unit := label + ".service"
	ran, err = d.run("systemctl", "--user", "enable", "--now", unit)
	if err != nil {
		return cmdenv.Failf("could not run `systemctl --user enable --now`: %s", err)
	}
	if !ran.ok {
		return cmdenv.Failf("systemctl --user enable --now %s failed: %s", unit, ran.stderr)
	}
	return nil
}

func (d systemd) unload(label, _ string) {
	_, _ = d.run("systemctl", "--user", "disable", "--now", label+".service")
	_, _ = d.run("systemctl", "--user", "daemon-reload")
}

// ---- running a program ----

// program runs name with args and says how it ended; an error means it did not start, and its
// text is Rust's io::Error text.
type program func(name string, args ...string) (ran, error)

// ran is how a program ended.
type ran struct {
	ok bool
	// stderr is what it wrote on standard error, trimmed.
	stderr string
	// status is how it ended, as Rust's ExitStatus prints it: "exit status: 1".
	status string
}

// runProgram runs a program with no input and its output kept, as Rust's Command::output does.
func runProgram(name string, args ...string) (ran, error) {
	cmd := exec.Command(name, args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	var exit *exec.ExitError
	if err != nil && !errors.As(err, &exit) {
		if errors.Is(err, exec.ErrNotFound) {
			// Rust's execvp looks the name up itself and finds nothing.
			err = syscall.ENOENT
		}
		return ran{}, errors.New(client.IOText(err))
	}
	return ran{ok: err == nil, stderr: trimmed(stderr.Bytes()), status: exitStatus(cmd.ProcessState)}, nil
}

// trimmed is String::from_utf8_lossy(b).trim().
func trimmed(b []byte) string {
	text := string(b)
	if !utf8.Valid(b) {
		text = client.LossyUTF8(b)
	}
	return strings.TrimFunc(text, unicode.IsSpace)
}

// exitStatus is how Rust prints an ExitStatus on Unix.
func exitStatus(state *os.ProcessState) string {
	if state == nil {
		return ""
	}
	ws, ok := state.Sys().(syscall.WaitStatus)
	switch {
	case !ok || ws.Exited():
		return fmt.Sprintf("exit status: %d", state.ExitCode())
	case ws.Signaled():
		text := fmt.Sprintf("signal: %d%s", int(ws.Signal()), signalName(ws.Signal()))
		if ws.CoreDump() {
			text += " (core dumped)"
		}
		return text
	}
	return state.String()
}

// signalName is Rust's signal_string: " (SIGTERM)" for a signal it knows, else nothing.
func signalName(sig syscall.Signal) string {
	if name, ok := signalNames[sig]; ok {
		return " (" + name + ")"
	}
	return ""
}

var signalNames = map[syscall.Signal]string{
	syscall.SIGHUP: "SIGHUP", syscall.SIGINT: "SIGINT", syscall.SIGQUIT: "SIGQUIT",
	syscall.SIGILL: "SIGILL", syscall.SIGTRAP: "SIGTRAP", syscall.SIGABRT: "SIGABRT",
	syscall.SIGBUS: "SIGBUS", syscall.SIGFPE: "SIGFPE", syscall.SIGKILL: "SIGKILL",
	syscall.SIGUSR1: "SIGUSR1", syscall.SIGSEGV: "SIGSEGV", syscall.SIGUSR2: "SIGUSR2",
	syscall.SIGPIPE: "SIGPIPE", syscall.SIGALRM: "SIGALRM", syscall.SIGTERM: "SIGTERM",
	syscall.SIGCHLD: "SIGCHLD", syscall.SIGCONT: "SIGCONT", syscall.SIGSTOP: "SIGSTOP",
	syscall.SIGTSTP: "SIGTSTP", syscall.SIGTTIN: "SIGTTIN", syscall.SIGTTOU: "SIGTTOU",
	syscall.SIGURG: "SIGURG", syscall.SIGXCPU: "SIGXCPU", syscall.SIGXFSZ: "SIGXFSZ",
	syscall.SIGVTALRM: "SIGVTALRM", syscall.SIGPROF: "SIGPROF", syscall.SIGWINCH: "SIGWINCH",
	syscall.SIGIO: "SIGIO", syscall.SIGSYS: "SIGSYS",
}
