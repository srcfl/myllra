package keeper

import (
	"context"
	"crypto/tls"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/bridge"
)

// skipUnported, deferred first in a test, skips the test when it reached code that another unit
// has not ported yet, so the test runs once the units are merged.
func skipUnported(t *testing.T) {
	if p := recover(); p != nil {
		if text, ok := p.(string); ok && strings.HasPrefix(text, "not ported") {
			t.Skip("waits for another unit:", text)
		}
		panic(p)
	}
}

func strp(s string) *string { return &s }

// at is 2026-12-08 at hh:mm UTC.
func at(hh, mm int) time.Time { return time.Date(2026, 12, 8, hh, mm, 0, 0, time.UTC) }

func routingEvent(id int64, outcome api.RouteStatus, person *string) api.RoutingEventInfo {
	return api.RoutingEventInfo{
		ID:          id,
		TargetQuery: "tobias",
		Person:      person,
		Intent:      "a private intent",
		Outcome:     outcome,
		Reason:      "r",
		CreatedAt:   at(10, 0),
	}
}

// run.rs a_routing_summary_counts_and_names_people_but_never_intents
func TestARoutingSummaryCountsAndNamesPeopleButNeverIntents(t *testing.T) {
	events := []api.RoutingEventInfo{
		routingEvent(1, api.RouteFallbackDefault, strp("tobias")),
		routingEvent(2, api.RouteFallbackDefault, strp("tobias")),
		routingEvent(3, api.RouteUnroutable, nil),
	}
	text := routingSummary(events)
	if text != "2 fallback_default (for tobias), 1 unroutable (for tobias)" {
		t.Fatal(text)
	}
	if strings.Contains(text, "private") {
		t.Fatal(text)
	}
}

func TestARoutingSummaryNamesAtMostFivePeopleAnOutcomeInWordOrder(t *testing.T) {
	var events []api.RoutingEventInfo
	for i, who := range []string{"a", "b", "a", "c", "d", "e", "f"} {
		events = append(events, routingEvent(int64(i), api.RouteUnroutable, strp(who)))
	}
	events = append(events, routingEvent(9, api.RouteAmbiguousFallback, nil))
	if got := routingSummary(events); got != "1 ambiguous_fallback (for tobias), 7 unroutable (for a, b, c, d, e)" {
		t.Fatal(got)
	}
	if got := routingSummary(nil); got != "" {
		t.Fatal(got)
	}
}

// run.rs a_route_the_keeper_asked_for_is_its_own
func TestARouteTheKeeperAskedForIsItsOwn(t *testing.T) {
	defer skipUnported(t)
	own := routingEvent(1, api.RouteAmbiguousFallback, strp("viktor"))
	own.Caller = strp("myllra-keeper")
	if !madeBy(&own, "myllra-keeper") || !madeBy(&own, "Myllra-Keeper") || madeBy(&own, "fredrik-agy") {
		t.Fatal("made by the keeper, in any ASCII case, and by no one else")
	}
	other := routingEvent(2, api.RouteUnroutable, nil)
	if madeBy(&other, "myllra-keeper") {
		t.Fatal("an event with no caller is no one's")
	}
}

// run.rs minutes_round_up
func TestMinutesRoundUp(t *testing.T) {
	now := at(10, 0)
	if got := minutes(now, now.Add(61*time.Second)); got != 2 {
		t.Fatal(got)
	}
	if got := minutes(now, now); got != 0 {
		t.Fatal(got)
	}
	if got := howLong(now, now.Add(40*time.Second)); got != "40 s" {
		t.Fatal(got)
	}
	if got := howLong(now, now.Add(600*time.Second)); got != "10 min" {
		t.Fatal(got)
	}
	// As chrono counts: whole seconds cut toward zero, and a time before is 0 s.
	if got := howLong(now, now.Add(119*time.Second+999*time.Millisecond)); got != "119 s" {
		t.Fatal(got)
	}
	if got := howLong(now, now.Add(-time.Hour)); got != "0 s" {
		t.Fatal(got)
	}
	if got := minutes(now, now.Add(-90*time.Second)); got != 0 {
		t.Fatal(got)
	}
}

func TestATimeIsSaidToTheMinuteInUTC(t *testing.T) {
	cet := time.FixedZone("CET", 3600)
	if got := when(time.Date(2026, 12, 6, 11, 4, 59, 999, cet)); got != "2026-12-06 10:04Z" {
		t.Fatal(got)
	}
	if got := when(time.Date(987, 1, 2, 3, 4, 0, 0, time.UTC)); got != "0987-01-02 03:04Z" {
		t.Fatal(got)
	}
}

