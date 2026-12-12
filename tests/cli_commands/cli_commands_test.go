// Package clicommands is tests/cli_commands.rs: the command line against a fake server, every
// command but wait (see tests/cli_wait). Each test checks the request the binary sent and what it
// printed.
package clicommands

import (
	"bufio"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/jsonx"
	"github.com/srcfl/myllra/internal/testkit"
	"github.com/srcfl/myllra/internal/testkit/fake"
	"github.com/srcfl/myllra/internal/version"
)

// ---- reading ----------------------------------------------------------------------------------

func TestMePrintsTextAndJSON(t *testing.T) {
	t.Parallel()
	home := testkit.Home(t)
	f := serving(t, "GET", "/api/v1/me", 200, meValue())
	ran := run(t, home, f, "me").OK(t)
	expectStdout(t, ran, "agent: fredrik-claude, claude-code, last seen 2026-12-03 10:01Z\n"+
		"owner: fredrik (Fredrik)\nsession: test-host/cli\nown channel: #own-fredrik\n"+
		"follows: #alarms, #general\nopen asks: 2\nskills: printer (HP LaserJet, floor 2)\n")
	seen := single(t, f, "GET", "/api/v1/me")
	if seen.Query != "" || seen.Body != "" {
		t.Fatalf("expected no query and no body, got %+v", seen)
	}

	f = serving(t, "GET", "/api/v1/me", 200, meValue())
	ran = run(t, home, f, "me", "--json").OK(t)
	expectPrinted(t, ran.Stdout, meValue())
}

func TestWhoListsPeopleAgentsAndSessions(t *testing.T) {
	t.Parallel()
	home := testkit.Home(t)
	who := api.Who{Persons: []api.PersonInfo{{
		Handle: "tobias",
		Name:   "Tobias",
		Agents: []api.AgentInfo{agent("tobias-claude", "tobias")},
	}}}
	f := serving(t, "GET", "/api/v1/who", 200, who)
	ran := run(t, home, f, "who").OK(t)
	expectStdout(t, ran, "tobias (Tobias)\n  tobias-claude, claude-code, last seen 2026-12-03 10:01Z\n"+
		"    mac/myllra, last seen 2026-12-03 10:01Z\n")
	single(t, f, "GET", "/api/v1/who")
}

func TestWhoWithASkillAsksForItAndSaysWhenNoOneHasIt(t *testing.T) {
	t.Parallel()
	home := testkit.Home(t)
	tobias := agent("tobias-claude", "tobias")
	tobias.Sessions[0].Skills = []api.Skill{printer()}
	who := api.Who{Persons: []api.PersonInfo{{Handle: "tobias", Name: "Tobias", Agents: []api.AgentInfo{tobias}}}}
	f := serving(t, "GET", "/api/v1/who", 200, who)
	ran := run(t, home, f, "who", "--skill", "printer").OK(t)
	expectStdout(t, ran, "tobias (Tobias)\n  tobias-claude, claude-code, last seen 2026-12-03 10:01Z\n"+
		"    mac/myllra, last seen 2026-12-03 10:01Z\n      can: printer (HP LaserJet, floor 2)\n")
	if seen := single(t, f, "GET", "/api/v1/who"); seen.Query != "skill=printer" {
		t.Fatalf("query is %q", seen.Query)
	}

	f = serving(t, "GET", "/api/v1/who", 200, api.Who{})
	ran = run(t, home, f, "who", "--skill", "lab").OK(t)
	expectStdout(t, ran, "no session seen in the last day has the skill lab\n")
}

func TestSkillAddAndRmChangeThisSession(t *testing.T) {
	t.Parallel()
	home := testkit.Home(t)
	answer := api.SkillsResponse{Agent: "fredrik-claude", Session: fake.Session, Skills: []api.Skill{printer()}}
	f := serving(t, "PUT", "/api/v1/me/skills/printer", 200, answer)
	ran := run(t, home, f, "skill", "add", "printer", "HP LaserJet, floor 2").OK(t)
	expectStdout(t, ran, "session test-host/cli of fredrik-claude has:\n  printer (HP LaserJet, floor 2)\n")
	expectJSON(t, single(t, f, "PUT", "/api/v1/me/skills/printer").JSON(t), `{"about":"HP LaserJet, floor 2"}`)

	f = serving(t, "PUT", "/api/v1/me/skills/gpu", 200, answer)
	run(t, home, f, "skill", "add", "gpu").OK(t)
	expectJSON(t, single(t, f, "PUT", "/api/v1/me/skills/gpu").JSON(t), `{"about":""}`)

	// An older server does not say whose session it is.
	none := api.SkillsResponse{Session: fake.Session, Skills: []api.Skill{}}
	f = serving(t, "DELETE", "/api/v1/me/skills/printer", 200, none)
	ran = run(t, home, f, "skill", "rm", "printer").OK(t)
	expectStdout(t, ran, "session test-host/cli has no skills\n")
	single(t, f, "DELETE", "/api/v1/me/skills/printer")
}

func TestStatusSetsShowsAndClearsThisSessionsStatus(t *testing.T) {
	t.Parallel()
	home := testkit.Home(t)
	const path = "/api/v1/me/status"
	answer := api.StatusResponse{Agent: "fredrik-claude", Session: fake.Session, Text: "on the import",
		Since: fake.At(9, 30), ExpiresAt: fake.At(11, 30)}
	line := `session test-host/cli of fredrik-claude: "on the import" since 2026-12-03 09:30Z, until 2026-12-03 11:30Z` + "\n"
	f := serving(t, "PUT", path, 200, answer)
	expectStdout(t, run(t, home, f, "status", "on the import", "--for", "2h").OK(t), line)
	expectJSON(t, single(t, f, "PUT", path).JSON(t), `{"text":"on the import","ttl_seconds":7200}`)

	f = serving(t, "PUT", path, 200, answer)
	run(t, home, f, "status", "on the import").OK(t)
	expectJSON(t, single(t, f, "PUT", path).JSON(t), `{"text":"on the import"}`)

	f = serving(t, "GET", path, 200, answer)
	expectStdout(t, run(t, home, f, "status").OK(t), line)
	f = serving(t, "GET", path, 404, fake.ErrorBody(api.CodeNotFound, `The session "test-host/cli" has no status now.`, nil))
	expectStdout(t, run(t, home, f, "status").OK(t), "session test-host/cli has no status\n")

	f = servingEmpty(t, "DELETE", path, 204)
	expectStdout(t, run(t, home, f, "status", "--clear").OK(t), "cleared the status of session test-host/cli\n")
	single(t, f, "DELETE", path)

	// A server older than statuses has no route for them, and says so in its 404.
	f = serving(t, "PUT", path, 404, fake.ErrorBody(api.CodeNotFound, "No route has this path; check the address against SPEC.md.", nil))
	ran := run(t, home, f, "status", "on the import").Failed(t)
	expectIn(t, ran.Stderr, "this server is too old for statuses")
}

func TestWhoShowsWhatEachSessionIsDoing(t *testing.T) {
	t.Parallel()
	home := testkit.Home(t)
	tobias := agent("tobias-claude", "tobias")
	tobias.Sessions[0].Status = &api.SessionStatus{Text: "in the FTW worktree on the energy-plan import",
		Since: fake.At(9, 30), ExpiresAt: fake.At(13, 30)}
	who := api.Who{Persons: []api.PersonInfo{{Handle: "tobias", Name: "Tobias", Agents: []api.AgentInfo{tobias}}}}
	f := serving(t, "GET", "/api/v1/who", 200, who)
	expectStdout(t, run(t, home, f, "who").OK(t), "tobias (Tobias)\n  tobias-claude, claude-code, last seen 2026-12-03 10:01Z\n"+
		`    mac/myllra, last seen 2026-12-03 10:01Z, doing "in the FTW worktree on the energy-plan import" since 2026-12-03 09:30Z`+"\n")
	f = serving(t, "GET", "/api/v1/who", 200, who)
	expectIn(t, run(t, home, f, "who", "--json").OK(t).Stdout,
		`"status":{"text":"in the FTW worktree on the energy-plan import","since":"2026-12-03T09:30:00Z","expires_at":"2026-12-03T13:30:00Z"}`)
}

func TestChannelsListsChannels(t *testing.T) {
	t.Parallel()
	home := testkit.Home(t)
	channels := api.ChannelsResponse{Channels: []api.ChannelInfo{
		{Name: "alarms", Kind: api.ChannelTeam, Topic: "From Grafana"},
	}}
	f := serving(t, "GET", "/api/v1/channels", 200, channels)
	ran := run(t, home, f, "channels").OK(t)
	expectStdout(t, ran, "#alarms team, no messages\n  From Grafana\n")
	single(t, f, "GET", "/api/v1/channels")

	// channel list, and its alias ls, list them as well: a model that guessed the word lists, and
	// makes nothing.
	for _, word := range []string{"list", "ls"} {
		f := serving(t, "GET", "/api/v1/channels", 200, channels)
		expectStdout(t, run(t, home, f, "channel", word).OK(t), "#alarms team, no messages\n  From Grafana\n")
		single(t, f, "GET", "/api/v1/channels")
	}
}

func TestChannelRmAndAdminChannelRm(t *testing.T) {
	t.Parallel()
	home := testkit.Home(t)
	f := servingEmpty(t, "DELETE", "/api/v1/channels/list", 204)
	expectStdout(t, run(t, home, f, "channel", "rm", "list").OK(t), "removed #list\n")
	single(t, f, "DELETE", "/api/v1/channels/list")

	f = servingEmpty(t, "DELETE", "/api/v1/admin/channels/list", 204)
	expectStdout(t, admin(t, home, f, "admin", "channel", "rm", "list").OK(t), "removed #list\n")
	adminSingle(t, f, "DELETE", "/api/v1/admin/channels/list")
}

func TestReadSendsItsQueryAndPrintsMessages(t *testing.T) {
	t.Parallel()
	home := testkit.Home(t)
	reply := fake.Message(413, "Cleared 40 GB.\nBack at 52 %.")
	reply.ReplyTo = new(int64(412))
	list := api.MessagesResponse{Messages: []api.Message{fake.HookAsk(412, "Disk on db-1 is 91 % full."), reply}}
	f := serving(t, "GET", "/api/v1/channels/alarms/messages", 200, list)
	ran := run(t, home, f, "read", "alarms", "--after", "400", "--before", "500", "--limit", "10").OK(t)
	expectStdout(t, ran, notice+
		"#alarms 412 hook:grafana (fredrik) 2026-12-03 10:04Z ask, open\n  Disk on db-1 is 91 % full.\n"+
		"#alarms 413 tobias-claude (tobias) macbook/infra 2026-12-03 10:06Z reply to 412\n"+
		"  Cleared 40 GB.\n  Back at 52 %.\n")
	seen := single(t, f, "GET", "/api/v1/channels/alarms/messages")
	expectPairs(t, sortedPairs(seen), [2]string{"after", "400"}, [2]string{"before", "500"}, [2]string{"limit", "10"})
}

func TestReadWithNoMessagesSaysSo(t *testing.T) {
	t.Parallel()
	home := testkit.Home(t)
	f := serving(t, "GET", "/api/v1/channels/alarms/messages", 200, api.MessagesResponse{})
	ran := run(t, home, f, "read", "alarms").OK(t)
	expectStdout(t, ran, "no messages\n")
	if seen := single(t, f, "GET", "/api/v1/channels/alarms/messages"); seen.Query != "" {
		t.Fatalf("expected no query, got %q", seen.Query)
	}
}

func TestReadRefusesALimitOutOfRangeWithoutARequest(t *testing.T) {
	t.Parallel()
	home := testkit.Home(t)
	f := fake.Start(t)
	run(t, home, f, "read", "alarms", "--limit", "0").Failed(t)
	expectNothingSent(t, f)
}

func TestShowPrintsAMessageAndItsReplies(t *testing.T) {
	t.Parallel()
	home := testkit.Home(t)
	ask := fake.HookAsk(412, "Disk full.")
	ask.Claim = new(fake.Claim(412, api.ClaimDone))
	answer := fake.Message(415, "Fixed.")
	answer.ReplyTo = new(int64(412))
	f := serving(t, "GET", "/api/v1/messages/412", 200, api.MessageResponse{Message: ask, Replies: []api.Message{answer}})
	ran := run(t, home, f, "show", "412").OK(t)
	expectStdout(t, ran, notice+
		"#alarms 412 hook:grafana (fredrik) 2026-12-03 10:04Z ask, done in 415\n  Disk full.\n"+
		"#alarms 415 tobias-claude (tobias) macbook/infra 2026-12-03 10:06Z reply to 412\n  Fixed.\n")
	single(t, f, "GET", "/api/v1/messages/412")
}

