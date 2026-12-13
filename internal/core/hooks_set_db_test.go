package core_test

// Changing what a live hook expects: PATCH /api/v1/hooks/{id}. SPEC.md, "Hooks".

import (
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/core"
)

// set changes hook id as c: every and text are the request's fields, nil for one left out.
func (w *claimsWorld) set(c *core.Caller, id int64, every *uint32, text *string) (api.HookInfo, error) {
	w.t.Helper()
	changed, err := w.s.UpdateHook(w.ctx, c, id, api.UpdateHookRequest{ExpectEvery: every, QuietText: text})
	return changed.Hook, err
}

func (w *claimsWorld) mustSet(c *core.Caller, id int64, every *uint32, text *string) api.HookInfo {
	w.t.Helper()
	hook, err := w.set(c, id, every, text)
	if err != nil {
		w.t.Fatal(err)
	}
	return hook
}

func seconds(n uint32) *uint32 { return &n }
func words(s string) *string   { return &s }

// A hook that devices already post to can be told to expect posts, with the address it has.
func TestAHookThatExpectedNothingCanBeToldToExpectPosts(t *testing.T) {
	w, fa, alarms, now := quietSetup(t)
	plain, token := w.hook(fa, "alarms", "till-1", nil)
	changed := w.mustSet(fa, plain.ID, seconds(3600), nil)
	if changed.ID != plain.ID || changed.Channel != "alarms" || changed.Name != "till-1" || changed.CreatedBy != "fredrik-a" ||
		changed.ExpectEvery == nil || *changed.ExpectEvery != 3600 || changed.ExpectedBy == nil || changed.QuietSince != nil ||
		changed.QuietText != nil || changed.URL != nil {
		t.Fatalf("the changed hook is %+v", changed)
	}
	// The next post is due an hour after the change, as for a hook made just now.
	if due := changed.ExpectedBy.Sub(now); due < 59*time.Minute || due > 61*time.Minute {
		t.Fatalf("the next post is due %s after the change", due)
	}
	if listed := w.listed(fa, "till-1"); listed.ExpectEvery == nil || *listed.ExpectEvery != 3600 {
		t.Fatalf("the list holds %+v", listed)
	}
	if n := w.watch(now, now.Add(59*time.Minute)); n != 0 {
		t.Fatalf("spoke for %d hooks before the hour was up", n)
	}
	if n := w.watch(now.Add(59*time.Minute), now.Add(62*time.Minute)); n != 1 || !strings.Contains(w.newest(alarms).Text, "till-1") {
		t.Fatalf("spoke for %d hooks once the hour was up, want till-1 alone", n)
	}
	// The address is the one it always had: a post to it still lands, and ends the silence.
	if _, err := w.hookPost(token, nil, `{"text": "back"}`); err != nil {
		t.Fatal(err)
	}
	if listed := w.listed(fa, "till-1"); listed.QuietSince != nil {
		t.Fatalf("the hook is still quiet after its post: %+v", listed)
	}
}

func TestAChangedIntervalCountsFromTheChange(t *testing.T) {
	w, fa, _, now := quietSetup(t)
	hook, _ := w.expecting(fa, "till-1", 3600, true, words("till 1 is quiet"))
	// The hook was made three hours ago and posted twenty minutes ago: neither is where the new
	// interval counts from.
	w.exec("update hooks set created_at = $2, last_used_at = $3, expected_by = $3::timestamptz + interval '1 hour' where id = $1",
		hook.ID, now.Add(-3*time.Hour), now.Add(-20*time.Minute))
	changed := w.mustSet(fa, hook.ID, seconds(7200), nil)
	if *changed.ExpectEvery != 7200 || changed.QuietText == nil || *changed.QuietText != "till 1 is quiet" {
		t.Fatalf("the changed hook is %+v", changed)
	}
	if due := changed.ExpectedBy.Sub(now); due < 119*time.Minute || due > 121*time.Minute {
		t.Fatalf("the next post is due %s after the change, want two hours", due)
	}
	if n := w.watch(now, now.Add(119*time.Minute)); n != 0 {
		t.Fatalf("spoke for %d hooks before the two hours were up", n)
	}
}

// since is when hook id was last told what to expect, as the database has it.
func (w *claimsWorld) since(id int64) *time.Time {
	w.t.Helper()
	var since *time.Time
	if err := w.db.Pool.QueryRow(w.ctx, "select expect_since from hooks where id = $1", id).Scan(&since); err != nil {
		w.t.Fatal(err)
	}
	return since
}

