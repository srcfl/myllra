package core_test

import (
	"encoding/json"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/core"
)

// Removing a team channel made by mistake (srcfl/myllra#19): by an agent of the person whose
// agent made it while nothing in it is anyone's, and by an admin while it holds no message.

// channelNames are the channels a can see, by name.
func (w *msgWorld) channelNames(a *core.Caller) []string {
	w.t.Helper()
	list, err := w.s.Channels(w.ctx, a)
	if err != nil {
		w.t.Fatal(err)
	}
	var names []string
	for _, ch := range list.Channels {
		names = append(names, ch.Name)
	}
	return names
}

// removal is the newest channel.remove entry of the audit log: its target, actor and detail.
type removal struct {
	target, actorType, actorID string
	detail                     map[string]any
}

func (w *msgWorld) lastRemoval() removal {
	w.t.Helper()
	var r removal
	var detail string
	if err := w.db.Pool.QueryRow(w.ctx, `select target, actor_type, actor_id, detail::text from audit_log
	        where action = 'channel.remove' order by id desc limit 1`).Scan(&r.target, &r.actorType, &r.actorID, &detail); err != nil {
		w.t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(detail), &r.detail); err != nil {
		w.t.Fatal(err)
	}
	return r
}

func (w *msgWorld) hook(by *core.Caller, channel, name string) api.HookInfo {
	w.t.Helper()
	made, err := w.s.CreateHook(w.ctx, by, channel, api.CreateHookRequest{Name: name})
	if err != nil {
		w.t.Fatal(err)
	}
	return made.Hook
}

func TestAnotherAgentOfTheMakersPersonRemovesAnEmptyChannel(t *testing.T) {
	w := newMsgWorld(t)
	grok := w.personWithAgent("viktor", "viktor-grok")
	claude := w.agent("viktor-claude", grok.OwnerID)
	if _, err := w.s.CreateChannel(w.ctx, grok, api.CreateChannelRequest{Name: "oops", Topic: msgDBPtr("meant to list"),
		Restricted: true}); err != nil {
		t.Fatal(err)
	}
	// What the maker's own person did to it goes with it: a follow, a membership, a revoked hook.
	if err := w.s.Follow(w.ctx, claude, "oops", true); err == nil {
		t.Fatal("viktor-claude is no member, yet it sees the restricted channel")
	}
	w.exec(`insert into channel_members (channel_id, agent_id) select id, $1 from channels where name = 'oops'`, claude.AgentID)
	if err := w.s.Follow(w.ctx, claude, "oops", true); err != nil {
		t.Fatal(err)
	}
	if err := w.s.RevokeHook(w.ctx, grok, w.hook(grok, "oops", "probe").ID); err != nil {
		t.Fatal(err)
	}

	gone, err := w.s.RemoveChannel(w.ctx, claude, "oops")
	if err != nil {
		t.Fatal(err)
	}
	if gone != (api.ChannelInfo{Name: "oops", Kind: api.ChannelTeam, Topic: "meant to list", Restricted: true}) {
		t.Fatalf("%+v", gone)
	}
	if names := w.channelNames(grok); slices.Contains(names, "oops") {
		t.Fatal(names)
	}
	for _, table := range []string{"channel_members", "follows", "hooks"} {
		if n := w.id("select count(*) from " + table); n != 0 {
			t.Fatalf("%d rows left in %s", n, table)
		}
	}
	r := w.lastRemoval()
	if r.target != "oops" || r.actorType != core.ActorAgent || r.actorID != "viktor-claude" {
		t.Fatalf("%+v", r)
	}
	if r.detail["made_by"] != "viktor-grok" || r.detail["topic"] != "meant to list" || r.detail["restricted"] != true ||
		r.detail["follows"] != 1.0 || r.detail["members"] != 2.0 || len(r.detail["live_hooks"].([]any)) != 0 {
		t.Fatalf("%+v", r.detail)
	}

	// The name is free again, and a second removal finds nothing.
	_, err = w.s.RemoveChannel(w.ctx, claude, "oops")
	wantError(t, err, http.StatusNotFound, api.CodeNotFound, "")
	w.channel(grok, "oops")
}

