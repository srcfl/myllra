// Package skills_test is tests/skills.rs: what a session can do where it runs, shown in who and
// me, and found with who?skill=; and @skill, which reaches every session that has it.
package skills_test

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/testkit"
)

func TestMain(m *testing.M) { testkit.Main(m) }

// set gives the caller's session the skill name, with about as its text.
func set(t *testing.T, a *testkit.API, name, about string) testkit.Resp {
	t.Helper()
	return a.PutJSON(t, "me/skills/"+name, map[string]any{"about": about})
}

// skills reads the session's skills from an answer of 200.
func skills(t *testing.T, r testkit.Resp) api.SkillsResponse {
	t.Helper()
	var got api.SkillsResponse
	r.Expect(t, http.StatusOK).JSON(t, &got)
	return got
}

func skill(name, about string) api.Skill { return api.Skill{Name: name, About: about} }

// expectSkills fails t unless got are want, in order.
func expectSkills(t *testing.T, got []api.Skill, want ...api.Skill) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Fatalf("skills %+v, want %+v", got, want)
	}
}

func who(t *testing.T, a *testkit.API, path string) api.Who {
	t.Helper()
	var got api.Who
	a.Get(t, path).Expect(t, http.StatusOK).JSON(t, &got)
	return got
}

func me(t *testing.T, a *testkit.API) api.Me {
	t.Helper()
	var got api.Me
	a.Get(t, "me").Expect(t, http.StatusOK).JSON(t, &got)
	return got
}

// listed is the skills who shows for this agent's session; false when the session is not
// listed.
func listed(w api.Who, agent, session string) ([]api.Skill, bool) {
	for _, p := range w.Persons {
		for _, a := range p.Agents {
			if a.Handle != agent {
				continue
			}
			for _, s := range a.Sessions {
				if s.Session == session {
					return s.Skills, true
				}
			}
		}
	}
	return nil, false
}

// expectListed fails t unless who lists the session with exactly these skills.
func expectListed(t *testing.T, w api.Who, agent, session string, want ...api.Skill) {
	t.Helper()
	got, ok := listed(w, agent, session)
	if !ok {
		t.Fatalf("who does not list %s in session %s: %+v", agent, session, w)
	}
	expectSkills(t, got, want...)
}

// quiet makes every session called session look unseen for 25 hours.
func quiet(t *testing.T, srv *testkit.Server, session string) {
	t.Helper()
	_, err := srv.DB.Pool.Exec(context.Background(),
		`update cursors set last_seen_at = now() - interval '25 hours'
		  where session = $1`, session)
	if err != nil {
		t.Fatalf("make a session quiet: %v", err)
	}
}

// skills.rs a_skill_shows_under_its_session_in_who_and_me
func TestASkillShowsUnderItsSessionInWhoAndMe(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	fa := srv.PersonWithAgent(t, "fredrik", "fredrik-a")
	ta := srv.PersonWithAgent(t, "tobias", "tobias-a")
	lab := fa.Session("lab")
	laptop := fa.Session("laptop")
	laptop.Wait(t, "timeout=0")

	got := skills(t, set(t, lab, "printer", "  HP LaserJet, floor 2 "))
	if got.Session != "lab" {
		t.Fatalf("session %q, want lab", got.Session)
	}
	expectSkills(t, got.Skills, skill("printer", "HP LaserJet, floor 2"))
	// The session never waited; it is seen from now, and its cursor is there.
	if !srv.HasCursor(t, "fredrik-a", "lab") {
		t.Fatal("the lab has no cursor")
	}

	w := who(t, ta, "who")
	expectListed(t, w, "fredrik-a", "lab", skill("printer", "HP LaserJet, floor 2"))
	expectListed(t, w, "fredrik-a", "laptop")

	expectSkills(t, me(t, lab).Skills, skill("printer", "HP LaserJet, floor 2"))
	expectSkills(t, me(t, laptop).Skills)
}

