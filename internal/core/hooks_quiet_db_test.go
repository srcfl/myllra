package core_test

// A hook that says how often it posts, and what the server writes when it falls quiet. SPEC.md,
// "Hooks".

import (
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/apierr"
	"github.com/srcfl/myllra/internal/core"
)

// quietSetup makes Fredrik's agent and the channel alarms, and looks once as of now: the test
// database is a copy of one made some time ago, and a server that has just looked was not away.
func quietSetup(t *testing.T) (w *claimsWorld, fa *core.Caller, alarms int64, now time.Time) {
	w = newClaimsWorld(t)
	fa = w.personWithAgent("fredrik", "fredrik-a")
	alarms = w.team("alarms", false, fa)
	now = time.Now()
	w.look(now)
	return w, fa, alarms, now
}

// expecting makes a hook on alarms that posts every `every` seconds.
func (w *claimsWorld) expecting(c *core.Caller, name string, every uint32, ask bool, text *string) (api.HookInfo, string) {
	w.t.Helper()
	made, err := w.s.CreateHook(w.ctx, c, "alarms", api.CreateHookRequest{Name: name, Ask: &ask, ExpectEvery: &every, QuietText: text})
	if err != nil {
		w.t.Fatal(err)
	}
	return made.Hook, claimsHookToken(w.t, made.Hook)
}

// look runs the server's look for quiet hooks as of at and gives back how many it spoke for.
func (w *claimsWorld) look(at time.Time) int {
	w.t.Helper()
	return w.lookFrom(at, nil)
}

// lookFrom runs SayQuietHooks as of at with startedAt as the server process's start time.
func (w *claimsWorld) lookFrom(at time.Time, startedAt *time.Time) int {
	w.t.Helper()
	n, err := w.s.SayQuietHooks(w.ctx, &at, startedAt)
	if err != nil {
		w.t.Fatal(err)
	}
	return n
}

// watch looks once a minute from one minute after `from` until `to`, as a running server does,
// and gives back how many hooks it spoke for in all.
func (w *claimsWorld) watch(from, to time.Time) int {
	w.t.Helper()
	said := 0
	for at := from.Add(time.Minute); !at.After(to); at = at.Add(time.Minute) {
		said += w.look(at)
	}
	return said
}

// newest is the newest message in channel; nil when it holds none.
func (w *claimsWorld) newest(channel int64) *api.Message {
	w.t.Helper()
	var id *int64
	if err := w.db.Pool.QueryRow(w.ctx, "select max(id) from messages where channel_id = $1", channel).Scan(&id); err != nil {
		w.t.Fatal(err)
	}
	if id == nil {
		return nil
	}
	m := w.message(*id)
	return &m
}

func (w *claimsWorld) listed(c *core.Caller, name string) api.HookInfo {
	w.t.Helper()
	list, err := w.s.Hooks(w.ctx, c, "alarms")
	if err != nil {
		w.t.Fatal(err)
	}
	for _, h := range list.Hooks {
		if h.Name == name {
			return h
		}
	}
	w.t.Fatalf("no hook %s in the list", name)
	return api.HookInfo{}
}