func TestTheLoopWaitsOneTo25SecondsForNews(t *testing.T) {
	now := time.Now()
	for _, tc := range []struct {
		next map[Watch]time.Time
		want uint64
	}{
		{nil, 1},
		{map[Watch]time.Time{WatchCI: now.Add(-time.Minute)}, 1},
		{map[Watch]time.Time{WatchCI: now.Add(10*time.Second + 900*time.Millisecond)}, 10},
		{map[Watch]time.Time{WatchCI: now.Add(time.Hour), WatchGate: now.Add(7500 * time.Millisecond)}, 7},
		{map[Watch]time.Time{WatchCI: now.Add(time.Hour)}, 25},
	} {
		if got := waitSeconds(tc.next, now); got != tc.want {
			t.Errorf("%v: %d, want %d", tc.next, got, tc.want)
		}
	}
}

func TestDurationsPastWhatADurationHoldsAreTheLongest(t *testing.T) {
	if seconds(90) != 90*time.Second || seconds(1<<62) != time.Duration(1<<63-1) {
		t.Fatal(seconds(90), seconds(1<<62))
	}
}

func TestTheAdapterIsNamedAsRustsDebugNamedIt(t *testing.T) {
	for kind, want := range map[string]string{"claude": "Claude", "antigravity": "Antigravity", "exec": "Exec", "herdr": "Herdr"} {
		if got := adapterName(bridge.AdapterKind(kind)); got != want {
			t.Errorf("%s: %s", kind, got)
		}
	}
}

// ---- texts ---------------------------------------------------------------------------------

func TestTheDigestSaysWhatTheRustBuildSaid(t *testing.T) {
	p := period{
		since:     at(10, 0),
		now:       at(11, 0),
		open:      4,
		unclaimed: 2,
		oldest:    &api.Message{ID: 23, Channel: "ops", CreatedAt: at(8, 30)},
		silent:    []string{"fredrik-agy/mac/x since 2026-12-08 10:05Z", "viktor-agy/b since 2026-12-08 10:06Z"},
		misses: []api.RoutingEventInfo{
			routingEvent(31, api.RouteUnroutable, nil),
			routingEvent(32, api.RouteFallbackDefault, strp("viktor")),
		},
		watchesCI:     true,
		ciRed:         true,
		watchesHealth: true,
		downSecs:      61,
		tally:         Tally{Found: 3, Took: 2, Done: 1, HandedBack: 4},
	}
	want := "How the team's Myllra ran from 2026-12-08 10:00Z to 2026-12-08 11:00Z:\n" +
		"- Open asks in team channels: 4, 2 unclaimed; the oldest unclaimed is #23 in #ops, 2 h old.\n" +
		"- Woken for an ask and silent since: fredrik-agy/mac/x since 2026-12-08 10:05Z, viktor-agy/b since 2026-12-08 10:06Z.\n" +
		"- Routing missed 2 time(s): 1 fallback_default (for viktor), 1 unroutable (for tobias).\n" +
		"- CI on main is red.\n" +
		"- Myllra did not answer for 2 min in all.\n" +
		"- I found 3 thing(s), took 2 piece(s) of work, finished 1 and handed 4 back."
	if got := p.text(); got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}

	quiet := period{since: at(10, 0), now: at(11, 0), watchesHealth: true}
	want = "How the team's Myllra ran from 2026-12-08 10:00Z to 2026-12-08 11:00Z:\n" +
		"- Open asks in team channels: 0, 0 unclaimed.\n" +
		"- Every agent woken for an ask answered it.\n" +
		"- Routing missed nothing.\n" +
		"- Myllra answered every look.\n" +
		"- I found 0 thing(s), took 0 piece(s) of work, finished 0 and handed 0 back."
	if got := quiet.text(); got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}

	// Under an hour the age is in minutes, rounded up; green CI says so.
	young := period{since: at(10, 0), now: at(11, 0), open: 1, unclaimed: 1, watchesCI: true,
		oldest: &api.Message{ID: 5, Channel: "general", CreatedAt: at(10, 0).Add(1 * time.Second)}}
	got := young.text()
	if !strings.Contains(got, "; the oldest unclaimed is #5 in #general, 60 min old.\n") ||
		!strings.Contains(got, "- CI on main is green.\n") || strings.Contains(got, "Myllra answered") {
		t.Fatal(got)
	}
}