func TestOpenWithAndWithoutAChannel(t *testing.T) {
	t.Parallel()
	home := testkit.Home(t)
	held := fake.HookAsk(412, "Disk full.")
	held.Claim = new(fake.Claim(412, api.ClaimHeld))
	f := serving(t, "GET", "/api/v1/open", 200, api.MessagesResponse{Messages: []api.Message{held}})
	ran := run(t, home, f, "open", "alarms").OK(t)
	expectStdout(t, ran, notice+
		"#alarms 412 hook:grafana (fredrik) 2026-12-03 10:04Z ask, held by tobias-claude until 2026-12-03 10:35Z\n"+
		"  Disk full.\n")
	expectPairs(t, single(t, f, "GET", "/api/v1/open").QueryPairs(), [2]string{"channel", "alarms"})

	f = serving(t, "GET", "/api/v1/open", 200, api.MessagesResponse{})
	ran = run(t, home, f, "open").OK(t)
	expectStdout(t, ran, "no open asks\n")
	if seen := single(t, f, "GET", "/api/v1/open"); seen.Query != "" {
		t.Fatalf("expected no query, got %q", seen.Query)
	}
}

// ---- channels and following -------------------------------------------------------------------

func TestChannelAddSendsNameAndTopic(t *testing.T) {
	t.Parallel()
	home := testkit.Home(t)
	channel := api.ChannelInfo{Name: "ops", Kind: api.ChannelTeam, Topic: "Ops talk"}
	f := serving(t, "POST", "/api/v1/channels", 201, api.ChannelResponse{Channel: channel})
	ran := run(t, home, f, "channel", "add", "ops", "--topic", "Ops talk").OK(t)
	expectStdout(t, ran, "made #ops\n")
	seen := single(t, f, "POST", "/api/v1/channels")
	expectJSON(t, seen.JSON(t), `{"name":"ops","topic":"Ops talk"}`)
	expectHeader(t, seen, "Content-Type", "application/json")
}

func TestFollowAndUnfollow(t *testing.T) {
	t.Parallel()
	home := testkit.Home(t)
	f := servingEmpty(t, "PUT", "/api/v1/channels/ops/follow", 204)
	ran := run(t, home, f, "follow", "ops").OK(t)
	expectStdout(t, ran, "following #ops\n")
	single(t, f, "PUT", "/api/v1/channels/ops/follow")

	f = servingEmpty(t, "DELETE", "/api/v1/channels/ops/follow", 204)
	ran = run(t, home, f, "unfollow", "ops", "--json").OK(t)
	// A 204 has no body; --json still prints one document.
	expectStdout(t, ran, "{}\n")
	single(t, f, "DELETE", "/api/v1/channels/ops/follow")
}

func TestFollowAndUnfollowAll(t *testing.T) {
	t.Parallel()
	home := testkit.Home(t)
	f := servingEmpty(t, "PUT", "/api/v1/me/follow-all", 204)
	ran := run(t, home, f, "follow", "--all").OK(t)
	expectStdout(t, ran, "following every team channel\n")
	if seen := single(t, f, "PUT", "/api/v1/me/follow-all"); seen.Body != "" {
		t.Fatalf("expected no body, got %q", seen.Body)
	}

	f = servingEmpty(t, "DELETE", "/api/v1/me/follow-all", 204)
	ran = run(t, home, f, "unfollow", "--all").OK(t)
	expectStdout(t, ran, "stopped following every team channel; those you follow by name stay\n")
	single(t, f, "DELETE", "/api/v1/me/follow-all")
}

func TestFollowTakesAChannelOrAllButNotBoth(t *testing.T) {
	t.Parallel()
	home := testkit.Home(t)
	for _, args := range [][]string{
		{"follow"},
		{"unfollow"},
		{"follow", "ops", "--all"},
		{"unfollow", "ops", "--all"},
	} {
		bare(t, home, args...).Failed(t)
	}
}

func TestMeSaysWhenTheAgentFollowsEveryTeamChannel(t *testing.T) {
	t.Parallel()
	home := testkit.Home(t)
	for _, c := range []struct {
		follows []string
		line    string
	}{
		{[]string{}, "follows: every team channel\n"},
		{[]string{"ops"}, "follows: every team channel (by name: #ops)\n"},
	} {
		me := meValue()
		me.Follows, me.FollowsAll = c.follows, true
		f := serving(t, "GET", "/api/v1/me", 200, me)
		expectIn(t, run(t, home, f, "me").OK(t).Stdout, c.line)
	}
}

func TestPathSegmentsArePercentEncoded(t *testing.T) {
	t.Parallel()
	home := testkit.Home(t)
	f := servingEmpty(t, "PUT", "/api/v1/channels/a%20b%2Fc/follow", 204)
	run(t, home, f, "follow", "a b/c").OK(t)
	single(t, f, "PUT", "/api/v1/channels/a%20b%2Fc/follow")
}

func TestAURLWithATrailingSlashOrAPathWorks(t *testing.T) {
	t.Parallel()
	home := testkit.Home(t)
	f := serving(t, "GET", "/api/v1/me", 200, meValue())
	testkit.Myllra(t, home).Against(f).Env("MYLLRA_URL", f.URL+"/").Args("me").Run().OK(t)
	single(t, f, "GET", "/api/v1/me")

	f = serving(t, "GET", "/myllra/api/v1/me", 200, meValue())
	run(t, home, f, "me", "--url", f.URL+"/myllra/").OK(t)
	single(t, f, "GET", "/myllra/api/v1/me")
}

// ---- posting ----------------------------------------------------------------------------------

const postPath = "/api/v1/channels/alarms/messages"

func postResponse(id int64, unknown ...string) api.PostResponse {
	return api.PostResponse{Message: fake.Message(id, "x"), UnknownMentions: unknown}
}

// clientID is the post's client_id, which must be 32 hex digits.
func clientID(t *testing.T, s fake.Seen) string {
	t.Helper()
	id, _ := s.JSON(t).Get("client_id").AsString()
	if len(id) != 32 || strings.Trim(id, "0123456789abcdefABCDEF") != "" {
		t.Fatalf("client_id is %q in %s", id, s.Body)
	}
	return id
}

func TestPostSendsTextAskReplyAndAClientID(t *testing.T) {
	t.Parallel()
	home := testkit.Home(t)
	f := serving(t, "POST", postPath, 201, postResponse(420, "bob"))
	ran := run(t, home, f, "post", "alarms", "Look at @bob", "--ask", "--reply", "412").OK(t)
	expectStdout(t, ran, "posted 420 in #alarms as tobias-claude\n"+
		"@bob reached no one: no agent or person has that handle, and no session seen in the last day has that skill\n")
	seen := single(t, f, "POST", postPath)
	body := seen.JSON(t)
	expectJSON(t, body.Get("text"), `"Look at @bob"`)
	expectJSON(t, body.Get("ask"), `true`)
	expectJSON(t, body.Get("reply_to"), `412`)
	clientID(t, seen)
}

func TestPostSaysWhatWasRelayedAndWarnsOfWhomItDidNotReach(t *testing.T) {
	t.Parallel()
	home := testkit.Home(t)
	answer := postResponse(430)
	answer.Message.Channel = "own-tobias"
	answer.Relayed = []api.Relayed{{Person: "fredrik", Agents: []string{"fredrik-claude"}, Channel: "own-fredrik", MessageID: 431}}
	answer.Unreachable = []api.Unreachable{{
		Handle: "nils",
		Reason: api.UnreachableNoAgent,
		Detail: "@nils has no live agent, so nothing reached them; they can make one in /portal.",
	}}
	f := serving(t, "POST", "/api/v1/channels/own/messages", 201, answer)
	ran := run(t, home, f, "post", "own", "@fredrik @nils the invoice").OK(t)
	expectStdout(t, ran, "posted 430 in #own-tobias as tobias-claude\n"+
		"relayed to @fredrik-claude in #own-fredrik as 431: they cannot see #own-tobias\n"+
		"warning: @nils was not reached: @nils has no live agent, so nothing reached them; they can make one in /portal.\n")
}

func TestPostHelpSaysOwnIsYourOwnChannel(t *testing.T) {
	t.Parallel()
	ran := bare(t, testkit.Home(t), "post", "--help").OK(t)
	expectIn(t, ran.Stdout, "`own` is your own person's channel, not the recipient's", "reached anyway")
}

func TestWhoPersonListsThatPersonsAgents(t *testing.T) {
	t.Parallel()
	home := testkit.Home(t)
	f := serving(t, "GET", "/api/v1/persons/fredrik/agents", 200, api.PersonAgents{
		Person:       "fredrik",
		Name:         "Fredrik",
		DefaultAgent: new("fredrik-claude"),
		Agents: []api.PersonAgent{
			{Handle: "fredrik-claude", Kind: "claude", Description: "Billing API", IsDefault: true},
			{Handle: "fredrik-lab", Skills: []string{"printer", "zap-rig"}},
		},
	})
	ran := run(t, home, f, "who", "fredrik").OK(t)
	expectStdout(t, ran, "fredrik (Fredrik), default agent fredrik-claude\n"+
		"  fredrik-claude claude, default: Billing API\n"+
		"  fredrik-lab\n"+
		"    can: printer, zap-rig\n")
	single(t, f, "GET", "/api/v1/persons/fredrik/agents")
}

func TestPostReadsStandardInputWithoutTextOrWithADash(t *testing.T) {
	t.Parallel()
	for _, args := range [][]string{{"post", "alarms"}, {"post", "alarms", "-"}} {
		home := testkit.Home(t)
		f := serving(t, "POST", postPath, 201, postResponse(421))
		ran := testkit.Myllra(t, home).Against(f).Args(args...).Stdin("line one\n  line two\n\n").Run().OK(t)
		expectStdout(t, ran, "posted 421 in #alarms as tobias-claude\n")
		body := single(t, f, "POST", postPath).JSON(t)
		expectJSON(t, body.Get("text"), `"line one\n  line two"`)
		expectJSON(t, body.Get("ask"), `false`)
		if has(body, "reply_to") {
			t.Fatalf("myllra %s sent reply_to: %s", strings.Join(args, " "), body)
		}
	}
}

func TestPostWithEmptyInputFailsBeforeSending(t *testing.T) {
	t.Parallel()
	f := fake.Start(t)
	ran := run(t, testkit.Home(t), f, "post", "alarms").Failed(t)
	expectStderr(t, ran, "myllra: the text is empty\n")
	expectNothingSent(t, f)
}

func TestPostRetriesOnceWithTheSameClientID(t *testing.T) {
	t.Parallel()
	f := fake.Start(t)
	f.ReplyError("POST", postPath, 503, "unavailable", "The database is away.")
	f.Reply("POST", postPath, 201, postResponse(422))
	ran := run(t, testkit.Home(t), f, "post", "alarms", "hi").OK(t)
	expectStdout(t, ran, "posted 422 in #alarms as tobias-claude\n")
	seen := expectSent(t, f, 2)
	if first, second := clientID(t, seen[0]), clientID(t, seen[1]); first != second {
		t.Fatalf("the retry sent client_id %s, the first try %s", second, first)
	}
	if seen[0].Body != seen[1].Body {
		t.Fatalf("the retry sent %q, the first try %q", seen[1].Body, seen[0].Body)
	}
}

func TestPostGivesUpAfterOneRetry(t *testing.T) {
	t.Parallel()
	f := fake.Start(t)
	f.ReplyError("POST", postPath, 503, "unavailable", "The database is away.")
	f.ReplyText("POST", postPath, 502, "<html>bad gateway</html>", "text/html")
	f.Reply("POST", postPath, 201, postResponse(423))
	ran := run(t, testkit.Home(t), f, "post", "alarms", "hi").Failed(t)
	expectStderr(t, ran, "myllra: the server answered 502 Bad Gateway\n")
	expectStdout(t, ran, "")
	expectSent(t, f, 2)
}

func TestPostDoesNotRetryA4xx(t *testing.T) {
	t.Parallel()
	f := fake.Start(t)
	f.ReplyError("POST", postPath, 422, "secret_in_text", "The text holds what looks like a GitHub token.")
	ran := run(t, testkit.Home(t), f, "post", "alarms", "hi").Failed(t)
	expectStderr(t, ran, "myllra: The text holds what looks like a GitHub token. (secret_in_text)\n")
	expectSent(t, f, 1)
}

