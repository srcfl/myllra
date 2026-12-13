package hooks

// Changing what a live hook expects: PATCH /api/v1/hooks/{id}. SPEC.md, "Hooks". The times are
// tested in internal/core, where the clock can be set.

import (
	"fmt"
	"net/http"
	"testing"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/testkit"
)

func TestAHookIsToldWhatToExpectAndKeepsItsAddress(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	fa, path := setup(t, srv)
	var list api.HooksResponse
	listHooks(t, fa, "alarms").JSON(t, &list)
	hook := fmt.Sprintf("hooks/%d", list.Hooks[0].ID)

	var changed api.HookResponse
	fa.Patch(t, hook, map[string]any{"expect_every": 3600, "quiet_text": "@fredrik grafana is quiet"}).
		Expect(t, http.StatusOK).JSON(t, &changed)
	if changed.Hook.ID != list.Hooks[0].ID || changed.Hook.Channel != "alarms" || changed.Hook.Name != "grafana" ||
		changed.Hook.CreatedBy != "fredrik-a" || changed.Hook.ExpectEvery == nil || *changed.Hook.ExpectEvery != 3600 ||
		changed.Hook.ExpectedBy == nil || changed.Hook.QuietSince != nil || changed.Hook.QuietText == nil ||
		*changed.Hook.QuietText != "@fredrik grafana is quiet" {
		t.Fatalf("the changed hook is %+v", changed.Hook)
	}
	// The address is shown when the hook is made and never again, a change included.
	answer, _ := fa.Patch(t, hook, map[string]any{"expect_every": 7200}).Expect(t, http.StatusOK).Value(t).AsObject()
	inner, _ := answer["hook"].AsObject()
	if _, there := inner["url"]; there {
		t.Fatal("a change answered the hook's address")
	}
	// And it is the address the hook always had: a pulse to it counts.
	srv.Anon().PostRaw(t, path+"?pulse=true", nil).Expect(t, http.StatusNoContent)
	listHooks(t, fa, "alarms").JSON(t, &list)
	if list.Hooks[0].LastUsedAt == nil || *list.Hooks[0].ExpectEvery != 7200 || *list.Hooks[0].QuietText != "@fredrik grafana is quiet" {
		t.Fatalf("after the pulse the list holds %+v", list.Hooks[0])
	}

	// 0 takes the interval away, and the hook is listed with the bytes a plain hook always had.
	fa.Patch(t, hook, map[string]any{"expect_every": 0}).Expect(t, http.StatusOK)
	plain, _ := listHooks(t, fa, "alarms").Value(t).AsObject()
	hooks, _ := plain["hooks"].AsArray()
	first, _ := hooks[0].AsObject()
	for _, field := range []string{"expect_every", "expected_by", "quiet_since", "quiet_text"} {
		if _, there := first[field]; there {
			t.Fatalf("a hook that expects nothing any more is listed with %s", field)
		}
	}
}

func TestAHookChangeThatIsRefused(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	fa, _ := setup(t, srv)
	ta := srv.PersonWithAgent(t, "tobias", "tobias-a")
	var list api.HooksResponse
	listHooks(t, fa, "alarms").JSON(t, &list)
	hook := fmt.Sprintf("hooks/%d", list.Hooks[0].ID)

	fa.Patch(t, hook, map[string]any{}).ExpectError(t, http.StatusBadRequest, api.CodeInvalid)
	fa.Patch(t, hook, map[string]any{"expect_every": 30}).ExpectError(t, http.StatusBadRequest, api.CodeInvalid)
	fa.Patch(t, hook, map[string]any{"expect_every": 604801}).ExpectError(t, http.StatusBadRequest, api.CodeInvalid)
	fa.Patch(t, hook, map[string]any{"quiet_text": "quiet"}).ExpectError(t, http.StatusBadRequest, api.CodeInvalid)
	fa.Patch(t, hook, map[string]any{"expect_every": 0, "quiet_text": "quiet"}).ExpectError(t, http.StatusBadRequest, api.CodeInvalid)
	fa.Patch(t, hook, map[string]any{"expect_every": 60, "quiet_text": "token xoxb-1234567890-1234567890123-AbCdEfGhIjKl"}).
		ExpectError(t, http.StatusUnprocessableEntity, api.CodeSecretInText)
	// Who may revoke a hook may change it: an agent of the person whose agent made it.
	ta.Patch(t, hook, map[string]any{"expect_every": 60}).ExpectError(t, http.StatusForbidden, api.CodeForbidden)
	fa.Patch(t, "hooks/999999", map[string]any{"expect_every": 60}).ExpectError(t, http.StatusNotFound, api.CodeNotFound)
	fa.Delete(t, hook).Expect(t, http.StatusNoContent)
	fa.Patch(t, hook, map[string]any{"expect_every": 60}).ExpectError(t, http.StatusNotFound, api.CodeNotFound)
}