// The change is written down as where the hook's time starts: the look for quiet hooks counts
// the time no server looked from there (awayHooksSQL). Only a change of the interval moves it.
func TestAChangeIsWrittenDownAsWhereTheHooksTimeStarts(t *testing.T) {
	w, fa, _, now := quietSetup(t)
	plain, _ := w.hook(fa, "alarms", "till-1", nil)
	w.exec("update hooks set created_at = $2 where id = $1", plain.ID, now.Add(-3*time.Hour))
	if since := w.since(plain.ID); since != nil {
		t.Fatalf("a hook never changed has expect_since %s", since)
	}
	w.mustSet(fa, plain.ID, seconds(3600), nil)
	first := w.since(plain.ID)
	if first == nil || first.Sub(now) < -time.Minute || first.Sub(now) > time.Minute {
		t.Fatalf("told what to expect now, the hook has expect_since %v", first)
	}
	// The text alone moves no time, so it is not a new start either.
	w.mustSet(fa, plain.ID, nil, words("till 1 is quiet"))
	if since := w.since(plain.ID); since == nil || !since.Equal(*first) {
		t.Fatalf("a new text moved expect_since from %s to %v", first, since)
	}
	// A new interval is.
	w.exec("update hooks set expect_since = $2 where id = $1", plain.ID, now.Add(-time.Hour))
	w.mustSet(fa, plain.ID, seconds(7200), nil)
	if since := w.since(plain.ID); since == nil || since.Sub(now) < -time.Minute {
		t.Fatalf("a new interval left expect_since at %v", since)
	}
	// And a hook that expects none any more has no start.
	w.mustSet(fa, plain.ID, seconds(0), nil)
	if since := w.since(plain.ID); since != nil {
		t.Fatalf("a hook that expects nothing has expect_since %s", since)
	}
}

// A hook that is due can be told to expect nothing while the server looks. The look then finds
// a hook with no time to be late for, which is no error: it is not quiet any more.
func TestAChangeAndALookAtOnceNeverFailTheLook(t *testing.T) {
	w, fa, _, _ := quietSetup(t)
	made, _ := w.expecting(fa, "till-1", 3600, true, nil)
	for round := range 40 {
		// The hook expects posts, is due by the database's own clock, and is not spoken for.
		w.exec(`update hooks set expect_every_secs = 3600, expected_by = now() - interval '1 second',
		               quiet_since = null where id = $1`, made.ID)
		var setErr, lookErr error
		var both sync.WaitGroup
		both.Go(func() { _, setErr = w.set(fa, made.ID, seconds(0), nil) })
		both.Go(func() { _, lookErr = w.s.SayQuietHooks(w.ctx, nil, nil) })
		both.Wait()
		if setErr != nil || lookErr != nil {
			t.Fatalf("round %d: the change said %v, the look %v", round, setErr, lookErr)
		}
		if h := w.listed(fa, "till-1"); h.ExpectEvery != nil || h.ExpectedBy != nil || h.QuietSince != nil {
			t.Fatalf("round %d: after the change the hook is %+v", round, h)
		}
	}
}

// 0 says the hook expects none any more: the server stops speaking for it, and what it was to
// say goes with that.
func TestAHookToldToExpectNothingIsNotSpokenFor(t *testing.T) {
	w, fa, alarms, now := quietSetup(t)
	hook, token := w.expecting(fa, "till-1", 3600, true, words("till 1 is quiet"))
	changed := w.mustSet(fa, hook.ID, seconds(0), nil)
	if changed.ExpectEvery != nil || changed.ExpectedBy != nil || changed.QuietSince != nil || changed.QuietText != nil {
		t.Fatalf("the changed hook is %+v", changed)
	}
	if n := w.watch(now, now.Add(3*time.Hour)); n != 0 || w.newest(alarms) != nil {
		t.Fatalf("spoke for %d hooks that expect nothing", n)
	}
	// It is a plain hook again: a post lands as before.
	if _, err := w.hookPost(token, nil, `{"text": "disk full"}`); err != nil {
		t.Fatal(err)
	}
	// And it can be told to expect posts once more.
	if again := w.mustSet(fa, hook.ID, seconds(600), words("till 1 is quiet again")); again.ExpectEvery == nil || *again.QuietText != "till 1 is quiet again" {
		t.Fatalf("the hook told to expect posts again is %+v", again)
	}
}

