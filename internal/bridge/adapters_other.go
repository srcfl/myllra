//go:build !unix

package bridge

import "os/exec"

// inGroupOfItsOwn does nothing where there are no process groups.
func inGroupOfItsOwn(*exec.Cmd) {}

// killGroup kills the child alone where there are no process groups.
func killGroup(cmd *exec.Cmd) {
	if cmd.Process != nil {
		_ = cmd.Process.Kill()
	}
}

// programPath leaves finding the program to os/exec where there is no execvp.
func programPath(string, []string, string) (string, error) { return "", nil }