func TestAQuietHookIsSpokenForOnceUntilItPostsAgain(t *testing.T) {
	w, fa, alarms, now := quietSetup(t)
	made, token := w.expecting(fa, "till-1", 3600, true, nil)
	if made.ExpectEvery == nil || *made.ExpectEvery != 3600 || made.ExpectedBy == nil || made.QuietSince != nil {
		t.Fatalf("the new hook is %+v", made)
	}

	// Within the hour nothing is said.
	if n := w.watch(now, now.Add(59*time.Minute)); n != 0 || w.newest(alarms) != nil {
		t.Fatalf("spoke for %d hooks before any was due", n)
	}
	// Past it, the server speaks as the hook: an ask, since the hook posts asks.
	if n := w.watch(now.Add(59*time.Minute), now.Add(61*time.Minute)); n != 1 {
		t.Fatalf("spoke for %d hooks, want 1", n)
	}
	said := w.newest(alarms)
	want := api.Author{Kind: api.AuthorHook, Name: "till-1", Owner: "fredrik"}
	if said == nil || said.Author != want || !said.Ask || !strings.Contains(said.Text, "till-1") || !strings.Contains(said.Text, "never posted") {
		t.Fatalf("the quiet line is %+v", said)
	}
	if h := w.listed(fa, "till-1"); h.QuietSince == nil {
		t.Fatalf("the list does not say the hook is quiet: %+v", h)
	}
	// Once only, however long the silence, and whether or not the server was away meanwhile.
	if n := w.watch(now.Add(61*time.Minute), now.Add(90*time.Minute)) + w.look(now.Add(48*time.Hour)); n != 0 || w.newest(alarms).ID != said.ID {
		t.Fatalf("spoke again for a hook that was quiet already (%d)", n)
	}

	// A post ends the silence, and the next one is spoken for again.
	posted, err := w.hookPost(token, nil, "till 1 is back")
	if err != nil {
		t.Fatal(err)
	}
	if h := w.listed(fa, "till-1"); h.QuietSince != nil || h.ExpectedBy == nil || !h.ExpectedBy.After(*made.ExpectedBy) {
		t.Fatalf("after a post the hook is %+v", h)
	}
	again := time.Now()
	w.look(again)
	if n := w.watch(again, again.Add(59*time.Minute)); n != 0 {
		t.Fatalf("spoke for %d hooks within the hour after a post", n)
	}
	if n := w.watch(again.Add(59*time.Minute), again.Add(61*time.Minute)); n != 1 {
		t.Fatalf("spoke for %d hooks after the second silence, want 1", n)
	}
	if line := w.newest(alarms); line.ID <= posted.ID || !strings.Contains(line.Text, "last post") {
		t.Fatalf("the second quiet line is %+v", line)
	}
}

// A duplicate post (same key while an ask is still open) writes no message, yet counts as a use:
// it clears quiet_since and pushes expected_by forward atomically.
func TestADuplicatePostClearsQuietAndMovesExpectedBy(t *testing.T) {
	w, fa, alarms, now := quietSetup(t)
	_, token := w.expecting(fa, "till-1", 3600, true, nil)
	key := "disk"
	first, err := w.hookPost(token, &key, "disk full")
	if err != nil {
		t.Fatal(err)
	}
	if n := w.watch(now, now.Add(62*time.Minute)); n != 1 {
		t.Fatalf("spoke for %d hooks after silence, want 1", n)
	}
	if h := w.listed(fa, "till-1"); h.QuietSince == nil {
		t.Fatalf("hook should be quiet: %+v", h)
	}
	dup, err := w.hookPost(token, &key, "disk still full")
	if err != nil {
		t.Fatal(err)
	}
	if !dup.Duplicate || dup.ID != first.ID {
		t.Fatalf("expected duplicate of %d, got %+v", first.ID, dup)
	}
	h := w.listed(fa, "till-1")
	if h.QuietSince != nil || h.ExpectedBy == nil || !h.ExpectedBy.After(time.Now().Add(59*time.Minute)) {
		t.Fatalf("duplicate did not clear quiet or move expected_by: %+v", h)
	}
	_ = alarms
}

func TestAQuietHookSaysItsOwnText(t *testing.T) {
	w, fa, alarms, now := quietSetup(t)
	tobias := w.person("tobias", 0)
	w.agent("tobias-a", tobias)
	text := "@tobias till 1 in Kalmar has gone quiet"
	w.expecting(fa, "till-1", 60, false, &text)
	if n := w.watch(now, now.Add(2*time.Minute)); n != 1 {
		t.Fatalf("spoke for %d hooks, want 1", n)
	}
	said := w.newest(alarms)
	if said.Text != text || said.Ask || len(said.Mentions) != 1 || said.Mentions[0] != "tobias" {
		t.Fatalf("the quiet line is %+v", said)
	}
}

func TestOnlyHooksThatExpectPostsAndAreLiveAreSpokenFor(t *testing.T) {
	w, fa, alarms, now := quietSetup(t)
	w.hook(fa, "alarms", "plain", nil)
	revoked, _ := w.expecting(fa, "gone", 60, true, nil)
	if err := w.s.RevokeHook(w.ctx, fa, revoked.ID); err != nil {
		t.Fatal(err)
	}
	if n := w.watch(now, now.Add(10*time.Minute)); n != 0 || w.newest(alarms) != nil {
		t.Fatalf("spoke for %d hooks, want none", n)
	}
	if h := w.listed(fa, "plain"); h.ExpectEvery != nil || h.ExpectedBy != nil {
		t.Fatalf("a hook that expects nothing is %+v", h)
	}
}

