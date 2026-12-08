// Command myllra is the one binary: myllra serve runs the server, every other subcommand is the
// command line.
//
// No signal is caught here: a command stopped with Ctrl-C dies as the Rust build's did, and
// myllra serve installs its own SIGINT and SIGTERM handling for a graceful stop.
//
// SIGPIPE is the one exception. The Rust runtime ignores it, so a write to a closed pipe is an
// error the command reports (myllra wait then acks nothing, and exits 1). Go would die of the
// signal on standard output instead. Notify, not Ignore: a program the bridge or keeper starts
// still gets SIGPIPE at its default, as Rust's Command gives it.
package main

import (
	"context"
	"os"
	"os/signal"
	"syscall"

	"github.com/srcfl/myllra/internal/cli"
	"github.com/srcfl/myllra/internal/cli/cmdenv"
)

func main() {
	signal.Notify(make(chan os.Signal, 1), syscall.SIGPIPE)
	r := &cmdenv.Run{Env: os.LookupEnv, Stdin: os.Stdin, Stdout: os.Stdout, Stderr: os.Stderr}
	os.Exit(cli.Main(context.Background(), os.Args[1:], r))
}