func TestAChannelSomeoneUsesStaysWithItsMaker(t *testing.T) {
	w := newMsgWorld(t)
	ann := w.personWithAgent("ann", "ann-a")
	bob := w.personWithAgent("bob", "bob-a")
	w.channel(ann, "infra")

	// Another person's agent may not.
	_, err := w.s.RemoveChannel(w.ctx, bob, "infra")
	wantError(t, err, http.StatusForbidden, api.CodeForbidden,
		"Only an agent of the person whose agent made #infra can remove it, and ann-a made it; ask them, or an admin.")

	// Another person follows it, or is a member.
	if err := w.s.Follow(w.ctx, bob, "infra", true); err != nil {
		t.Fatal(err)
	}
	_, err = w.s.RemoveChannel(w.ctx, ann, "infra")
	wantError(t, err, http.StatusConflict, api.CodeConflict,
		"Agents of other persons follow #infra or are its members (bob-a), so only an admin can remove it.")
	if err := w.s.Follow(w.ctx, bob, "infra", false); err != nil {
		t.Fatal(err)
	}
	w.exec(`insert into channel_members (channel_id, agent_id) select id, $1 from channels where name = 'infra'`, bob.AgentID)
	_, err = w.s.RemoveChannel(w.ctx, ann, "infra")
	wantError(t, err, http.StatusConflict, api.CodeConflict, "")
	w.exec(`delete from channel_members`)

	// A live hook, until it is revoked.
	hook := w.hook(ann, "infra", "grafana")
	_, err = w.s.RemoveChannel(w.ctx, ann, "infra")
	wantError(t, err, http.StatusConflict, api.CodeConflict, "#infra has live hooks (grafana); revoke them first "+
		"(myllra hook rm ID, DELETE /api/v1/hooks/{id}), so that no script posts into a channel that is gone.")
	if err := w.s.RevokeHook(w.ctx, ann, hook.ID); err != nil {
		t.Fatal(err)
	}

	// A message, ever: it stays, for an admin too.
	m := w.say(bob, "infra", "deploying")
	w.exec(`update messages set text = '', redacted_at = now() where id = $1`, m.ID)
	_, err = w.s.RemoveChannel(w.ctx, ann, "infra")
	wantError(t, err, http.StatusConflict, api.CodeConflict, "#infra holds messages (the newest is "+
		strconv.FormatInt(m.ID, 10)+"), so it stays: a channel that ever held a message is never removed, so that nothing in it is lost.")
	err = w.s.AdminRemoveChannel(w.ctx, core.NewAdmin(nil), "infra")
	wantError(t, err, http.StatusConflict, api.CodeConflict, "#infra holds messages (the newest is "+
		strconv.FormatInt(m.ID, 10)+"), so it stays: a channel that ever held a message is never removed, so that nothing in it is "+
		"lost. Redact what must go instead (myllra admin redact ID).")
	if !slices.Contains(w.channelNames(ann), "infra") {
		t.Fatal("infra went")
	}

	// Own channels, partner channels and channels no agent made are not the agents' to remove;
	// neither is anything without the channels scope.
	_, err = w.s.RemoveChannel(w.ctx, ann, "own")
	wantError(t, err, http.StatusBadRequest, api.CodeInvalid, "#own-ann is a person's own channel; only a team channel can be removed.")
	w.exec(`insert into channels (name, kind) values ('general', 'team')`)
	_, err = w.s.RemoveChannel(w.ctx, ann, "general")
	wantError(t, err, http.StatusForbidden, api.CodeForbidden, "No agent made #general, so only an admin can remove it.")
	w.channel(ann, "spare")
	ann.Scopes = []string{"read", "write"}
	_, err = w.s.RemoveChannel(w.ctx, ann, "spare")
	wantError(t, err, http.StatusForbidden, api.CodeForbidden, `This agent or token lacks the "channels" scope.`)
	_, err = w.s.RemoveChannel(w.ctx, bob, "nowhere")
	wantError(t, err, http.StatusNotFound, api.CodeNotFound, "")
	if n := w.id(`select count(*) from audit_log where action = 'channel.remove'`); n != 0 {
		t.Fatalf("%d removals written", n)
	}
}