// A restart is a few looks that did not happen. It gives no hook a new interval, so a server that
// restarts many times a day still speaks for a hook that posts once a day.
func TestARestartDoesNotStartAHooksTimeAgain(t *testing.T) {
	w, fa, _, now := quietSetup(t)
	w.expecting(fa, "nightly", 3600, true, nil)
	said := 0
	// A restart every ten minutes: each time the looks of two minutes are missing.
	for at := now.Add(time.Minute); !at.After(now.Add(61 * time.Minute)); at = at.Add(time.Minute) {
		if minute := int(at.Sub(now) / time.Minute); minute%10 == 8 || minute%10 == 9 {
			continue
		}
		said += w.look(at)
	}
	if said != 1 {
		t.Fatalf("spoke for %d hooks through six restarts in the hour, want 1", said)
	}
}

// While no server looked, none took posts either. That time does not count against a hook: its
// post is due that much later. A hook that has posted since the last look lost nothing.
func TestTheTimeTheServerWasAwayDoesNotCountAgainstAHook(t *testing.T) {
	w, fa, alarms, now := quietSetup(t)
	w.expecting(fa, "till-1", 3600, true, nil)
	back, _ := w.expecting(fa, "till-2", 3600, true, nil)
	if n := w.watch(now, now.Add(30*time.Minute)); n != 0 {
		t.Fatalf("spoke for %d hooks in the first half hour", n)
	}
	// The server is away for four and a half hours. till-2 posts as soon as it is back, before
	// the first look.
	returned := now.Add(5 * time.Hour)
	w.exec("update hooks set last_used_at = $2, expected_by = $2::timestamptz + interval '1 hour' where id = $1",
		back.ID, returned.Add(-time.Second))
	if n := w.look(returned); n != 0 || w.newest(alarms) != nil {
		t.Fatalf("spoke for %d hooks at the first look after the stop", n)
	}
	// till-1 had half an hour left when the server went, and has it still.
	if n := w.watch(returned, returned.Add(29*time.Minute)); n != 0 {
		t.Fatalf("spoke for %d hooks before the time till-1 had left was up", n)
	}
	if n := w.watch(returned.Add(29*time.Minute), returned.Add(31*time.Minute)); n != 1 || !strings.Contains(w.newest(alarms).Text, "till-1") {
		t.Fatalf("spoke for %d hooks half an hour after the stop, want till-1 alone", n)
	}
	// till-2 has the hour its own post gave it, and no more.
	if n := w.watch(returned.Add(31*time.Minute), returned.Add(59*time.Minute)); n != 0 {
		t.Fatalf("spoke for %d hooks before till-2 was due", n)
	}
	if n := w.watch(returned.Add(59*time.Minute), returned.Add(61*time.Minute)); n != 1 || !strings.Contains(w.newest(alarms).Text, "till-2") {
		t.Fatalf("spoke for %d hooks an hour after till-2's post, want till-2 alone", n)
	}
}

// A hook that posted between the last look and a crash lost the whole outage too: crediting every
// hook whose last stamp is older than the new process's start time (startedAt) keeps it from
// getting a false quiet line right after restart, while a hook that posted after restart keeps
// its own fresh deadline.
func TestAHookThatPostedJustBeforeAnOutageIsNotSpokenForAfterRestart(t *testing.T) {
	w, fa, alarms, now := quietSetup(t)
	beforeCrash, _ := w.expecting(fa, "till-1", 3600, true, nil)
	afterRestart, _ := w.expecting(fa, "till-2", 3600, true, nil)
	// Last look is at T0 (now). till-1 posts at T0+30s, then the server dies at T0+50s.
	tPost := now.Add(30 * time.Second)
	w.exec("update hooks set last_used_at = $2, expected_by = $2::timestamptz + interval '1 hour' where id = $1",
		beforeCrash.ID, tPost)
	// The server comes back 5 hours later (startedAt = T0+5h). till-2 posts 10s after start.
	started := now.Add(5 * time.Hour)
	w.exec("update hooks set last_used_at = $2, expected_by = $2::timestamptz + interval '1 hour' where id = $1",
		afterRestart.ID, started.Add(10*time.Second))
	// First look after restart at T0+5h01m: neither hook is quiet.
	firstLook := started.Add(time.Minute)
	if n := w.lookFrom(firstLook, &started); n != 0 || w.newest(alarms) != nil {
		t.Fatalf("spoke for %d hooks at first look after outage, want 0", n)
	}
	// till-1 keeps its full hour (not overshot past 1h from firstLook) and speaks after an hour.
	if n := w.watch(firstLook, firstLook.Add(59*time.Minute)); n != 0 {
		t.Fatalf("spoke for %d hooks before either was due", n)
	}
	if n := w.watch(firstLook.Add(59*time.Minute), firstLook.Add(62*time.Minute)); n != 2 {
		t.Fatalf("spoke for %d hooks once both intervals ran out, want 2", n)
	}
}

