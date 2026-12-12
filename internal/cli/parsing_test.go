package cli

import (
	"testing"

	"github.com/srcfl/myllra/internal/cli/argv"
	"github.com/srcfl/myllra/internal/version"
)

// Include construction of the command tree. A new process does this once on every run.
func BenchmarkCLIParse(b *testing.B) {
	for _, args := range [][]string{{"--help"}, {"me"}, {"wait", "--timeout", "0", "--no-ack", "--json"}} {
		b.Run(args[0], func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				_, err := argv.Parse(commandTree(), version.Version, args)
				if args[0] == "--help" {
					if e, ok := err.(*argv.Error); !ok || e.Kind != argv.KindHelp {
						b.Fatalf("help: %v", err)
					}
				} else if err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