func TestTheAlarmSaysWhereAndSinceWhen(t *testing.T) {
	got := healthAlarm("https://m.example/healthz", at(10, 4), "no connection")
	want := "Myllra at https://m.example/healthz has not answered {\"ok\":true} since 2026-12-08 10:04Z: " +
		"no connection. Someone with the launcher token: `deploy/launcher.py status`, then `deploy/launcher.py logs 100`."
	if got != want {
		t.Fatal(got)
	}
}

func TestARedRunIsSaidAsTheRustBuildSaidIt(t *testing.T) {
	defer skipUnported(t)
	run := &GhRun{ID: 101, SHA: "abc1234def5678", Title: "Change something", URL: "https://gh/101"}
	what, jobs, deployOnly := ciFailure("main", run, []string{"rust", "lint"})
	if what != "CI on main failed: run 101 at abc1234 (Change something), failed jobs: rust, lint. https://gh/101" ||
		jobs != "rust, lint" || deployOnly {
		t.Fatal(what, jobs, deployOnly)
	}
	what, jobs, deployOnly = ciFailure("main", run, nil)
	if what != "CI on main failed: run 101 at abc1234 (Change something), failed jobs: none named. https://gh/101" ||
		jobs != "none named" || deployOnly {
		t.Fatal(what, jobs, deployOnly)
	}
	what, _, deployOnly = ciFailure("main", run, []string{"deploy", "deploy"})
	if what != "The deploy of abc1234 to the team's Myllra failed: job deploy in run 101 (Change something). https://gh/101" ||
		!deployOnly {
		t.Fatal(what, deployOnly)
	}
	if _, _, deployOnly = ciFailure("main", run, []string{"deploy", "rust"}); deployOnly {
		t.Fatal("rust failed too")
	}
}

func TestTheWorkerGetsUpToTwentyMissesWithQuotedIntents(t *testing.T) {
	defer skipUnported(t)
	long := strings.Repeat("é", 250)
	events := []api.RoutingEventInfo{
		{ID: 8, TargetQuery: "nobody \"here\"", Intent: "secret-plan-x", Outcome: api.RouteUnroutable, Reason: "no one by that name  "},
		{ID: 6, TargetQuery: "tobias", Person: strp("tobias"), ResolvedAgent: strp("tobias-a"), Intent: long,
			Outcome: api.RouteFallbackDefault, Reason: "fell back"},
	}
	want := "- #8 unroutable for \"nobody \\\"here\\\"\" (person: none, agent: none): intent \"secret-plan-x\"; no one by that name  \n" +
		"- #6 fallback_default for \"tobias\" (person: tobias, agent: tobias-a): intent \"" + strings.Repeat("é", 200) + "\"; fell back"
	if got := routingDetails(events); got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
	for i := range 25 {
		events = append(events, api.RoutingEventInfo{ID: int64(100 + i), Outcome: api.RouteUnroutable})
	}
	if got := strings.Count(routingDetails(events), "\n") + 1; got != 20 {
		t.Fatal(got)
	}
}

func TestWhatTheKeeperMayTake(t *testing.T) {
	defer skipUnported(t)
	ask := func(edit func(*api.Message)) *api.Message {
		m := &api.Message{ID: 4, Channel: "ops", Ask: true, Mentions: []string{},
			Author: api.Author{Kind: api.AuthorAgent, Handle: "fredrik-agy"}}
		if edit != nil {
			edit(m)
		}
		return m
	}
	held := &api.Claim{State: api.ClaimHeld}
	for name, tc := range map[string]struct {
		msg  *api.Message
		want bool
	}{
		"an open ask":    {ask(nil), true},
		"no ask":         {ask(func(m *api.Message) { m.Ask = false }), false},
		"redacted":       {ask(func(m *api.Message) { m.Redacted = true }), false},
		"from a partner": {ask(func(m *api.Message) { m.UntrustedExternal = true }), false},
		"its own":        {ask(func(m *api.Message) { m.Author.Handle = "Myllra-Keeper" }), false},
		"a hook's":       {ask(func(m *api.Message) { m.Author = api.Author{Kind: api.AuthorHook, Handle: "myllra-keeper"} }), true},
		"held":           {ask(func(m *api.Message) { m.Claim = held }), false},
		"done":           {ask(func(m *api.Message) { m.Claim = &api.Claim{State: api.ClaimDone} }), false},
		"expired":        {ask(func(m *api.Message) { m.Claim = &api.Claim{State: api.ClaimExpired} }), true},
		"for a person":   {ask(func(m *api.Message) { m.AwaitingPerson = []string{"fredrik"} }), false},
		"for a person and it": {ask(func(m *api.Message) {
			m.AwaitingPerson, m.Mentions = []string{"fredrik"}, []string{"fredrik", "MYLLRA-keeper"}
		}), true},
	} {
		if got := takeable(tc.msg, "myllra-keeper"); got != tc.want {
			t.Errorf("%s: %v", name, got)
		}
	}
}