// If the process stayed alive through a database or network pause (startedAt older than the last
// look), hooks from at or before the last look are still credited.
func TestADBOutageWithoutProcessRestartStillCreditsHooks(t *testing.T) {
	w, fa, alarms, now := quietSetup(t)
	w.expecting(fa, "till-1", 3600, true, nil)
	startedLongAgo := now.Add(-24 * time.Hour)
	if n := w.watch(now, now.Add(30*time.Minute)); n != 0 {
		t.Fatalf("spoke for %d hooks in the first half hour", n)
	}
	returned := now.Add(5 * time.Hour)
	if n := w.lookFrom(returned, &startedLongAgo); n != 0 || w.newest(alarms) != nil {
		t.Fatalf("spoke for %d hooks right after DB pause, want 0", n)
	}
	if n := w.watch(returned, returned.Add(29*time.Minute)); n != 0 {
		t.Fatalf("spoke for %d hooks before remaining 30m ran out", n)
	}
	if n := w.watch(returned.Add(29*time.Minute), returned.Add(31*time.Minute)); n != 1 {
		t.Fatalf("spoke for %d hooks after remaining 30m ran out, want 1", n)
	}
}

func TestAPulseCountsAsAPostAndWritesNothing(t *testing.T) {
	w, fa, alarms, _ := quietSetup(t)
	made, token := w.expecting(fa, "till-1", 3600, true, nil)
	if err := w.s.HookPulse(w.ctx, token, nil); err != nil {
		t.Fatal(err)
	}
	h := w.listed(fa, "till-1")
	if w.newest(alarms) != nil || h.LastUsedAt == nil || !h.ExpectedBy.After(*made.ExpectedBy) {
		t.Fatalf("after a pulse the hook is %+v and the channel holds %+v", h, w.newest(alarms))
	}

	// A pulse may say when the next one comes, such as a till that is switched off for the night.
	night := "7200"
	if err := w.s.HookPulse(w.ctx, token, &night); err != nil {
		t.Fatal(err)
	}
	pulsed := time.Now()
	w.look(pulsed)
	if n := w.watch(pulsed, pulsed.Add(119*time.Minute)); n != 0 {
		t.Fatalf("spoke for %d hooks inside the time the pulse named", n)
	}
	if n := w.watch(pulsed.Add(119*time.Minute), pulsed.Add(121*time.Minute)); n != 1 {
		t.Fatalf("spoke for %d hooks past the time the pulse named, want 1", n)
	}
	// The pulse after that ends the silence, and the hook's own interval counts again.
	if err := w.s.HookPulse(w.ctx, token, nil); err != nil {
		t.Fatal(err)
	}
	if h := w.listed(fa, "till-1"); h.QuietSince != nil || h.ExpectedBy.After(time.Now().Add(61*time.Minute)) {
		t.Fatalf("after the next pulse the hook is %+v", h)
	}

	// A hook that expects nothing takes a pulse too; a time it names changes nothing there.
	_, plain := w.hook(fa, "alarms", "plain", nil)
	if err := w.s.HookPulse(w.ctx, plain, &night); err != nil {
		t.Fatal(err)
	}
	if h := w.listed(fa, "plain"); h.LastUsedAt == nil || h.ExpectedBy != nil {
		t.Fatalf("after a pulse the plain hook is %+v", h)
	}
	for _, bad := range []string{"0", "59", "604801", "soon", "-60", "60.5", "", "99999999999"} {
		if e, isAPI := apiError(w.s.HookPulse(w.ctx, token, &bad)); !isAPI || e.Status != http.StatusBadRequest {
			t.Fatalf("a pulse with next %q answered %v", bad, e)
		}
	}
	if e, isAPI := apiError(w.s.HookPulse(w.ctx, "myllra_in_nothing-here", nil)); !isAPI || e.Status != http.StatusNotFound {
		t.Fatalf("a pulse to no hook answered %v", e)
	}
}