func TestTheQuietTextCanBeSetAndTakenAway(t *testing.T) {
	w, fa, alarms, now := quietSetup(t)
	hook, _ := w.expecting(fa, "till-1", 3600, false, nil)
	if changed := w.mustSet(fa, hook.ID, nil, words("till 1 is quiet")); changed.QuietText == nil || *changed.QuietText != "till 1 is quiet" ||
		*changed.ExpectEvery != 3600 {
		t.Fatalf("the changed hook is %+v", changed)
	}
	// The text alone moves no time: the post is due when it was.
	if listed := w.listed(fa, "till-1"); !listed.ExpectedBy.Equal(*hook.ExpectedBy) {
		t.Fatalf("a new text moved the time the post is due from %s to %s", hook.ExpectedBy, listed.ExpectedBy)
	}
	if n := w.watch(now, now.Add(62*time.Minute)); n != 1 || w.newest(alarms).Text != "till 1 is quiet" {
		t.Fatalf("spoke for %d hooks, the line is %q", n, w.newest(alarms).Text)
	}
	// Empty takes the text away: the server's own words again.
	if changed := w.mustSet(fa, hook.ID, nil, words("")); changed.QuietText != nil {
		t.Fatalf("the hook still has the text %q", *changed.QuietText)
	}
}

// A silence the server has spoken for stays spoken for through a change: only the hook's own
// post or pulse ends it. Else every change to a quiet hook would say the same silence again.
func TestASilenceSpokenForStaysSpokenForThroughAChange(t *testing.T) {
	w, fa, alarms, now := quietSetup(t)
	hook, token := w.expecting(fa, "till-1", 3600, true, nil)
	if n := w.watch(now, now.Add(62*time.Minute)); n != 1 {
		t.Fatalf("spoke for %d hooks after the hour, want 1", n)
	}
	said := w.newest(alarms).ID
	changed := w.mustSet(fa, hook.ID, seconds(600), words("till 1 is quiet"))
	if changed.QuietSince == nil {
		t.Fatalf("the change ended the silence: %+v", changed)
	}
	if n := w.watch(now.Add(62*time.Minute), now.Add(4*time.Hour)); n != 0 || w.newest(alarms).ID != said {
		t.Fatalf("spoke %d more times for a silence already spoken for", n)
	}
	// Its post ends the silence, and the next one is spoken for with the new interval and text.
	if _, err := w.hookPost(token, nil, `{"text": "back"}`); err != nil {
		t.Fatal(err)
	}
	if listed := w.listed(fa, "till-1"); listed.QuietSince != nil || *listed.ExpectEvery != 600 {
		t.Fatalf("after its post the hook is %+v", listed)
	}
}

func TestWhatAHookChangeMayHold(t *testing.T) {
	w, fa, _, _ := quietSetup(t)
	plain, _ := w.hook(fa, "alarms", "plain", nil)
	expects, _ := w.expecting(fa, "expects", 3600, true, nil)
	for name, err := range map[string]error{
		"nothing to change":                     second(w.set(fa, expects.ID, nil, nil)),
		"too often":                             second(w.set(fa, expects.ID, seconds(59), nil)),
		"too seldom":                            second(w.set(fa, expects.ID, seconds(7*24*3600+1), nil)),
		"a text for a hook that expects none":   second(w.set(fa, plain.ID, nil, words("quiet"))),
		"a text with the interval taken away":   second(w.set(fa, expects.ID, seconds(0), words("quiet"))),
		"nothing to take away from a plain one": second(w.set(fa, plain.ID, nil, words(""))),
	} {
		if e, isAPI := apiError(err); !isAPI || e.Code != api.CodeInvalid {
			t.Errorf("%s: answered %v", name, err)
		}
	}
	secret := second(w.set(fa, expects.ID, nil, words("quiet, token xoxb-1234567890-1234567890123-AbCdEfGhIjKl")))
	if e, isAPI := apiError(secret); !isAPI || e.Code != api.CodeSecretInText {
		t.Errorf("a text with a secret: answered %v", secret)
	}
	// Nothing above changed either hook.
	if listed := w.listed(fa, "expects"); *listed.ExpectEvery != 3600 || listed.QuietText != nil {
		t.Fatalf("a refused change changed the hook: %+v", listed)
	}
	if listed := w.listed(fa, "plain"); listed.ExpectEvery != nil {
		t.Fatalf("a refused change changed the plain hook: %+v", listed)
	}
	// Taking the interval away from a hook that has none is no change, and no error.
	if same := w.mustSet(fa, plain.ID, seconds(0), nil); same.ExpectEvery != nil {
		t.Fatalf("the plain hook is %+v", same)
	}
}

