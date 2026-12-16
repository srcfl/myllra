package server_test

import (
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"runtime/debug"
	"strings"
	"testing"

	"github.com/srcfl/myllra/internal/server"
)

func TestTheMemoryLimitFollowsTheContainers(t *testing.T) {
	const missing = "-"
	for _, tc := range []struct {
		name, v2, v1, own string
		want              int64 // 0 for none
	}{
		{"cgroup v2", "536870912\n", missing, "", 429496728},
		{"cgroup v1", missing, "536870912\n", "", 429496728},
		{"v2 goes first", "max\n", "536870912\n", "", 0},
		{"v2 without a limit", "max\n", missing, "", 0},
		{"v1 without a limit", missing, "9223372036854771712\n", "", 0},
		{"no container", missing, missing, "", 0},
		{"not a number", "lots\n", missing, "", 0},
		{"zero", "0\n", missing, "", 0},
		{"GOMEMLIMIT goes first", "536870912\n", missing, "300MiB", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := debug.SetMemoryLimit(math.MaxInt64)
			defer debug.SetMemoryLimit(before)
			dir := t.TempDir()
			files := []string{filepath.Join(dir, "v2"), filepath.Join(dir, "v1")}
			for name, text := range map[string]string{"v2": tc.v2, "v1": tc.v1} {
				if text != missing {
					if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o600); err != nil {
						t.Fatal(err)
					}
				}
			}
			var log strings.Builder
			server.LimitMemory(func(string) (string, bool) { return tc.own, tc.own != "" }, files, slog.New(slog.NewTextHandler(&log, nil)))
			want := tc.want
			if want == 0 {
				want = math.MaxInt64
			}
			if got := debug.SetMemoryLimit(-1); got != want {
				t.Errorf("the limit is %d, want %d", got, want)
			}
			if logged := strings.Count(log.String(), "\n"); logged != 0 != (tc.want != 0) || logged > 1 {
				t.Errorf("logged %q", log.String())
			}
		})
	}
}