// A post and the server's look at the same moment: the hook's time moves in the transaction that
// writes the post, so the look never writes a quiet line after a post it should have seen.
func TestAPostAndALookAtOnceNeverSayQuietAfterThePost(t *testing.T) {
	w, fa, alarms, _ := quietSetup(t)
	made, token := w.expecting(fa, "till-1", 3600, true, nil)
	for round := range 25 {
		// The hook is due, by the database's own clock, and not spoken for.
		w.exec("update hooks set expected_by = now() - interval '1 second', quiet_since = null where id = $1", made.ID)
		var posted api.IncomingResponse
		var postErr, lookErr error
		var both sync.WaitGroup
		both.Go(func() { posted, postErr = w.hookPost(token, nil, "till 1 says hello") })
		both.Go(func() { _, lookErr = w.s.SayQuietHooks(w.ctx, nil, nil) })
		both.Wait()
		if postErr != nil || lookErr != nil {
			t.Fatalf("round %d: the post said %v, the look %v", round, postErr, lookErr)
		}
		if line := w.newest(alarms); line.ID != posted.ID {
			t.Fatalf("round %d: message %d came after the post %d: %q", round, line.ID, posted.ID, line.Text)
		}
		if h := w.listed(fa, "till-1"); h.QuietSince != nil || !h.ExpectedBy.After(time.Now().Add(59*time.Minute)) {
			t.Fatalf("round %d: after the post the hook is %+v", round, h)
		}
	}
}

// A resolve is a post like any other for a hook that expects posts: it ends the hook's silence
// and moves its next post on, whether it closes an ask, finds it closed or finds none. The quiet
// lines, asks without a key, stay open: no resolve speaks of them.
func TestAResolveCountsAsAPostForAHookThatExpectsPosts(t *testing.T) {
	w, fa, _, _ := quietSetup(t)
	made, token := w.expecting(fa, "till-1", 3600, true, nil)
	disk, cpu := "disk", "cpu"
	alarm, err := w.hookPost(token, &disk, "disk full")
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name   string
		key    *string
		closes bool
	}{{"closes the ask", &disk, true}, {"finds the ask closed", &disk, false}, {"finds no ask", &cpu, false}}
	for _, c := range cases {
		w.exec("update hooks set expected_by = now() - interval '1 second' where id = $1", made.ID)
		if n, err := w.s.SayQuietHooks(w.ctx, nil, nil); err != nil || n != 1 {
			t.Fatalf("%s: spoke for %d hooks after silence (%v), want 1", c.name, n, err)
		}
		over, err := w.s.HookPost(w.ctx, token, c.key, true, []byte("it is over"))
		if err != nil {
			t.Fatal(err)
		}
		if closed := over.Resolved != nil && *over.Resolved == alarm.ID; closed != c.closes {
			t.Fatalf("%s: the resolve answered %+v", c.name, over)
		}
		h := w.listed(fa, "till-1")
		if h.QuietSince != nil || h.ExpectedBy == nil || !h.ExpectedBy.After(time.Now().Add(59*time.Minute)) {
			t.Fatalf("%s: the resolve did not clear quiet or move expected_by: %+v", c.name, h)
		}
	}
	open := w.id(`select count(*) from messages m
	               where m.hook_id = $1 and m.ask and m.dedup_key is null
	                 and not exists (select 1 from claims c where c.message_id = m.id)`, made.ID)
	if open != int64(len(cases)) {
		t.Fatalf("%d quiet lines are open asks, want %d", open, len(cases))
	}
}

