package hooks

// A hook that expects posts, and the pulse: a post that writes nothing. SPEC.md, "Hooks". What
// the server writes for a quiet hook is tested in internal/core, where the clock can be set.

import (
	"fmt"
	"net/http"
	"testing"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/testkit"
)

func TestAHookThatExpectsPostsSaysSoInTheList(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	fa := srv.PersonWithAgent(t, "fredrik", "fredrik-a")
	fa.CreateChannel(t, "alarms")
	var made api.HookResponse
	fa.Post(t, "channels/alarms/hooks", map[string]any{"name": "till-1", "expect_every": 3600, "quiet_text": "till 1 is quiet"}).
		Expect(t, http.StatusCreated).JSON(t, &made)
	if made.Hook.ExpectEvery == nil || *made.Hook.ExpectEvery != 3600 || made.Hook.ExpectedBy == nil || made.Hook.QuietSince != nil ||
		made.Hook.QuietText == nil || *made.Hook.QuietText != "till 1 is quiet" {
		t.Fatalf("the hook is %+v", made.Hook)
	}
	fa.Post(t, "channels/alarms/hooks", map[string]any{"name": "plain"}).Expect(t, http.StatusCreated)
	fa.Post(t, "channels/alarms/hooks", map[string]any{"name": "x", "expect_every": 30}).ExpectError(t, http.StatusBadRequest, api.CodeInvalid)
	fa.Post(t, "channels/alarms/hooks", map[string]any{"name": "x", "quiet_text": "quiet"}).ExpectError(t, http.StatusBadRequest, api.CodeInvalid)

	// A hook that expects nothing is listed with the bytes it always had.
	raw := listHooks(t, fa, "alarms")
	var list api.HooksResponse
	raw.JSON(t, &list)
	if len(list.Hooks) != 2 || list.Hooks[0].ExpectEvery == nil || list.Hooks[0].QuietText == nil || *list.Hooks[0].QuietText != "till 1 is quiet" || list.Hooks[1].ExpectEvery != nil {
		t.Fatalf("the list is %+v", list.Hooks)
	}
	plain, _ := raw.Value(t).AsObject()
	hooks, _ := plain["hooks"].AsArray()
	second, _ := hooks[1].AsObject()
	for _, field := range []string{"expect_every", "expected_by", "quiet_since", "quiet_text"} {
		if _, there := second[field]; there {
			t.Fatalf("a hook that expects nothing is listed with %s", field)
		}
	}
}

func TestAPulseAnswers204AndWritesNothing(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	fa, path := setup(t, srv)
	resp := srv.Anon().PostRaw(t, path+"?pulse=true", nil).Expect(t, http.StatusNoContent)
	if len(resp.Body) != 0 {
		t.Fatalf("a pulse answered a body: %s", resp.Body)
	}
	// A body is not read as a message either, and semicolons in other parameters do not drop pulse.
	srv.Anon().PostRaw(t, path+"?pulse=true&next=7200", []byte("ignored")).Expect(t, http.StatusNoContent)
	srv.Anon().PostRaw(t, path+"?note=a;b&pulse=true&next=7200", nil).Expect(t, http.StatusNoContent)
	var read api.MessagesResponse
	fa.Get(t, "channels/alarms/messages").Expect(t, http.StatusOK).JSON(t, &read)
	if len(read.Messages) != 0 {
		t.Fatalf("a pulse wrote %d messages", len(read.Messages))
	}
	var list api.HooksResponse
	listHooks(t, fa, "alarms").JSON(t, &list)
	if list.Hooks[0].LastUsedAt == nil {
		t.Fatal("a pulse did not count as a use of the hook")
	}

	srv.Anon().PostRaw(t, path+"?pulse=true&next=30", nil).ExpectError(t, http.StatusBadRequest, api.CodeInvalid)
	srv.Anon().PostRaw(t, path+"?pulse=true&next=soon", nil).ExpectError(t, http.StatusBadRequest, api.CodeInvalid)
	srv.Anon().PostRaw(t, path+"?pulse=true&next=60&next=120", nil).ExpectError(t, http.StatusBadRequest, api.CodeInvalid)
	srv.Anon().PostRaw(t, "/in/myllra_in_nothing-here?pulse=true", nil).ExpectError(t, http.StatusNotFound, api.CodeNotFound)
	// Without pulse=true the post is a message as before, and stray/repeated pulse or next
	// parameters are ignored, as unknown query parameters on /in/{token} are.
	for i, q := range []string{
		"?pulse=false&next=30",
		"?pulse=false&next=abc",
		"?next=https://example.com/runbook",
		"?next=a&next=b",
		"?pulse=1",
		"?pulse=TRUE",
		"?pulse=",
		"?pulse",
		"?pulse=perhaps",
		"?pulse=true&pulse=true",
	} {
		incoming(t, srv, path+q, fmt.Sprintf("disk full %d", i), http.StatusCreated)
	}
	fa.Get(t, "channels/alarms/messages").Expect(t, http.StatusOK).JSON(t, &read)
	if len(read.Messages) != 10 {
		t.Fatalf("%d messages in alarms, want 10", len(read.Messages))
	}
}

