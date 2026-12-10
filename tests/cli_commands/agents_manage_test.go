package clicommands

import (
	"strings"
	"testing"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/testkit"
	"github.com/srcfl/myllra/internal/testkit/fake"
)

// myllra agent beyond add, describe and keys: update, rm, default and rename.

func TestAgentUpdateSendsOnlyWhatItIsGiven(t *testing.T) {
	t.Parallel()
	home := testkit.Home(t)
	made := agent("johan-codex", "johan")
	made.Name = "Johan Codex"
	made.Kind = ""
	made.Description = "Billing"

	f := serving(t, "PATCH", "/api/v1/agents/johan-codex", 200, api.AgentResponse{Agent: made})
	ran := run(t, home, f, "agent", "update", "johan-codex", "--name", "Johan Codex", "--kind", "").OK(t)
	expectIn(t, ran.Stdout, "updated johan-codex (Johan Codex)", "Billing")
	expectJSON(t, single(t, f, "PATCH", "/api/v1/agents/johan-codex").JSON(t), `{"name":"Johan Codex","kind":""}`)

	f = serving(t, "PATCH", "/api/v1/agents/johan-codex", 200, api.AgentResponse{Agent: made})
	ran = run(t, home, f, "agent", "update", "johan-codex").Failed(t)
	expectIn(t, ran.Stderr, "--name, --kind or --description")
	expectNothingSent(t, f)
}

func TestAgentRmRemovesOneOfThePersonsAgents(t *testing.T) {
	t.Parallel()
	home := testkit.Home(t)
	f := servingEmpty(t, "DELETE", "/api/v1/agents/johan-codex", 204)
	ran := run(t, home, f, "agent", "rm", "johan-codex").OK(t)
	if ran.Stdout != "removed johan-codex; its keys and OAuth tokens no longer work\n" {
		t.Fatalf("got %q", ran.Stdout)
	}
	single(t, f, "DELETE", "/api/v1/agents/johan-codex")
}

func TestAgentDefaultMakesOneThePersonsDefault(t *testing.T) {
	t.Parallel()
	home := testkit.Home(t)
	made := agent("johan-codex", "johan")
	made.IsDefault = true
	f := serving(t, "PUT", "/api/v1/agents/johan-codex/default", 200, api.AgentResponse{Agent: made})
	ran := run(t, home, f, "agent", "default", "johan-codex").OK(t)
	if ran.Stdout != "johan-codex is now the default agent of johan\n" {
		t.Fatalf("got %q", ran.Stdout)
	}
	single(t, f, "PUT", "/api/v1/agents/johan-codex/default")
}

// renamed is the server's answer to a rename of from to handle.
func renamed(handle, from string) api.AgentResponse {
	made := agent(handle, "fredrik")
	made.Aliases = []api.AgentAlias{{Handle: from, Until: fake.At(10, 1).AddDate(0, 0, 30)}}
	return api.AgentResponse{Agent: made}
}

func TestAgentRenameMovesTheKeyInTheConfigFile(t *testing.T) {
	t.Parallel()
	home := testkit.Home(t)
	path := configFile(home)
	f := serving(t, "POST", "/api/v1/agents/fredrik-agy/rename", 200, renamed("fredrik-lab", "fredrik-agy"))
	writeFile(t, path, twoKeys(f)+"refresh_token = \"refresh-agy\"\nclient_id = \"cli\"\n"+
		"token_endpoint = \"https://example.com/oauth/token\"\nexpires_at = 1800000000\n")

	ran := fromConfig(t, home).Args("agent", "rename", "fredrik-agy", "fredrik-lab", "--agent", "fredrik-claude").Run().OK(t)
	want := "renamed fredrik-agy to fredrik-lab; fredrik-agy still reaches it until 2027-01-02 10:01Z, " +
		"and no one else can ever have it\n" +
		"moved its key in " + path + " from [agents.fredrik-agy] to [agents.fredrik-lab]\n"
	if ran.Stdout != want {
		t.Fatalf("got %q, want %q", ran.Stdout, want)
	}
	seen := single(t, f, "POST", "/api/v1/agents/fredrik-agy/rename")
	expectJSON(t, seen.JSON(t), `{"handle":"fredrik-lab"}`)
	expectHeader(t, seen, "Myllra-Agent", "fredrik-claude")

	file := readConfig(t, path)
	file.expectAgentKey(t, "fredrik-lab", agyKey)
	file.expectAgentKey(t, "fredrik-claude", fake.Key)
	if _, ok := file.agents()["fredrik-agy"]; ok || file["url"] != f.URL {
		t.Fatalf("got %v", file)
	}
	moved, _ := file.agents()["fredrik-lab"].(map[string]any)
	if moved["refresh_token"] != "refresh-agy" || moved["client_id"] != "cli" || moved["expires_at"] != int64(1800000000) {
		t.Fatalf("the renewal fields did not move with the key: %v", moved)
	}
	expectMode(t, path, 0o600)
}