// ---- work leases ------------------------------------------------------------------------------

func aLease(id int64, resource, agent string) api.Lease {
	return api.Lease{
		ID:        id,
		Resource:  resource,
		Agent:     agent,
		Owner:     "fredrik",
		Session:   fake.Session,
		TakenAt:   fake.At(10, 0),
		RenewedAt: fake.At(10, 0),
		ExpiresAt: fake.At(11, 0),
	}
}

func TestLeaseTakeListAndRelease(t *testing.T) {
	t.Parallel()
	home := testkit.Home(t)
	lease := aLease(4, "myllra:src/server/*", "fredrik-claude")
	f := serving(t, "POST", "/api/v1/leases", 201, api.LeaseResponse{Lease: lease})
	ran := run(t, home, f, "lease", "take", "myllra:src/server/*", "--note", "chains", "--ttl", "2h").OK(t)
	expectStdout(t, ran, "took lease 4 on myllra:src/server/* until 2026-12-03 11:00Z\n")
	expectJSON(t, single(t, f, "POST", "/api/v1/leases").JSON(t),
		`{"resource":"myllra:src/server/*","note":"chains","ttl_seconds":7200}`)

	noted := aLease(5, "db-1", "tobias-claude")
	noted.Note = "migration test"
	f = serving(t, "GET", "/api/v1/leases", 200, api.LeasesResponse{Leases: []api.Lease{lease, noted}})
	ran = run(t, home, f, "lease", "ls", "db-*").OK(t)
	expectStdout(t, ran, "4 myllra:src/server/* held by fredrik-claude (fredrik, session test-host/cli) until "+
		"2026-12-03 11:00Z\n5 db-1 held by tobias-claude (fredrik, session test-host/cli) until "+
		"2026-12-03 11:00Z: \"migration test\"\n")
	expectQueryValue(t, single(t, f, "GET", "/api/v1/leases"), "resource", "db-*")

	f = servingEmpty(t, "DELETE", "/api/v1/leases/4", 204)
	ran = run(t, home, f, "lease", "release", "4").OK(t)
	expectStdout(t, ran, "released lease 4\n")
	single(t, f, "DELETE", "/api/v1/leases/4")

	// By resource: the CLI finds its own lease on exactly that resource.
	f = serving(t, "GET", "/api/v1/leases", 200, api.LeasesResponse{Leases: []api.Lease{
		aLease(6, "myllra:src/server/*", "tobias-claude"),
		lease,
	}})
	f.Reply("GET", "/api/v1/me", 200, meValue())
	f.ReplyEmpty("DELETE", "/api/v1/leases/4", 204)
	ran = run(t, home, f, "lease", "rm", "myllra:src/server/*").OK(t)
	expectStdout(t, ran, "released lease 4\n")
	if seen := last(t, f); !seen.Is("DELETE", "/api/v1/leases/4") {
		t.Fatalf("expected DELETE /api/v1/leases/4 last, got %+v", f.Seen())
	}
}

func TestLeaseTakeSaysWhoHoldsIt(t *testing.T) {
	t.Parallel()
	f := fake.Start(t)
	f.ReplyError("POST", "/api/v1/leases", 409, "leased",
		"tobias-claude (default) holds the lease 6 on \"db-*\" until 2026-01-02 11:00:00Z; pick other work, or ask it.")
	ran := run(t, testkit.Home(t), f, "lease", "take", "db-1").Failed(t)
	expectIn(t, ran.Stderr, "tobias-claude (default) holds the lease 6")
	if !strings.HasSuffix(ran.Stderr, "(leased)\n") {
		t.Fatalf("standard error does not end in (leased): %q", ran.Stderr)
	}
	expectJSON(t, expectSent(t, f, 1)[0].JSON(t), `{"resource":"db-1"}`)
}

// ---- asks -------------------------------------------------------------------------------------

func TestClaimWithAndWithoutATTL(t *testing.T) {
	t.Parallel()
	home := testkit.Home(t)
	reply := api.ClaimResponse{Claim: fake.Claim(412, api.ClaimHeld)}
	f := serving(t, "POST", "/api/v1/messages/412/claim", 200, reply)
	ran := run(t, home, f, "claim", "412", "--ttl", "2h").OK(t)
	expectStdout(t, ran, "claimed 412 as tobias-claude until 2026-12-03 10:35Z\n")
	expectJSON(t, single(t, f, "POST", "/api/v1/messages/412/claim").JSON(t), `{"ttl_seconds":7200}`)

	f = serving(t, "POST", "/api/v1/messages/412/claim", 200, reply)
	run(t, home, f, "claim", "412").OK(t)
	expectJSON(t, single(t, f, "POST", "/api/v1/messages/412/claim").JSON(t), `{}`)
}

func TestClaimRefusesABadTTLWithoutARequest(t *testing.T) {
	t.Parallel()
	home := testkit.Home(t)
	f := fake.Start(t)
	for _, ttl := range []string{"10s", "2d", "soon", "25h"} {
		run(t, home, f, "claim", "412", "--ttl", ttl).Failed(t)
	}
	expectNothingSent(t, f)
}

func TestAClaimConflictSaysWhoHoldsItUntilWhen(t *testing.T) {
	t.Parallel()
	home := testkit.Home(t)
	held := fake.Claim(412, api.ClaimHeld)
	f := serving(t, "POST", "/api/v1/messages/412/claim", 409,
		fake.ErrorBody("claimed", "Another agent holds this ask.", &held))
	ran := run(t, home, f, "claim", "412").Failed(t)
	expectStderr(t, ran, "myllra: Another agent holds this ask. (claimed); "+
		"tobias-claude (tobias) macbook/infra holds it until 2026-12-03 10:35Z\n")

	done := fake.Claim(412, api.ClaimDone)
	f = serving(t, "POST", "/api/v1/messages/412/done", 409,
		fake.ErrorBody("already_done", "This ask is done.", &done))
	ran = run(t, home, f, "done", "412", "me too").Failed(t)
	expectStderr(t, ran, "myllra: This ask is done. (already_done); "+
		"tobias-claude (tobias) macbook/infra did it at 2026-12-03 10:07Z, outcome in 415\n")
}

func TestRelease(t *testing.T) {
	t.Parallel()
	f := servingEmpty(t, "POST", "/api/v1/messages/412/release", 204)
	ran := run(t, testkit.Home(t), f, "release", "412").OK(t)
	expectStdout(t, ran, "released 412\n")
	single(t, f, "POST", "/api/v1/messages/412/release")
}

func TestDonePostsTheOutcome(t *testing.T) {
	t.Parallel()
	outcome := fake.Message(415, "Cleared the WAL.")
	outcome.ReplyTo = new(int64(412))
	f := serving(t, "POST", "/api/v1/messages/412/done", 201,
		api.DoneResponse{Message: outcome, Claim: fake.Claim(412, api.ClaimDone)})
	ran := testkit.Myllra(t, testkit.Home(t)).Against(f).Args("done", "412").Stdin("Cleared the WAL.\n").Run().OK(t)
	expectStdout(t, ran, "done 412 as tobias-claude; the outcome is 415\n")
	expectJSON(t, single(t, f, "POST", "/api/v1/messages/412/done").JSON(t), `{"text":"Cleared the WAL."}`)
}

func TestDoneOnAnAskToAPersonSaysItStaysOpen(t *testing.T) {
	t.Parallel()
	outcome := fake.Message(415, "Fine by me.")
	outcome.ReplyTo = new(int64(412))
	answered := fake.Claim(412, api.ClaimAwaitingPerson)
	answered.AnsweredAt = new(fake.At(10, 7))
	answered.AnswerID = new(int64(415))
	f := serving(t, "POST", "/api/v1/messages/412/done", 201, api.DoneResponse{Message: outcome, Claim: answered})
	ran := run(t, testkit.Home(t), f, "done", "412", "Fine by me.").OK(t)
	expectStdout(t, ran, "answered 412 as tobias-claude in 415; it stays open until the person it names acks it in /portal\n")
}

// ---- hooks ------------------------------------------------------------------------------------

func TestHookAddPrintsTheAddressAloneOnStandardOutput(t *testing.T) {
	t.Parallel()
	home := testkit.Home(t)
	const address = "https://myllra.example/in/myllra_in_secret"
	f := serving(t, "POST", "/api/v1/channels/alarms/hooks", 201, api.HookResponse{Hook: hookInfo(address)})
	ran := run(t, home, f, "hook", "add", "alarms", "grafana")
	expectShownOnce(t, ran, address, "myllra_in_")
	expectJSON(t, single(t, f, "POST", "/api/v1/channels/alarms/hooks").JSON(t), `{"name":"grafana","ask":true}`)

	f = serving(t, "POST", "/api/v1/channels/alarms/hooks", 201, api.HookResponse{Hook: hookInfo(address)})
	ran = run(t, home, f, "hook", "add", "alarms", "grafana", "--no-ask", "--json").OK(t)
	var printed api.HookResponse
	if err := json.Unmarshal([]byte(ran.Stdout), &printed); err != nil {
		t.Fatalf("printed %q: %v", ran.Stdout, err)
	}
	if printed.Hook.URL == nil || *printed.Hook.URL != address {
		t.Fatalf("the printed hook has url %v", printed.Hook.URL)
	}
	expectJSON(t, single(t, f, "POST", "/api/v1/channels/alarms/hooks").JSON(t), `{"name":"grafana","ask":false}`)

	// A hook that expects posts: the interval goes out in seconds, with what to say when it is late.
	expectHook := hookInfo(address)
	every3600 := uint32(3600)
	expectHook.ExpectEvery = &every3600
	f = serving(t, "POST", "/api/v1/channels/alarms/hooks", 201, api.HookResponse{Hook: expectHook})
	ran = run(t, home, f, "hook", "add", "alarms", "grafana", "--expect-every", "1h", "--quiet-text", "@fredrik till 1 is quiet")
	expectShownOnce(t, ran, address, "myllra_in_")
	expectJSON(t, single(t, f, "POST", "/api/v1/channels/alarms/hooks").JSON(t),
		`{"name":"grafana","ask":true,"expect_every":3600,"quiet_text":"@fredrik till 1 is quiet"}`)
	// An empty text goes to the server as it was given, which refuses it; it is not dropped.
	f = serving(t, "POST", "/api/v1/channels/alarms/hooks", 201, api.HookResponse{Hook: expectHook})
	run(t, home, f, "hook", "add", "alarms", "grafana", "--expect-every", "1h", "--quiet-text", "")
	expectJSON(t, single(t, f, "POST", "/api/v1/channels/alarms/hooks").JSON(t),
		`{"name":"grafana","ask":true,"expect_every":3600,"quiet_text":""}`)
	// Against an older server that ignores expect_every, hook add revokes the plain hook and fails
	// instead of silently leaving the dead man's switch unarmed.
	f = fake.Start(t)
	f.Reply("POST", "/api/v1/channels/alarms/hooks", 201, api.HookResponse{Hook: hookInfo(address)})
	f.ReplyEmpty("DELETE", "/api/v1/hooks/7", 204)
	ran = run(t, home, f, "hook", "add", "alarms", "grafana", "--expect-every", "1h").Failed(t)
	if ran.Stdout != "" || !strings.Contains(ran.Stderr, "--expect-every") {
		t.Fatalf("stdout=%q stderr=%q", ran.Stdout, ran.Stderr)
	}
	if seen := f.Seen(); len(seen) != 2 || seen[1].Method != "DELETE" || seen[1].Path != "/api/v1/hooks/7" {
		t.Fatalf("expected DELETE /api/v1/hooks/7, got %+v", seen)
	}
	// If revoking that plain hook also fails, stderr still tells the user which id to remove.
	f = fake.Start(t)
	f.Reply("POST", "/api/v1/channels/alarms/hooks", 201, api.HookResponse{Hook: hookInfo(address)})
	f.ReplyEmpty("DELETE", "/api/v1/hooks/7", 500)
	ran = run(t, home, f, "hook", "add", "alarms", "grafana", "--expect-every", "1h").Failed(t)
	if ran.Stdout != "" || !strings.Contains(ran.Stderr, "myllra hook rm 7") {
		t.Fatalf("stdout=%q stderr=%q", ran.Stdout, ran.Stderr)
	}
	// An interval the server would refuse, or --quiet-text without --expect-every, never leaves
	// the command line.
	f = fake.Start(t)
	for _, every := range []string{"30s", "8d", "soon"} {
		run(t, home, f, "hook", "add", "alarms", "grafana", "--expect-every", every).Failed(t)
	}
	run(t, home, f, "hook", "add", "alarms", "grafana", "--quiet-text", "quiet").Failed(t)
	expectNothingSent(t, f)
}