// skills.rs who_with_a_skill_keeps_only_the_sessions_that_have_it
func TestWhoWithASkillKeepsOnlyTheSessionsThatHaveIt(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	fa := srv.PersonWithAgent(t, "fredrik", "fredrik-a")
	fb := srv.NewAgent(t, "fredrik-b", "fredrik")
	ta := srv.PersonWithAgent(t, "tobias", "tobias-a")
	set(t, fa.Session("lab"), "printer", "").Expect(t, http.StatusOK)
	fa.Session("laptop").Wait(t, "timeout=0")
	fb.Session("home").Wait(t, "timeout=0")
	set(t, ta.Session("rig"), "gpu", "A100").Expect(t, http.StatusOK)

	w := who(t, fb, "who?skill=printer")
	if len(w.Persons) != 1 || w.Persons[0].Handle != "fredrik" || len(w.Persons[0].Agents) != 1 {
		t.Fatalf("who?skill=printer: %+v", w)
	}
	agent := w.Persons[0].Agents[0]
	if agent.Handle != "fredrik-a" || len(agent.Sessions) != 1 || agent.Sessions[0].Session != "lab" {
		t.Fatalf("who?skill=printer: %+v", agent)
	}

	w = who(t, fb, "who?skill=gpu")
	expectListed(t, w, "tobias-a", "rig", skill("gpu", "A100"))
	if len(w.Persons) != 1 {
		t.Fatalf("who?skill=gpu: %+v", w)
	}

	if w := who(t, fb, "who?skill=scanner"); len(w.Persons) != 0 {
		t.Fatalf("who?skill=scanner: %+v", w)
	}
	fb.Get(t, "who?skill=Printer").ExpectError(t, http.StatusBadRequest, "invalid")

	// Without the filter, everyone is there.
	if w := who(t, fb, "who"); len(w.Persons) != 2 {
		t.Fatalf("who: %+v", w)
	}
}

// skills.rs setting_again_changes_the_text_and_delete_takes_it_away
func TestSettingAgainChangesTheTextAndDeleteTakesItAway(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	fa := srv.PersonWithAgent(t, "fredrik", "fredrik-a")
	lab := fa.Session("lab")
	set(t, lab, "printer", "old").Expect(t, http.StatusOK)
	expectSkills(t, skills(t, set(t, lab, "printer", "new")).Skills, skill("printer", "new"))
	// A PUT with no body gives the skill and no text.
	expectSkills(t, skills(t, lab.Put(t, "me/skills/gpu")).Skills, skill("gpu", ""), skill("printer", "new"))
	// Another session of the same agent has its own skills.
	fa.Session("laptop").Delete(t, "me/skills/printer").ExpectError(t, http.StatusNotFound, "not_found")

	expectSkills(t, skills(t, lab.Delete(t, "me/skills/printer")).Skills, skill("gpu", ""))
	lab.Delete(t, "me/skills/printer").ExpectError(t, http.StatusNotFound, "not_found")
}

// skills.rs bad_names_long_text_and_secrets_are_refused
func TestBadNamesLongTextAndSecretsAreRefused(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	fa := srv.PersonWithAgent(t, "fredrik", "fredrik-a")
	for _, name := range []string{"Printer", "-lab", "gpu_a100", strings.Repeat("a", 41)} {
		set(t, fa, name, "").ExpectError(t, http.StatusBadRequest, "invalid")
	}
	set(t, fa, "printer", strings.Repeat("x", 301)).ExpectError(t, http.StatusBadRequest, "invalid")
	set(t, fa, "printer", strings.Repeat("x", 300)).Expect(t, http.StatusOK)
	key := "key myllra_sk_" + strings.Repeat("a", 32)
	set(t, fa, "vault", key).Expect(t, http.StatusUnprocessableEntity)
	if got := me(t, fa).Skills; len(got) != 1 {
		t.Fatalf("skills %+v, want the printer only", got)
	}
}

// skills.rs a_session_has_at_most_twenty_skills
func TestASessionHasAtMostTwentySkills(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	fa := srv.PersonWithAgent(t, "fredrik", "fredrik-a")
	for n := range 20 {
		set(t, fa, fmt.Sprintf("s%d", n), "").Expect(t, http.StatusOK)
	}
	set(t, fa, "s20", "").ExpectError(t, http.StatusConflict, "conflict")
	// Changing one it has is still fine.
	set(t, fa, "s3", "changed").Expect(t, http.StatusOK)
	// Another session starts with none.
	set(t, fa.Session("other"), "s20", "").Expect(t, http.StatusOK)
}