func TestAgentRenameOfItselfSaysToNameItAnew(t *testing.T) {
	t.Parallel()
	home := testkit.Home(t)
	path := configFile(home)
	answer := renamed("fredrik-main", "fredrik-claude")
	f := serving(t, "POST", "/api/v1/agents/fredrik-claude/rename", 200, answer)
	writeFile(t, path, twoKeys(f))
	ran := fromConfig(t, home).Env("MYLLRA_AGENT", "fredrik-claude").Args("agent", "rename", "fredrik-claude", "fredrik-main", "--json").Run()
	// --json: the answer alone on standard output, what was done on standard error.
	if ran.Code != 0 {
		t.Fatalf("got %s", ran)
	}
	expectPrinted(t, ran.Stdout, answer)
	expectIn(t, ran.Stderr, "from [agents.fredrik-claude] to [agents.fredrik-main]",
		"--agent or MYLLRA_AGENT names it fredrik-claude: name it fredrik-main from now on")
	readConfig(t, path).expectAgentKey(t, "fredrik-main", fake.Key)
}

func TestAgentRenameLeavesAConfigFileItShouldNotChange(t *testing.T) {
	t.Parallel()
	// A file for another server.
	home := testkit.Home(t)
	path := configFile(home)
	other := "url = \"https://other.example\"\n\n[agents.fredrik-agy]\nkey = \"other-key\"\n"
	writeFile(t, path, other)
	f := serving(t, "POST", "/api/v1/agents/fredrik-agy/rename", 200, renamed("fredrik-lab", "fredrik-agy"))
	ran := run(t, home, f, "agent", "rename", "fredrik-agy", "fredrik-lab").OK(t)
	expectIn(t, ran.Stdout, path+" keeps [agents.fredrik-agy] for https://other.example, not for this server: left as it is")
	if readFile(t, path) != other {
		t.Fatal("the file changed")
	}

	// A file that has the new handle already.
	both := twoKeys(f) + "\n[agents.fredrik-lab]\nkey = \"lab-key\"\n"
	writeFile(t, path, both)
	f.Reply("POST", "/api/v1/agents/fredrik-agy/rename", 200, renamed("fredrik-lab", "fredrik-agy"))
	ran = run(t, home, f, "agent", "rename", "fredrik-agy", "fredrik-lab").OK(t)
	expectIn(t, ran.Stdout, path+" already has [agents.fredrik-lab]: [agents.fredrik-agy] left as it is")
	if readFile(t, path) != both {
		t.Fatal("the file changed")
	}

	// A refused rename changes nothing, and a file without the agent is not written.
	writeFile(t, path, twoKeys(f))
	f.ReplyError("POST", "/api/v1/agents/fredrik-agy/rename", 409, "conflict", "fredrik-lab is taken")
	ran = run(t, home, f, "agent", "rename", "fredrik-agy", "fredrik-lab").Failed(t)
	expectIn(t, ran.Stderr, "fredrik-lab is taken")
	if readFile(t, path) != twoKeys(f) {
		t.Fatal("the file changed")
	}
	none := testkit.Home(t)
	g := serving(t, "POST", "/api/v1/agents/fredrik-agy/rename", 200, renamed("fredrik-lab", "fredrik-agy"))
	ran = run(t, none, g, "agent", "rename", "fredrik-agy", "fredrik-lab").OK(t)
	if strings.Contains(ran.Stdout, "config") {
		t.Fatalf("got %q", ran.Stdout)
	}
	expectMissing(t, configFile(none))
}
