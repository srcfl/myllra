//go:build linux || darwin

package cli

import (
	"fmt"
	"io"
	"os"
	"syscall"
	"unsafe"
)

// isTerminal reports whether r is a terminal, as Rust's IsTerminal does: by asking the system
// for the terminal's settings. A pipe, a file and /dev/null are not terminals, though /dev/null
// is a character device like one.
func isTerminal(r io.Reader) bool {
	f, ok := r.(*os.File)
	if !ok {
		return false
	}
	conn, err := f.SyscallConn()
	if err != nil {
		return false
	}
	var errno syscall.Errno
	err = conn.Control(func(fd uintptr) {
		var settings syscall.Termios
		_, _, errno = syscall.Syscall(syscall.SYS_IOCTL, fd, ioctlReadTermios, uintptr(unsafe.Pointer(&settings)))
	})
	return err == nil && errno == 0
}

// exitText is how Rust writes the ExitStatus of a child that ended: `exit status: 1`, or
// `signal: 9 (SIGKILL)` and ` (core dumped)` when it dumped core.
func exitText(state *os.ProcessState) string {
	ws, ok := state.Sys().(syscall.WaitStatus)
	if !ok || ws.Exited() {
		return fmt.Sprintf("exit status: %d", state.ExitCode())
	}
	if !ws.Signaled() {
		return state.String()
	}
	text := fmt.Sprintf("signal: %d", int(ws.Signal()))
	if name, ok := signalNames[ws.Signal()]; ok {
		text += " (" + name + ")"
	} else if name, ok := osSignalNames[ws.Signal()]; ok {
		text += " (" + name + ")"
	}
	if ws.CoreDump() {
		text += " (core dumped)"
	}
	return text
}

// signalNames are the signals Rust names on every Unix it builds for; osSignalNames, beside
// this file, are those of one system.
var signalNames = map[syscall.Signal]string{
	syscall.SIGHUP:    "SIGHUP",
	syscall.SIGINT:    "SIGINT",
	syscall.SIGQUIT:   "SIGQUIT",
	syscall.SIGILL:    "SIGILL",
	syscall.SIGTRAP:   "SIGTRAP",
	syscall.SIGABRT:   "SIGABRT",
	syscall.SIGBUS:    "SIGBUS",
	syscall.SIGFPE:    "SIGFPE",
	syscall.SIGKILL:   "SIGKILL",
	syscall.SIGUSR1:   "SIGUSR1",
	syscall.SIGSEGV:   "SIGSEGV",
	syscall.SIGUSR2:   "SIGUSR2",
	syscall.SIGPIPE:   "SIGPIPE",
	syscall.SIGALRM:   "SIGALRM",
	syscall.SIGTERM:   "SIGTERM",
	syscall.SIGCHLD:   "SIGCHLD",
	syscall.SIGCONT:   "SIGCONT",
	syscall.SIGSTOP:   "SIGSTOP",
	syscall.SIGTSTP:   "SIGTSTP",
	syscall.SIGTTIN:   "SIGTTIN",
	syscall.SIGTTOU:   "SIGTTOU",
	syscall.SIGURG:    "SIGURG",
	syscall.SIGXCPU:   "SIGXCPU",
	syscall.SIGXFSZ:   "SIGXFSZ",
	syscall.SIGVTALRM: "SIGVTALRM",
	syscall.SIGPROF:   "SIGPROF",
	syscall.SIGWINCH:  "SIGWINCH",
	syscall.SIGIO:     "SIGIO",
	syscall.SIGSYS:    "SIGSYS",
}