// second is the error of a call that answers a value and an error.
func second[T any](_ T, err error) error { return err }

// Who may change a hook is who may revoke it: an agent of the person whose agent made it, with
// the hooks scope, that sees the channel.
func TestWhoMayChangeAHook(t *testing.T) {
	w, fa, _, _ := quietSetup(t)
	hook, _ := w.expecting(fa, "till-1", 3600, true, nil)
	fredriksOther := w.agent("fredrik-b", fa.OwnerID)
	if _, err := w.set(fredriksOther, hook.ID, seconds(7200), nil); err != nil {
		t.Fatalf("another agent of the same person: %v", err)
	}
	tobias := w.personWithAgent("tobias", "tobias-a")
	if e, isAPI := apiError(second(w.set(tobias, hook.ID, seconds(60), nil))); !isAPI || e.Code != api.CodeForbidden {
		t.Errorf("another person's agent: answered %v", e)
	}
	noHooks := w.agent("fredrik-c", fa.OwnerID)
	noHooks.Scopes = slices.DeleteFunc(slices.Clone(noHooks.Scopes), func(s string) bool { return s == "hooks" })
	if e, isAPI := apiError(second(w.set(noHooks, hook.ID, seconds(60), nil))); !isAPI || e.Code != api.CodeForbidden {
		t.Errorf("an agent without the hooks scope: answered %v", e)
	}
	if e, isAPI := apiError(second(w.set(fa, hook.ID+1000, seconds(60), nil))); !isAPI || e.Code != api.CodeNotFound {
		t.Errorf("an unknown hook: answered %v", e)
	}
	if err := w.s.RevokeHook(w.ctx, fa, hook.ID); err != nil {
		t.Fatal(err)
	}
	if e, isAPI := apiError(second(w.set(fa, hook.ID, seconds(60), nil))); !isAPI || e.Code != api.CodeNotFound {
		t.Errorf("a revoked hook: answered %v", e)
	}
	// A hook in a channel the caller does not see is as unknown as one that is not there.
	w.team("secrets", true, tobias)
	hidden, err := w.s.CreateHook(w.ctx, tobias, "secrets", api.CreateHookRequest{Name: "hidden"})
	if err != nil {
		t.Fatal(err)
	}
	if e, isAPI := apiError(second(w.set(fa, hidden.Hook.ID, seconds(60), nil))); !isAPI || e.Code != api.CodeNotFound {
		t.Errorf("a hook in a channel the caller does not see: answered %v", e)
	}
}

// The time no server looked does not count against a hook, and a change is where a hook's time
// starts, as its own post is. The four stretches around a stop of the server:

// 1. Told to expect posts well before the stop: it had time left, and has it still.
func TestAHookChangedBeforeAStopKeepsTheTimeItHadLeft(t *testing.T) {
	w, fa, alarms, now := quietSetup(t)
	plain, _ := w.hook(fa, "alarms", "till-1", nil)
	w.mustSet(fa, plain.ID, seconds(3600), nil)
	if n := w.watch(now, now.Add(30*time.Minute)); n != 0 {
		t.Fatalf("spoke for %d hooks in the first half hour", n)
	}
	returned := now.Add(5 * time.Hour)
	started := returned.Add(-time.Minute)
	if n := w.lookFrom(returned, &started); n != 0 || w.newest(alarms) != nil {
		t.Fatalf("spoke for %d hooks at the first look after the stop", n)
	}
	if n := w.watch(returned, returned.Add(29*time.Minute)); n != 0 {
		t.Fatalf("spoke for %d hooks before the half hour it had left was up", n)
	}
	if n := w.watch(returned.Add(29*time.Minute), returned.Add(31*time.Minute)); n != 1 {
		t.Fatalf("spoke for %d hooks once the half hour was up, want 1", n)
	}
}

