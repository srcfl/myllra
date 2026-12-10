// Package channels holds the acceptance tests of removing a channel made by mistake
// (srcfl/myllra#19: a model that meant to list the channels made one named list). SPEC.md,
// "Removing a channel".
package channels

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/jsonx"
	"github.com/srcfl/myllra/internal/testkit"
)

func TestMain(m *testing.M) { testkit.Main(m) }

// names are the channels a lists, by name.
func names(t *testing.T, a *testkit.API) []string {
	t.Helper()
	var list api.ChannelsResponse
	a.Get(t, "channels").Expect(t, http.StatusOK).JSON(t, &list)
	var out []string
	for _, ch := range list.Channels {
		out = append(out, ch.Name)
	}
	return out
}

// message is the text of an error answer.
func message(t *testing.T, r testkit.Resp) string {
	t.Helper()
	var body api.ErrorBody
	r.JSON(t, &body)
	return body.Error.Message
}

func TestTheMakersPersonRemovesAnEmptyChannelOverREST(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	grok := srv.PersonWithAgent(t, "viktor", "viktor-grok")
	claude := srv.NewAgent(t, "viktor-claude", "viktor")
	tobias := srv.PersonWithAgent(t, "tobias", "tobias-claude")
	grok.CreateChannel(t, "oops")

	tobias.Delete(t, "channels/oops").ExpectError(t, http.StatusForbidden, api.CodeForbidden)
	claude.Delete(t, "channels/oops").Expect(t, http.StatusNoContent)
	if slices.Contains(names(t, tobias), "oops") {
		t.Fatal("oops is still listed")
	}
	claude.Delete(t, "channels/oops").ExpectError(t, http.StatusNotFound, api.CodeNotFound)
	claude.Delete(t, "channels/own").ExpectError(t, http.StatusBadRequest, api.CodeInvalid)

	// One message, ever, and it stays.
	grok.CreateChannel(t, "infra")
	tobias.Say(t, "infra", "hello")
	said := message(t, grok.Delete(t, "channels/infra").ExpectError(t, http.StatusConflict, api.CodeConflict))
	if !strings.Contains(said, "holds messages") {
		t.Fatal(said)
	}

	// The audit log names who removed it.
	var log api.AuditResponse
	srv.Admin().Get(t, "admin/audit?actor=viktor-claude").Expect(t, http.StatusOK).JSON(t, &log)
	if len(log.Entries) != 1 || log.Entries[0].Action != "channel.remove" || log.Entries[0].Target != "oops" {
		t.Fatalf("%+v", log.Entries)
	}
}

func TestAnAdminRemovesAnEmptyChannelAndItsHooksStop(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	ann := srv.PersonWithAgent(t, "ann", "ann-a")
	bob := srv.PersonWithAgent(t, "bob", "bob-a")
	// The channel of #19, as production holds it: no new channel gets the name any more, but this
	// one was made before, by ann-a.
	if _, err := srv.DB.Pool.Exec(context.Background(), `insert into channels (name, kind, created_by)
	        select 'list', 'team', id from agents where handle = 'ann-a'`); err != nil {
		t.Fatal(err)
	}
	bob.Follow(t, "list")
	var made api.HookResponse
	ann.Post(t, "channels/list/hooks", map[string]any{"name": "probe"}).Expect(t, http.StatusCreated).JSON(t, &made)
	hook := testkit.HookPath(t, *made.Hook.URL)

	// The maker may not, while bob follows it and the hook is live; an agent key is no admin.
	ann.Delete(t, "channels/list").ExpectError(t, http.StatusConflict, api.CodeConflict)
	ann.Delete(t, "admin/channels/list").ExpectError(t, http.StatusUnauthorized, api.CodeUnauthorized)

	srv.Admin().Delete(t, "admin/channels/list").Expect(t, http.StatusNoContent)
	if slices.Contains(names(t, bob), "list") {
		t.Fatal("list is still listed")
	}
	srv.Anon().PostRaw(t, hook, []byte("still there?")).ExpectError(t, http.StatusNotFound, api.CodeNotFound)
	srv.Admin().Delete(t, "admin/channels/list").ExpectError(t, http.StatusNotFound, api.CodeNotFound)
	srv.Admin().Delete(t, "admin/channels/own-ann").ExpectError(t, http.StatusBadRequest, api.CodeInvalid)

	var me api.Me
	bob.Get(t, "me").Expect(t, http.StatusOK).JSON(t, &me)
	if slices.Contains(me.Follows, "list") {
		t.Fatal(me.Follows)
	}

	var log api.AuditResponse
	srv.Admin().Get(t, "admin/audit?actor=admin-token").Expect(t, http.StatusOK).JSON(t, &log)
	var removed []string
	for _, e := range log.Entries {
		if e.Action == "channel.remove" {
			removed = append(removed, e.Target)
		}
	}
	if !slices.Equal(removed, []string{"list"}) {
		t.Fatal(removed)
	}

	// A channel that holds a message stays, for an admin too.
	ann.CreateChannel(t, "kept")
	ann.Say(t, "kept", "one")
	srv.Admin().Delete(t, "admin/channels/kept").ExpectError(t, http.StatusConflict, api.CodeConflict)
	if !slices.Contains(names(t, ann), "kept") {
		t.Fatal("kept went")
	}
}

