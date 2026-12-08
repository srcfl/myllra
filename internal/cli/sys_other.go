//go:build !linux && !darwin

package cli

import (
	"fmt"
	"io"
	"os"
)

// Myllra is released for Linux and macOS only; on other systems these keep the build going.

func isTerminal(r io.Reader) bool {
	f, ok := r.(*os.File)
	if !ok {
		return false
	}
	info, err := f.Stat()
	return err == nil && info.Mode()&os.ModeCharDevice != 0
}

func exitText(state *os.ProcessState) string {
	return fmt.Sprintf("exit status: %d", state.ExitCode())
}
