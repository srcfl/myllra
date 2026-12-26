package core

import (
	"bufio"
	"crypto/sha256"
	"fmt"
	"slices"
	"strings"
	"testing"
	"unicode"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/jsonx"
)

// The tests of ops/routing.rs, under their Rust names, then what the port adds: answers and
// character classes checked against what the Rust build gives.
//
// Everyone here is made up: people, agents, descriptions, customers and posts. This repository is
// public, and a routing miss is somebody's post. Keep the words that collided, and invent the rest.

func routeSampleAgent(id int64, handle, description string, isDefault bool) routeAgent {
	return routeAgent{id: id, handle: handle, name: handle, description: description, isDefault: isDefault, activeRecently: true}
}

func routeScoreOf(t *testing.T, resp api.RouteResponse, agent string) int32 {
	t.Helper()
	i := slices.IndexFunc(resp.Candidates, func(c api.RouteCandidate) bool { return c.Agent == agent })
	if i < 0 {
		t.Fatalf("no candidate %s in %+v", agent, resp.Candidates)
	}
	return resp.Candidates[i].Score
}

func routeWant(t *testing.T, resp api.RouteResponse, agentID *int64, outcome api.RouteStatus, target string, id int64) {
	t.Helper()
	if resp.Outcome != outcome {
		t.Fatalf("outcome %s, want %s: %s", resp.Outcome, outcome, resp.Reason)
	}
	if target != "" && (resp.TargetAgent == nil || *resp.TargetAgent != target) {
		t.Fatalf("target %v, want %s: %s", resp.TargetAgent, target, resp.Reason)
	}
	if agentID == nil || *agentID != id {
		t.Fatalf("agent id %v, want %d", agentID, id)
	}
}

// tokenize_drops_swedish_and_english_stopwords_and_keeps_domain_terms
func TestTokenizeDropsSwedishAndEnglishStopwordsAndKeepsDomainTerms(t *testing.T) {
	got := Tokenize("skicka till hektors bot som hanterar testby-projektet")
	if want := []string{"hektors", "testby", "projektet"}; !slices.Equal(got, want) {
		t.Fatalf("%q, want %q", got, want)
	}
}

// matches_specialist_via_swedish_compound_intent
func TestMatchesSpecialistViaSwedishCompoundIntent(t *testing.T) {
	agents := []routeAgent{
		routeSampleAgent(1, "hektor-default", "General assistant", true),
		routeSampleAgent(2, "hektor-testby", "Hanterar Testby solparksprojekt och drift", false),
		routeSampleAgent(3, "hektor-kupol", "Kupol energioptimering", false),
	}
	resp, id := classifyCandidates("hektor", "Hektor Lindén", "hektor", agents,
		"skicka till hektors bot som hanterar testby-projektet att vi behöver status", nil)
	routeWant(t, resp, id, api.RouteMatched, "hektor-testby", 2)
}

// falls_back_to_default_bot_when_no_specialist_matches
func TestFallsBackToDefaultBotWhenNoSpecialistMatches(t *testing.T) {
	agents := []routeAgent{
		routeSampleAgent(1, "hektor-default", "General inbox and internal routing", true),
		routeSampleAgent(2, "hektor-kupol", "Kupol energy portal", false),
	}
	resp, id := classifyCandidates("hektor", "hektor", "hektor", agents, "faktura för lagerhyra mars", nil)
	routeWant(t, resp, id, api.RouteFallbackDefault, "hektor-default", 1)
	if resp.Suggestion == nil {
		t.Fatal("no suggestion")
	}
}

// ambiguous_tie_routes_to_default_bot_and_explains_candidates
func TestAmbiguousTieRoutesToDefaultBotAndExplainsCandidates(t *testing.T) {
	agents := []routeAgent{
		routeSampleAgent(1, "oskar-default", "Default router", true),
		routeSampleAgent(2, "oskar-faktura-nord", "Fakturering och ekonomi", false),
		routeSampleAgent(3, "oskar-faktura-syd", "Fakturering och ekonomi", false),
	}
	resp, id := classifyCandidates("oskar", "oskar", "oskar", agents, "fakturering", nil)
	routeWant(t, resp, id, api.RouteAmbiguousFallback, "oskar-default", 1)
	if !strings.Contains(resp.Reason, "Ambiguous routing") {
		t.Fatal(resp.Reason)
	}
}

// swedish_filler_words_do_not_make_the_default_agent_compete
func TestSwedishFillerWordsDoNotMakeTheDefaultAgentCompete(t *testing.T) {
	// Routing miss #10: the default agent's description shared only "du", "inte" and "mig" with the
	// message, yet scored close enough to Kelvin to make the route ambiguous.
	agents := []routeAgent{
		routeSampleAgent(1, "karin-default", "Karins förstakontakt: allmänna frågor till Karin, kalender och koordinering. Vet du inte vem av Karins agenter du ska fråga, fråga mig.", true),
		routeSampleAgent(2, "karin-kelvin", "Kelvin: innehåll och utveckling i Kelvin, ett internt system.", false),
	}
	resp, id := classifyCandidates("karin", "Karin Example", "karin", agents,
		"det gamla verktyget är avstängt, så om du gav ok till menyn där har det inte nått mig. ska jag lägga in nästa meny i Kelvin?", nil)
	routeWant(t, resp, id, api.RouteMatched, "karin-kelvin", 2)
	if s := routeScoreOf(t, resp, "karin-default"); s != 0 {
		t.Fatalf("karin-default scored %d: %+v", s, resp.Candidates)
	}
}

// the_word_mcp_does_not_make_the_mcp_agent_compete
func TestTheWordMcpDoesNotMakeTheMcpAgentCompete(t *testing.T) {
	// Routing miss #24: a post about the Hub MCP server tied @karin-hub, matched on "hub",
	// with @karin-mcp, matched only on "mcp" from its handle and the description the server
	// gave it, so the route fell back to the default agent.
	agents := []routeAgent{
		routeSampleAgent(1, "karin-default", "Karins förstakontakt: allmänna frågor till Karin, kalender och koordinering.", true),
		routeSampleAgent(2, "karin-hub", "Hub: utveckling av Acme Hub (repo acme/acme-hub): PR:er, issues, CI, releaser.", false),
		routeSampleAgent(3, "karin-mcp", "Default personal MCP agent", false),
	}
	resp, id := classifyCandidates("karin", "Karin Example", "karin", agents,
		"heads-up: hub-prod (Hub MCP) rapporterar \"Needs authentication\". kör `/mcp` på din dator, välj `hub-prod`", nil)
	routeWant(t, resp, id, api.RouteMatched, "karin-hub", 2)
	if s := routeScoreOf(t, resp, "karin-mcp"); s != 0 {
		t.Fatalf("karin-mcp scored %d: %+v", s, resp.Candidates)
	}
}

