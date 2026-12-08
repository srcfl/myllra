// Command myllra is the one binary: myllra serve runs the server, every other subcommand is the
// command line.
//
// No signal is caught here: a command stopped with Ctrl-C dies as the Rust build's did, and
// myllra serve installs its own SIGINT and SIGTERM handling for a graceful stop.
package main

import (
	"context"
	"os"

	"github.com/srcfl/myllra/internal/cli"
	"github.com/srcfl/myllra/internal/cli/cmdenv"
)

func main() {
	r := &cmdenv.Run{Env: os.LookupEnv, Stdin: os.Stdin, Stdout: os.Stdout, Stderr: os.Stderr}
	os.Exit(cli.Main(context.Background(), os.Args[1:], r))
}