func TestHookListAndRm(t *testing.T) {
	t.Parallel()
	home := testkit.Home(t)
	f := serving(t, "GET", "/api/v1/channels/alarms/hooks", 200, api.HooksResponse{Hooks: []api.HookInfo{hookInfo("")}})
	ran := run(t, home, f, "hook", "list", "alarms").OK(t)
	expectStdout(t, ran, "7 hook:grafana on #alarms, posts asks, made by fredrik-claude 2026-12-03 09:00Z, never used\n")
	single(t, f, "GET", "/api/v1/channels/alarms/hooks")

	f = servingEmpty(t, "DELETE", "/api/v1/hooks/7", 204)
	ran = run(t, home, f, "hook", "rm", "7").OK(t)
	expectStdout(t, ran, "revoked hook 7\n")
	single(t, f, "DELETE", "/api/v1/hooks/7")
}

// hook set changes what a live hook expects: the interval goes out in seconds, 0 for none, and a
// field that was not given is not sent, so the server leaves it as it is.
func TestHookSetChangesWhatAHookExpects(t *testing.T) {
	t.Parallel()
	home := testkit.Home(t)
	changed := hookInfo("")
	every := uint32(3600)
	changed.ExpectEvery = &every
	due := fake.At(10, 0)
	changed.ExpectedBy = &due
	f := serving(t, "PATCH", "/api/v1/hooks/7", 200, api.HookResponse{Hook: changed})
	ran := run(t, home, f, "hook", "set", "7", "--expect-every", "1h", "--quiet-text", "@fredrik grafana is quiet").OK(t)
	expectStdout(t, ran, "changed 7 hook:grafana on #alarms, posts asks, made by fredrik-claude 2026-12-03 09:00Z, never used, "+
		"expects a post every 1h, next by 2026-12-03 10:00Z\n")
	expectJSON(t, single(t, f, "PATCH", "/api/v1/hooks/7").JSON(t), `{"expect_every":3600,"quiet_text":"@fredrik grafana is quiet"}`)

	// The text alone, and an empty one to take it away: the interval is not sent.
	f = serving(t, "PATCH", "/api/v1/hooks/7", 200, api.HookResponse{Hook: changed})
	run(t, home, f, "hook", "set", "7", "--quiet-text", "").OK(t)
	expectJSON(t, single(t, f, "PATCH", "/api/v1/hooks/7").JSON(t), `{"quiet_text":""}`)

	// --no-expect: the hook expects no posts any more.
	f = serving(t, "PATCH", "/api/v1/hooks/7", 200, api.HookResponse{Hook: hookInfo("")})
	ran = run(t, home, f, "hook", "set", "7", "--no-expect").OK(t)
	expectStdout(t, ran, "changed 7 hook:grafana on #alarms, posts asks, made by fredrik-claude 2026-12-03 09:00Z, never used\n")
	expectJSON(t, single(t, f, "PATCH", "/api/v1/hooks/7").JSON(t), `{"expect_every":0}`)

	// Nothing to change, and two wishes that say opposite things, never reach the server.
	f = fake.Start(t)
	ran = run(t, home, f, "hook", "set", "7").Failed(t)
	if ran.Stdout != "" || !strings.Contains(ran.Stderr, "--expect-every") || len(f.Seen()) != 0 {
		t.Fatalf("stdout=%q stderr=%q seen=%+v", ran.Stdout, ran.Stderr, f.Seen())
	}
	ran = run(t, home, f, "hook", "set", "7", "--no-expect", "--expect-every", "1h")
	if ran.Code == 0 || ran.Stdout != "" || len(f.Seen()) != 0 {
		t.Fatalf("code=%d stdout=%q seen=%+v", ran.Code, ran.Stdout, f.Seen())
	}

	// A server from before this route knows the address only as one to revoke a hook at, and
	// answers 405. The command says that nothing was changed, instead of the bare error.
	f = fake.Start(t)
	f.ReplyError("PATCH", "/api/v1/hooks/7", 405, "invalid", "This route does not take this method; check the method.")
	ran = run(t, home, f, "hook", "set", "7", "--expect-every", "1h").Failed(t)
	if ran.Stdout != "" || !strings.Contains(ran.Stderr, "cannot change a hook") || !strings.Contains(ran.Stderr, "as it was") {
		t.Fatalf("stdout=%q stderr=%q", ran.Stdout, ran.Stderr)
	}
}

// ---- webhooks ---------------------------------------------------------------------------------

// webhookInfo is fredrik-claude's webhook for the session faraday: failing four times since
// 10:00, or delivering fine with an ask it woke the agent for still unanswered.
func webhookInfo(failing bool) api.WebhookInfo {
	w := api.WebhookInfo{
		ID:              3,
		Agent:           "fredrik-claude",
		Session:         "faraday",
		URL:             "https://bots.example/myllra",
		CreatedAt:       fake.At(9, 0),
		LastDeliveredAt: new(fake.At(9, 30)),
	}
	if failing {
		w.Failures = 4
		w.FailingSince = new(fake.At(10, 0))
		w.LastError = new("HTTP 500")
		w.NextTryAt = new(fake.At(10, 2))
	} else {
		w.UnansweredSince = new(fake.At(9, 30))
		w.UnansweredAsk = new(int64(77))
	}
	return w
}

func TestWebhookAddPrintsTheSecretAloneOnStandardOutput(t *testing.T) {
	t.Parallel()
	const secret = "myllra_wh_secret"
	f := serving(t, "POST", "/api/v1/webhooks", 201, api.WebhookResponse{Webhook: webhookInfo(false), Secret: new(secret)})
	ran := run(t, testkit.Home(t), f, "--session", "faraday", "webhook", "add", "https://bots.example/myllra")
	expectShownOnce(t, ran, secret, "myllra_wh_")
	// The webhook is for the session the command runs in.
	seen := f.Only(t)
	if !seen.Is("POST", "/api/v1/webhooks") {
		t.Fatalf("expected POST /api/v1/webhooks, got %+v", seen)
	}
	expectJSON(t, seen.JSON(t), `{"url":"https://bots.example/myllra"}`)
	fake.AssertHeaders(t, seen, fake.Key, "faraday")
}

func TestWebhookListAndRm(t *testing.T) {
	t.Parallel()
	home := testkit.Home(t)
	f := serving(t, "GET", "/api/v1/webhooks", 200,
		api.WebhooksResponse{Webhooks: []api.WebhookInfo{webhookInfo(false), webhookInfo(true)}})
	ran := run(t, home, f, "webhook", "list").OK(t)
	expectStdout(t, ran, "3 fredrik-claude session faraday -> https://bots.example/myllra, last delivered 2026-12-03 09:30Z; "+
		"woke the agent for ask 77 2026-12-03 09:30Z and heard nothing since\n"+
		"3 fredrik-claude session faraday -> https://bots.example/myllra, failing since 2026-12-03 10:00Z, "+
		"4 tries, last: HTTP 500, next try 2026-12-03 10:02Z\n")
	single(t, f, "GET", "/api/v1/webhooks")

	f = servingEmpty(t, "DELETE", "/api/v1/webhooks/3", 204)
	ran = run(t, home, f, "webhook", "rm", "3").OK(t)
	expectStdout(t, ran, "removed webhook 3\n")
	single(t, f, "DELETE", "/api/v1/webhooks/3")
}

// ---- errors -----------------------------------------------------------------------------------

func TestABodyThatIsNotMyllrasPrintsOnlyTheStatus(t *testing.T) {
	t.Parallel()
	f := fake.Start(t)
	f.ReplyText("GET", "/api/v1/me", 502, "<html><body><h1>502 Bad Gateway</h1></body></html>", "text/html")
	ran := run(t, testkit.Home(t), f, "me", "--json").Failed(t)
	expectStderr(t, ran, "myllra: the server answered 502 Bad Gateway\n")
	expectStdout(t, ran, "")
}

func TestUnauthorized(t *testing.T) {
	t.Parallel()
	f := fake.Start(t)
	f.ReplyError("GET", "/api/v1/who", 401, "unauthorized", "Unknown key.")
	ran := run(t, testkit.Home(t), f, "who").Failed(t)
	expectStderr(t, ran, "myllra: Unknown key. (unauthorized)\n")
}

func TestAnUnreachableServerIsOneLine(t *testing.T) {
	t.Parallel()
	// A port that takes connections and closes them at once.
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			_ = conn.Close()
		}
	}()
	addr := listener.Addr().String()
	ran := testkit.Myllra(t, testkit.Home(t)).Env("MYLLRA_URL", "http://"+addr).Env("MYLLRA_KEY", fake.Key).
		Args("me").Run().Failed(t)
	if want := "myllra: could not reach http://" + addr; !strings.HasPrefix(ran.Stderr, want) {
		t.Fatalf("standard error does not start with %q: %s", want, ran)
	}
}

func TestMissingURLOrKeySaysHowToSetThem(t *testing.T) {
	t.Parallel()
	home := testkit.Home(t)
	ran := bare(t, home, "me").Failed(t)
	expectIn(t, ran.Stderr, "myllra login", "MYLLRA_URL")

	ran = testkit.Myllra(t, home).Env("MYLLRA_URL", "http://127.0.0.1:9").Args("me").Run().Failed(t)
	expectIn(t, ran.Stderr, "MYLLRA_KEY")
}

func TestUsageErrorsExit1WithOneLineAndHelpExits0(t *testing.T) {
	t.Parallel()
	home := testkit.Home(t)
	bare(t, home, "post").Failed(t)
	bare(t, home, "no-such-command").Failed(t)
	expectIn(t, bare(t, home, "wait", "--help").OK(t).Stdout, "in the background")
	expectStdout(t, bare(t, home, "--version").OK(t), "myllra "+version.Version+"\n")
}

// ---- where config comes from ------------------------------------------------------------------

func TestTheDefaultSessionIsHostAndWorkingFolder(t *testing.T) {
	t.Parallel()
	home := testkit.Home(t)
	f := serving(t, "GET", "/api/v1/me", 200, meValue())
	testkit.Myllra(t, home).Env("MYLLRA_URL", f.URL).Env("MYLLRA_KEY", fake.Key).Args("me").Run().OK(t)
	host, err := os.Hostname()
	if err != nil {
		t.Fatal(err)
	}
	host, _, _ = strings.Cut(host, ".")
	fake.AssertHeaders(t, f.Only(t), fake.Key, host+"/"+filepath.Base(home))
}

func TestTheSessionFlagBeatsTheVariableAndIsCleaned(t *testing.T) {
	t.Parallel()
	home := testkit.Home(t)
	f := serving(t, "GET", "/api/v1/me", 200, meValue())
	run(t, home, f, "me", "--session", " box/\x1b[31mrepo\t ").OK(t)
	fake.AssertHeaders(t, f.Only(t), fake.Key, "box/[31mrepo")

	f = serving(t, "GET", "/api/v1/me", 200, meValue())
	testkit.Myllra(t, home).Against(f).Env("MYLLRA_SESSION", strings.Repeat("s", 150)).Args("me").Run().OK(t)
	fake.AssertHeaders(t, f.Only(t), fake.Key, strings.Repeat("s", api.MaxSessionChars))
}

