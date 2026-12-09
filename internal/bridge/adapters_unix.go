//go:build unix

package bridge

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
)

// inGroupOfItsOwn makes cmd start a process group of its own, so its whole tree can be killed.
func inGroupOfItsOwn(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

// stopGroup asks the child's process group, the child included, to end: SIGTERM. A group that
// is already gone is fine.
func stopGroup(cmd *exec.Cmd) {
	if cmd.Process == nil {
		return
	}
	_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM)
}

// killGroup kills the child's process group, the child included. A group that is already gone
// is fine.
func killGroup(cmd *exec.Cmd) {
	if cmd.Process == nil {
		return
	}
	_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
}

// programPath finds bin as the worker's execvp finds it: in the PATH of the environment the
// worker gets, so a PATH from the keeper's env_file counts, as it did for Rust's Command; and
// from dir, the worker's folder, when that PATH names a relative folder. A file found but not
// runnable is "Permission denied" when nothing better is found, as execvp has it.
func programPath(bin string, env []string, dir string) (string, error) {
	if strings.Contains(bin, "/") {
		return bin, nil
	}
	if bin == "" {
		return "", syscall.ENOENT
	}
	if len(bin) > 255 {
		return "", syscall.ENAMETOOLONG
	}
	// musl's execvp has this PATH when the environment has none.
	search := "/usr/local/bin:/bin:/usr/bin"
	for _, kv := range env {
		if v, ok := strings.CutPrefix(kv, "PATH="); ok {
			search = v
		}
	}
	denied := false
	for _, folder := range strings.Split(search, ":") {
		candidate := bin
		if folder != "" {
			candidate = folder + "/" + bin
		}
		at := candidate
		if dir != "" && !filepath.IsAbs(candidate) {
			at = filepath.Join(dir, candidate)
		}
		info, err := os.Stat(at)
		switch {
		case errors.Is(err, syscall.EACCES):
			denied = true
		case err != nil:
		case info.IsDir() || syscall.Access(at, 1 /* X_OK */) != nil:
			denied = true
		default:
			return candidate, nil
		}
	}
	if denied {
		return "", syscall.EACCES
	}
	return "", syscall.ENOENT
}
