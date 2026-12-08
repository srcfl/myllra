package cli

import "syscall"

// ioctlReadTermios reads a terminal's settings: it fails on anything that is no terminal.
const ioctlReadTermios = syscall.TCGETS

var osSignalNames = map[syscall.Signal]string{
	syscall.SIGSTKFLT: "SIGSTKFLT",
	syscall.SIGPWR:    "SIGPWR",
}