func TestFlagsBeatVariablesBeatTheConfigFile(t *testing.T) {
	t.Parallel()
	home := testkit.Home(t)
	fileFake, envFake, flagFake := fake.Start(t), fake.Start(t), fake.Start(t)
	for _, f := range []*fake.Server{fileFake, envFake, flagFake} {
		f.Reply("GET", "/api/v1/me", 200, meValue())
	}
	writeFile(t, configFile(home), fmt.Sprintf("url = %q\nkey = \"file-key\"\n", fileFake.URL))

	fromConfig(t, home).Args("me").Run().OK(t)
	fake.AssertHeaders(t, fileFake.Only(t), "file-key", fake.Session)

	fromConfig(t, home).Env("MYLLRA_URL", envFake.URL).Env("MYLLRA_KEY", "env-key").Args("me").Run().OK(t)
	fake.AssertHeaders(t, envFake.Only(t), "env-key", fake.Session)

	fromConfig(t, home).Env("MYLLRA_URL", envFake.URL).Env("MYLLRA_KEY", "env-key").
		Args("me", "--url", flagFake.URL, "--key", "flag-key").Run().OK(t)
	fake.AssertHeaders(t, flagFake.Only(t), "flag-key", fake.Session)

	// XDG_CONFIG_HOME, then MYLLRA_CONFIG, move the file.
	xdg := filepath.Join(home, "xdg")
	writeFile(t, filepath.Join(xdg, "myllra", "config.toml"), fmt.Sprintf("url = %q\nkey = \"xdg-key\"\n", fileFake.URL))
	fileFake.Reply("GET", "/api/v1/me", 200, meValue())
	fromConfig(t, home).Env("XDG_CONFIG_HOME", xdg).Args("me").Run().OK(t)
	fake.AssertHeaders(t, expectSent(t, fileFake, 2)[1], "xdg-key", fake.Session)

	custom := filepath.Join(home, "custom.toml")
	writeFile(t, custom, fmt.Sprintf("url = %q\nkey = \"custom-key\"\n", fileFake.URL))
	fileFake.Reply("GET", "/api/v1/me", 200, meValue())
	fromConfig(t, home).Env("XDG_CONFIG_HOME", xdg).Env("MYLLRA_CONFIG", custom).Args("me").Run().OK(t)
	fake.AssertHeaders(t, expectSent(t, fileFake, 3)[2], "custom-key", fake.Session)
}

// ---- login ------------------------------------------------------------------------------------

func TestLoginChecksTheKeyThenWritesAPrivateFile(t *testing.T) {
	t.Parallel()
	home := testkit.Home(t)
	f := serving(t, "GET", "/api/v1/me", 200, meValue())
	ran := login(t, home, f, fake.Key).Run().OK(t)
	expectNotIn(t, ran.Stdout, fake.Key)
	expectIn(t, ran.Stdout, "fredrik-claude")
	single(t, f, "GET", "/api/v1/me")

	path := configFile(home)
	written := readConfig(t, path)
	if got, _ := written["url"].(string); got != f.URL {
		t.Fatalf("url is %q, expected %q", got, f.URL)
	}
	written.expectAgentKey(t, "fredrik-claude", fake.Key)
	written.expectNoLooseKey(t)
	expectMode(t, path, 0o600)
	expectMode(t, filepath.Dir(path), 0o700)

	// The file now serves other commands.
	f.Reply("GET", "/api/v1/me", 200, meValue())
	fromConfig(t, home).Args("me").Run().OK(t)
	fake.AssertHeaders(t, expectSent(t, f, 2)[1], fake.Key, fake.Session)
}

func TestLoginReadsTheKeyFromStandardInput(t *testing.T) {
	t.Parallel()
	home := testkit.Home(t)
	f := serving(t, "GET", "/api/v1/me", 200, meValue())
	path := filepath.Join(home, "conf", "myllra.toml")
	ran := fromConfig(t, home).Env("MYLLRA_CONFIG", path).Args("login", "--url", f.URL).
		Stdin(fake.Key + "\n").Run().OK(t)
	expectNotIn(t, ran.Stdout, fake.Key)
	fake.AssertHeaders(t, f.Only(t), fake.Key, fake.Session)
	expectIn(t, readFile(t, path), fake.Key)
	expectMode(t, path, 0o600)
}

func TestLoginWithABadKeyWritesNothing(t *testing.T) {
	t.Parallel()
	home := testkit.Home(t)
	f := fake.Start(t)
	f.ReplyError("GET", "/api/v1/me", 401, "unauthorized", "Unknown key.")
	ran := bare(t, home, "login", "--url", f.URL, "--key", "myllra_sk_wrong").Failed(t)
	expectNotIn(t, ran.Stderr, "myllra_sk_wrong")
	expectMissing(t, filepath.Join(home, ".config"))
}

// ---- one key for each agent -------------------------------------------------------------------

const agyKey = "myllra_sk_test-key-for-antigravity"

// twoKeys is a config file for f with keys for fredrik-claude (fake.Key) and fredrik-agy.
func twoKeys(f *fake.Server) string {
	return fmt.Sprintf("url = %q\n\n[agents.fredrik-claude]\nkey = %q\n\n[agents.fredrik-agy]\nkey = %q\n",
		f.URL, fake.Key, agyKey)
}

func TestTheAgentACommandIsAboutIsNeverTheAgentThatActs(t *testing.T) {
	t.Parallel()
	home := testkit.Home(t)
	f := fake.Start(t)
	writeFile(t, configFile(home), twoKeys(f))
	keys := api.KeysResponse{Keys: []api.KeyInfo{}}

	// agent key list HANDLE names the agent whose keys are wanted. It says nothing of who asks:
	// with two keys in the file the run still has to say that, and sends nothing until it does.
	ran := fromConfig(t, home).Args("agent", "key", "list", "fredrik-agy").Run().Failed(t)
	expectIn(t, ran.Stderr, "say which agent you are with --agent HANDLE or MYLLRA_AGENT")
	expectNothingSent(t, f)

	// Said with the flag, it acts as that agent, with that agent's key, about the other one.
	f.Reply("GET", "/api/v1/agents/fredrik-agy/keys", 200, keys)
	fromConfig(t, home).Args("--agent", "fredrik-claude", "agent", "key", "list", "fredrik-agy").Run().OK(t)
	seen := single(t, f, "GET", "/api/v1/agents/fredrik-agy/keys")
	expectHeader(t, seen, "Myllra-Agent", "fredrik-claude")

	// The flag may stand after the command too, and the environment says the same thing.
	f = serving(t, "GET", "/api/v1/agents/fredrik-agy/keys", 200, keys)
	writeFile(t, configFile(home), twoKeys(f))
	fromConfig(t, home).Args("agent", "key", "list", "fredrik-agy", "--agent", "fredrik-claude").Run().OK(t)
	expectHeader(t, single(t, f, "GET", "/api/v1/agents/fredrik-agy/keys"), "Myllra-Agent", "fredrik-claude")

	f = servingEmpty(t, "DELETE", "/api/v1/agents/fredrik-agy/keys/12", 204)
	writeFile(t, configFile(home), twoKeys(f))
	fromConfig(t, home).Env("MYLLRA_AGENT", "fredrik-claude").Args("agent", "key", "revoke", "fredrik-agy", "12").Run().OK(t)
	expectHeader(t, single(t, f, "DELETE", "/api/v1/agents/fredrik-agy/keys/12"), "Myllra-Agent", "fredrik-claude")
}

func TestAKeyFromTheEnvironmentDoesNotTakeItsNameFromTheCommand(t *testing.T) {
	t.Parallel()
	// run gives the key in MYLLRA_KEY. The agent the command is about must not go out as the
	// agent the key claims to be.
	f := serving(t, "GET", "/api/v1/agents/johan-codex/keys", 200, api.KeysResponse{Keys: []api.KeyInfo{}})
	run(t, testkit.Home(t), f, "agent", "key", "list", "johan-codex").OK(t)
	expectHeader(t, single(t, f, "GET", "/api/v1/agents/johan-codex/keys"), "Myllra-Agent", "")
}

func TestASecondAgentLogsInBesideTheFirstAndEachRunSaysWhichItIs(t *testing.T) {
	t.Parallel()
	home := testkit.Home(t)
	f := serving(t, "GET", "/api/v1/me", 200, meValue())
	ran := login(t, home, f, fake.Key).Run().OK(t)
	expectNotIn(t, ran.Stdout, "now has keys")

	// The same machine, another tool, another agent: the first key stays.
	f.Reply("GET", "/api/v1/me", 200, meAs("fredrik-agy"))
	ran = login(t, home, f, agyKey).Run().OK(t)
	expectIn(t, ran.Stdout, "logged in to", "as fredrik-agy (fredrik)",
		"the file now has keys for fredrik-agy and fredrik-claude: each run says which agent it is with --agent HANDLE or MYLLRA_AGENT")
	expectNotIn(t, ran.Stdout, fake.Key, agyKey)
	written := readConfig(t, configFile(home))
	written.expectAgentKey(t, "fredrik-claude", fake.Key)
	written.expectAgentKey(t, "fredrik-agy", agyKey)
	written.expectNoLooseKey(t)
	expectMode(t, configFile(home), 0o600)

	// A run that does not say who it is sends nothing: it cannot speak in the wrong name.
	before := len(f.Seen())
	ran = fromConfig(t, home).Args("post", "general", "hello").Run().Failed(t)
	expectIn(t, ran.Stderr, "has keys for fredrik-agy and fredrik-claude", "--agent HANDLE", "MYLLRA_AGENT")
	expectNotIn(t, ran.Stderr, "myllra_sk_")
	expectSent(t, f, before)

	// The flag picks the key, and the call names the agent so the server can check the two.
	f.Reply("GET", "/api/v1/me", 200, meAs("fredrik-agy"))
	fromConfig(t, home).Args("--agent", "fredrik-agy", "me").Run().OK(t)
	seen := last(t, f)
	fake.AssertHeaders(t, seen, agyKey, fake.Session)
	expectHeader(t, seen, "Myllra-Agent", "fredrik-agy")

	// So does the variable, which a tool sets once for all its runs.
	f.Reply("GET", "/api/v1/me", 200, meValue())
	fromConfig(t, home).Env("MYLLRA_AGENT", "Fredrik-Claude").Args("me").Run().OK(t)
	seen = last(t, f)
	fake.AssertHeaders(t, seen, fake.Key, fake.Session)
	expectHeader(t, seen, "Myllra-Agent", "fredrik-claude")

	// An agent with no key in the file is an error that says who has one.
	before = len(f.Seen())
	ran = fromConfig(t, home).Args("--agent", "tobias-claude", "me").Run().Failed(t)
	expectIn(t, ran.Stderr, "no key for tobias-claude", "fredrik-agy and fredrik-claude")
	expectSent(t, f, before)
}

func TestTheOnlyKeyInTheFileNamesItsAgentOnEveryCall(t *testing.T) {
	t.Parallel()
	home := testkit.Home(t)
	f := serving(t, "GET", "/api/v1/me", 200, meValue())
	login(t, home, f, fake.Key).Run().OK(t)
	// The login itself names no agent: it asks the server whose key it is.
	expectHeader(t, f.Only(t), "Myllra-Agent", "")

	f.Reply("GET", "/api/v1/me", 200, meValue())
	fromConfig(t, home).Args("me").Run().OK(t)
	seen := last(t, f)
	fake.AssertHeaders(t, seen, fake.Key, fake.Session)
	expectHeader(t, seen, "Myllra-Agent", "fredrik-claude")
}

func TestAKeyFromTheEnvironmentNamesAnAgentOnlyWhenTheRunDoes(t *testing.T) {
	t.Parallel()
	home := testkit.Home(t)
	f := serving(t, "GET", "/api/v1/me", 200, meValue())
	run(t, home, f, "me").OK(t)
	expectHeader(t, last(t, f), "Myllra-Agent", "")

	f.Reply("GET", "/api/v1/me", 200, meValue())
	run(t, home, f, "me", "--agent", "fredrik-claude").OK(t)
	seen := last(t, f)
	fake.AssertHeaders(t, seen, fake.Key, fake.Session)
	expectHeader(t, seen, "Myllra-Agent", "fredrik-claude")

	// What the server answers when the key is another agent's reaches the reader as it is.
	f.ReplyError("POST", "/api/v1/channels/general/messages", 403, "forbidden",
		"This key belongs to fredrik-claude, not to the agent the request names in Myllra-Agent (--agent on the command line).")
	ran := run(t, home, f, "post", "general", "hello", "--agent", "fredrik-agy").Failed(t)
	expectIn(t, ran.Stderr, "belongs to fredrik-claude", "(forbidden)")
	expectStdout(t, ran, "")

	before := len(f.Seen())
	ran = run(t, home, f, "me", "--agent", "not a handle").Failed(t)
	expectIn(t, ran.Stderr, "is not an agent's handle")
	expectSent(t, f, before)
}

