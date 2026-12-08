package fake_test

import (
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/testkit/fake"
)

func send(t *testing.T, method, url, body string) (int, http.Header, string) {
	t.Helper()
	req, err := http.NewRequest(method, url, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+fake.Key)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	got, _ := io.ReadAll(res.Body)
	return res.StatusCode, res.Header, string(got)
}

func TestRepliesGoOutInTheOrderQueuedForTheirRoute(t *testing.T) {
	f := fake.Start(t)
	f.Reply("POST", "/api/v1/ack", 200, api.AckResponse{Cursor: 6})
	f.ReplyError("POST", "/api/v1/ack", 503, "unavailable", "Not now.")
	f.ReplyEmpty("PUT", "/api/v1/channels/alarms/follow", 204)
	f.ReplyText("GET", "/", 200, "<!doctype html>", "text/html; charset=utf-8")

	status, header, body := send(t, "POST", f.URL+"/api/v1/ack?x=1", `{"up_to":6}`)
	if status != 200 || header.Get("Content-Type") != "application/json" || body != `{"cursor":6}` {
		t.Fatalf("%d %v %s", status, header, body)
	}
	status, _, body = send(t, "POST", f.URL+"/api/v1/ack", "")
	if status != 503 || body != `{"error":{"code":"unavailable","message":"Not now."}}` {
		t.Fatalf("%d %s", status, body)
	}
	status, header, body = send(t, "PUT", f.URL+"/api/v1/channels/alarms/follow", "")
	if status != 204 || header.Get("Content-Type") != "" || body != "" {
		t.Fatalf("%d %v %q", status, header, body)
	}
	if status, header, body = send(t, "GET", f.URL+"/", ""); header.Get("Content-Type") != "text/html; charset=utf-8" || body != "<!doctype html>" {
		t.Fatalf("%d %v %q", status, header, body)
	}
	// The queue for the route is used up.
	status, _, body = send(t, "POST", f.URL+"/api/v1/ack", "")
	if status != 404 || body != `{"error":{"code":"not_found","message":"fake: nothing queued for POST /api/v1/ack"}}` {
		t.Fatalf("%d %s", status, body)
	}

	seen := f.Seen()
	if len(seen) != 5 || !seen[0].Is("POST", "/api/v1/ack") || seen[0].Query != "x=1" || seen[0].Body != `{"up_to":6}` {
		t.Fatalf("%+v", seen)
	}
	if up, _ := seen[0].JSON(t).Get("up_to").AsI64(); up != 6 {
		t.Fatalf("%s", seen[0].Body)
	}
	if seen[1].Query != "" || seen[0].Header.Get("Authorization") != "Bearer "+fake.Key {
		t.Fatalf("%+v", seen[1])
	}
}

func TestThePathIsTakenAsItCameStillEncoded(t *testing.T) {
	f := fake.Start(t)
	f.ReplyEmpty("PUT", "/api/v1/channels/a%20b%2Fc/follow", 204)
	if status, _, body := send(t, "PUT", f.URL+"/api/v1/channels/a%20b%2Fc/follow", ""); status != 204 {
		t.Fatalf("the encoded path got %d %s", status, body)
	}
	// Decoded, it is another path, with nothing queued.
	if status, _, body := send(t, "PUT", f.URL+"/api/v1/channels/a%20b/c/follow", ""); status != 404 ||
		body != `{"error":{"code":"not_found","message":"fake: nothing queued for PUT /api/v1/channels/a%20b/c/follow"}}` {
		t.Fatalf("%d %s", status, body)
	}
	if seen := f.Seen(); len(seen) != 2 || !seen[0].Is("PUT", "/api/v1/channels/a%20b%2Fc/follow") ||
		seen[1].Path != "/api/v1/channels/a%20b/c/follow" {
		t.Fatalf("%+v", seen)
	}
}