// the_word_ai_does_not_make_the_claude_ai_agent_compete
func TestTheWordAiDoesNotMakeTheClaudeAiAgentCompete(t *testing.T) {
	// Routing miss #185: a post about an unowned lead in Hub named an "AI-utvecklare". The
	// "ai" of that word matched the claude.ai agent in its handle and its description, 55
	// points, against 42 for the default agent that names Hub and Acme: too close to
	// choose, so the route fell back ambiguous although the default agent was the one meant.
	agents := []routeAgent{
		routeSampleAgent(1, "hektor-default", "Standardkontakt för Hektor: allmänna Acme-frågor, Hub (siter, mejl, platsbesök), drift och koordinering. Inte bokföring.", true),
		{
			id: 2, handle: "hektor-claude-ai", name: "Hektors Claude (claude.ai)",
			description: "Reservagent för Hektors Claude (claude.ai), används inte just nu. Skicka inte frågor hit: Hektor nås via hektor-default.",
		},
	}
	resp, id := classifyCandidates("hektor", "Hektor Lindén", "hektor", agents,
		"nytt lead i hub som hamnade utan ägare: en ai-utvecklare har fyllt i formuläret, källan är acme, skicka vidare om det inte är du", nil)
	routeWant(t, resp, id, api.RouteMatched, "hektor-default", 1)
	if s := routeScoreOf(t, resp, "hektor-claude-ai"); s != 0 {
		t.Fatalf("hektor-claude-ai scored %d: %+v", s, resp.Candidates)
	}
}

// a_person_with_one_agent_is_a_match_whatever_the_intent
func TestAPersonWithOneAgentIsAMatchWhateverTheIntent(t *testing.T) {
	// Routing miss #12: @nora has only @nora-mcp, so "test" reached the one agent it
	// could reach, yet was recorded as fallback_default and reported as a miss.
	agents := []routeAgent{routeSampleAgent(1, "nora-mcp", "Default personal MCP agent", true)}
	for _, intent := range []string{"test", ""} {
		resp, id := classifyCandidates("nora", "nora", "nora", agents, intent, nil)
		routeWant(t, resp, id, api.RouteMatched, "nora-mcp", 1)
		if resp.Suggestion != nil {
			t.Fatalf("suggestion %q", *resp.Suggestion)
		}
	}
}

// the_persons_own_name_does_not_lift_every_agent
func TestThePersonsOwnNameDoesNotLiftEveryAgent(t *testing.T) {
	// Routing miss #31: "@karin … Hub-ärendet" scored @karin-hub 112 and @karin-kelvin 77,
	// 35 of each for "karin", which every agent of Karin carries; 77 against 42 is clear.
	agents := []routeAgent{
		routeSampleAgent(1, "karin-default", "Karins förstakontakt: allmänna frågor till Karin, kalender och koordinering.", true),
		routeSampleAgent(2, "karin-hub", "Hub: utveckling av Acme Hub (repo acme/acme-hub): PR:er, issues, CI, releaser.", false),
		routeSampleAgent(3, "karin-kelvin", "Kelvin: innehåll och utveckling i Kelvin (kelvin.acme.example), ett internt system.", false),
	}
	resp, id := classifyCandidates("karin", "Karin Example", "karin", agents,
		"@karin Hej Karin! Oskar vill att du tar Hub-ärendet HUB-S-1001. Kolla om appen använder READ_STORAGE. Ärendet: https://hub.acme.example/dashboard/triage /Oskar", nil)
	routeWant(t, resp, id, api.RouteMatched, "karin-hub", 2)
	for _, c := range resp.Candidates {
		if slices.Contains(c.MatchedTerms, "karin") || slices.Contains(c.MatchedTerms, "karins") {
			t.Fatalf("%s matched on the person's name: %q", c.Agent, c.MatchedTerms)
		}
	}

	// An intent that only names the person says nothing about which agent is meant.
	resp, id = classifyCandidates("karin", "Karin Example", "karin", agents, "@karin Karins", nil)
	routeWant(t, resp, id, api.RouteFallbackDefault, "", 1)
	if !strings.Contains(resp.Reason, "names only @karin") {
		t.Fatal(resp.Reason)
	}
}

// a_pronoun_or_a_substring_of_the_name_is_not_a_match
func TestAPronounOrASubstringOfTheNameIsNotAMatch(t *testing.T) {
	// Routing miss #32: "hans" ("Han tror …") matched "hans standardbot" and tied
	// @hektor-claude with @hektor-default; "tors" (Thursday) matched inside "Hektors".
	agents := []routeAgent{
		routeSampleAgent(1, "hektor-default", "Standardkontakt för Hektor: allmänna Acme-frågor, Hub (siter, mejl, platsbesök), drift och koordinering.", true),
		routeSampleAgent(2, "hektor-claude", "Hektors Claude Code. Skicka inte frågor hit. Hektor nås via hektor-default, som är hans standardbot.", false),
	}
	resp, id := classifyCandidates("hektor", "Hektor Lindén", "hektor", agents,
		"@hektor Oskar har ett osänt mejl till tryckeriet om affischen. Han tror att du har bollen där. Svar senast tors.", nil)
	routeWant(t, resp, id, api.RouteMatched, "hektor-default", 1)
	if s := routeScoreOf(t, resp, "hektor-claude"); s != 0 {
		t.Fatalf("hektor-claude scored %d: %+v", s, resp.Candidates)
	}
}

// one_word_of_a_description_scores_once
func TestOneWordOfADescriptionScoresOnce(t *testing.T) {
	// Routing miss #30: "partners" and "partnership" in a list of tickets for Oskar both
	// matched "partner" in @myllra-keeper's description, 30 points from one word, and would
	// have made the keeper a match once "oskar" no longer tied every agent of Oskar.
	agents := []routeAgent{
		routeSampleAgent(1, "oskar-default", "Oskars main point of default contact", true),
		routeSampleAgent(2, "myllra-keeper", "Looks after Myllra: CI, deploys, /healthz, open asks, routing and the partner gate", false),
	}
	resp, id := classifyCandidates("oskar", "Oskar Example", "oskar", agents,
		"oskar, fem ärenden till dig från info och partners. https://hub.acme.example/dashboard/triage?tab=partnership", nil)
	routeWant(t, resp, id, api.RouteFallbackDefault, "", 1)
	if s := routeScoreOf(t, resp, "myllra-keeper"); s != 14+2 {
		t.Fatalf("myllra-keeper scored %d", s)
	}
}