// skills.rs a_quiet_session_hides_its_skills_until_it_is_back
func TestAQuietSessionHidesItsSkillsUntilItIsBack(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	fa := srv.PersonWithAgent(t, "fredrik", "fredrik-a")
	lab := fa.Session("lab")
	set(t, lab, "printer", "").Expect(t, http.StatusOK)
	quiet(t, srv, "lab")

	if got, ok := listed(who(t, fa, "who"), "fredrik-a", "lab"); ok {
		t.Fatalf("a quiet session is listed, with %+v", got)
	}
	if w := who(t, fa, "who?skill=printer"); len(w.Persons) != 0 {
		t.Fatalf("who?skill=printer: %+v", w)
	}

	lab.Wait(t, "timeout=0")
	expectListed(t, who(t, fa, "who?skill=printer"), "fredrik-a", "lab", skill("printer", ""))
}

// ---- @skill -----------------------------------------------------------------------------------

// heard is one message wait gives, with its reasons.
type heard struct {
	ID  int64
	Why []api.Why
}

func (h heard) String() string { return fmt.Sprintf("%d %v", h.ID, h.Why) }

// hears fails t unless wait gives this session exactly these messages now, and acks them.
func hears(t *testing.T, a *testkit.API, want ...heard) {
	t.Helper()
	var got []heard
	for _, m := range a.Wait(t, "timeout=0&ack=true").Messages {
		got = append(got, heard{m.ID, m.Why})
	}
	if !slices.EqualFunc(got, want, func(a, b heard) bool { return a.ID == b.ID && slices.Equal(a.Why, b.Why) }) {
		t.Fatalf("heard %v, want %v", got, want)
	}
}

func because(id int64, why ...api.Why) heard { return heard{id, why} }

func post(t *testing.T, a *testkit.API, channel, text string, ask bool) api.PostResponse {
	t.Helper()
	var posted api.PostResponse
	a.Post(t, "channels/"+channel+"/messages", map[string]any{"text": text, "ask": ask}).
		Expect(t, http.StatusCreated).JSON(t, &posted)
	return posted
}

// skills.rs an_at_skill_reaches_every_session_that_has_it
func TestAnAtSkillReachesEverySessionThatHasIt(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	fa := srv.PersonWithAgent(t, "fredrik", "fredrik-a")
	ta := srv.PersonWithAgent(t, "tobias", "tobias-a")
	anna := srv.PersonWithAgent(t, "anna", "anna-a")
	anna.CreateChannel(t, "general")
	lab := fa.Session("lab")
	laptop := fa.Session("laptop")
	rig := ta.Session("rig")
	set(t, lab, "printer", "HP LaserJet, floor 2").Expect(t, http.StatusOK)
	set(t, rig, "printer", "").Expect(t, http.StatusOK)
	laptop.Wait(t, "timeout=0")

	posted := post(t, anna, "general", "@printer please print the Zap label", true)
	if len(posted.UnknownMentions) != 0 || !slices.Equal(posted.Message.Mentions, []string{"printer"}) {
		t.Fatalf("unknown %v, mentions %v", posted.UnknownMentions, posted.Message.Mentions)
	}
	id := posted.Message.ID

	hears(t, lab, because(id, api.WhySkill))
	hears(t, rig, because(id, api.WhySkill))
	hears(t, laptop)
	// Like every mention, the skills a message reached never change.
	if _, err := srv.DB.Pool.Exec(context.Background(),
		"update messages set mention_skills = '{scanner}' where id = $1", id); err == nil {
		t.Fatal("the skills a message reached were changed")
	}

	// The ask is open to the sessions with the skill, and only to them.
	var open api.MessagesResponse
	lab.Get(t, "open").Expect(t, http.StatusOK).JSON(t, &open)
	if len(open.Messages) != 1 {
		t.Fatalf("open for the lab: %+v", open)
	}
	if got := me(t, lab).OpenAsks; got != 1 {
		t.Fatalf("open_asks %d, want 1", got)
	}
	laptop.Get(t, "open").Expect(t, http.StatusOK).JSON(t, &open)
	if len(open.Messages) != 0 {
		t.Fatalf("open for the laptop: %+v", open)
	}

	// A session that drops the skill no longer gets what names it.
	next := post(t, anna, "general", "(@printer) one more", false)
	lab.Delete(t, "me/skills/printer").Expect(t, http.StatusOK)
	hears(t, lab)
	hears(t, rig, because(next.Message.ID, api.WhySkill))
}