func TestAPulseToARevokedHookIs404(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	fa := srv.PersonWithAgent(t, "fredrik", "fredrik-a")
	fa.CreateChannel(t, "alarms")
	var made api.HookResponse
	fa.Post(t, "channels/alarms/hooks", map[string]any{"name": "till-1", "expect_every": 3600}).
		Expect(t, http.StatusCreated).JSON(t, &made)
	path := testkit.HookPath(t, *made.Hook.URL)
	srv.Anon().PostRaw(t, path+"?pulse=true", nil).Expect(t, http.StatusNoContent)

	fa.Delete(t, fmt.Sprintf("hooks/%d", made.Hook.ID)).Expect(t, http.StatusNoContent)
	srv.Anon().PostRaw(t, path+"?pulse=true", nil).ExpectError(t, http.StatusNotFound, api.CodeNotFound)
}

func TestAPulseSharesTheHooksRateLimit(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	_, path := setup(t, srv)
	for range 60 {
		srv.Anon().PostRaw(t, path+"?pulse=true", nil).Expect(t, http.StatusNoContent)
	}
	resp := srv.Anon().PostRaw(t, path+"?pulse=true", nil).ExpectError(t, http.StatusTooManyRequests, api.CodeRateLimited)
	if resp.Header.Get("Retry-After") == "" {
		t.Fatal("rate-limited pulse had no Retry-After header")
	}
}

// A pulse is read before the body, so a resolve sent with it, in the query or the body, closes
// nothing and writes nothing.
func TestAPulseWithAResolveIsOnlyAPulse(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	fa, path := setup(t, srv)
	alarm := incoming(t, srv, path, `{"text": "disk full", "key": "disk"}`, http.StatusCreated)
	srv.Anon().PostRaw(t, path+"?pulse=true&resolve=true&key=disk", []byte(`{"text": "over", "key": "disk", "resolve": true}`)).
		Expect(t, http.StatusNoContent)
	if open := openIn(t, fa, "alarms"); len(open) != 1 || open[0] != alarm.ID {
		t.Fatalf("open asks are %v, want only %d", open, alarm.ID)
	}
	if last := lastMessage(t, fa, "alarms"); last.ID != alarm.ID {
		t.Fatalf("a pulse with a resolve wrote message %d", last.ID)
	}
	// What a resolve or a post would refuse is not read either: no key, or the key twice.
	srv.Anon().PostRaw(t, path+"?pulse=true&resolve=true", nil).Expect(t, http.StatusNoContent)
	srv.Anon().PostRaw(t, path+"?pulse=true&key=a&key=b", nil).Expect(t, http.StatusNoContent)
	// Without pulse=true the resolve is a resolve.
	over := incoming(t, srv, path+"?pulse=false&resolve=true&key=disk", "disk has room again", http.StatusCreated)
	if over.Resolved == nil || *over.Resolved != alarm.ID {
		t.Fatalf("the resolve answered %+v, the alarm is %d", over, alarm.ID)
	}
}