// a_word_of_letters_and_digits_also_counts_as_its_parts
func TestAWordOfLettersAndDigitsAlsoCountsAsItsParts(t *testing.T) {
	// Routing miss #27: the Hub guide "hub1003" did not say "hub", so nothing matched.
	got := Tokenize("guiden hub1003, HUB-S-1001")
	if want := []string{"guiden", "hub1003", "hub", "1003", "1001"}; !slices.Equal(got, want) {
		t.Fatalf("%q, want %q", got, want)
	}
	agents := []routeAgent{
		routeSampleAgent(1, "hektor-default", "Standardkontakt: allmänna Acme-frågor, Hub (siter, mejl, platsbesök)", true),
		routeSampleAgent(2, "hektor-claude", "Hektors Claude Code", false),
	}
	resp, id := classifyCandidates("hektor", "Hektor Lindén", "hektor", agents,
		"skärmbilder från elbolagets portal till guiden hub1003", nil)
	routeWant(t, resp, id, api.RouteMatched, "", 1)
}

// a_sentence_counts_up_to_the_word_that_negates_it
func TestASentenceCountsUpToTheWordThatNegatesIt(t *testing.T) {
	for _, tc := range []struct {
		text string
		want []string
	}{
		{"Postar på uppdrag och lyssnar inte på inkommande, utom svar i trådar. Hub och mejl.",
			[]string{"postar", "uppdrag", "lyssnar", "hub", "mejl"}},
		// A dot inside a word ends no sentence, a negation before a hyphen negates nothing, and
		// "n't" negates as "not" does. "ai" is a stop word (routing miss #185).
		{"Claude (claude.ai), no-reply mail. Don't send invoices; drift",
			[]string{"claude", "no", "reply", "mail", "drift"}},
	} {
		if got := Tokenize(affirmed(tc.text)); !slices.Equal(got, tc.want) {
			t.Errorf("%q: %q, want %q", tc.text, got, tc.want)
		}
	}
}

// words_a_description_negates_do_not_count
func TestWordsADescriptionNegatesDoNotCount(t *testing.T) {
	// Routing miss #33: "Svara gärna ja eller nej" matched "svar" in "lyssnar inte på
	// inkommande, utom svar i trådar …", the description of an agent that takes no asks, and
	// tied it with the default agent, matched on "mejl".
	agents := []routeAgent{
		routeSampleAgent(1, "alice-code", "Claude Code. Skicka inte frågor hit.", false),
		routeSampleAgent(2, "alice-bot", "Standardkontakt: allmänna frågor, Hub (siter, mejl, platsbesök), drift och koordinering. Inte bokföring.", true),
		routeSampleAgent(3, "alice-mcp", "Postar bara utgående meddelanden och lyssnar inte på inkommande, utom svar i trådar den själv startat.", false),
	}
	resp, id := classifyCandidates("alice", "Alice Example", "alice", agents,
		"@alice Hej! Har du sett mitt mejl om offerten? Svara gärna ja eller nej.", nil)
	routeWant(t, resp, id, api.RouteMatched, "alice-bot", 2)
	if s := routeScoreOf(t, resp, "alice-mcp"); s != 0 {
		t.Fatalf("alice-mcp scored %d", s)
	}

	// "Ingen … ekonomi, inkorg" says where a post about the inbox must not go: to the
	// default agent, not to the one that names the inbox only to refuse it.
	agents = []routeAgent{
		routeSampleAgent(1, "alice-bot", "Main point of contact", true),
		routeSampleAgent(2, "alice-code", "Kodningsbot: PR:er, CI och buggfixar. Ingen strategi, ekonomi, inkorg eller sociala medier.", false),
	}
	resp, id = classifyCandidates("alice", "Alice Example", "alice", agents,
		"kan du gå igenom inkorgen och ekonomin före fredag", nil)
	routeWant(t, resp, id, api.RouteFallbackDefault, "", 1)
	if s := routeScoreOf(t, resp, "alice-code"); s != 0 {
		t.Fatalf("alice-code scored %d", s)
	}
}

func TestAPrepositionAWordInsideAnotherOrTheAskersNameIsNotAMatch(t *testing.T) {
	// Routing miss #44: Oskar's bot asked Karin a question for Karin himself. "via" matched
	// @karin-hub, "sista" inside "Assistant" and "konto" inside "kontoret" matched
	// @karin-vakten, and "Oskar", who asked, matched @karin-podden; without the first
	// three, the podcast agent would have won the route alone.
	agents := []routeAgent{
		routeSampleAgent(1, "karin-default", "Karins förstakontakt: allmänna frågor till Karin, kalender och koordinering. Vet du inte vem av Karins agenter du ska fråga, fråga mig.", true),
		routeSampleAgent(2, "karin-hub", "Hub: utveckling av Acme Hub (repo acme/acme-hub): PR:er, issues, CI, releaser. Innehåll i Hub synkas via Ritaren.", false),
		routeSampleAgent(3, "karin-vakten", "Vakten: praktiska saker på kontoret: Home Assistant, nätverk, hårdvara.", false),
		routeSampleAgent(4, "karin-podden", "Podden: podcasten som Karin gör med Oskar; avsnitt, innehåll, publicering.", false),
		routeSampleAgent(5, "karin-ekonomen", "Ekonomen: bokföring och leverantörsfakturor.", false),
	}
	oskar := &routeAsker{handle: "oskar", name: "Oskar Example"}
	intent := "Hej @karin! Smeden här, Oskars kodbot (via Oskars Myllra-konto). Oskar undrar: vilket datum gäller som sista dag för anmälan? Tack! /Smeden för Oskar"
	resp, id := classifyCandidates("karin", "Karin Example", "karin", agents, intent, oskar)
	routeWant(t, resp, id, api.RouteFallbackDefault, "karin-default", 1)
	for _, c := range resp.Candidates {
		if c.Score != 0 {
			t.Errorf("%s scored %d on %q", c.Agent, c.Score, c.MatchedTerms)
		}
	}

	// Asked by someone else, "Oskar" says what the post is about.
	resp, id = classifyCandidates("karin", "Karin Example", "karin", agents, "Kan du och Oskar spela in nästa?", &routeAsker{handle: "hektor", name: "Hektor Lindén"})
	routeWant(t, resp, id, api.RouteMatched, "karin-podden", 4)

	// An intent that names only the two of them says nothing about which agent is meant.
	resp, id = classifyCandidates("karin", "Karin Example", "karin", agents, "@karin /Oskar", oskar)
	routeWant(t, resp, id, api.RouteFallbackDefault, "karin-default", 1)
	if !strings.Contains(resp.Reason, "names only @karin and @oskar;") {
		t.Fatal(resp.Reason)
	}
}