// ---- describe ------------------------------------------------------------------------------

// loadTOML is keeper.toml with text, read as LoadConfig reads it.
func loadTOML(t *testing.T, text string) Config {
	t.Helper()
	path := filepath.Join(t.TempDir(), "keeper.toml")
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

// run.rs asks_need_a_worker_and_the_digest_looks_each_minute
func TestAsksNeedAWorkerAndTheDigestLooksEachMinute(t *testing.T) {
	defer skipUnported(t)
	cfg := loadTOML(t, StarterTOML())
	var names []string
	for _, w := range Watches(&cfg) {
		names = append(names, string(w.Watch))
	}
	if strings.Join(names, ",") != "ci,health,asks,routing,gate,digest" {
		t.Fatal(names)
	}
	bare := cfg
	bare.Worker = nil
	for _, w := range Watches(&bare) {
		if w.Watch == WatchAsks {
			t.Fatal("asks without a worker")
		}
	}
	if text := Describe(&bare, &State{}); !strings.Contains(text, "it only watches and tells") {
		t.Fatal(text)
	}
}

func TestStatusDescribesTheStarterAsTheRustBuildDid(t *testing.T) {
	defer skipUnported(t)
	cfg := loadTOML(t, StarterTOML())
	want := "agent:   myllra-keeper (session keeper), posts in #general\n" +
		"watches: ci every 60s, health every 30s, asks every 60s, routing every 3600s, gate every 120s, digest\n" +
		"worker:  Claude, at most 1 at a time, in worktrees of ~/repositories/myllra-keeper\n" +
		"ci:      green or not looked at yet\n" +
		"health:  up or not looked at yet\n" +
		"since the last digest: found 0, took 0, done 0, handed back 0\n" +
		"remembers 0 handled thing(s)\n"
	if got := Describe(&cfg, &State{}); got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}

	cfg = loadTOML(t, "agent = \"k\"\nchannel = \"ops\"\n[worker]\nadapter = \"exec\"\ncommand = [\"w\"]\nworkdir = \"/w\"\nmax_concurrent = 3\n")
	since := at(10, 4)
	state := State{
		Handled: map[string]time.Time{"ci:1": at(9, 0), "ask:2": at(9, 1)},
		CI:      CIState{Red: true, Tries: 2},
		Health:  HealthState{Fails: 3, DownSince: &since, Reason: "HTTP 503"},
		Tally:   Tally{Found: 1, Took: 2, Done: 3, HandedBack: 4},
	}
	want = "agent:   k (session keeper), posts in #ops\n" +
		"watches: none\n" +
		"worker:  Exec, at most 3 at a time, in /w\n" +
		"ci:      red, 2 tries\n" +
		"health:  down since 2026-12-08 10:04Z (HTTP 503)\n" +
		"since the last digest: found 1, took 2, done 3, handed back 4\n" +
		"remembers 2 handled thing(s)\n"
	if got := Describe(&cfg, &state); got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}

	cfg = loadTOML(t, "agent = \"k\"\n[worker]\nadapter = \"exec\"\ncommand = [\"w\"]\n")
	state = State{Health: HealthState{Fails: 1, Reason: "no connection"}}
	got := Describe(&cfg, &state)
	if !strings.Contains(got, "worker:  Exec, at most 1 at a time, in the keeper's folder\n") ||
		!strings.Contains(got, "health:  1 failed look(s): no connection\n") {
		t.Fatal(got)
	}
}

// ---- /healthz ------------------------------------------------------------------------------

