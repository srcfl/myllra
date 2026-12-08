// Package cliwaitpipe is tests/cli_wait_pipe.rs: myllra wait whose standard output is closed
// must not ack what nobody read.
//
// It is a package of its own, as the Rust test was a file of its own, so its test binary runs no
// other test: no other process is being started at the moment the pipe closes, and none can hold
// a copy of the pipe's read end.
package cliwaitpipe

import (
	"io"
	"strings"
	"testing"
	"time"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/testkit"
	"github.com/srcfl/myllra/internal/testkit/fake"
)

func TestMain(m *testing.M) { testkit.Main(m) }

// cli_wait_pipe.rs closed_standard_output_means_no_ack
func TestClosedStandardOutputMeansNoAck(t *testing.T) {
	t.Parallel()
	f := fake.Start(t)
	gate := f.ReplyGated("GET", "/api/v1/wait", 200, api.WaitResponse{
		Messages: []api.Message{fake.Message(6, "nobody reads this")},
		Cursor:   6,
	})
	f.Reply("POST", "/api/v1/ack", 200, api.AckResponse{Cursor: 6})
	sp := testkit.Myllra(t, testkit.Home(t)).Against(f).Args("wait").Spawn()
	// Close the read end, and only then let the messages go out.
	if err := sp.Stdout.Close(); err != nil {
		t.Fatal(err)
	}
	gate.Open()

	code := sp.Wait(time.Minute)
	stderr, err := io.ReadAll(sp.Stderr)
	if err != nil {
		t.Fatal(err)
	}
	if code != 1 {
		t.Fatalf("exit %d, stderr %q", code, stderr)
	}
	if !strings.HasPrefix(string(stderr), "myllra: could not write to standard output") {
		t.Errorf("%q", stderr)
	}
	if !strings.Contains(string(stderr), "nothing was acked") {
		t.Errorf("%q", stderr)
	}
	seen := f.Only(t)
	if !seen.Is("GET", "/api/v1/wait") || seen.GateTimedOut {
		t.Fatalf("%+v", seen)
	}
}