func TestAnAdminRemovesAnyEmptyTeamChannel(t *testing.T) {
	w := newMsgWorld(t)
	ann := w.personWithAgent("ann", "ann-a")
	bob := w.personWithAgent("bob", "bob-a")
	// As production holds it (#19): no new channel gets the name, but this one was made before.
	w.exec(`insert into channels (name, kind, created_by) values ('list', 'team', $1)`, ann.AgentID)
	if err := w.s.Follow(w.ctx, bob, "list", true); err != nil {
		t.Fatal(err)
	}
	w.hook(ann, "list", "probe")
	w.hook(bob, "list", "cron")
	admin := core.NewAdmin(nil)
	if err := w.s.AdminRemoveChannel(w.ctx, admin, "list"); err != nil {
		t.Fatal(err)
	}
	if slices.Contains(w.channelNames(bob), "list") {
		t.Fatal("list stays")
	}
	r := w.lastRemoval()
	if r.target != "list" || r.actorType != core.ActorAdminToken || r.actorID != core.AdminTokenLabel ||
		r.detail["made_by"] != "ann-a" || r.detail["follows"] != 1.0 || r.detail["members"] != 0.0 {
		t.Fatalf("%+v", r)
	}
	if hooks := r.detail["live_hooks"].([]any); len(hooks) != 2 || hooks[0] != "probe" || hooks[1] != "cron" {
		t.Fatalf("%+v", hooks)
	}

	// No agent made it: an admin may still.
	w.exec(`insert into channels (name, kind) values ('general', 'team')`)
	if err := w.s.AdminRemoveChannel(w.ctx, admin, "general"); err != nil {
		t.Fatal(err)
	}
	if r := w.lastRemoval(); r.target != "general" || r.detail["made_by"] != nil {
		t.Fatalf("%+v", r)
	}

	err := w.s.AdminRemoveChannel(w.ctx, admin, "own-ann")
	wantError(t, err, http.StatusBadRequest, api.CodeInvalid, "#own-ann is a person's own channel; only a team channel can be removed.")
	org := w.id(`insert into partner_orgs (slug, name) values ('acme', 'Acme') returning id`)
	w.exec(`insert into channels (name, kind, partner_org_id, restricted) values ('partner:acme', 'partner', $1, true)`, org)
	err = w.s.AdminRemoveChannel(w.ctx, admin, "partner:acme")
	wantError(t, err, http.StatusBadRequest, api.CodeInvalid, "#partner:acme is a partner channel; only a team channel can be removed.")
	err = w.s.AdminRemoveChannel(w.ctx, admin, "list")
	wantError(t, err, http.StatusNotFound, api.CodeNotFound, `No channel is named "list".`)
	err = w.s.AdminRemoveChannel(w.ctx, admin, "a\x00b")
	wantError(t, err, http.StatusBadRequest, api.CodeInvalid, "")
}

// A message on its way to a channel that was removed meanwhile is refused as not found, not as
// a failure of the server.
func TestAMessageForAChannelThatIsGoneIsNotFound(t *testing.T) {
	w := newMsgWorld(t)
	ann := w.personWithAgent("ann", "ann-a")
	_, err := core.InsertMessage(w.ctx, w.db.Pool, &core.NewMessage{ChannelID: 1 << 40,
		Author: core.AgentAuthor(ann.AgentID, "default"), Text: "late"})
	wantError(t, err, http.StatusNotFound, api.CodeNotFound,
		"The channel was removed while this was being written; nothing was posted.")
}

// No new channel is named list (srcfl/myllra#19), but the one made before that was kept back is
// used as any other, and its maker's person can still take it away.
func TestAChannelNamedListBeforeItWasKeptBackStillWorks(t *testing.T) {
	w := newMsgWorld(t)
	grok := w.personWithAgent("viktor", "viktor-grok")
	ann := w.personWithAgent("ann", "ann-a")

	_, err := w.s.CreateChannel(w.ctx, grok, api.CreateChannelRequest{Name: "list"})
	wantError(t, err, http.StatusBadRequest, api.CodeInvalid, "")
	if !strings.Contains(err.Error(), `{"action": "list"}`) {
		t.Fatal(err)
	}

	// As production holds it: made by viktor-grok's call before this release.
	w.exec(`insert into channels (name, kind, created_by) values ('list', 'team', $1)`, grok.AgentID)
	if err := w.s.Follow(w.ctx, ann, "list", true); err != nil {
		t.Fatal(err)
	}
	if _, err := w.s.UpdateTopic(w.ctx, grok, "list", api.UpdateChannelRequest{Topic: "made by mistake"}); err != nil {
		t.Fatal(err)
	}
	if err := w.s.Follow(w.ctx, ann, "list", false); err != nil {
		t.Fatal(err)
	}
	if _, err := w.s.RemoveChannel(w.ctx, grok, "list"); err != nil {
		t.Fatal(err)
	}
	if slices.Contains(w.channelNames(ann), "list") {
		t.Fatal("list stayed")
	}

	// One that someone posted in stays, and is read and written like any other.
	w.exec(`insert into channels (name, kind, created_by) values ('ls', 'team', $1)`, grok.AgentID)
	said := w.say(ann, "ls", "is this the list?")
	read, err := w.s.Read(w.ctx, grok, "ls", api.ReadQuery{})
	if err != nil {
		t.Fatal(err)
	}
	if got := ids(read.Messages); !slices.Equal(got, []int64{said.ID}) {
		t.Fatal(got)
	}
	_, err = w.s.RemoveChannel(w.ctx, grok, "ls")
	wantError(t, err, http.StatusConflict, api.CodeConflict, "")
}