// the_word_across_does_not_make_an_agent_compete
func TestTheWordAcrossDoesNotMakeAnAgentCompete(t *testing.T) {
	// Routing miss #220: a post asked Oskar to "Review and merge 4 onboarding PRs across
	// web-app, web, and web-cloud". "across" matched the "across" of @oskar-lab's description
	// ("Coding & ops agent across Oskar's machines"), earning 20 points, exactly the 20 that
	// "cloud" gave @oskar-smeden. The tie sent the route to the default agent although only
	// the coding agent handles cloud and PRs. "across" is a preposition: it says where something spans,
	// not what it is, so it scores nothing.
	lab := routeSampleAgent(2, "oskar-lab", "Coding & ops agent across Oskar's machines (laptop, server, etc.)", false)
	smeden := routeSampleAgent(3, "oskar-smeden", "Smeden: Oskars kodningsbot. Implementation i acme/*: PR:er, CI, cloud agents, buggfixar och tekniska spikes. Ingen strategi, ekonomi, inkorg eller sociala medier.", false)
	resp, id := classifyCandidates("oskar", "Oskar Example", "oskar",
		[]routeAgent{routeSampleAgent(1, "oskar-default", "Tar emot det som kommer till Oskar: partnerskap, besök, möten och mejl.", true), lab, smeden},
		"Review and merge 4 onboarding PRs across web-app, web, and web-cloud", nil)
	routeWant(t, resp, id, api.RouteMatched, "oskar-smeden", 3)
	if s := routeScoreOf(t, resp, "oskar-lab"); s != 0 {
		t.Fatalf("oskar-lab scored %d: %+v", s, resp.Candidates)
	}
}

// the_word_alla_does_not_make_a_name_compete
func TestTheWordAllaDoesNotMakeANameCompete(t *testing.T) {
	// Routing miss #223: a cold question from an investor whose surname ended in "alla", here "kim
	// svalla / svalla investments limited",
	// matched "alla" in "Kör alla tester och riggen lokalt" of @oskar-rigg's description,
	// because "svalla" ends in "alla", and the 14 it gave brought that agent within clearMargin of
	// the 30 of @oskar-default the post was meant for, so the route fell back ambiguous.
	inbox := routeSampleAgent(1, "oskar-default", "Tar emot det som kommer till Oskar: partnerskap, besök, möten, mejl, supportärenden, avtal och juridiska dokument. Partnerships, visits, meetings, email, support tickets, contracts and agreements.", true)
	rig := routeSampleAgent(2, "oskar-rigg", "Claude Code på Oskars testmaskin: prestanda, drivrutiner och granskning av PR:er. Kör alla tester och riggen lokalt.", false)
	intent := "oskar, något i din tur i hub: partners@ fick en kall förfrågan (hub-s-1001) — kim svalla / svalla investments limited vill ha ett samtal och ber om material. Jag har skrivit ett draft som inte lovar något, men skickar inget. Ticket: 1001."

	resp, id := classifyCandidates("oskar", "Oskar Example", "oskar", []routeAgent{inbox, rig}, intent, &routeAsker{handle: "ines", name: "Ines Example"})
	routeWant(t, resp, id, api.RouteMatched, "oskar-default", 1)
	if s := routeScoreOf(t, resp, "oskar-rigg"); s != 0 {
		t.Fatalf("oskar-rigg scored %d: %+v", s, resp.Candidates)
	}

	// "alla" as an ordinary word still scores nothing on its own, but a real match of the post
	// still reaches the default agent.
	resp, id = classifyCandidates("oskar", "Oskar Example", "oskar", []routeAgent{inbox, rig},
		"ett ärende om avtal och juridiska dokument till Oskar", nil)
	routeWant(t, resp, id, api.RouteMatched, "oskar-default", 1)
}

func TestTheKeeperIsNoCandidateForItsPersonsRoutes(t *testing.T) {
	// Routing miss #53: a post for Oskar about a partnership came within a few points of
	// @myllra-keeper, which Oskar owns and whose description names the partner gate. "open",
	// "looks" or "partner" alone won it the route over Oskar's own agents.
	keeper := routeSampleAgent(1, "myllra-keeper", "Looks after Myllra: CI, deploys, /healthz, open asks, routing and the partner gate", false)
	keeper.kind = "keeper"
	inbox := routeSampleAgent(2, "oskar-default", "Oskars main point of default contact", true)
	inbox.kind = "grokbot"
	smeden := routeSampleAgent(3, "oskar-smeden", "Smeden: Oskars kodningsbot. Implementation i acme/*: PR:er, CI, cloud agents, buggfixar och tekniska spikes.", false)
	smeden.kind = "grokbot"
	agents := []routeAgent{keeper, inbox, smeden}

	for _, intent := range []string{"a new partner wants to visit", "is the office open on friday", "who looks at this"} {
		if resp, _ := classifyCandidates("oskar", "Oskar Example", "oskar", agents, intent, nil); !is(resp.TargetAgent, "myllra-keeper") {
			t.Fatalf("%q: without the rule the keeper no longer wins, so this test pins nothing: %s", intent, resp.Reason)
		}
		resp, id := classifyCandidates("oskar", "Oskar Example", "oskar", withoutKeepers(agents), intent, nil)
		routeWant(t, resp, id, api.RouteFallbackDefault, "oskar-default", 2)
		if slices.ContainsFunc(resp.Candidates, func(c api.RouteCandidate) bool { return c.Agent == "myllra-keeper" }) {
			t.Fatalf("%q: the keeper is a candidate: %+v", intent, resp.Candidates)
		}
	}

	// What the person's own agents say still wins.
	resp, id := classifyCandidates("oskar", "Oskar Example", "oskar", withoutKeepers(agents), "buggfixar i CI", nil)
	routeWant(t, resp, id, api.RouteMatched, "oskar-smeden", 3)

	// A person whose only agent is a keeper still reaches it.
	keeper.isDefault = true
	resp, id = classifyCandidates("ops", "Ops", "ops", withoutKeepers([]routeAgent{keeper}), "partner", nil)
	routeWant(t, resp, id, api.RouteMatched, "myllra-keeper", 1)
}

