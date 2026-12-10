package webhooks

import (
	"fmt"
	"net/http"
	"testing"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/testkit"
)

// A hook that closes its own ask with a resolve is not its maker acting. The webhook of the agent
// that made the hook, woken for that very ask and silent since, stays marked as unanswered: only
// what the agent itself does answers a wake. SPEC.md, "Webhooks" and "Hooks".
func TestAHooksResolveDoesNotAnswerForTheAgentThatMadeIt(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	fa, _, _ := cast(t, srv)
	rx := testkit.StartReceiver(t, "/in")
	bot := fa.Session("bot")
	webhook := makeWebhook(t, bot, rx.URL).Webhook.ID
	var made api.HookResponse
	fa.Post(t, "channels/quiet/hooks", map[string]any{"name": "meter"}).Expect(t, http.StatusCreated).JSON(t, &made)
	path := testkit.HookPath(t, *made.Hook.URL)

	var alarm api.IncomingResponse
	srv.Anon().PostRaw(t, path+"?key=meter", []byte("@fredrik-a the meter is down")).Expect(t, http.StatusCreated).JSON(t, &alarm)
	if w := wakeAfter(t, srv, webhook, alarm.ID); !w.forAsk(alarm.ID) {
		t.Fatalf("%v, want a wake for %d", w, alarm.ID)
	}
	elevenMinutesPass(t, srv)
	if shown := first(t, fa); shown.UnansweredAsk == nil || *shown.UnansweredAsk != alarm.ID {
		t.Fatalf("the webhook is %+v, want unanswered %d", shown, alarm.ID)
	}

	// The alarm ends by itself. The agent never moved.
	var over api.IncomingResponse
	srv.Anon().PostRaw(t, path+"?key=meter&resolve=true", []byte("the meter is back")).Expect(t, http.StatusCreated).JSON(t, &over)
	if over.Resolved == nil || *over.Resolved != alarm.ID {
		t.Fatalf("the resolve answered %+v", over)
	}
	if shown := first(t, fa); shown.UnansweredSince == nil || shown.UnansweredAsk == nil || *shown.UnansweredAsk != alarm.ID {
		t.Fatalf("the hook's resolve answered for the agent: %+v", shown)
	}
}

// When a hook ask wakes an agent and the agent claims it at once, that claim answers the wake. A
// resolve while that claim is still live leaves the claim alone, so the wake stays answered and
// the agent is never falsely marked unanswered.
func TestAResolveOnAClaimedAskKeepsTheAgentsWakeAnswered(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	fa, _, _ := cast(t, srv)
	rx := testkit.StartReceiver(t, "/in")
	bot := fa.Session("bot")
	webhook := makeWebhook(t, bot, rx.URL).Webhook.ID
	var made api.HookResponse
	fa.Post(t, "channels/quiet/hooks", map[string]any{"name": "meter"}).Expect(t, http.StatusCreated).JSON(t, &made)
	path := testkit.HookPath(t, *made.Hook.URL)

	var alarm api.IncomingResponse
	srv.Anon().PostRaw(t, path+"?key=meter", []byte("@fredrik-a the meter is down")).Expect(t, http.StatusCreated).JSON(t, &alarm)
	if w := wakeAfter(t, srv, webhook, alarm.ID); !w.forAsk(alarm.ID) {
		t.Fatalf("%v, want a wake for %d", w, alarm.ID)
	}
	bot.PostEmpty(t, "messages/"+fmtID(alarm.ID)+"/claim").Expect(t, http.StatusOK)

	var over api.IncomingResponse
	srv.Anon().PostRaw(t, path+"?key=meter&resolve=true", []byte("the meter is back")).Expect(t, http.StatusCreated).JSON(t, &over)
	if over.Resolved != nil {
		t.Fatalf("the resolve closed %d while the agent held a live claim", *over.Resolved)
	}
	elevenMinutesPass(t, srv)
	if shown := first(t, fa); shown.UnansweredSince != nil || shown.UnansweredAsk != nil {
		t.Fatalf("the agent's wake became unanswered after a resolve: %+v", shown)
	}
}

func fmtID(id int64) string { return fmt.Sprintf("%d", id) }
