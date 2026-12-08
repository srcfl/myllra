package cli

import "syscall"

// ioctlReadTermios reads a terminal's settings: it fails on anything that is no terminal.
const ioctlReadTermios = syscall.TIOCGETA

var osSignalNames = map[syscall.Signal]string{
	syscall.SIGEMT:  "SIGEMT",
	syscall.SIGINFO: "SIGINFO",
}