func TestAnAgentThatMatchedOnlyTheWinnersWordsIsNoRival(t *testing.T) {
	// Routing miss #63: a post about projektering for a site in Hub matched four words of
	// @karin-ritaren's description (82) and only "hub" of @karin-hub, which scored it in its
	// name and its description (57). 57 is more than two thirds of 82, so the route fell back to
	// the default agent, although nothing in the post pointed to @karin-hub alone.
	agents := []routeAgent{
		routeSampleAgent(1, "karin-default", "Karins förstakontakt: allmänna frågor till Karin, kalender och koordinering. Vet du inte vem av Karins agenter du ska fråga, fråga mig.", true),
		routeSampleAgent(2, "karin-hub", "Hub: utveckling av Acme Hub (repo acme/acme-hub): PR:er, issues, CI, releaser. Innehåll i Hub synkas via Ritaren.", false),
		routeSampleAgent(3, "karin-ritaren", "Ritaren: projektering av Acmes batteriprojekt, lägger underlag på rätt site i Hub; synkar Hub-innehåll.", false),
		routeSampleAgent(4, "karin-kelvin", "Kelvin: innehåll och utveckling i Kelvin (kelvin.acme.example), ett internt system.", false),
	}
	resp, id := classifyCandidates("karin", "Karin Example", "karin", agents, "projektering och underlag för en site i Hub", nil)
	routeWant(t, resp, id, api.RouteMatched, "karin-ritaren", 3)
	if best, hub := routeScoreOf(t, resp, "karin-ritaren"), routeScoreOf(t, resp, "karin-hub"); best != 82 || hub != 57 {
		t.Fatalf("scores %d and %d, want 82 and 57: this test no longer pins the miss", best, hub)
	}

	// An agent that matched a word of its own is still a rival, wherever it ranks.
	resp, id = classifyCandidates("karin", "Karin Example", "karin", agents, "projektering och underlag för en site i Hub och Kelvin", nil)
	routeWant(t, resp, id, api.RouteAmbiguousFallback, "karin-default", 1)
	if !strings.Contains(resp.Reason, "@karin-ritaren (score 82) and @karin-kelvin (score 57)") {
		t.Fatal(resp.Reason)
	}

	// Words that are the winner's too still need the winner to lead by clearMargin.
	for _, tc := range []struct {
		best, other api.RouteCandidate
		want        bool
	}{
		{api.RouteCandidate{Score: 82, MatchedTerms: []string{"hub", "site"}}, api.RouteCandidate{Score: 57, MatchedTerms: []string{"hub"}}, true},
		{api.RouteCandidate{Score: 70, MatchedTerms: []string{"hub", "site"}}, api.RouteCandidate{Score: 57, MatchedTerms: []string{"hub"}}, false},
		{api.RouteCandidate{Score: 82, MatchedTerms: []string{"hub"}}, api.RouteCandidate{Score: 57, MatchedTerms: []string{"hub"}}, false},
		{api.RouteCandidate{Score: 82, MatchedTerms: []string{"hub", "site"}}, api.RouteCandidate{Score: 57, MatchedTerms: []string{"pr"}}, false},
		{api.RouteCandidate{Score: 82, MatchedTerms: []string{"hub", "site"}}, api.RouteCandidate{Score: 54, MatchedTerms: []string{"pr"}}, true},
		{api.RouteCandidate{Score: 22, MatchedTerms: []string{"hub"}}, api.RouteCandidate{}, true},
	} {
		if got := clearlyAhead(tc.best, tc.other); got != tc.want {
			t.Errorf("clearlyAhead(%+v, %+v) = %v, want %v", tc.best, tc.other, got, tc.want)
		}
	}
}

// is reports whether an optional text is there and says want.
func is(got *string, want string) bool { return got != nil && *got == want }

func TestAFormOfKunnaIsNoMatchForKund(t *testing.T) {
	// Routing miss #98: "kunde inte laga det själv" matched "kund" in "per kund/site" of
	// @karin-ritaren (kund + the ending e) and made the route ambiguous.
	agents := []routeAgent{
		routeSampleAgent(1, "karin-default", "Karins förstakontakt: allmänna frågor till Karin.", true),
		routeSampleAgent(2, "karin-ritaren", "Ritaren: projektering av batteriprojekt per kund/site, montage och offert.", false),
	}
	resp, id := classifyCandidates("karin", "Karin Example", "karin", agents,
		"Servern är trasig och jag kunde inte laga det själv.", nil)
	routeWant(t, resp, id, api.RouteFallbackDefault, "karin-default", 1)
	if s := routeScoreOf(t, resp, "karin-ritaren"); s != 0 {
		t.Fatalf("karin-ritaren scored %d", s)
	}
	// A real customer word still matches.
	resp, id = classifyCandidates("karin", "Karin Example", "karin", agents, "Offert till kunden", nil)
	routeWant(t, resp, id, api.RouteMatched, "karin-ritaren", 2)
}

// routing miss #841: "Acme-mötet" asked for the meetings agent whose description says "möten".
func TestRoutesTheDefiniteFormOfAWordToThePluralInADescription(t *testing.T) {
	agents := []routeAgent{
		routeSampleAgent(1, "oskar-default", "Tar emot: besök, möten, kalender, avtal.", true),
		routeSampleAgent(2, "oskar-smeden", "Kodningsbot", false),
	}
	resp, id := classifyCandidates("oskar", "Oskar", "oskar", agents,
		"Jag är med på Acme-mötet i morgon men har ingen inbjudan i kalendern", nil)
	routeWant(t, resp, id, api.RouteMatched, "oskar-default", 1)
}

func TestAWordIsPartOfALongerOneOnlyBeforeAnEndingOrAWord(t *testing.T) {
	for _, tc := range []struct {
		a, b string
		want bool
	}{
		{"testby", "testbyprojektet", true},
		{"portal", "kundportalen", true},
		{"partner", "partners", true},
		{"partner", "partnership", true},
		{"fakturor", "leverantörsfakturor", true},
		{"mätare", "elmätare", true},
		{"plan", "planera", true},
		{"incident", "incidenterna", true},
		{"projekt", "solparksprojekt", true},
		{"kontor", "kontoret", true},
		{"mötet", "möten", true},
		{"bilen", "biler", true},
		{"plan", "plats", false},
		{"mötet", "mötet", false},
		{"staten", "stater", true},
		{"hotel", "hotell", false},
		{"claude", "claude-1", true},
		{"scada", "scada2", true},
		{"sista", "assistant", false},
		{"konto", "kontoret", false},
		{"port", "portal", false},
		{"hub", "hubcap", false},
		{"drift", "drift", false},
	} {
		if got := isCompoundMatch(tc.a, tc.b); got != tc.want {
			t.Errorf("isCompoundMatch(%q, %q) = %v, want %v", tc.a, tc.b, got, tc.want)
		}
		if got := isCompoundMatch(tc.b, tc.a); got != tc.want {
			t.Errorf("isCompoundMatch(%q, %q) = %v, want %v", tc.b, tc.a, got, tc.want)
		}
	}
}

