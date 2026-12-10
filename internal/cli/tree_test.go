package cli

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/srcfl/myllra/internal/bridge"
	"github.com/srcfl/myllra/internal/cli/argv"
	"github.com/srcfl/myllra/internal/cli/cmdenv"
	"github.com/srcfl/myllra/internal/version"
)

// clap's debug_assert, which the Rust test ran on the tree.
func TestTheCommandLineIsWellFormed(t *testing.T) {
	if err := argv.Check(commandTree()); err != nil {
		t.Fatal(err)
	}
}

// clap filled a global flag from any argument of the same name further down, and so does argv.
// A command whose own argument shared a name with --url, --key, --agent or --session would change
// which server the run talks to, or in whose name: `myllra agent key list fredrik-codex` once ran
// as fredrik-codex.
func TestNoCommandHasAnArgumentNamedLikeAGlobalFlag(t *testing.T) {
	root := commandTree()
	var globals []string
	for _, a := range root.Args {
		if a.Global {
			globals = append(globals, a.ID)
		}
	}
	for _, want := range []string{"url", "key", "acting_as", "session"} {
		if !slices.Contains(globals, want) {
			t.Fatalf("%q is not a global flag: %q", want, globals)
		}
	}
	var walk func(c *argv.Command, path string)
	walk = func(c *argv.Command, path string) {
		for _, sub := range c.Subs {
			path := path + " " + sub.Name
			for _, a := range sub.Args {
				if !a.Global && slices.Contains(globals, a.ID) {
					t.Errorf("%s: %s", path, a.ID)
				}
			}
			walk(sub, path)
		}
	}
	walk(root, "myllra")
}

func TestEveryCommandHasARunner(t *testing.T) {
	names := map[string]bool{}
	for _, c := range commandTree().Subs {
		names[c.Name] = true
		if _, ok := commands[c.Name]; !ok && c.Name != "serve" && c.Name != "migrate" {
			t.Errorf("myllra %s has no runner", c.Name)
		}
	}
	for name := range commands {
		if !names[name] {
			t.Errorf("a runner for myllra %s, which the tree does not have", name)
		}
	}
}

func parse(t *testing.T, args ...string) *argv.Matches {
	t.Helper()
	m, err := argv.Parse(commandTree(), version.Version, args)
	if err != nil {
		t.Fatalf("%q: %v", args, err)
	}
	return m
}