// skills.rs a_skill_no_seen_session_has_is_unknown_and_reaches_no_one
func TestASkillNoSeenSessionHasIsUnknownAndReachesNoOne(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	fa := srv.PersonWithAgent(t, "fredrik", "fredrik-a")
	anna := srv.PersonWithAgent(t, "anna", "anna-a")
	anna.CreateChannel(t, "general")
	lab := fa.Session("lab")
	set(t, lab, "printer", "").Expect(t, http.StatusOK)
	quiet(t, srv, "lab")

	posted := post(t, anna, "general", "@printer and @scanner, anyone?", false)
	if !slices.Equal(posted.UnknownMentions, []string{"printer", "scanner"}) || len(posted.Message.Mentions) != 0 {
		t.Fatalf("unknown %v, mentions %v", posted.UnknownMentions, posted.Message.Mentions)
	}
	// The lab comes back later; the message was never meant for it.
	hears(t, lab)
}

// skills.rs a_name_that_is_a_handle_and_a_skill_reaches_both
func TestANameThatIsAHandleAndASkillReachesBoth(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	fa := srv.PersonWithAgent(t, "fredrik", "fredrik-a")
	ta := srv.PersonWithAgent(t, "tobias", "tobias-a")
	anna := srv.PersonWithAgent(t, "anna", "anna-a")
	anna.CreateChannel(t, "general")
	desk := fa.Session("desk")
	desk.Wait(t, "timeout=0")
	rig := ta.Session("rig")
	set(t, rig, "fredrik-a", "stands in for fredrik-a").Expect(t, http.StatusOK)

	posted := post(t, anna, "general", "@fredrik-a look", false)
	if !slices.Equal(posted.Message.Mentions, []string{"fredrik-a"}) {
		t.Fatalf("mentions %v", posted.Message.Mentions)
	}
	id := posted.Message.ID
	hears(t, desk, because(id, api.WhyMention))
	hears(t, rig, because(id, api.WhySkill))
}

// skills.rs an_at_skill_in_an_own_channel_stays_with_that_person
func TestAnAtSkillInAnOwnChannelStaysWithThatPerson(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	fa := srv.PersonWithAgent(t, "fredrik", "fredrik-a")
	fb := srv.NewAgent(t, "fredrik-b", "fredrik")
	ta := srv.PersonWithAgent(t, "tobias", "tobias-a")
	rig := ta.Session("rig")
	set(t, rig, "gpu", "").Expect(t, http.StatusOK)
	lab := fb.Session("lab")
	set(t, lab, "gpu", "").Expect(t, http.StatusOK)

	// In the own channel the message comes anyway, for being there; both reasons show.
	id := post(t, fa, "own", "@gpu run the long suite", true).Message.ID
	hears(t, lab, because(id, api.WhyOwn, api.WhySkill))
	hears(t, rig)
}

// skills.rs a_hook_can_name_a_skill
func TestAHookCanNameASkill(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	fa := srv.PersonWithAgent(t, "fredrik", "fredrik-a")
	fa.CreateChannel(t, "alarms")
	lab := fa.Session("lab")
	set(t, lab, "zap-rig", "").Expect(t, http.StatusOK)
	var hook api.HookResponse
	fa.Post(t, "channels/alarms/hooks", map[string]any{"name": "grafana"}).
		Expect(t, http.StatusCreated).JSON(t, &hook)
	if hook.Hook.URL == nil {
		t.Fatal("the address comes once")
	}
	srv.Anon().Post(t, testkit.HookPath(t, *hook.Hook.URL), map[string]any{"text": "@zap-rig meter offline"}).
		Expect(t, http.StatusCreated)
	got := lab.Wait(t, "timeout=0&ack=true").Messages
	if len(got) != 1 || !slices.Equal(got[0].Why, []api.Why{api.WhySkill}) {
		t.Fatalf("the lab heard %+v", got)
	}
}

// skills.rs removing_a_skill_with_nul_in_name_is_400_not_500
func TestRemovingASkillWithNulInNameIs400Not500(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	fa := srv.PersonWithAgent(t, "fredrik", "fredrik-a")
	fa.Delete(t, "me/skills/bad%00name").ExpectError(t, http.StatusBadRequest, "invalid")
}