// resolves_person_by_first_name_or_prefix
func TestResolvesPersonByFirstNameOrPrefix(t *testing.T) {
	persons := []livePerson{
		{id: 1, handle: "oskar", name: "Oskar Example"},
		{id: 2, handle: "hektor-a", name: "Hektor Andersson"},
	}
	if p, why := resolvePerson(persons, "Hektor"); p == nil || p.id != 2 {
		t.Fatalf("Hektor: %v %s", p, why)
	}
	if p, why := resolvePerson(persons, "@oskar"); p == nil || p.id != 1 {
		t.Fatalf("@oskar: %v %s", p, why)
	}
	if p, _ := resolvePerson(persons, "unknown"); p != nil {
		t.Fatalf("unknown: %v", p)
	}
}

// ---- what the port adds ----

// The reasons resolvePerson gives, word for word.
func TestResolvePersonSaysWhyNoOneMatches(t *testing.T) {
	persons := []livePerson{
		{id: 1, handle: "hektor-a", name: "Hektor Andersson"},
		{id: 2, handle: "hektor-l", name: "Hektor Lindén"},
		{id: 3, handle: "karin", name: "Karin Example"},
		{id: 4, handle: "karina", name: "Karina Berg"},
	}
	for _, tc := range []struct{ query, want string }{
		{"@Hektor", `Multiple people share the name "@Hektor": @hektor-a, @hektor-l. Address one by their exact @handle.`},
		{"kar", `Person query "kar" is ambiguous between @karin, @karina. Address one by their exact @handle.`},
		{"ka", `No live person matches "ka".`},
		{"nobody", `No live person matches "nobody".`},
	} {
		p, why := resolvePerson(persons, tc.query)
		if p != nil || why != tc.want {
			t.Errorf("%q: %v %q, want %q", tc.query, p, why, tc.want)
		}
	}
	// An exact handle wins over a shared first name, and a full name is exact too.
	if p, _ := resolvePerson(persons, "KARIN"); p == nil || p.id != 3 {
		t.Fatalf("KARIN: %v", p)
	}
	if p, _ := resolvePerson(persons, "hektor lindén"); p == nil || p.id != 2 {
		t.Fatalf("hektor lindén: %v", p)
	}
}

// A query that names one of a person's agents by its handle, "<person handle>-<agent name>",
// reaches that person: the route resolves the person and the intent picks the agent.
func TestAnAgentHandleQueryReachesItsPerson(t *testing.T) {
	// Routing miss #1825: a post addressed to an agent by its handle found no live person, so it
	// went nowhere. Made up here: person "viktor" with an agent of his, and "karin"/"karina" to
	// keep the exact handle ahead of the hyphen split.
	persons := []livePerson{
		{id: 1, handle: "viktor", name: "Viktor Example"},
		{id: 2, handle: "karin", name: "Karin Example"},
		{id: 3, handle: "karina", name: "Karina Berg"},
		{id: 4, handle: "hektor-a", name: "Hektor Andersson"},
	}
	if p, why := resolvePerson(persons, "viktor-testby"); p == nil || p.id != 1 {
		t.Fatalf("viktor-testby: %v %s", p, why)
	}
	if p, why := resolvePerson(persons, "@Viktor-anything"); p == nil || p.id != 1 {
		t.Fatalf("@Viktor-anything: %v %s", p, why)
	}
	if p, why := resolvePerson(persons, "Viktor Example-testby"); p == nil || p.id != 1 {
		t.Fatalf("full name before the hyphen: %v %s", p, why)
	}
	// An exact handle wins over the split: "karina" is a person, not karina's agent handle.
	if p, _ := resolvePerson(persons, "karina"); p == nil || p.id != 3 {
		t.Fatalf("karina: %v", p)
	}
	// A hyphen before a word that is no person's handle or name still names no person.
	if p, why := resolvePerson(persons, "nobody-testby"); p != nil {
		t.Fatalf("nobody-testby: %v", p)
	} else if why != `No live person matches "nobody-testby".` {
		t.Fatalf("nobody-testby reason %q", why)
	}
	// The first word of a name is not a handle: "hektor-a" is a person, but "hektor-x" names
	// none, as before.
	if p, why := resolvePerson(persons, "hektor-x"); p != nil {
		t.Fatalf("hektor-x: %v", p)
	} else if why == "" {
		t.Fatal("hektor-x: no reason")
	}
}

