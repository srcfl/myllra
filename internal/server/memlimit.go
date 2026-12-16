package server

import (
	"log/slog"
	"os"
	"runtime/debug"
	"strconv"
	"strings"

	"github.com/srcfl/myllra/internal/api"
)

// cgroupLimits are the files that hold a container's memory limit in bytes: cgroup v2's, then
// v1's. The first one there is counts.
var cgroupLimits = []string{"/sys/fs/cgroup/memory.max", "/sys/fs/cgroup/memory/memory.limit_in_bytes"}

// noLimit is a limit no machine has. cgroup v1 gives a number close to 2^63 where v2 says max.
const noLimit = 1 << 50

// limitMemory tells the garbage collector to work harder as the process nears 80% of its
// container's memory limit. Left alone, Go lets garbage grow to the size of what is in use, so a
// few large files at once could pass the limit, and the kernel would kill the server. It is a
// soft limit: memory that is really in use may still go past it. GOMEMLIMIT, which Go reads
// itself, goes first.
func limitMemory(get api.Lookup, files []string, log *slog.Logger) {
	if own, _ := get("GOMEMLIMIT"); own != "" {
		return
	}
	limit, ok := containerMemory(files)
	if !ok {
		return
	}
	soft := limit / 5 * 4
	debug.SetMemoryLimit(soft)
	log.Info("soft memory limit set", "bytes", soft, "container_bytes", limit)
}

// containerMemory is the limit the first of files that can be read holds; false when there is
// none.
func containerMemory(files []string) (int64, bool) {
	for _, name := range files {
		raw, err := os.ReadFile(name)
		if err != nil {
			continue
		}
		// "max" is no number, so it is no limit.
		n, err := strconv.ParseInt(strings.TrimSpace(string(raw)), 10, 64)
		return n, err == nil && n > 0 && n < noLimit
	}
	return 0, false
}