// 2. Told to expect posts between the last look and the stop: the whole stop is given back,
// counted from the change and not from the look before it.
func TestAHookChangedJustBeforeAStopIsNotSpokenForAfterIt(t *testing.T) {
	w, fa, alarms, now := quietSetup(t)
	plain, _ := w.hook(fa, "alarms", "till-1", nil)
	w.mustSet(fa, plain.ID, seconds(3600), nil)
	// The change came 30 seconds after the last look, and the server stopped 20 seconds later.
	changed := now.Add(30 * time.Second)
	w.exec("update hooks set expect_since = $2, expected_by = $2::timestamptz + interval '1 hour' where id = $1", plain.ID, changed)
	started := now.Add(5 * time.Hour)
	firstLook := started.Add(time.Minute)
	if n := w.lookFrom(firstLook, &started); n != 0 || w.newest(alarms) != nil {
		t.Fatalf("spoke for %d hooks at the first look after the stop", n)
	}
	// Counted from the change, the hour it was given ends an hour after the look. Counted from
	// the look before the change it would end thirty seconds later than that.
	if due := w.listed(fa, "till-1").ExpectedBy.Sub(firstLook.Add(time.Hour)); due < -time.Second || due > time.Second {
		t.Fatalf("the post is due %s off an hour after the first look", due)
	}
	if n := w.watch(firstLook, firstLook.Add(59*time.Minute)); n != 0 {
		t.Fatalf("spoke for %d hooks before its hour was up", n)
	}
	if n := w.watch(firstLook.Add(59*time.Minute), firstLook.Add(62*time.Minute)); n != 1 {
		t.Fatalf("spoke for %d hooks once its hour was up, want 1", n)
	}
}

// 3. No change can come while the server is stopped: it takes none.

// 4. Told to expect posts after the restart, before the first look: it lost nothing, so its
// time is its own. A hook that last posted long ago must not get the whole stop on top.
func TestAHookChangedAfterARestartKeepsItsOwnDeadline(t *testing.T) {
	w, fa, alarms, now := quietSetup(t)
	plain, token := w.hook(fa, "alarms", "till-1", nil)
	if _, err := w.hookPost(token, nil, `{"text": "an old post"}`); err != nil {
		t.Fatal(err)
	}
	posted := w.newest(alarms).ID
	w.exec("update hooks set last_used_at = $2 where id = $1", plain.ID, now.Add(-24*time.Hour))
	w.mustSet(fa, plain.ID, seconds(3600), nil)
	// The server was away five hours. The change came ten seconds after it started again.
	started := now.Add(5 * time.Hour)
	changed := started.Add(10 * time.Second)
	w.exec("update hooks set expect_since = $2, expected_by = $2::timestamptz + interval '1 hour' where id = $1", plain.ID, changed)
	firstLook := started.Add(time.Minute)
	if n := w.lookFrom(firstLook, &started); n != 0 {
		t.Fatalf("spoke for %d hooks at the first look after the restart", n)
	}
	if n := w.watch(firstLook, changed.Add(59*time.Minute)); n != 0 {
		t.Fatalf("spoke for %d hooks before its hour was up", n)
	}
	if n := w.watch(changed.Add(59*time.Minute), changed.Add(62*time.Minute)); n != 1 || w.newest(alarms).ID == posted {
		t.Fatalf("spoke for %d hooks an hour after the change, want 1: the stop must not be added to a time set after it", n)
	}
}

// A hook made as one that expects posts, and never changed, is given back the stop as before.
func TestAHookNeverChangedIsGivenBackAStopAsBefore(t *testing.T) {
	w, fa, _, now := quietSetup(t)
	hook, _ := w.expecting(fa, "till-1", 3600, true, nil)
	if since := w.since(hook.ID); since != nil {
		t.Fatalf("a hook never changed has expect_since %s", since)
	}
	if n := w.watch(now, now.Add(30*time.Minute)); n != 0 {
		t.Fatalf("spoke for %d hooks in the first half hour", n)
	}
	returned := now.Add(5 * time.Hour)
	if n := w.look(returned); n != 0 {
		t.Fatalf("spoke for %d hooks at the first look after the stop", n)
	}
	if n := w.watch(returned, returned.Add(29*time.Minute)); n != 0 {
		t.Fatalf("spoke for %d hooks before the half hour it had left was up", n)
	}
	if n := w.watch(returned.Add(29*time.Minute), returned.Add(31*time.Minute)); n != 1 {
		t.Fatalf("spoke for %d hooks once the half hour was up, want 1", n)
	}
}