func TestTheQueryIsReadAsAForm(t *testing.T) {
	f := fake.Start(t)
	send(t, "GET", f.URL+"/api/v1/messages?channel=%23alarms&q=disk+full&channel=again", "")
	seen := f.Only(t)
	if v, ok := seen.QueryValue("q"); !ok || v != "disk full" {
		t.Fatalf("%q %v", v, ok)
	}
	if v, _ := seen.QueryValue("channel"); v != "#alarms" {
		t.Fatalf("the first of two: %q", v)
	}
	if _, ok := seen.QueryValue("limit"); ok {
		t.Fatal("a value for a name that is not there")
	}
	if pairs := seen.QueryPairs(); len(pairs) != 3 || pairs[2] != [2]string{"channel", "again"} {
		t.Fatalf("%q", pairs)
	}
}

func TestAWaitWithNothingQueuedHoldsForItsTimeoutAndBringsNothing(t *testing.T) {
	f := fake.Start(t)
	start := time.Now()
	status, _, body := send(t, "GET", f.URL+"/api/v1/wait?timeout=1", "")
	if status != 200 || body != `{"messages":[],"cursor":0,"more":false}` {
		t.Fatalf("%d %s", status, body)
	}
	if held := time.Since(start); held < time.Second || held > 5*time.Second {
		t.Fatalf("held for %v", held)
	}
}

func TestAHeldWaitEndsWithTheTest(t *testing.T) {
	var f *fake.Server
	answered := make(chan time.Duration, 1)
	t.Run("holds", func(t *testing.T) {
		f = fake.Start(t)
		go func() {
			start := time.Now()
			res, err := http.Get(f.URL + "/api/v1/wait")
			if err == nil {
				res.Body.Close()
			}
			answered <- time.Since(start)
		}()
		for len(f.Seen()) == 0 {
			time.Sleep(5 * time.Millisecond)
		}
	})
	if held := <-answered; held > 5*time.Second {
		t.Fatalf("the wait held %v after its test ended", held)
	}
}

func TestAGatedReplyWaitsForItsGate(t *testing.T) {
	f := fake.Start(t)
	gate := f.ReplyGated("GET", "/api/v1/wait", 200, api.WaitResponse{Messages: []api.Message{fake.Message(6, "hi")}, Cursor: 6})
	got := make(chan string, 1)
	go func() {
		res, err := http.Get(f.URL + "/api/v1/wait")
		if err != nil {
			got <- err.Error()
			return
		}
		defer res.Body.Close()
		body, _ := io.ReadAll(res.Body)
		got <- string(body)
	}()
	select {
	case body := <-got:
		t.Fatalf("answered before the gate opened: %s", body)
	case <-time.After(200 * time.Millisecond):
	}
	gate.Open()
	gate.Open()
	if body := <-got; !strings.Contains(body, `"text":"hi"`) {
		t.Fatal(body)
	}
	if f.Only(t).GateTimedOut {
		t.Fatal("the gate timed out")
	}
}

func TestTheFixturesAreWhatTheCommandLineTestsExpect(t *testing.T) {
	m := fake.Message(6, "Disk on db-1 is 91 % full.")
	if m.Channel != "alarms" || m.Author.Handle != "tobias-claude" || m.Ask || !m.CreatedAt.Equal(fake.At(10, 6)) || m.Mentions == nil {
		t.Fatalf("%+v", m)
	}
	ask := fake.HookAsk(7, "Who takes it?")
	if ask.Author.Kind != api.AuthorHook || ask.Author.Name != "grafana" || ask.Author.Owner != "fredrik" || !ask.Ask || !ask.CreatedAt.Equal(fake.At(10, 4)) {
		t.Fatalf("%+v", ask)
	}
	held := fake.Claim(7, api.ClaimHeld)
	if held.DoneAt != nil || held.OutcomeID != nil || !held.ExpiresAt.Equal(fake.At(10, 35)) {
		t.Fatalf("%+v", held)
	}
	done := fake.Claim(7, api.ClaimDone)
	if done.DoneAt == nil || !done.DoneAt.Equal(fake.At(10, 7)) || done.OutcomeID == nil || *done.OutcomeID != 415 {
		t.Fatalf("%+v", done)
	}
}
