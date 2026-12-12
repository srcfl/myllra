package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/cli/cmdenv"
	"github.com/srcfl/myllra/internal/client"
	"github.com/srcfl/myllra/internal/testkit/fake"
	"github.com/srcfl/myllra/internal/version"
)

func envOf(vars map[string]string) cmdenv.Env {
	return func(name string) (string, bool) { v, ok := vars[name]; return v, ok }
}

func TestTheFlags(t *testing.T) {
	for _, tc := range []struct {
		args    []string
		out     string
		problem string
	}{
		{[]string{"--help"}, usage, "done"},
		{[]string{"--version"}, "myllra-tui " + version.Version + "\n", "done"},
		{[]string{"--nope"}, "", "flag provided but not defined: -nope; see myllra-tui --help"},
		{[]string{"general"}, "", `it takes no argument "general"; see myllra-tui --help`},
		{[]string{"--agent", "alice-claude"}, "", ""},
	} {
		var out bytes.Buffer
		o, err := parse(tc.args, &out)
		said := ""
		if err != nil {
			said = err.Error()
		}
		if said != tc.problem || out.String() != tc.out {
			t.Errorf("%q gave %q and printed %q", tc.args, said, out.String())
		}
		if tc.problem == "" && (*o.global.ActingAs != "alice-claude" || o.global.URL != nil || o.global.Session != nil) {
			t.Errorf("%q gave %+v", tc.args, o.global)
		}
	}
}

// Without a terminal it says so, and asks the server nothing.
func TestItNeedsATerminal(t *testing.T) {
	null, err := os.OpenFile(os.DevNull, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer null.Close()
	if err := run(nil, envOf(nil), null, null, &bytes.Buffer{}); err == nil || !strings.Contains(err.Error(), "needs a terminal") {
		t.Errorf("it gave %v", err)
	}
}

// It is the same client as myllra: the same config file, variables and flags, the agent named with
// every call. Only the session is its own, so that the agent running in this folder hears the person.
func TestItSignsInAsMyllraDoes(t *testing.T) {
	t.Parallel()
	f := fake.Start(t)
	home := t.TempDir()
	config := filepath.Join(home, "config.toml")
	text := "url = \"" + f.URL + "\"\n\n[agents.alice-claude]\nkey = \"" + fake.Key + "\"\n"
	if err := os.WriteFile(config, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name  string
		env   map[string]string
		args  []string
		want  string // the session
		agent string
	}{
		{"variables", map[string]string{"MYLLRA_URL": f.URL, "MYLLRA_KEY": fake.Key, "MYLLRA_SESSION": "laptop/shop"}, nil, "laptop/shop/tui", ""},
		{"the session flag", map[string]string{"MYLLRA_URL": f.URL, "MYLLRA_KEY": fake.Key}, []string{"--session", "bench"}, "bench", ""},
		{"the config file", map[string]string{"MYLLRA_CONFIG": config, "MYLLRA_SESSION": "laptop/shop"}, nil, "laptop/shop/tui", "alice-claude"},
	} {
		f.Reply("GET", "/api/v1/channels", 200, api.ChannelsResponse{Channels: []api.ChannelInfo{}})
		o, err := parse(tc.args, &bytes.Buffer{})
		if err != nil {
			t.Fatal(err)
		}
		c, session, cache, err := connect(&o, envOf(tc.env), home)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if _, err := c.Channels(context.Background()); err != nil {
			t.Fatal(err)
		}
		requests := f.Seen()
		got := requests[len(requests)-1].Header
		if got.Get("Authorization") != "Bearer "+fake.Key || got.Get(api.SessionHeader) != tc.want || session != tc.want ||
			got.Get(api.AgentHeader) != tc.agent || cache == nil {
			t.Errorf("%s: session %q, agent %q", tc.name, got.Get(api.SessionHeader), got.Get(api.AgentHeader))
		}
	}
	if _, _, _, err := connect(&options{}, envOf(map[string]string{"HOME": home}), home); err == nil || err.Error() != client.NoURL {
		t.Errorf("without a login it gave %v", err)
	}
}