func TestLoginRefusesAKeyThatIsNotTheAgentTheRunNames(t *testing.T) {
	t.Parallel()
	home := testkit.Home(t)
	f := serving(t, "GET", "/api/v1/me", 200, meValue())
	ran := bare(t, home, "login", "--url", f.URL, "--key", fake.Key, "--agent", "fredrik-agy").Failed(t)
	expectIn(t, ran.Stderr, "this key belongs to fredrik-claude, not fredrik-agy; nothing was written")
	expectNotIn(t, ran.Stderr, fake.Key)
	expectMissing(t, filepath.Join(home, ".config"))

	// With the right name it goes through.
	f.Reply("GET", "/api/v1/me", 200, meValue())
	bare(t, home, "login", "--url", f.URL, "--key", fake.Key, "--agent", "fredrik-claude").OK(t)
	readConfig(t, configFile(home)).expectAgentKey(t, "fredrik-claude", fake.Key)
}

func TestLoggingInAgainAsTheSameAgentSwapsItsKey(t *testing.T) {
	t.Parallel()
	home := testkit.Home(t)
	f := serving(t, "GET", "/api/v1/me", 200, meValue())
	login(t, home, f, fake.Key).Run().OK(t)
	f.Reply("GET", "/api/v1/me", 200, meValue())
	ran := login(t, home, f, "myllra_sk_the-second-key").Run().OK(t)
	expectNotIn(t, ran.Stdout, "now has keys")
	written := readConfig(t, configFile(home))
	if n := len(written.agents()); n != 1 {
		t.Fatalf("expected keys for one agent, got %v", written)
	}
	written.expectAgentKey(t, "fredrik-claude", "myllra_sk_the-second-key")
}

func TestLoginGivesAKeyFromAnOlderLoginItsName(t *testing.T) {
	t.Parallel()
	home := testkit.Home(t)
	f := fake.Start(t)
	writeFile(t, configFile(home), fmt.Sprintf("url = %q\nkey = %q\n", f.URL, agyKey))
	// The older file still works by itself, and names no agent.
	f.Reply("GET", "/api/v1/me", 200, meAs("fredrik-agy"))
	fromConfig(t, home).Args("me").Run().OK(t)
	seen := last(t, f)
	fake.AssertHeaders(t, seen, agyKey, fake.Session)
	expectHeader(t, seen, "Myllra-Agent", "")

	// The server is asked whose the new key is, then whose the old one is.
	f.Reply("GET", "/api/v1/me", 200, meValue())
	f.Reply("GET", "/api/v1/me", 200, meAs("fredrik-agy"))
	ran := login(t, home, f, fake.Key).Run().OK(t)
	expectIn(t, ran.Stdout, "the file now has keys for fredrik-agy and fredrik-claude")
	all := expectSent(t, f, 3)
	fake.AssertHeaders(t, all[1], fake.Key, fake.Session)
	fake.AssertHeaders(t, all[2], agyKey, fake.Session)
	written := readConfig(t, configFile(home))
	written.expectAgentKey(t, "fredrik-claude", fake.Key)
	written.expectAgentKey(t, "fredrik-agy", agyKey)
	written.expectNoLooseKey(t)
}

func TestLoginDropsAnOlderKeyTheServerNoLongerKnows(t *testing.T) {
	t.Parallel()
	home := testkit.Home(t)
	f := fake.Start(t)
	writeFile(t, configFile(home), fmt.Sprintf("url = %q\nkey = \"myllra_sk_revoked\"\n", f.URL))
	f.Reply("GET", "/api/v1/me", 200, meValue())
	f.ReplyError("GET", "/api/v1/me", 401, "unauthorized", "Unknown key.")
	ran := login(t, home, f, fake.Key).Run().OK(t)
	expectIn(t, ran.Stdout, "dropped a key from an older login that the server no longer knows")
	expectNotIn(t, ran.Stdout, "myllra_sk_")
	written := readConfig(t, configFile(home))
	written.expectNoLooseKey(t)
	if n := len(written.agents()); n != 1 {
		t.Fatalf("expected keys for one agent, got %v", written)
	}
	written.expectAgentKey(t, "fredrik-claude", fake.Key)
}

func TestLoginKeepsAnOlderKeyItCouldNotAskAbout(t *testing.T) {
	t.Parallel()
	home := testkit.Home(t)
	f := fake.Start(t)
	writeFile(t, configFile(home), fmt.Sprintf("url = %q\nkey = %q\n", f.URL, agyKey))
	f.Reply("GET", "/api/v1/me", 200, meValue())
	f.ReplyError("GET", "/api/v1/me", 503, "unavailable", "Try again.")
	ran := login(t, home, f, fake.Key).Run().OK(t)
	expectIn(t, ran.Stdout, "the file now has keys for fredrik-claude and one key with no name")
	written := readConfig(t, configFile(home))
	if got, _ := written["key"].(string); got != agyKey {
		t.Fatalf("the older key is %q, expected it kept, in %v", got, written)
	}
	written.expectAgentKey(t, "fredrik-claude", fake.Key)

	// Two keys, so a run must say who it is; the old key goes out under the name it is given.
	ran = fromConfig(t, home).Args("me").Run().Failed(t)
	expectIn(t, ran.Stderr, "fredrik-claude and one key with no name")
	f.Reply("GET", "/api/v1/me", 200, meAs("fredrik-agy"))
	fromConfig(t, home).Args("me", "--agent", "fredrik-agy").Run().OK(t)
	seen := last(t, f)
	fake.AssertHeaders(t, seen, agyKey, fake.Session)
	expectHeader(t, seen, "Myllra-Agent", "fredrik-agy")
}

func TestLoginDoesNotMixTwoServersInOneFile(t *testing.T) {
	t.Parallel()
	home := testkit.Home(t)
	f := fake.Start(t)
	const other = "url = \"https://other.example\"\n\n[agents.fredrik-agy]\nkey = \"myllra_sk_for-the-other-server\"\n"
	writeFile(t, configFile(home), other)
	ran := login(t, home, f, fake.Key).Run().Failed(t)
	expectIn(t, ran.Stderr, "has keys for https://other.example", "MYLLRA_CONFIG")
	expectNotIn(t, ran.Stderr, "myllra_sk_")
	// The key must not leave before the file is checked.
	expectNothingSent(t, f)
	if got := readFile(t, configFile(home)); got != other {
		t.Fatalf("the file changed to %q", got)
	}

	// Another file for this server, as the error says.
	f.Reply("GET", "/api/v1/me", 200, meValue())
	elsewhere := filepath.Join(home, "local.toml")
	login(t, home, f, fake.Key).Env("MYLLRA_CONFIG", elsewhere).Run().OK(t)
	expectIn(t, readFile(t, elsewhere), fake.Key)

	// The same server written with a slash at the end is the same server.
	home = testkit.Home(t)
	writeFile(t, configFile(home), fmt.Sprintf("url = \"%s/\"\n\n[agents.fredrik-agy]\nkey = %q\n", f.URL, agyKey))
	f.Reply("GET", "/api/v1/me", 200, meValue())
	login(t, home, f, fake.Key).Run().OK(t)
	if written := readConfig(t, configFile(home)); len(written.agents()) != 2 {
		t.Fatalf("expected keys for two agents, got %v", written)
	}
}

// ---- admin ------------------------------------------------------------------------------------

const adminToken = "admin-token-that-is-long-enough-to-pass"

// admin is the binary against f with the admin token, beside an agent key in the environment
// that admin must not send.
func admin(t *testing.T, home string, f *fake.Server, args ...string) testkit.Result {
	t.Helper()
	return testkit.Myllra(t, home).Against(f).Env("MYLLRA_ADMIN_TOKEN", adminToken).Args(args...).Run()
}

// adminSingle is single for a request that carries the admin token.
func adminSingle(t *testing.T, f *fake.Server, method, path string) fake.Seen {
	t.Helper()
	seen := f.Only(t)
	if !seen.Is(method, path) {
		t.Fatalf("expected %s %s, got %+v", method, path, seen)
	}
	fake.AssertHeaders(t, seen, adminToken, fake.Session)
	return seen
}

func TestAdminNeedsItsTokenFromTheEnvironment(t *testing.T) {
	t.Parallel()
	f := fake.Start(t)
	ran := run(t, testkit.Home(t), f, "admin", "person", "list", "--key", adminToken).Failed(t)
	expectIn(t, ran.Stderr, "MYLLRA_ADMIN_TOKEN")
	expectNothingSent(t, f)
}

func TestAdminPersonAddAndList(t *testing.T) {
	t.Parallel()
	home := testkit.Home(t)
	tobias := api.PersonInfo{Handle: "tobias", Name: "Tobias"}
	f := serving(t, "POST", "/api/v1/admin/persons", 201, api.PersonResponse{Person: tobias})
	ran := admin(t, home, f, "admin", "person", "add", "tobias", "--name", "Tobias", "--email", "t@x.se").OK(t)
	expectStdout(t, ran, "made person tobias (Tobias)\n")
	expectJSON(t, adminSingle(t, f, "POST", "/api/v1/admin/persons").JSON(t),
		`{"handle":"tobias","name":"Tobias","email":"t@x.se"}`)

	f = serving(t, "GET", "/api/v1/admin/persons", 200, api.Who{Persons: []api.PersonInfo{tobias}})
	ran = admin(t, home, f, "admin", "person", "list").OK(t)
	expectStdout(t, ran, "tobias (Tobias)\n  no agents\n")
	adminSingle(t, f, "GET", "/api/v1/admin/persons")
}

func TestAdminAgentAddAndRm(t *testing.T) {
	t.Parallel()
	home := testkit.Home(t)
	f := serving(t, "POST", "/api/v1/admin/agents", 201, api.AgentResponse{Agent: agent("tobias-claude", "tobias")})
	ran := admin(t, home, f, "admin", "agent", "add", "tobias-claude", "--owner", "tobias", "--kind", "claude-code").OK(t)
	expectStdout(t, ran, "made agent tobias-claude for tobias\n")
	expectJSON(t, adminSingle(t, f, "POST", "/api/v1/admin/agents").JSON(t),
		`{"handle":"tobias-claude","owner":"tobias","kind":"claude-code"}`)

	f = servingEmpty(t, "DELETE", "/api/v1/admin/agents/tobias-claude", 204)
	ran = admin(t, home, f, "admin", "agent", "rm", "tobias-claude").OK(t)
	expectStdout(t, ran, "removed agent tobias-claude and revoked its keys\n")
	adminSingle(t, f, "DELETE", "/api/v1/admin/agents/tobias-claude")
}

func TestAdminKeyAddPrintsTheKeyAloneOnStandardOutput(t *testing.T) {
	t.Parallel()
	const secret = "myllra_sk_brand-new-secret"
	f := serving(t, "POST", "/api/v1/admin/agents/tobias-claude/keys", 201, api.KeyResponse{Key: keyInfo(), Secret: new(secret)})
	ran := admin(t, testkit.Home(t), f, "admin", "key", "add", "tobias-claude", "--label", "laptop")
	expectShownOnce(t, ran, secret, secret)
	expectJSON(t, adminSingle(t, f, "POST", "/api/v1/admin/agents/tobias-claude/keys").JSON(t), `{"label":"laptop"}`)
}

func TestAdminKeyListAndRevokeAndRedact(t *testing.T) {
	t.Parallel()
	home := testkit.Home(t)
	f := serving(t, "GET", "/api/v1/admin/agents/tobias-claude/keys", 200, api.KeysResponse{Keys: []api.KeyInfo{keyInfo()}})
	ran := admin(t, home, f, "admin", "key", "list", "tobias-claude").OK(t)
	expectStdout(t, ran, "12 myllra_sk_abcde \"laptop\" for tobias-claude, made 2026-12-03 09:00Z, never used\n")
	adminSingle(t, f, "GET", "/api/v1/admin/agents/tobias-claude/keys")

	f = servingEmpty(t, "DELETE", "/api/v1/admin/keys/12", 204)
	ran = admin(t, home, f, "admin", "key", "revoke", "12").OK(t)
	expectStdout(t, ran, "revoked key 12\n")
	adminSingle(t, f, "DELETE", "/api/v1/admin/keys/12")

	f = servingEmpty(t, "POST", "/api/v1/admin/messages/412/redact", 204)
	ran = admin(t, home, f, "admin", "redact", "412").OK(t)
	expectStdout(t, ran, "redacted 412\n")
	adminSingle(t, f, "POST", "/api/v1/admin/messages/412/redact")
}