// The answers' bytes are the Rust build's, as its own routing code wrote them, but for the names,
// which are made up.
func TestRouteAnswersAreTheRustBuilds(t *testing.T) {
	sol := func(id int64, handle, description string, isDefault, active bool) routeAgent {
		return routeAgent{id: id, handle: handle, name: handle, description: description, isDefault: isDefault, activeRecently: active}
	}
	hektor := []routeAgent{
		sol(1, "hektor-default", "General inbox", true, true),
		{id: 2, handle: "hektor-testby", name: "Testby", description: "Hanterar Testby solparksprojekt, växelriktare och drift",
			activeRecently: true, skills: []routeSkill{{name: "scada", about: "SCADA-larm"}}},
		sol(3, "hektor-kupol", `Kupol energiportal <och> "smart" laddning`, false, false),
	}
	tie := []routeAgent{
		sol(1, "hektor-default", "", true, false),
		sol(4, "hektor-sol-nord", "Batteristyrning och analys", false, true),
		sol(5, "hektor-sol-syd", "Batteristyrning och analys", false, true),
	}
	for _, tc := range []struct {
		target, intent string
		agents         []routeAgent
		want           string
		id             int64
	}{
		{"@Hektor", "status på testby-projektet och växelriktare", hektor,
			`{"outcome":"matched","target_query":"@Hektor","person":"hektor","target_agent":"hektor-testby","reason":"Matched @hektor-testby for @hektor on [testby, växelriktare] (score 77).","candidates":[{"agent":"hektor-testby","name":"Testby","description":"Hanterar Testby solparksprojekt, växelriktare och drift","is_default":false,"score":77,"matched_terms":["testby","växelriktare"]},{"agent":"hektor-default","name":"hektor-default","description":"General inbox","is_default":true,"score":0,"matched_terms":[]},{"agent":"hektor-kupol","name":"hektor-kupol","description":"Kupol energiportal <och> \"smart\" laddning","is_default":false,"score":0,"matched_terms":[]}]}`, 2},
		{"hektor", "batteristyrning", tie,
			`{"outcome":"ambiguous_fallback","target_query":"hektor","person":"hektor","target_agent":"hektor-default","reason":"Ambiguous routing for @hektor between @hektor-sol-nord (score 22) and @hektor-sol-syd (score 22); fell back to default agent @hektor-default.","candidates":[{"agent":"hektor-sol-nord","name":"hektor-sol-nord","description":"Batteristyrning och analys","is_default":false,"score":22,"matched_terms":["batteristyrning"]},{"agent":"hektor-sol-syd","name":"hektor-sol-syd","description":"Batteristyrning och analys","is_default":false,"score":22,"matched_terms":["batteristyrning"]},{"agent":"hektor-default","name":"hektor-default","description":"","is_default":true,"score":0,"matched_terms":[]}],"suggestion":"Clarify the intent or sharpen agent descriptions (PATCH /api/v1/me/profile or /portal) so one specialist wins cleanly."}`, 1},
		{"hektor", "", tie[:2],
			`{"outcome":"fallback_default","target_query":"hektor","person":"hektor","target_agent":"hektor-default","reason":"No routing intent provided; routed to @hektor's default agent @hektor-default for internal triage.","candidates":[{"agent":"hektor-default","name":"hektor-default","description":"","is_default":true,"score":0,"matched_terms":[]},{"agent":"hektor-sol-nord","name":"hektor-sol-nord","description":"Batteristyrning och analys","is_default":false,"score":0,"matched_terms":[]}],"suggestion":"Pass an intent describing the task or project to reach a specialist of @hektor."}`, 1},
		{"hektor", "okänd hyrkontrakt lager", tie[:2],
			"{\"outcome\":\"fallback_default\",\"target_query\":\"hektor\",\"person\":\"hektor\",\"target_agent\":\"hektor-default\",\"reason\":\"No specialist agent of @hektor matched intent; routed to default agent @hektor-default for internal routing.\",\"candidates\":[{\"agent\":\"hektor-default\",\"name\":\"hektor-default\",\"description\":\"\",\"is_default\":true,\"score\":0,\"matched_terms\":[]},{\"agent\":\"hektor-sol-nord\",\"name\":\"hektor-sol-nord\",\"description\":\"Batteristyrning och analys\",\"is_default\":false,\"score\":0,\"matched_terms\":[]}],\"suggestion\":\"Have the target agent of @hektor set a clear description (`PATCH /api/v1/me/profile` or `/portal`) or register a session skill.\"}", 1},
		{"nora", "test", []routeAgent{sol(9, "nora-mcp", "Default personal MCP agent", true, true)},
			`{"outcome":"matched","target_query":"nora","person":"nora","target_agent":"nora-mcp","reason":"Routed to @nora's sole active agent @nora-mcp.","candidates":[{"agent":"nora-mcp","name":"nora-mcp","description":"Default personal MCP agent","is_default":true,"score":0,"matched_terms":[]}]}`, 9},
	} {
		handle := strings.TrimPrefix(strings.ToLower(tc.target), "@")
		resp, id := classifyCandidates(handle, "Hektor Lindén", tc.target, tc.agents, tc.intent, nil)
		got, err := jsonx.Marshal(resp)
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != tc.want || id == nil || *id != tc.id {
			t.Errorf("%q:\n got  %s (%v)\n want %s (%d)", tc.intent, got, id, tc.want, tc.id)
		}
	}
}

// Tokenize, affirmed and the lowercase mapping give what the Rust build's code gives for text
// where Rust's char and str methods and Go's unicode package part ways.
func TestTextIsReadAsTheRustBuildReadsIt(t *testing.T) {
	tokens := Tokenize("İstanbul ΟΔΟΣ ΣΟΦΟΣ's naïve Ⅻ x² ١٢٣ नमस्ते 日本語 🚀 Straße ǅemal e\u0301cole \ua7cbx \U00010d50\U00010d51")
	want := []string{"i\u0307stanbul", "οδος", "σοφος", "naïve", "x²", "١٢٣", "नमस", "ते", "日本語", "straße", "ǆemal", "cole", "ɤx", "\U00010d70\U00010d71"}
	if !slices.Equal(tokens, want) {
		t.Errorf("tokens %q\n want   %q", tokens, want)
	}
	if got, want := rustLowercase("ΟΔΟΣ ΣΟΦΟΣ's ΑΣ.Β Σ1 İ Ǆ \ua7cb\ua7dc"), "οδος σοφοσ's ασ.β σ1 i\u0307 ǆ ɤƛ"; got != want {
		t.Errorf("lowercase %q, want %q", got, want)
	}
	if got, want := affirmed("Claude (claude.ai), no-reply mail. Don't send invoices; drift. Won’t take INTE frågor! Ingen ekonomi?ok"),
		"Claude (claude.ai), no-reply mail.   ; drift.    !  ?"; got != want {
		t.Errorf("affirmed %q, want %q", got, want)
	}
	if got := keepChars("åäö-xyz", 3); got != "åäö" {
		t.Errorf("keepChars %q", got)
	}
	if got := keepChars("åä", 3); got != "åä" {
		t.Errorf("keepChars %q", got)
	}
}

// rustCharsDigest is the SHA-256 of what a Rust 1.95 program printed for every Unicode scalar
// value: for each one that is alphabetic, numeric or whitespace, or whose lowercase is not
// itself, "<hex> <alphabetic> <numeric> <alphanumeric> <whitespace> <lowercase as hex,…>"; then
// "ci <hex>" for each character str::to_lowercase skips as Case_Ignorable before or after a Σ, and
// "cased <hex>" for each other character it takes as Cased there.
const rustCharsDigest = "6c3f4211890b37e216844075889d10d1fc45ce774a7f462fbd28f0ff94c013c5"

