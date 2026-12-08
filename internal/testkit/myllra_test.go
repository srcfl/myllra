package testkit_test

import (
	"bufio"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/testkit"
	"github.com/srcfl/myllra/internal/testkit/fake"
	"github.com/srcfl/myllra/internal/version"
)

// The binary itself, run with nothing of this process's environment.
func TestTheBinaryRunsInItsHomeWithNothingElse(t *testing.T) {
	home := testkit.Home(t)
	testkit.Myllra(t, home).Args("--version").Run().OK(t)
	ran := testkit.Myllra(t, home).Args("--version").Run()
	if ran.Stdout != "myllra "+version.Version+"\n" {
		t.Fatalf("%s", ran)
	}
	// Without MYLLRA_URL and a key, as the developer's own config would give, nothing is sent.
	testkit.Myllra(t, home).Args("me").Run().Failed(t)
}

func TestARunAgainstTheFakeSendsTheKeyAndSession(t *testing.T) {
	f := fake.Start(t)
	f.Reply("POST", "/api/v1/channels/alarms/messages", 201, api.PostResponse{Message: fake.Message(6, "Disk full."), UnknownMentions: []string{}})
	home := testkit.Home(t)
	ran := testkit.Myllra(t, home).Against(f).Args("post", "alarms").Stdin("Disk full.\n").Run().OK(t)
	if !strings.HasPrefix(ran.Stdout, "posted 6 in #alarms") {
		t.Fatalf("%s", ran)
	}
	seen := f.Only(t)
	fake.AssertHeaders(t, seen, fake.Key, fake.Session)
	if text, _ := seen.JSON(t).Get("text").AsString(); text != "Disk full." {
		t.Fatalf("%s", seen.Body)
	}

	// A later value of a variable takes the place of the earlier one.
	f.ReplyError("GET", "/api/v1/me", 401, "unauthorized", "This key is not valid.")
	testkit.Myllra(t, home).Against(f).Env("MYLLRA_KEY", "myllra_sk_other").Args("me").Run().Failed(t)
	if got := f.Seen()[1].Header.Get("Authorization"); got != "Bearer myllra_sk_other" {
		t.Fatal(got)
	}
}

func TestAStartedRunGoesOnUntilItIsFinished(t *testing.T) {
	f := fake.Start(t)
	held := testkit.Myllra(t, testkit.Home(t)).Against(f).Args("wait", "--timeout", "1").Start()
	if !held.Running() {
		t.Fatal("the wait exited at once")
	}
	ran := held.Finish(10 * time.Second)
	// Nothing came within the time: exit 2, and nothing to print.
	if ran.Code != 2 || ran.Stdout != "" || held.Running() {
		t.Fatalf("%s", ran)
	}
	if !f.Only(t).Is("GET", "/api/v1/wait") {
		t.Fatalf("%+v", f.Seen())
	}
}

func TestASpawnedRunIsReadAsItGoesAndCanBeKilled(t *testing.T) {
	f := fake.Start(t)
	gate := f.ReplyGated("GET", "/api/v1/wait", 200, api.WaitResponse{Messages: []api.Message{fake.Message(6, "Disk full.")}, Cursor: 6})
	f.Reply("POST", "/api/v1/ack", 200, api.AckResponse{Cursor: 6})
	sp := testkit.Myllra(t, testkit.Home(t)).Against(f).Args("wait").Spawn()
	gate.Open()
	lines := bufio.NewScanner(sp.Stdout)
	if !lines.Scan() || !strings.HasPrefix(lines.Text(), "myllra: 1 message.") {
		t.Fatalf("%q %v", lines.Text(), lines.Err())
	}
	for lines.Scan() {
	}
	if code := sp.Wait(10 * time.Second); code != 0 {
		t.Fatalf("exit %d", code)
	}

	slow := testkit.Myllra(t, testkit.Home(t)).Against(f).Args("wait", "--timeout", "20").Spawn()
	if !slow.Running() {
		t.Fatal("the wait exited at once")
	}
	slow.Kill()
	if slow.Running() || slow.Wait(time.Second) != -1 {
		t.Fatal("still running after Kill")
	}
}

func TestOKAndFailedReadTheRunAsTheRustHarnessDid(t *testing.T) {
	testkit.Result{Code: 0, Stdout: "anything\n"}.OK(t)
	testkit.Result{Code: 1, Stderr: "myllra: no such channel; see myllra --help\n"}.Failed(t)
	testkit.Result{Code: 1, Stderr: "myllra: no newline at the end"}.Failed(t)
}

// A relative MYLLRA_TEST_BIN is taken from the root of the checkout, not the package's folder,
// where go test runs the tests.
func TestARelativeTestBinIsTakenFromTheModulesRoot(t *testing.T) {
	t.Setenv(testkit.TestBin, "go.mod")
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	if got := testkit.Binary(t); got != filepath.Join(root, "go.mod") {
		t.Fatalf("%s", got)
	}
	if _, err := os.Stat(filepath.Join(root, "go.mod")); err != nil {
		t.Fatal(err)
	}
}