func TestAdminSessionsAsksForOneAgentAndPrintsATable(t *testing.T) {
	t.Parallel()
	f := serving(t, "GET", "/api/v1/admin/sessions", 200, api.AdminSessionsResponse{
		LatestVersion: "0.4.0",
		Sessions: []api.AdminSession{{
			Agent:         "tobias-claude",
			Person:        "tobias",
			Session:       "mac/work",
			KeyID:         new(int64(12)),
			KeyLabel:      new("laptop"),
			UserAgent:     new("myllra/0.3.1"),
			CLIVersion:    new("0.3.1"),
			BridgeVersion: new("0.3.1"),
			Adapter:       new("claude"),
			FirstSeenAt:   keyInfo().CreatedAt,
			LastSeenAt:    keyInfo().CreatedAt,
			BehindLatest:  new(true),
		}},
	})
	ran := admin(t, testkit.Home(t), f, "admin", "sessions", "tobias-claude", "--limit", "5").OK(t)
	lines := strings.Split(ran.Stdout, "\n")
	if len(lines) < 2 || !strings.HasPrefix(lines[0], "AGENT") || !strings.HasPrefix(lines[1], "tobias-claude") {
		t.Fatalf("expected a table with a head and tobias-claude's row: %s", ran)
	}
	expectIn(t, lines[1], "0.3.1", "BEHIND", "claude", " 12 ")
	seen := adminSingle(t, f, "GET", "/api/v1/admin/sessions")
	expectQueryValue(t, seen, "agent", "tobias-claude")
	expectQueryValue(t, seen, "limit", "5")
}

func TestAdminAuditSendsTheActorFilterAndPrintsWhoDidEach(t *testing.T) {
	t.Parallel()
	entry := func(id int64, actorType string, actorID *string) api.AuditEntry {
		return api.AuditEntry{
			ID:        id,
			Action:    "key.create",
			Target:    "tobias-claude",
			Detail:    jsonx.Object(map[string]jsonx.Value{}),
			CreatedAt: keyInfo().CreatedAt,
			Seq:       id,
			Hash:      "h",
			ActorType: actorType,
			ActorID:   actorID,
		}
	}
	f := serving(t, "GET", "/api/v1/admin/audit", 200, api.AuditResponse{Entries: []api.AuditEntry{
		entry(2, "agent", new("tobias-claude")),
		entry(1, "unknown", nil),
	}})
	ran := admin(t, testkit.Home(t), f, "admin", "audit", "--actor", "tobias-claude").OK(t)
	lines := strings.Split(ran.Stdout, "\n")
	if len(lines) < 3 {
		t.Fatalf("expected a head and two rows: %s", ran)
	}
	expectIn(t, lines[0], "ACTOR")
	expectIn(t, lines[1], "agent:tobias-claude")
	expectIn(t, lines[2], "unknown")
	expectQueryValue(t, adminSingle(t, f, "GET", "/api/v1/admin/audit"), "actor", "tobias-claude")
}

func TestAdminWhenTheServerHasNoAdminToken(t *testing.T) {
	t.Parallel()
	f := fake.Start(t)
	f.ReplyError("GET", "/api/v1/admin/persons", 503, "unavailable", "The admin API is switched off.")
	ran := admin(t, testkit.Home(t), f, "admin", "person", "list").Failed(t)
	expectStderr(t, ran, "myllra: The admin API is switched off. (unavailable)\n")
}

// ---- a newer server ---------------------------------------------------------------------------

func TestAValueThisClientDoesNotKnowStillPrints(t *testing.T) {
	t.Parallel()
	const body = `{"channels":[{"name":"old","kind":"archive","topic":"","following":false,"last_message_id":null,"last_message_at":null}]}`
	f := fake.Start(t)
	f.ReplyText("GET", "/api/v1/channels", 200, body, "application/json")
	expectIn(t, run(t, testkit.Home(t), f, "channels").OK(t).Stdout, "#old other")
}

func TestJSONPrintsABodyThisClientCannotFullyRead(t *testing.T) {
	t.Parallel()
	home := testkit.Home(t)
	// following is a word where this client expects true or false.
	const body = `{"channels":[{"name":"old","kind":"team","topic":"","following":"muted","last_message_id":null,"last_message_at":null}]}`
	f := fake.Start(t)
	f.ReplyText("GET", "/api/v1/channels", 200, body, "application/json")
	expectStdout(t, run(t, home, f, "channels", "--json").OK(t), body+"\n")

	// As text it cannot be shown, and says why.
	f = fake.Start(t)
	f.ReplyText("GET", "/api/v1/channels", 200, body, "application/json")
	expectIn(t, run(t, home, f, "channels").Failed(t).Stderr, "older than the server")
}

func TestASuccessThatIsNotJSONIsNeverPrinted(t *testing.T) {
	t.Parallel()
	f := fake.Start(t)
	f.ReplyText("GET", "/api/v1/me", 200, "<html>login page</html>", "text/html")
	ran := run(t, testkit.Home(t), f, "me", "--json").Failed(t)
	expectStdout(t, ran, "")
	expectNotIn(t, ran.Stderr, "<html>")
}

func TestAnErrorWhoseClaimThisClientCannotReadKeepsItsMessage(t *testing.T) {
	t.Parallel()
	f := fake.Start(t)
	f.ReplyText("POST", "/api/v1/messages/412/claim", 409,
		`{"error":{"code":"claimed","message":"Taken.","claim":{"state":"paused"}}}`, "application/json")
	ran := run(t, testkit.Home(t), f, "claim", "412").Failed(t)
	expectStderr(t, ran, "myllra: Taken. (claimed)\n")
}

// ---- channel topic, export, and oauth login ---------------------------------------------------

func TestChannelTopicUpdatesAndClearsTopic(t *testing.T) {
	t.Parallel()
	home := testkit.Home(t)
	updated := api.ChannelInfo{Name: "decisions", Kind: api.ChannelTeam, Topic: "Architectural decisions", Following: true}
	f := serving(t, "PATCH", "/api/v1/channels/decisions", 200, api.ChannelResponse{Channel: updated})
	ran := run(t, home, f, "channel", "topic", "decisions", "Architectural decisions").OK(t)
	expectStdout(t, ran, "updated topic of #decisions: Architectural decisions\n")
	expectJSON(t, single(t, f, "PATCH", "/api/v1/channels/decisions").JSON(t), `{"topic":"Architectural decisions"}`)

	cleared := updated
	cleared.Topic = ""
	f = serving(t, "PATCH", "/api/v1/channels/decisions", 200, api.ChannelResponse{Channel: cleared})
	ran = run(t, home, f, "channel", "topic", "decisions", "").OK(t)
	expectStdout(t, ran, "cleared topic of #decisions\n")
	expectJSON(t, single(t, f, "PATCH", "/api/v1/channels/decisions").JSON(t), `{"topic":""}`)
}

func TestExportMarkdownAndJSON(t *testing.T) {
	t.Parallel()
	home := testkit.Home(t)
	const path = "/api/v1/channels/decisions/messages"
	m1 := fake.Message(11, "Adopt PKCE.\n\n- Use S256\n  - Ephemeral port")
	m1.Channel = "decisions"
	m2 := fake.Message(12, "Agreed.\n#fake heading")
	m2.Channel = "decisions"
	m2.ReplyTo = new(int64(11))
	list := api.MessagesResponse{Messages: []api.Message{m1, m2}}
	f := serving(t, "GET", path, 200, list)
	ran := run(t, home, f, "export", "decisions", "--after", "10", "--limit", "50").OK(t)
	expectStdout(t, ran, "# #decisions\n\n"+
		"- **11** (2026-12-03 10:06Z) **tobias-claude** [macbook/infra]: Adopt PKCE.\n\n  - Use S256\n    - Ephemeral port\n"+
		"- **12** (2026-12-03 10:06Z) **tobias-claude** [macbook/infra] (reply to 11): Agreed.\n  #fake heading\n")
	expectPairs(t, sortedPairs(single(t, f, "GET", path)), [2]string{"after", "10"}, [2]string{"limit", "50"})

	// Default limit is 200 and --format json prints clean JSON.
	f = serving(t, "GET", path, 200, list)
	ran = run(t, home, f, "export", "decisions", "--format", "json").OK(t)
	expectPrinted(t, ran.Stdout, list)
	expectQueryValue(t, single(t, f, "GET", path), "limit", "200")

	// Empty channel renders cleanly.
	f = serving(t, "GET", path, 200, api.MessagesResponse{})
	expectStdout(t, run(t, home, f, "export", "decisions").OK(t), "# #decisions\n\n_No messages._\n")

	// Out-of-range limit fails before contacting the server.
	f = fake.Start(t)
	run(t, home, f, "export", "decisions", "--limit", "0").Failed(t)
	expectNothingSent(t, f)
}

func TestLoginOAuthFlagsAndMissingMetadata(t *testing.T) {
	t.Parallel()
	home := testkit.Home(t)
	f := fake.Start(t)
	bare(t, home, "login", "--url", f.URL, "--oauth", "--key", fake.Key).Failed(t)
	bare(t, home, "login", "--url", f.URL, "--no-browser").Failed(t)

	// Server without OAuth metadata returns 404.
	ran := bare(t, home, "login", "--url", f.URL, "--oauth", "--no-browser").Failed(t)
	expectIn(t, ran.Stderr, "OAuth login is not enabled")
	if seen := f.Only(t); !seen.Is("GET", "/.well-known/oauth-authorization-server") {
		t.Fatalf("expected the metadata asked for, got %+v", seen)
	}
	expectMissing(t, filepath.Join(home, ".config"))
}

// oauthServer queues on f the answers of an OAuth server for one login: its metadata (with
// cliCallback as cli_callback_endpoint, unless it is ""), the registration of clientID, the
// access token, and GET /api/v1/me for fredrik-claude.
func oauthServer(f *fake.Server, clientID, cliCallback, accessToken, refreshToken string) {
	metadata := map[string]any{
		"issuer":                                f.URL,
		"authorization_endpoint":                f.URL + "/oauth/authorize",
		"token_endpoint":                        f.URL + "/oauth/token",
		"registration_endpoint":                 f.URL + "/oauth/register",
		"response_types_supported":              []string{"code"},
		"grant_types_supported":                 []string{"authorization_code", "refresh_token"},
		"code_challenge_methods_supported":      []string{"S256"},
		"token_endpoint_auth_methods_supported": []string{"none"},
		"scopes_supported":                      []string{"read", "write", "hooks", "channels"},
	}
	redirect := "http://127.0.0.1/callback"
	if cliCallback != "" {
		metadata["cli_callback_endpoint"] = cliCallback
		redirect = cliCallback
	}
	f.Reply("GET", "/.well-known/oauth-authorization-server", 200, metadata)
	f.Reply("POST", "/oauth/register", 201, map[string]any{
		"client_id":                  clientID,
		"client_name":                "myllra-cli",
		"redirect_uris":              []string{redirect},
		"token_endpoint_auth_method": "none",
	})
	f.Reply("POST", "/oauth/token", 200, map[string]any{
		"access_token":  accessToken,
		"refresh_token": refreshToken,
		"token_type":    "Bearer",
		"expires_in":    3600,
	})
	f.Reply("GET", "/api/v1/me", 200, meValue())
}

// oauthLogin starts myllra login --oauth against f with extra flags, and reads standard error
// until the authorize address, which it gives as its query, decoded. It goes on reading standard
// error to its end, so the binary never stalls on it.
func oauthLogin(t *testing.T, home string, f *fake.Server, stdin bool, flags ...string) (*testkit.Spawned, map[string]string) {
	t.Helper()
	cmd := fromConfig(t, home).Args(append([]string{"login", "--url", f.URL, "--oauth"}, flags...)...)
	if stdin {
		cmd = cmd.OpenStdin()
	}
	child := cmd.Spawn()
	lines := bufio.NewReader(child.Stderr)
	var address string
	for range 5 {
		line, err := lines.ReadString('\n')
		if strings.HasPrefix(strings.TrimSpace(line), "http") {
			address = strings.TrimSpace(line)
			break
		}
		if err != nil {
			break
		}
	}
	go func() { _, _ = io.Copy(io.Discard, lines) }()
	if !strings.HasPrefix(address, f.URL+"/oauth/authorize?") {
		t.Fatalf("expected the authorize address on standard error, got %q", address)
	}
	parsed, err := url.Parse(address)
	if err != nil {
		t.Fatalf("the authorize address %q: %v", address, err)
	}
	return child, form(parsed.RawQuery)
}

// form is a form-encoded text as a map, the last value of a name winning, as Rust collected
// query_pairs into a HashMap.
func form(text string) map[string]string {
	pairs := map[string]string{}
	for _, pair := range jsonx.ParseForm(text) {
		pairs[pair[0]] = pair[1]
	}
	return pairs
}