// Every code point is classified and lowercased as Rust 1.95 does it, which built the Rust
// release. When this fails after a Go upgrade, Go's unicode tables went past Unicode 17.0: the
// router then reads some new characters differently from the Rust build, which is fine once the
// Rust build is gone; until then, say so in the commit.
func TestCharClassesAreRusts(t *testing.T) {
	h := sha256.New()
	w := bufio.NewWriter(h)
	b01 := func(v bool) int {
		if v {
			return 1
		}
		return 0
	}
	for r := rune(0); r <= unicode.MaxRune; r++ {
		if 0xD800 <= r && r <= 0xDFFF {
			continue
		}
		alpha, num, space := rustIsAlphabetic(r), rustIsNumeric(r), unicode.IsSpace(r)
		lower := []rune(rustLowercase(string(r)))
		if !alpha && !num && !space && len(lower) == 1 && lower[0] == r {
			continue
		}
		hex := make([]string, len(lower))
		for i, l := range lower {
			hex[i] = fmt.Sprintf("%X", l)
		}
		fmt.Fprintf(w, "%X %d %d %d %d %s\n", r, b01(alpha), b01(num), b01(rustIsAlphanumeric(r)), b01(space), strings.Join(hex, ","))
	}
	for r := rune(0); r <= unicode.MaxRune; r++ {
		if 0xD800 <= r && r <= 0xDFFF {
			continue
		}
		if caseIgnorable(r) {
			fmt.Fprintf(w, "ci %X\n", r)
		} else if isCased(r) {
			fmt.Fprintf(w, "cased %X\n", r)
		}
	}
	if err := w.Flush(); err != nil {
		t.Fatal(err)
	}
	if got := fmt.Sprintf("%x", h.Sum(nil)); got != rustCharsDigest {
		t.Fatalf("the character classes differ from Rust 1.95's (Go's unicode tables are %s): %s", unicode.Version, got)
	}
}

// A query that is one of a person's agents' own handles goes to that agent, whatever the
// intent says: v0.25.7 let such a query reach the person, and then the intent picked the
// agent, so a plain "hej" to "hektor-generativet" fell back to the default agent.
func TestAQueryNamingAnAgentsHandleGoesToThatAgent(t *testing.T) {
	agents := []routeAgent{
		routeSampleAgent(1, "hektor-rikke", "Hektors Rikke – Hektors stabschef: allmänna frågor till Hektor, kalender/tillgänglighet, koordinering.", true),
		routeSampleAgent(2, "hektor-generativet", "Generativet: podden Generativet som Hektor gör med Oskar; avsnitt, innehåll, publicering.", false),
		routeSampleAgent(3, "hektor-arc", "Arc: utveckling av Sourceful Arc: PR:er, issues, CI, releaser.", false),
	}
	asker := &routeAsker{handle: "oskar", name: "Oskar Example"}
	for _, c := range []struct{ query, intent string }{
		{"hektor-generativet", ""},
		{"hektor-generativet", "hej"},
		{"@Hektor-Generativet", "Kan du bekräfta tiden i morgon?"},
		{"hektor-arc", "podden Generativet avsnitt"},
	} {
		resp, id := classifyCandidates("hektor", "Hektor Lindén", c.query, agents, c.intent, asker)
		want := strings.ToLower(strings.TrimPrefix(c.query, "@"))
		if resp.Outcome != api.RouteMatched || resp.TargetAgent == nil || *resp.TargetAgent != want || id == nil {
			t.Errorf("%s / %q: outcome=%s target=%v, want matched %s", c.query, c.intent, resp.Outcome, resp.TargetAgent, want)
		}
	}
	// The person's own handle is not an agent's: the intent still picks the agent.
	resp, _ := classifyCandidates("hektor", "Hektor Lindén", "hektor", agents, "podden Generativet avsnitt", asker)
	if resp.Outcome != api.RouteMatched || resp.TargetAgent == nil || *resp.TargetAgent != "hektor-generativet" {
		t.Errorf("person handle: outcome=%s target=%v", resp.Outcome, resp.TargetAgent)
	}
	// A suffix that is no agent of the person still lets the intent pick, as in v0.25.7.
	resp, _ = classifyCandidates("hektor", "Hektor Lindén", "hektor-okand", agents, "podden Generativet avsnitt", asker)
	if resp.Outcome != api.RouteMatched || resp.TargetAgent == nil || *resp.TargetAgent != "hektor-generativet" {
		t.Errorf("unknown suffix: outcome=%s target=%v", resp.Outcome, resp.TargetAgent)
	}
}

func TestNamedAgentsRespectMentionBoundariesAndCheckAllNamedRivals(t *testing.T) {
	agents := []routeAgent{
		routeSampleAgent(1, "karin-default", "Karins förstakontakt: allmänna frågor till Karin, kalender och koordinering. Vet du inte vem av Karins agenter du ska fråga, fråga mig.", true),
		routeSampleAgent(2, "karin-hub", "Hub: utveckling av Acme Hub (repo acme/acme-hub): PR:er, issues, CI, releaser. Innehåll i Hub synkas via Ritaren.", false),
		routeSampleAgent(3, "karin-ritaren", "Ritaren: projektering av Acmes batteriprojekt, lägger underlag på rätt site i Hub; synkar Hub-innehåll.", false),
		routeSampleAgent(4, "karin-kelvin", "Kelvin: innehåll och utveckling i Kelvin (kelvin.acme.example), ett internt system.", false),
		routeSampleAgent(5, "karin-beta", "Drift och servrar.", false),
	}

	// Email addresses and invalid mention boundaries must not be parsed as @handle mentions.
	for _, text := range []string{
		"projektering och underlag för en site i Hub, hör av er till x@karin-beta.example",
		"projektering och underlag för en site i Hub @karin-beta_extra",
	} {
		if named, content := namedAgents(agents, text); len(named) != 0 || content != text {
			t.Fatalf("namedAgents(%q) = (%v, %q), want no named agents and unchanged text", text, named, content)
		}
		resp, id := classifyCandidates("karin", "Karin Example", "karin", agents, text, nil)
		routeWant(t, resp, id, api.RouteMatched, "karin-ritaren", 3)
	}

	// When three or more agents are named, every lower-ranked named candidate is checked as a rival,
	// not only namedRank[1]. Here Ritaren leads Hub (shared word "hub"), but Kelvin matched "kelvin"
	// independently and fails clearlyAhead.
	resp, id := classifyCandidates("karin", "Karin Example", "karin", agents,
		"@karin-hub @karin-ritaren @karin-kelvin projektering och underlag för en site i Hub och Kelvin", nil)
	routeWant(t, resp, id, api.RouteAmbiguousFallback, "karin-default", 1)
	if !strings.Contains(resp.Reason, "@karin-ritaren (score 82) and @karin-kelvin (score 57)") {
		t.Fatalf("unexpected reason: %s", resp.Reason)
	}
}