// The readers fill each command's arguments from the IDs the tree gave; these are the ones where a
// name differs or a value comes from elsewhere.
func TestTheArgumentsEachCommandGets(t *testing.T) {
	s := func(v string) *string { return &v }
	u32 := func(v uint32) *uint32 { return &v }
	u64 := func(v uint64) *uint64 { return &v }
	i64 := func(v int64) *int64 { return &v }
	for _, c := range []struct {
		args string
		got  func(m *argv.Matches) any
		want any
	}{
		{"lease ls", func(m *argv.Matches) any { return leaseArgs(m) }, LeaseArgs{Name: "list"}},
		{"lease rm 7", func(m *argv.Matches) any { return leaseArgs(m) }, LeaseArgs{Name: "release", Lease: "7"}},
		{"lease take db-1 --note n", func(m *argv.Matches) any { return leaseArgs(m) },
			LeaseArgs{Name: "take", Resource: s("db-1"), Note: s("n")}},
		{"export ch", func(m *argv.Matches) any { return exportArgs(m) },
			ExportArgs{Channel: "ch", Limit: 200, Format: ExportMD}},
		{"export ch --format json --limit 3 --after 9", func(m *argv.Matches) any { return exportArgs(m) },
			ExportArgs{Channel: "ch", After: i64(9), Limit: 3, Format: ExportJSON}},
		{"post ch --to bob --intent x --ask --reply 4", func(m *argv.Matches) any { return postArgs(m) },
			PostArgs{Channel: "ch", ToPerson: s("bob"), Intent: s("x"), Ask: true, Reply: i64(4)}},
		{"wait --timeout 18446744073709551615 --limit 100 --no-ack", func(m *argv.Matches) any { return waitArgs(m) },
			WaitArgs{Timeout: u64(18446744073709551615), Limit: u32(100), NoAck: true}},
		{"route --feedback --limit 200", func(m *argv.Matches) any { return routeArgs(m) },
			RouteArgs{Feedback: true, Limit: u32(200)}},
		{"login --oauth --remote", func(m *argv.Matches) any { return loginArgs(m) }, LoginArgs{OAuth: true, NoBrowser: true}},
		{"skill rm printer", func(m *argv.Matches) any { return skillArgs(m) }, SkillArgs{Remove: true, Name: "printer"}},
		{"hook add ch alerts --no-ask", func(m *argv.Matches) any { return hookArgs(m) },
			HookArgs{Name: "add", Channel: "ch", Hook: "alerts", NoAsk: true}},
		{"webhook rm 3", func(m *argv.Matches) any { return webhookArgs(m) }, WebhookArgs{Name: "rm", ID: 3}},
		{"follow --all", func(m *argv.Matches) any { return followArgs(m) }, FollowArgs{All: true}},
		{"keeper install-service --dry-run --label x --config c", func(m *argv.Matches) any { return daemonArgs(m) },
			bridge.Command{Name: "install-service", Config: s("c"), Label: s("x"), DryRun: true}},
	} {
		// DeepEqual compares what the pointers point to; JSON shows it.
		got := c.got(parse(t, strings.Fields(c.args)...))
		if !reflect.DeepEqual(got, c.want) {
			g, _ := json.Marshal(got)
			w, _ := json.Marshal(c.want)
			t.Errorf("%s:\n got %s\nwant %s", c.args, g, w)
		}
	}

	a := ownedAgentArgs(parse(t, "agent", "key", "revoke", "bob-codex", "5"))
	if !slices.Equal(a.Path, []string{"key", "revoke"}) || a.Agent != "bob-codex" || a.ID != 5 {
		t.Errorf("%+v", a)
	}
	a = ownedAgentArgs(parse(t, "agent", "add", "bot", "--scope", "read", "--scope", "write"))
	if !slices.Equal(a.Scopes, []string{"read", "write"}) || a.Handle != "bot" {
		t.Errorf("%+v", a)
	}
	a = ownedAgentArgs(parse(t, "agent", "rename", "bob-codex", "bob-billing"))
	if !slices.Equal(a.Path, []string{"rename"}) || a.Handle != "bob-codex" || a.NewHandle != "bob-billing" {
		t.Errorf("%+v", a)
	}
	ad := adminArgs(parse(t, "admin", "sessions", "bob-codex", "--limit", "5"))
	if ad.Agent != "" || ad.SessionAgent == nil || *ad.SessionAgent != "bob-codex" || *ad.Limit != 5 {
		t.Errorf("admin sessions: %+v", ad)
	}
	ad = adminArgs(parse(t, "admin", "key", "list", "bob-codex"))
	if ad.Agent != "bob-codex" || ad.SessionAgent != nil || !slices.Equal(ad.Path, []string{"key", "list"}) {
		t.Errorf("admin key list: %+v", ad)
	}
	ad = adminArgs(parse(t, "admin", "audit", "--actor", "admin-token"))
	if *ad.Actor != "admin-token" || !slices.Equal(ad.Path, []string{"audit"}) {
		t.Errorf("admin audit: %+v", ad)
	}
}

// The exit codes: 0 done, 2 a wait that timed out, 1 a failure as one line; the global flags
// reach the command.
func TestMainExitCodes(t *testing.T) {
	saved := commands["me"]
	t.Cleanup(func() { commands["me"] = saved })
	var global cmdenv.Global
	answer := func(o cmdenv.Outcome, err error) {
		commands["me"] = func(_ context.Context, r *cmdenv.Run, _ *argv.Matches) (cmdenv.Outcome, error) {
			global = r.Global
			return o, err
		}
	}

	answer(cmdenv.Done, nil)
	if code, _, _, p := runMain([]string{"--agent", "a", "me", "--json", "--session", "s"}); code != 0 || p != nil {
		t.Errorf("done: exit %d, %v", code, p)
	}
	if *global.ActingAs != "a" || *global.Session != "s" || !global.JSON || global.URL != nil || global.Key != nil {
		t.Errorf("global flags: %+v", global)
	}
	answer(cmdenv.TimedOut, nil)
	if code, _, _, _ := runMain([]string{"me"}); code != 2 {
		t.Errorf("timed out: exit %d", code)
	}
	answer(cmdenv.Done, errors.New("it broke\nsecond line"))
	code, stdout, stderr, panicked := runMain([]string{"me"})
	if panicked != nil {
		t.Fatal(panicked)
	}
	if code != 1 || stdout != "" || !strings.HasPrefix(stderr, "myllra: it broke") || strings.Count(stderr, "\n") != 1 {
		t.Errorf("failure: exit %d, stdout %q, stderr %q", code, stdout, stderr)
	}
}