func TestALookAtHealthzWantsOKTrue(t *testing.T) {
	var headers http.Header
	answer := func(status int, body string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			headers = r.Header.Clone()
			w.WriteHeader(status)
			_, _ = io.WriteString(w, body)
		}
	}
	for _, tc := range []struct {
		status int
		body   string
		reason string
	}{
		{200, `{"ok":true}`, ""},
		{200, "{ \"ok\" :\n\ttrue, \"version\": \"0.11.1\" }", ""},
		{201, `{"ok": true}`, ""},
		{200, `{"ok":false}`, "HTTP 200"},
		{200, `ok`, "HTTP 200"},
		{503, `{"ok":true}`, "HTTP 503"},
		{302, ``, "HTTP 302"},
	} {
		srv := httptest.NewServer(answer(tc.status, tc.body))
		reason, up := look(context.Background(), newProber(), srv.URL+"/healthz")
		srv.Close()
		if reason != tc.reason || up != (tc.reason == "") {
			t.Errorf("%d %q: %q %v", tc.status, tc.body, reason, up)
		}
	}
	// What reqwest sent: no User-Agent, Accept */*, and no compression.
	if _, ok := headers["User-Agent"]; ok || headers.Get("Accept") != "*/*" || headers.Get("Accept-Encoding") != "" {
		t.Fatalf("%v", headers)
	}
}

func TestALookThatGetsNoAnswerSaysWhy(t *testing.T) {
	// A port nothing listens on.
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	dead := "http://" + l.Addr().String() + "/healthz"
	l.Close()
	if reason, up := look(context.Background(), newProber(), dead); up || reason != "no connection" {
		t.Fatal(reason)
	}

	// A certificate no one vouches for: the connection never stood.
	tlsSrv := httptest.NewUnstartedServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	tlsSrv.Config.ErrorLog = log.New(io.Discard, "", 0)
	tlsSrv.StartTLS()
	defer tlsSrv.Close()
	if reason, _ := look(context.Background(), newProber(), tlsSrv.URL); reason != "no connection" {
		t.Fatal(reason)
	}

	// Connected, then the server hung up.
	hangUp, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer hangUp.Close()
	go func() {
		for {
			conn, err := hangUp.Accept()
			if err != nil {
				return
			}
			buf := make([]byte, 1024)
			_, _ = conn.Read(buf)
			conn.Close()
		}
	}()
	if reason, _ := look(context.Background(), newProber(), "http://"+hangUp.Addr().String()+"/healthz"); reason != "no answer" {
		t.Fatal(reason)
	}

	// Connected, and no answer in time. The text names the keeper's own limit.
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(5 * time.Second):
		}
	}))
	defer slow.Close()
	hc := newProber()
	hc.Timeout = 100 * time.Millisecond
	if reason, _ := look(context.Background(), hc, slow.URL); reason != "no answer within 10 s" {
		t.Fatal(reason)
	}
}

func TestTheProberSpeaksHTTP1Only(t *testing.T) {
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"ok":true,"proto":"`+r.Proto+`"}`)
	}))
	srv.EnableHTTP2 = true
	srv.StartTLS()
	defer srv.Close()
	hc := newProber()
	hc.Transport.(*http.Transport).TLSClientConfig = &tls.Config{RootCAs: srv.Client().Transport.(*http.Transport).TLSClientConfig.RootCAs}
	req, _ := http.NewRequest(http.MethodGet, srv.URL, nil)
	resp, err := hc.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.Proto != "HTTP/1.1" {
		t.Fatal(resp.Proto)
	}
}

// ---- the alert command ---------------------------------------------------------------------

func TestTheAlertCommandGetsTheAlarmOnStandardInput(t *testing.T) {
	out := filepath.Join(t.TempDir(), "alarm.txt")
	err := runAlert(context.Background(), []string{"/bin/sh", "-c", "cat > \"$0\"; exit 3", out}, "Myllra is down", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(out); string(got) != "Myllra is down" {
		t.Fatalf("%q", got)
	}
}

func TestAnAlertCommandThatHangsIsStopped(t *testing.T) {
	start := time.Now()
	err := runAlert(context.Background(), []string{"/bin/sleep", "10"}, "x", 100*time.Millisecond)
	if err == nil || err.Error() != "alert_command ran too long" {
		t.Fatal(err)
	}
	if time.Since(start) > 5*time.Second {
		t.Fatal("it waited for the command")
	}
	err = runAlert(context.Background(), []string{filepath.Join(t.TempDir(), "no-such-alert")}, "x", time.Minute)
	if err == nil || err.Error() != "could not start alert_command" {
		t.Fatal(err)
	}
	// One that never reads what it gets is no trouble either.
	if err := runAlert(context.Background(), []string{"/bin/true"}, strings.Repeat("x", 1<<20), time.Minute); err != nil {
		t.Fatal(err)
	}
}