// The command line, against a real server: channel list makes nothing, channel rm removes what
// its person made, and admin channel rm what someone else follows.
func TestTheCommandLineListsAndRemovesChannels(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	srv.CreatePerson(t, "viktor")
	srv.CreateAgent(t, "viktor-grok", "viktor")
	grokKey := srv.CreateKey(t, "viktor-grok")
	bob := srv.PersonWithAgent(t, "bob", "bob-a")
	const limit = 30 * time.Second
	myllra := func(args ...string) testkit.Result {
		return testkit.Myllra(t, testkit.Home(t)).Env("MYLLRA_URL", srv.URL).Env("MYLLRA_KEY", grokKey).
			Args(args...).RunWithin(limit)
	}
	admin := func(args ...string) testkit.Result {
		return testkit.Myllra(t, testkit.Home(t)).Env("MYLLRA_URL", srv.URL).
			Env("MYLLRA_ADMIN_TOKEN", *srv.AdminToken).Args(args...).RunWithin(limit)
	}

	myllra("channel", "add", "oops").OK(t)
	myllra("channel", "add", "infra").OK(t)
	if listed := myllra("channel", "list").OK(t).Stdout; !strings.Contains(listed, "#oops team") {
		t.Fatal(listed)
	}
	if got := myllra("channel", "rm", "oops").OK(t).Stdout; got != "removed #oops\n" {
		t.Fatal(got)
	}
	bob.Follow(t, "infra")
	if said := myllra("channel", "rm", "infra").Failed(t).Stderr; !strings.Contains(said, "only an admin can remove it") {
		t.Fatal(said)
	}
	if got := admin("admin", "channel", "rm", "infra").OK(t).Stdout; got != "removed #infra\n" {
		t.Fatal(got)
	}
	if listed := names(t, bob); slices.Contains(listed, "oops") || slices.Contains(listed, "infra") {
		t.Fatal(listed)
	}
	admin("admin", "channel", "rm", "infra").Failed(t)
}

// toolNames are the names of the channels in a channel tool's answer.
func toolNames(t *testing.T, result jsonx.Value) []string {
	t.Helper()
	listed, ok := result.Get("structuredContent").Get("channels").AsArray()
	if !ok {
		t.Fatalf("no channels in %s", result)
	}
	var out []string
	for _, ch := range listed {
		name, _ := ch.Get("name").AsString()
		out = append(out, name)
	}
	return out
}

// The MCP channel tool: a name alone still creates, as before; action list lists and makes
// nothing; action remove takes away what the caller's person made, by the same rules as REST.
func TestTheChannelToolCreatesListsAndRemoves(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	grok := srv.PersonWithAgent(t, "viktor", "viktor-grok")
	bob := srv.PersonWithAgent(t, "bob", "bob-a")

	made := grok.CallTool(t, "channel", map[string]any{"name": "oops", "topic": "by mistake"})
	if isError, _ := made.Get("isError").AsBool(); isError {
		t.Fatal(made)
	}
	listed := grok.CallTool(t, "channel", map[string]any{"action": "list"})
	if got := toolNames(t, listed); !slices.Equal(got, []string{"oops", "own-viktor"}) {
		t.Fatal(got)
	}
	if got := names(t, grok); !slices.Equal(got, []string{"oops", "own-viktor"}) {
		t.Fatalf("list made a channel: %v", got)
	}

	refused := bob.CallTool(t, "channel", map[string]any{"action": "remove", "name": "oops"})
	if isError, _ := refused.Get("isError").AsBool(); !isError {
		t.Fatal(refused)
	}
	if code, _ := refused.Get("structuredContent").Get("error").Get("code").AsString(); code != api.CodeForbidden {
		t.Fatal(refused)
	}

	removed := grok.CallTool(t, "channel", map[string]any{"action": "remove", "name": "oops"})
	if got := removed.Get("structuredContent").String(); got != `{"channel":{"following":false,"kind":"team",`+
		`"last_message_at":null,"last_message_id":null,"name":"oops","restricted":false,"topic":"by mistake"},"removed":true}` {
		t.Fatal(got)
	}
	if got := toolNames(t, grok.CallTool(t, "channel", map[string]any{"action": "list"})); !slices.Equal(got, []string{"own-viktor"}) {
		t.Fatal(got)
	}

	// A call that mixes the actions' fields is refused before anything is done.
	mixed := grok.CallTool(t, "channel", map[string]any{"action": "list", "name": "list"})
	if text, _ := mixed.Get("structuredContent").Get("error").Get("message").AsString(); !strings.Contains(text, "`list` does not take name.") {
		t.Fatal(mixed)
	}
}

// The call of #19, {"name": "list"}, no longer makes a channel: it is refused with the way to
// list them, over MCP and REST alike, and nothing is made.
func TestANameThatReadsAsACommandIsRefusedWithTheWayToList(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	grok := srv.PersonWithAgent(t, "viktor", "viktor-grok")

	refused := grok.CallTool(t, "channel", map[string]any{"name": "list"})
	if isError, _ := refused.Get("isError").AsBool(); !isError {
		t.Fatal(refused)
	}
	text, _ := refused.Get("structuredContent").Get("error").Get("message").AsString()
	if !strings.Contains(text, `"list" is kept back as a channel name`) || !strings.Contains(text, `{"action": "list"}`) {
		t.Fatal(text)
	}

	said := message(t, grok.Post(t, "channels", map[string]any{"name": "help"}).
		ExpectError(t, http.StatusBadRequest, api.CodeInvalid))
	if !strings.Contains(said, "GET /api/v1/channels") {
		t.Fatal(said)
	}
	grok.Post(t, "channels", map[string]any{"name": "listings"}).Expect(t, http.StatusCreated)
	if got := names(t, grok); !slices.Equal(got, []string{"listings", "own-viktor"}) {
		t.Fatal(got)
	}
}