// The stamp of a hook that expects posts commits with the resolve's line: while the hook's row is
// held, as the look for quiet hooks holds it when it marks the hook, the line is not there yet.
// So no look can come between the line and the stamp and speak for a hook that just posted.
func TestAResolveStampsAHookThatExpectsPostsWithItsLine(t *testing.T) {
	w, fa, alarms, _ := quietSetup(t)
	made, token := w.expecting(fa, "till-1", 3600, true, nil)
	key := "disk"
	alarm, err := w.hookPost(token, &key, "disk full")
	if err != nil {
		t.Fatal(err)
	}
	// The lock an update of the hook takes. It lets the line's insert through, which only
	// needs the hook to stay.
	holder, err := w.db.Pool.Begin(w.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Rollback(w.ctx)
	if _, err := holder.Exec(w.ctx, "select 1 from hooks where id = $1 for no key update", made.ID); err != nil {
		t.Fatal(err)
	}
	type outcome struct {
		answer api.IncomingResponse
		err    error
	}
	resolved := make(chan outcome, 1)
	go func() {
		answer, err := w.s.HookPost(w.ctx, token, &key, true, []byte("disk has room again"))
		resolved <- outcome{answer, err}
	}()
	for waiting, deadline := int64(0), time.Now().Add(10*time.Second); waiting == 0; {
		if time.Now().After(deadline) {
			t.Fatal("the resolve never waited for the hook's row")
		}
		time.Sleep(10 * time.Millisecond)
		waiting = w.id(`select count(*) from pg_stat_activity
		                 where datname = current_database() and wait_event_type = 'Lock'`)
	}
	if line := w.newest(alarms); line.ID != alarm.ID {
		t.Fatalf("message %d is there before the hook is stamped: %q", line.ID, line.Text)
	}
	if err := holder.Commit(w.ctx); err != nil {
		t.Fatal(err)
	}
	got := <-resolved
	if got.err != nil || got.answer.Resolved == nil || *got.answer.Resolved != alarm.ID {
		t.Fatalf("the resolve answered %+v, %v", got.answer, got.err)
	}
	if line := w.newest(alarms); line.ID != got.answer.ID {
		t.Fatalf("the newest message is %d, want the resolve's line %d", line.ID, got.answer.ID)
	}
}

func TestAResolveAndALookAtOnceNeverSayQuietAfterTheResolve(t *testing.T) {
	w, fa, alarms, _ := quietSetup(t)
	made, token := w.expecting(fa, "till-1", 3600, true, nil)
	key := "disk"
	for round := range 25 {
		// The alarm is open and unclaimed, so the resolve closes it: it holds the ask's lock and
		// the claim when it stamps the hook.
		alarm, err := w.hookPost(token, &key, "disk full")
		if err != nil {
			t.Fatal(err)
		}
		w.exec("update hooks set expected_by = now() - interval '1 second', quiet_since = null where id = $1", made.ID)
		var over api.IncomingResponse
		var postErr, lookErr error
		var both sync.WaitGroup
		both.Go(func() { over, postErr = w.s.HookPost(w.ctx, token, &key, true, []byte("disk has room again")) })
		both.Go(func() { _, lookErr = w.s.SayQuietHooks(w.ctx, nil, nil) })
		both.Wait()
		if postErr != nil || lookErr != nil {
			t.Fatalf("round %d: the resolve said %v, the look %v", round, postErr, lookErr)
		}
		if over.Resolved == nil || *over.Resolved != alarm.ID {
			t.Fatalf("round %d: the resolve answered %+v, the alarm is %d", round, over, alarm.ID)
		}
		if line := w.newest(alarms); line.ID != over.ID {
			t.Fatalf("round %d: message %d came after the resolve %d: %q", round, line.ID, over.ID, line.Text)
		}
		if h := w.listed(fa, "till-1"); h.QuietSince != nil || !h.ExpectedBy.After(time.Now().Add(59*time.Minute)) {
			t.Fatalf("round %d: after the resolve the hook is %+v", round, h)
		}
	}
}

func TestWhatAHookMayExpect(t *testing.T) {
	w, fa, _, _ := quietSetup(t)
	make := func(name string, every *uint32, text *string) error {
		_, err := w.s.CreateHook(w.ctx, fa, "alarms", api.CreateHookRequest{Name: name, ExpectEvery: every, QuietText: text})
		return err
	}
	u := func(n uint32) *uint32 { return &n }
	s := func(v string) *string { return &v }
	for name, err := range map[string]error{
		"too often":           make("a", u(59), nil),
		"too seldom":          make("b", u(7*24*3600+1), nil),
		"a text, no interval": make("c", nil, s("quiet")),
		"an empty text":       make("d", u(60), s("")),
	} {
		if e, isAPI := apiError(err); !isAPI || e.Code != api.CodeInvalid {
			t.Errorf("%s: answered %v", name, err)
		}
	}
	// The text is posted as it stands one day, so a secret in it is refused as in any post.
	secret := make("e", u(60), s("quiet, token xoxb-1234567890-1234567890123-AbCdEfGhIjKl"))
	if e, isAPI := apiError(secret); !isAPI || e.Code != api.CodeSecretInText {
		t.Errorf("a text with a secret: answered %v", secret)
	}
	if err := make("f", u(60), s("quiet")); err != nil {
		t.Fatal(err)
	}
	if err := make("g", u(7*24*3600), nil); err != nil {
		t.Fatal(err)
	}
}

// apiError is err as the error a caller sees.
func apiError(err error) (*apierr.Error, bool) {
	e, ok := err.(*apierr.Error)
	return e, ok
}