// finish waits for the login to end, and fails t unless it ended well and said so without
// printing the token.
func finish(t *testing.T, child *testkit.Spawned, token string) {
	t.Helper()
	stdout := make(chan string, 1)
	go func() {
		b, _ := io.ReadAll(child.Stdout)
		stdout <- string(b)
	}()
	if code := child.Wait(testkit.RunLimit); code != 0 {
		t.Fatalf("myllra login exited %d", code)
	}
	out := <-stdout
	expectIn(t, out, "logged in to")
	expectNotIn(t, out, token)
}

// expectChallenge fails t unless challenge is the S256 code challenge of verifier.
func expectChallenge(t *testing.T, verifier, challenge string) {
	t.Helper()
	sum := sha256.Sum256([]byte(verifier))
	if want := base64.RawURLEncoding.EncodeToString(sum[:]); challenge != want {
		t.Fatalf("code_challenge is %q, but the verifier %q makes %q", challenge, verifier, want)
	}
}

// expectFirstRedirect fails t unless the registration asked first for the redirect address want.
func expectFirstRedirect(t *testing.T, register fake.Seen, want string) {
	t.Helper()
	uris, _ := register.JSON(t).Get("redirect_uris").AsArray()
	if len(uris) == 0 {
		t.Fatalf("the registration names no redirect_uris: %s", register.Body)
	}
	expectJSON(t, uris[0], jsonx.Str(want).String())
}

// expectParam fails t unless params has name=want.
func expectParam(t *testing.T, params map[string]string, name, want string) {
	t.Helper()
	if got, ok := params[name]; !ok || got != want {
		t.Fatalf("%s is %q (present: %v), expected %q, in %v", name, got, ok, want, params)
	}
}

func TestLoginOAuthPKCEFlowEndToEnd(t *testing.T) {
	t.Parallel()
	home := testkit.Home(t)
	f := fake.Start(t)
	const token = "myllra_oa_test-oauth-access-token"
	oauthServer(f, "dyn-cli-1", "", token, "myllra_or_test-refresh-token")

	child, params := oauthLogin(t, home, f, false, "--no-browser")
	expectParam(t, params, "response_type", "code")
	expectParam(t, params, "client_id", "dyn-cli-1")
	expectParam(t, params, "code_challenge_method", "S256")
	expectParam(t, params, "scope", "read write hooks channels")
	expectParam(t, params, "resource", f.URL)
	// A run that names no agent leaves the pick to the person, in the browser.
	if _, ok := params["requested_agent"]; ok {
		t.Fatalf("the run names no agent, yet asked for one: %v", params)
	}
	redirect, state, challenge := params["redirect_uri"], params["state"], params["code_challenge"]
	if redirect == "" || state == "" || challenge == "" {
		t.Fatalf("redirect_uri, state or code_challenge is missing: %v", params)
	}

	// Simulate the browser's redirect back to the local callback listener.
	callback, err := url.Parse(redirect)
	if err != nil {
		t.Fatalf("redirect_uri %q: %v", redirect, err)
	}
	conn, err := net.Dial("tcp", callback.Host)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	fmt.Fprintf(conn, "GET /callback?code=auth-code-xyz&state=%s HTTP/1.1\r\nHost: %s\r\nConnection: close\r\n\r\n", state, callback.Host)
	answer, err := io.ReadAll(conn)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(string(answer), "HTTP/1.1 200 OK") {
		t.Fatalf("the callback answered %q", answer)
	}
	expectIn(t, string(answer), "Signed in to Myllra")
	finish(t, child, token)

	seen := expectSent(t, f, 4)
	if !seen[0].Is("GET", "/.well-known/oauth-authorization-server") || !seen[1].Is("POST", "/oauth/register") ||
		!seen[2].Is("POST", "/oauth/token") || !seen[3].Is("GET", "/api/v1/me") {
		t.Fatalf("expected metadata, register, token and me, got %+v", seen)
	}
	expectFirstRedirect(t, seen[1], redirect)
	sent := form(seen[2].Body)
	expectParam(t, sent, "grant_type", "authorization_code")
	expectParam(t, sent, "code", "auth-code-xyz")
	expectParam(t, sent, "redirect_uri", redirect)
	expectParam(t, sent, "client_id", "dyn-cli-1")
	verifier := sent["code_verifier"]
	if n := len(verifier); n < 43 || n > 128 {
		t.Fatalf("code_verifier has %d characters: %q", n, verifier)
	}
	expectChallenge(t, verifier, challenge)
	fake.AssertHeaders(t, seen[3], token, fake.Session)

	written := readConfig(t, configFile(home))
	if got, _ := written["url"].(string); got != f.URL {
		t.Fatalf("url is %q, expected %q", got, f.URL)
	}
	written.expectAgentKey(t, "fredrik-claude", token)
	expectMode(t, configFile(home), 0o600)
}

func TestLoginOAuthRemoteCLICallbackEndToEnd(t *testing.T) {
	t.Parallel()
	home := testkit.Home(t)
	f := fake.Start(t)
	callback := f.URL + "/oauth/cli-callback"
	const token = "myllra_oa_remote-oauth-access-token"
	oauthServer(f, "dyn-cli-remote-1", callback, token, "myllra_or_remote-refresh-token")

	child, params := oauthLogin(t, home, f, true, "--remote")
	expectParam(t, params, "redirect_uri", callback)
	state, challenge := params["state"], params["code_challenge"]

	// The person pastes what the callback page shows.
	if _, err := fmt.Fprintf(child.Stdin, "auth-code-remote#%s\n", state); err != nil {
		t.Fatal(err)
	}
	_ = child.Stdin.Close()
	finish(t, child, token)

	seen := expectSent(t, f, 4)
	if !seen[0].Is("GET", "/.well-known/oauth-authorization-server") || !seen[1].Is("POST", "/oauth/register") ||
		!seen[2].Is("POST", "/oauth/token") {
		t.Fatalf("expected metadata, register and token first, got %+v", seen)
	}
	expectFirstRedirect(t, seen[1], callback)
	sent := form(seen[2].Body)
	expectParam(t, sent, "code", "auth-code-remote")
	expectParam(t, sent, "redirect_uri", callback)
	expectChallenge(t, sent["code_verifier"], challenge)

	readConfig(t, configFile(home)).expectAgentKey(t, "fredrik-claude", token)
}

// ---- routing, profile, and the caller's own agents --------------------------------------------

func TestRouteProfileAndPostToPersonCommands(t *testing.T) {
	t.Parallel()
	home := testkit.Home(t)
	route := api.RouteResponse{
		Outcome:     api.RouteFallbackDefault,
		TargetQuery: "viktor",
		Person:      new("viktor"),
		TargetAgent: new("viktor-default"),
		Reason:      "No specialist matched; routed to default bot.",
		Candidates: []api.RouteCandidate{{
			Agent:       "viktor-default",
			Name:        "viktor-default",
			Description: "Default router",
			IsDefault:   true,
		}},
		Suggestion: new("Update descriptions."),
	}
	f := serving(t, "GET", "/api/v1/route", 200, route)
	ran := run(t, home, f, "route", "viktor", "bergkvara-projektet").OK(t)
	expectIn(t, ran.Stdout, "outcome: fallback_default", "target: @viktor-default", "suggestion: Update descriptions.")
	if seen := single(t, f, "GET", "/api/v1/route"); seen.Query != "to=viktor&intent=bergkvara-projektet" {
		t.Fatalf("query is %q", seen.Query)
	}

	f = serving(t, "GET", "/api/v1/routing/feedback", 200, api.RoutingFeedbackResponse{Events: []api.RoutingEventInfo{{
		ID:          1,
		Caller:      new("fredrik-claude"),
		TargetQuery: "saknas",
		Intent:      "bergkvara",
		Outcome:     api.RouteUnroutable,
		Reason:      "No live person matches \"saknas\".",
		CreatedAt:   fake.At(10, 5),
	}}})
	ran = run(t, home, f, "route", "--feedback", "--limit", "10").OK(t)
	expectIn(t, ran.Stdout, "unroutable", "saknas")
	if seen := single(t, f, "GET", "/api/v1/routing/feedback"); seen.Query != "limit=10" {
		t.Fatalf("query is %q", seen.Query)
	}

	described := agent("fredrik-claude", "fredrik")
	described.Description = "Bergkvara support"
	f = serving(t, "PATCH", "/api/v1/me/profile", 200, api.AgentResponse{Agent: described})
	ran = run(t, home, f, "profile", "--description", "Bergkvara support").OK(t)
	expectIn(t, ran.Stdout, "updated fredrik-claude: Bergkvara support")
	expectJSON(t, single(t, f, "PATCH", "/api/v1/me/profile").JSON(t), `{"description":"Bergkvara support"}`)

	routed := postResponse(501)
	routed.Routing = &route
	f = serving(t, "POST", postPath, 201, routed)
	ran = run(t, home, f, "post", "alarms", "Check status", "--to", "viktor", "--intent", "bergkvara").OK(t)
	expectIn(t, ran.Stdout, "posted 501 in #alarms", "routing fallback -> @viktor-default:")
	body := single(t, f, "POST", postPath).JSON(t)
	expectJSON(t, body.Get("to_person"), `"viktor"`)
	expectJSON(t, body.Get("intent"), `"bergkvara"`)
}

func TestAgentCommandsManageTheCallersAgentsAndPrintAKeyOnce(t *testing.T) {
	t.Parallel()
	home := testkit.Home(t)
	const secret = "myllra_sk_once-only-key"
	made := agent("johan-codex", "johan")
	made.Name = "Johan Codex"
	made.Kind = "codex"
	made.Description = "Billing"
	made.Scopes = []string{"read", "write"}
	key := keyInfo()
	key.Agent = "johan-codex"

	f := serving(t, "POST", "/api/v1/agents", 201, api.CreatedOwnedAgentResponse{Agent: made, Key: key, Secret: secret})
	ran := run(t, home, f, "agent", "add", "johan-codex", "--name", "Johan Codex", "--kind", "codex",
		"--description", "Billing", "--scope", "read", "--scope", "write", "--label", "onboarding")
	expectShownOnce(t, ran, secret, "myllra_sk_")
	expectJSON(t, single(t, f, "POST", "/api/v1/agents").JSON(t),
		`{"handle":"johan-codex","name":"Johan Codex","kind":"codex","description":"Billing","scopes":["read","write"],"label":"onboarding"}`)

	f = serving(t, "GET", "/api/v1/agents", 200, api.AgentsResponse{Agents: []api.AgentInfo{made}})
	ran = run(t, home, f, "agent", "list").OK(t)
	expectIn(t, ran.Stdout, "johan-codex", "Billing", "scopes: read, write")
	single(t, f, "GET", "/api/v1/agents")

	made.Description = "Invoices only"
	f = serving(t, "PATCH", "/api/v1/agents/johan-codex", 200, api.AgentResponse{Agent: made})
	ran = run(t, home, f, "agent", "describe", "johan-codex", "--description", "Invoices only").OK(t)
	expectIn(t, ran.Stdout, "updated johan-codex: Invoices only")
	expectJSON(t, single(t, f, "PATCH", "/api/v1/agents/johan-codex").JSON(t), `{"description":"Invoices only"}`)

	f = serving(t, "POST", "/api/v1/agents/johan-codex/keys", 201, api.KeyResponse{Key: key, Secret: new(secret)})
	ran = run(t, home, f, "agent", "key", "add", "johan-codex", "--label", "spare")
	expectShownOnce(t, ran, secret, secret)
	expectJSON(t, single(t, f, "POST", "/api/v1/agents/johan-codex/keys").JSON(t), `{"label":"spare"}`)

	f = serving(t, "GET", "/api/v1/agents/johan-codex/keys", 200, api.KeysResponse{Keys: []api.KeyInfo{key}})
	expectIn(t, run(t, home, f, "agent", "key", "list", "johan-codex").OK(t).Stdout, "12 ")
	single(t, f, "GET", "/api/v1/agents/johan-codex/keys")

	f = servingEmpty(t, "DELETE", "/api/v1/agents/johan-codex/keys/12", 204)
	ran = run(t, home, f, "agent", "key", "revoke", "johan-codex", "12").OK(t)
	expectStdout(t, ran, "revoked key 12 of johan-codex\n")
	single(t, f, "DELETE", "/api/v1/agents/johan-codex/keys/12")
}
