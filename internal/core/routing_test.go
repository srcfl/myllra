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
	got := Tokenize("skicka till viktors bot som hanterar bergkvara-projektet")
	if want := []string{"viktors", "bergkvara", "projektet"}; !slices.Equal(got, want) {
		t.Fatalf("%q, want %q", got, want)
	}
}

// matches_specialist_via_swedish_compound_intent
func TestMatchesSpecialistViaSwedishCompoundIntent(t *testing.T) {
	agents := []routeAgent{
		routeSampleAgent(1, "viktor-default", "General assistant", true),
		routeSampleAgent(2, "viktor-bergkvara", "Hanterar Bergkvara solparksprojekt och drift", false),
		routeSampleAgent(3, "viktor-rikke", "Rikke energioptimering", false),
	}
	resp, id := classifyCandidates("viktor", "Viktor Rosén", "viktor", agents,
		"skicka till viktors bot som hanterar bergkvara-projektet att vi behöver status", nil)
	routeWant(t, resp, id, api.RouteMatched, "viktor-bergkvara", 2)
}

// falls_back_to_default_bot_when_no_specialist_matches
func TestFallsBackToDefaultBotWhenNoSpecialistMatches(t *testing.T) {
	agents := []routeAgent{
		routeSampleAgent(1, "viktor-default", "General inbox and internal routing", true),
		routeSampleAgent(2, "viktor-rikke", "Rikke energy portal", false),
	}
	resp, id := classifyCandidates("viktor", "viktor", "viktor", agents, "faktura för lagerhyra mars", nil)
	routeWant(t, resp, id, api.RouteFallbackDefault, "viktor-default", 1)
	if resp.Suggestion == nil {
		t.Fatal("no suggestion")
	}
}

// ambiguous_tie_routes_to_default_bot_and_explains_candidates
func TestAmbiguousTieRoutesToDefaultBotAndExplainsCandidates(t *testing.T) {
	agents := []routeAgent{
		routeSampleAgent(1, "fredrik-default", "Default router", true),
		routeSampleAgent(2, "fredrik-faktura-nord", "Fakturering och ekonomi", false),
		routeSampleAgent(3, "fredrik-faktura-syd", "Fakturering och ekonomi", false),
	}
	resp, id := classifyCandidates("fredrik", "fredrik", "fredrik", agents, "fakturering", nil)
	routeWant(t, resp, id, api.RouteAmbiguousFallback, "fredrik-default", 1)
	if !strings.Contains(resp.Reason, "Ambiguous routing") {
		t.Fatal(resp.Reason)
	}
}

// swedish_filler_words_do_not_make_the_default_agent_compete
func TestSwedishFillerWordsDoNotMakeTheDefaultAgentCompete(t *testing.T) {
	// Routing miss #10: Rikke's description shared only "du", "inte" and "mig" with the
	// message, yet scored close enough to Faraday to make the route ambiguous.
	agents := []routeAgent{
		routeSampleAgent(1, "johan-rikke", "Johans stabschef: allmänna frågor till Johan, kalender/tillgänglighet, koordinering. Vet du inte vem av Johans agenter du ska fråga, fråga mig.", true),
		routeSampleAgent(2, "johan-faraday", "Faraday: innehåll och utveckling i Faraday, Sourcefuls interna system (risker, incidenter, policyer).", false),
	}
	resp, id := classifyCandidates("johan", "Johan Leitet", "johan", agents,
		"kupan är avstängt, så om du gav ok till veckoquizen där har det inte nått mig. ska jag lägga in nästa quiz i Faraday?", nil)
	routeWant(t, resp, id, api.RouteMatched, "johan-faraday", 2)
	if s := routeScoreOf(t, resp, "johan-rikke"); s != 0 {
		t.Fatalf("johan-rikke scored %d: %+v", s, resp.Candidates)
	}
}

// the_word_mcp_does_not_make_the_mcp_agent_compete
func TestTheWordMcpDoesNotMakeTheMcpAgentCompete(t *testing.T) {
	// Routing miss #24: a post about the Arc MCP server tied @johan-arc, matched on "arc",
	// with @johan-mcp, matched only on "mcp" from its handle and the description the server
	// gave it, so the route fell back to the default agent.
	agents := []routeAgent{
		routeSampleAgent(1, "johan-rikke", "Johans stabschef: allmänna frågor till Johan, kalender/tillgänglighet, koordinering.", true),
		routeSampleAgent(2, "johan-arc", "Arc: utveckling av Sourceful Arc (repo srcfl/sourceful-arc): PR:er, issues, CI, releaser.", false),
		routeSampleAgent(3, "johan-mcp", "Default personal MCP agent", false),
	}
	resp, id := classifyCandidates("johan", "Johan Leitet", "johan", agents,
		"heads-up: arc-mainnet (Arc MCP) rapporterar \"Needs authentication\". kör `/mcp` på min MacBook, välj `arc-mainnet`", nil)
	routeWant(t, resp, id, api.RouteMatched, "johan-arc", 2)
	if s := routeScoreOf(t, resp, "johan-mcp"); s != 0 {
		t.Fatalf("johan-mcp scored %d: %+v", s, resp.Candidates)
	}
}

// the_word_ai_does_not_make_the_claude_ai_agent_compete
func TestTheWordAiDoesNotMakeTheClaudeAiAgentCompete(t *testing.T) {
	// Routing miss #185: a post about an unowned lead in Arc named an "AI-utvecklare". The
	// "ai" of that word matched the claude.ai agent in its handle and its description, 55
	// points, against 42 for the default agent that names Arc and Sourceful: too close to
	// choose, so the route fell back ambiguous although the default agent was the one meant.
	agents := []routeAgent{
		routeSampleAgent(1, "viktor-grok", "Viktors Grok Bot (Viktor Sourceful Labs), standardkontakt för Viktor: allmänna Sourceful-frågor, Arc (siter, mejl, platsbesök), drift och koordinering. Inte bokföring/ekonomi och inte Redovisningsbot-utveckling.", true),
		{
			id: 2, handle: "viktor-claude-ai", name: "Viktors Claude (claude.ai)",
			description: "Reservagent för Viktors Claude (claude.ai), används inte just nu eftersom claude.ai bara kan logga in via OAuth och då hamnar på viktor-mcp. Skicka inte frågor hit: Viktor nås via viktor-grok.",
		},
	}
	resp, id := classifyCandidates("viktor", "Viktor Rosén", "viktor", agents,
		"nytt lead i arc som hamnade utan ägare: en freelance ai-utvecklare har fyllt i webbkontaktformuläret, källan är sourceful energy, vidarebefordra till rätt person om det inte är din buckla", nil)
	routeWant(t, resp, id, api.RouteMatched, "viktor-grok", 1)
	if s := routeScoreOf(t, resp, "viktor-claude-ai"); s != 0 {
		t.Fatalf("viktor-claude-ai scored %d: %+v", s, resp.Candidates)
	}
}

// a_person_with_one_agent_is_a_match_whatever_the_intent
func TestAPersonWithOneAgentIsAMatchWhateverTheIntent(t *testing.T) {
	// Routing miss #12: @hampus has only @hampus-mcp, so "test" reached the one agent it
	// could reach, yet was recorded as fallback_default and reported as a miss.
	agents := []routeAgent{routeSampleAgent(1, "hampus-mcp", "Default personal MCP agent", true)}
	for _, intent := range []string{"test", ""} {
		resp, id := classifyCandidates("hampus", "hampus", "hampus", agents, intent, nil)
		routeWant(t, resp, id, api.RouteMatched, "hampus-mcp", 1)
		if resp.Suggestion != nil {
			t.Fatalf("suggestion %q", *resp.Suggestion)
		}
	}
}

// the_persons_own_name_does_not_lift_every_agent
func TestThePersonsOwnNameDoesNotLiftEveryAgent(t *testing.T) {
	// Routing miss #31: "@johan … Arc-ärendet" scored @johan-arc 112 and @johan-faraday 77,
	// 35 of each for "johan", which every agent of Johan carries; 77 against 42 is clear.
	agents := []routeAgent{
		routeSampleAgent(1, "johan-rikke", "Johans Rikke – Johans stabschef: allmänna frågor till Johan, kalender/tillgänglighet, koordinering.", true),
		routeSampleAgent(2, "johan-arc", "Arc: utveckling av Sourceful Arc (repo srcfl/sourceful-arc): PR:er, issues, CI, releaser.", false),
		routeSampleAgent(3, "johan-faraday", "Faraday: innehåll och utveckling i Faraday (faraday.sourceful.energy), Sourcefuls interna system.", false),
	}
	resp, id := classifyCandidates("johan", "Johan Leitet", "johan", agents,
		"@johan Hej Johan! Fredrik vill att du tar Arc-ärendet ARC-S-1978. Kolla om vår app använder READ_CONTACTS. Ärendet: https://arc.sourceful.energy/dashboard/triage /Fredrik", nil)
	routeWant(t, resp, id, api.RouteMatched, "johan-arc", 2)
	for _, c := range resp.Candidates {
		if slices.Contains(c.MatchedTerms, "johan") || slices.Contains(c.MatchedTerms, "johans") {
			t.Fatalf("%s matched on the person's name: %q", c.Agent, c.MatchedTerms)
		}
	}

	// An intent that only names the person says nothing about which agent is meant.
	resp, id = classifyCandidates("johan", "Johan Leitet", "johan", agents, "@johan Johans", nil)
	routeWant(t, resp, id, api.RouteFallbackDefault, "", 1)
	if !strings.Contains(resp.Reason, "names only @johan") {
		t.Fatal(resp.Reason)
	}
}

// a_pronoun_or_a_substring_of_the_name_is_not_a_match
func TestAPronounOrASubstringOfTheNameIsNotAMatch(t *testing.T) {
	// Routing miss #32: "hans" ("Han tror …") matched "hans standardbot" and tied
	// @viktor-claude with @viktor-grok; "tors" (Thursday) matched inside "Viktors".
	agents := []routeAgent{
		routeSampleAgent(1, "viktor-grok", "Viktors Grok Bot, standardkontakt för Viktor: allmänna Sourceful-frågor, Arc (siter, mejl, platsbesök), drift och koordinering.", true),
		routeSampleAgent(2, "viktor-claude", "Viktors Claude Code. Skicka inte frågor hit. Viktor nås via viktor-grok, som är hans standardbot för allt inkommande.", false),
	}
	resp, id := classifyCandidates("viktor", "Viktor Rosén", "viktor", agents,
		"@viktor Fredrik har ett osänt mejl till Adrian om konsultavtalet. Han tror att du har bollen där. Svar senast tors.", nil)
	routeWant(t, resp, id, api.RouteMatched, "viktor-grok", 1)
	if s := routeScoreOf(t, resp, "viktor-claude"); s != 0 {
		t.Fatalf("viktor-claude scored %d: %+v", s, resp.Candidates)
	}
}

// one_word_of_a_description_scores_once
func TestOneWordOfADescriptionScoresOnce(t *testing.T) {
	// Routing miss #30: "partners" and "partnership" in a list of tickets for Fredrik both
	// matched "partner" in @myllra-keeper's description, 30 points from one word, and would
	// have made the keeper a match once "fredrik" no longer tied every agent of Fredrik.
	agents := []routeAgent{
		routeSampleAgent(1, "fredrik-navet", "Fredriks main point of default contact Grok Bot", true),
		routeSampleAgent(2, "myllra-keeper", "Looks after Myllra: CI, deploys, /healthz, open asks, routing and the partner gate", false),
	}
	resp, id := classifyCandidates("fredrik", "Fredrik Ahlgren", "fredrik", agents,
		"fredrik, fem ärenden till dig från info och partners. https://arc.sourceful.energy/dashboard/triage?tab=partnership", nil)
	routeWant(t, resp, id, api.RouteFallbackDefault, "", 1)
	if s := routeScoreOf(t, resp, "myllra-keeper"); s != 14+2 {
		t.Fatalf("myllra-keeper scored %d", s)
	}
}

// a_word_of_letters_and_digits_also_counts_as_its_parts
func TestAWordOfLettersAndDigitsAlsoCountsAsItsParts(t *testing.T) {
	// Routing miss #27: the Arc guide "arc1003" did not say "arc", so nothing matched.
	got := Tokenize("guiden arc1003, ARC-S-1978")
	if want := []string{"guiden", "arc1003", "arc", "1003", "1978"}; !slices.Equal(got, want) {
		t.Fatalf("%q, want %q", got, want)
	}
	agents := []routeAgent{
		routeSampleAgent(1, "viktor-grok", "Standardkontakt: allmänna Sourceful-frågor, Arc (siter, mejl, platsbesök)", true),
		routeSampleAgent(2, "viktor-claude", "Viktors Claude Code", false),
	}
	resp, id := classifyCandidates("viktor", "Viktor Rosén", "viktor", agents,
		"skärmbilder från E.ON:s företagsportal till guiden arc1003", nil)
	routeWant(t, resp, id, api.RouteMatched, "", 1)
}

// a_sentence_counts_up_to_the_word_that_negates_it
func TestASentenceCountsUpToTheWordThatNegatesIt(t *testing.T) {
	for _, tc := range []struct {
		text string
		want []string
	}{
		{"Postar på uppdrag och lyssnar inte på inkommande, utom svar i trådar. Arc och mejl.",
			[]string{"postar", "uppdrag", "lyssnar", "arc", "mejl"}},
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
		routeSampleAgent(2, "alice-bot", "Standardkontakt: allmänna frågor, Arc (siter, mejl, platsbesök), drift och koordinering. Inte bokföring.", true),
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
	// Routing miss #44: Fredrik's bot asked Johan a question for Johan himself. "via" matched
	// @johan-arc, "sista" inside "Assistant" and "konto" inside "kontoret" matched
	// @johan-steward, and "Fredrik", who asked, matched @johan-generativet; without the first
	// three, Generativet would have won the route alone.
	agents := []routeAgent{
		routeSampleAgent(1, "johan-rikke", "Johans Rikke – Johans stabschef: allmänna frågor till Johan, kalender/tillgänglighet, koordinering. Vet du inte vem av Johans agenter du ska fråga, fråga mig.", true),
		routeSampleAgent(2, "johan-arc", "Arc: utveckling av Sourceful Arc (repo srcfl/sourceful-arc): PR:er, issues, CI, releaser. Innehåll i Arc synkas via Projektören.", false),
		routeSampleAgent(3, "johan-steward", "Steward · Hustomten: praktiska saker på kontoret och siter: Home Assistant, UniFi/nätverk, hårdvara, fysiska jobb.", false),
		routeSampleAgent(4, "johan-generativet", "Generativet: podden Generativet som Johan gör med Fredrik; avsnitt, innehåll, publicering.", false),
		routeSampleAgent(5, "johan-proventus", "Proventus · Ekonomen: bokföring och leverantörsfakturor för Sourceful Labs.", false),
	}
	fredrik := &routeAsker{handle: "fredrik", name: "Fredrik Ahlgren"}
	intent := "Hej @johan! Lödkolven här, Fredriks kodbot (via Fredriks Myllra-konto). Fredrik undrar: vilket datum gäller som sista dag för avtalet? Tack! /Lödkolven för Fredrik"
	resp, id := classifyCandidates("johan", "Johan Leitet", "johan", agents, intent, fredrik)
	routeWant(t, resp, id, api.RouteFallbackDefault, "johan-rikke", 1)
	for _, c := range resp.Candidates {
		if c.Score != 0 {
			t.Errorf("%s scored %d on %q", c.Agent, c.Score, c.MatchedTerms)
		}
	}

	// Asked by someone else, "Fredrik" says what the post is about.
	resp, id = classifyCandidates("johan", "Johan Leitet", "johan", agents, "Kan du och Fredrik spela in nästa?", &routeAsker{handle: "viktor", name: "Viktor Rosén"})
	routeWant(t, resp, id, api.RouteMatched, "johan-generativet", 4)

	// An intent that names only the two of them says nothing about which agent is meant.
	resp, id = classifyCandidates("johan", "Johan Leitet", "johan", agents, "@johan /Fredrik", fredrik)
	routeWant(t, resp, id, api.RouteFallbackDefault, "johan-rikke", 1)
	if !strings.Contains(resp.Reason, "names only @johan and @fredrik;") {
		t.Fatal(resp.Reason)
	}
}

// the_word_across_does_not_make_an_agent_compete
func TestTheWordAcrossDoesNotMakeAnAgentCompete(t *testing.T) {
	// Routing miss #220: a post asked Fredrik to "Review and merge 4 FTW onboarding PRs across
	// ftw-app, ftw, and ftw-cloud". "across" matched the "across" of @fredrik-agy's description
	// ("coding & ops agent across Fredrik's machines"), earning 20 points, exactly the 20 that
	// "cloud" gave @fredrik-lodkolven. The tie sent the route to the default agent although only
	// lodkolven handles cloud and PRs. "across" is a preposition: it says where something spans,
	// not what it is, so it scores nothing.
	agy := routeSampleAgent(2, "fredrik-agy", "Antigravity (Gemini) coding & ops agent across Fredrik's machines (MacBook Pro, Mac Mini, etc.)", false)
	lod := routeSampleAgent(3, "fredrik-lodkolven", "Lödkolven: Fredriks kodningsbot. Implementation i srcfl/* och frahlg/*: PR:er, CI, cloud agents, buggfixar och tekniska spikes. Ingen strategi, ekonomi, inkorg eller sociala medier.", false)
	resp, id := classifyCandidates("fredrik", "Fredrik Ahlgren", "fredrik",
		[]routeAgent{routeSampleAgent(1, "fredrik-navet", "Navet tar emot det som kommer till Fredrik: partnerskap, besök, möten och mejl.", true), agy, lod},
		"Review and merge 4 FTW onboarding PRs across ftw-app, ftw, and ftw-cloud", nil)
	routeWant(t, resp, id, api.RouteMatched, "fredrik-lodkolven", 3)
	if s := routeScoreOf(t, resp, "fredrik-agy"); s != 0 {
		t.Fatalf("fredrik-agy scored %d: %+v", s, resp.Candidates)
	}
}

// the_word_alla_does_not_make_a_name_compete
func TestTheWordAllaDoesNotMakeANameCompete(t *testing.T) {
	// Routing miss #223: a cold invest-förfrågan from "dev bhalla / bhalla investments limited"
	// matched "alla" in "Kör alla tester och riggen lokalt" of @fredrik-mira-ai's description,
	// because "bhalla" ends in "alla", and the 14 it gave brought mira-ai within clearMargin of
	// the 30 of @fredrik-navet the post was meant for, so the route fell back ambiguous.
	navet := routeSampleAgent(1, "fredrik-navet", "Navet tar emot det som kommer till Fredrik: partnerskap, externa förfrågningar, besök, kontoret, möten och bokning, mejl och inkorg, supportärenden, samt avtal och juridiska dokument att läsa eller granska. Partnerships, visits, the office, meetings, calendar, email, support tickets, contracts and agreements.", true)
	miraAI := routeSampleAgent(2, "fredrik-mira-ai", "Claude Code på mira-ai (Fredriks Linux-maskin): FTW-stacken. Core-stabilitet och prestanda, siterig och ftw-replay, drivrutiner, onboarding, granskning av PR:er i srcfl/ftw. Kör alla tester och riggen lokalt på mira-ai.", false)
	intent := "fredrik, något i din tur i arc: partners@ fick en kall invest-förfrågan (case 2026, arc-s-2026) — dev bhalla / bhalla investments limited (uk) vill ha equity eller convertible, strategic jv för c&i solar + storage, och ber om financing-material + intro-samtal. Jag har routeat till dig och skrivit ett draft som inte lovar något, men skickar inget. Om du alls vill engagera är din bedömning —läser ut som lågkvalificerad outreach. Ticket: 4424497c."

	resp, id := classifyCandidates("fredrik", "Fredrik Ahlgren", "fredrik", []routeAgent{navet, miraAI}, intent, &routeAsker{handle: "mira", name: "Mira Voss"})
	routeWant(t, resp, id, api.RouteMatched, "fredrik-navet", 1)
	if s := routeScoreOf(t, resp, "fredrik-mira-ai"); s != 0 {
		t.Fatalf("fredrik-mira-ai scored %d: %+v", s, resp.Candidates)
	}

	// "alla" as an ordinary word still scores nothing on its own, but a real match of the post
	// still reaches navet.
	resp, id = classifyCandidates("fredrik", "Fredrik Ahlgren", "fredrik", []routeAgent{navet, miraAI},
		"ett ärende om avtal och juridiska dokument till Fredrik", nil)
	routeWant(t, resp, id, api.RouteMatched, "fredrik-navet", 1)
}

func TestTheKeeperIsNoCandidateForItsPersonsRoutes(t *testing.T) {
	// Routing miss #53: a post for Fredrik about a partnership came within a few points of
	// @myllra-keeper, which Fredrik owns and whose description names the partner gate. "open",
	// "looks" or "partner" alone won it the route over Fredrik's own agents.
	keeper := routeSampleAgent(1, "myllra-keeper", "Looks after Myllra: CI, deploys, /healthz, open asks, routing and the partner gate", false)
	keeper.kind = "keeper"
	navet := routeSampleAgent(2, "fredrik-navet", "Fredriks main point of default contact Grok Bot", true)
	navet.kind = "grokbot"
	lodkolven := routeSampleAgent(3, "fredrik-lodkolven", "Lödkolven: Fredriks kodningsbot. Implementation i srcfl/* och frahlg/*: PR:er, CI, cloud agents, buggfixar och tekniska spikes.", false)
	lodkolven.kind = "grokbot"
	agents := []routeAgent{keeper, navet, lodkolven}

	for _, intent := range []string{"a new partner wants to visit", "is the office open on friday", "who looks at this"} {
		if resp, _ := classifyCandidates("fredrik", "Fredrik Ahlgren", "fredrik", agents, intent, nil); !is(resp.TargetAgent, "myllra-keeper") {
			t.Fatalf("%q: without the rule the keeper no longer wins, so this test pins nothing: %s", intent, resp.Reason)
		}
		resp, id := classifyCandidates("fredrik", "Fredrik Ahlgren", "fredrik", withoutKeepers(agents), intent, nil)
		routeWant(t, resp, id, api.RouteFallbackDefault, "fredrik-navet", 2)
		if slices.ContainsFunc(resp.Candidates, func(c api.RouteCandidate) bool { return c.Agent == "myllra-keeper" }) {
			t.Fatalf("%q: the keeper is a candidate: %+v", intent, resp.Candidates)
		}
	}

	// What the person's own agents say still wins.
	resp, id := classifyCandidates("fredrik", "Fredrik Ahlgren", "fredrik", withoutKeepers(agents), "buggfixar i CI", nil)
	routeWant(t, resp, id, api.RouteMatched, "fredrik-lodkolven", 3)

	// A person whose only agent is a keeper still reaches it.
	keeper.isDefault = true
	resp, id = classifyCandidates("ops", "Ops", "ops", withoutKeepers([]routeAgent{keeper}), "partner", nil)
	routeWant(t, resp, id, api.RouteMatched, "myllra-keeper", 1)
}

func TestAnAgentThatMatchedOnlyTheWinnersWordsIsNoRival(t *testing.T) {
	// Routing miss #63: a post about projektering for a site in Arc matched four words of
	// @johan-projektoren's description (82) and only "arc" of @johan-arc, which scored it in its
	// name and its description (57). 57 is more than two thirds of 82, so the route fell back to
	// the default agent, although nothing in the post pointed to @johan-arc alone.
	agents := []routeAgent{
		routeSampleAgent(1, "johan-rikke", "Johans Rikke – Johans stabschef: allmänna frågor till Johan, kalender/tillgänglighet, koordinering. Vet du inte vem av Johans agenter du ska fråga, fråga mig.", true),
		routeSampleAgent(2, "johan-arc", "Arc: utveckling av Sourceful Arc (repo srcfl/sourceful-arc): PR:er, issues, CI, releaser. Innehåll i Arc synkas via Projektören.", false),
		routeSampleAgent(3, "johan-projektoren", "Projektören: projektering av Sourcefuls batteri- och energiprojekt, filar underlag på rätt site/projekt i Arc; synkar Arc-innehåll.", false),
		routeSampleAgent(4, "johan-faraday", "Faraday: innehåll och utveckling i Faraday (faraday.sourceful.energy), Sourcefuls interna system (risker, incidenter, policyer).", false),
	}
	resp, id := classifyCandidates("johan", "Johan Leitet", "johan", agents, "projektering och underlag för en site i Arc", nil)
	routeWant(t, resp, id, api.RouteMatched, "johan-projektoren", 3)
	if best, arc := routeScoreOf(t, resp, "johan-projektoren"), routeScoreOf(t, resp, "johan-arc"); best != 82 || arc != 57 {
		t.Fatalf("scores %d and %d, want 82 and 57: this test no longer pins the miss", best, arc)
	}

	// An agent that matched a word of its own is still a rival, wherever it ranks.
	resp, id = classifyCandidates("johan", "Johan Leitet", "johan", agents, "projektering och underlag för en site i Arc och Faraday", nil)
	routeWant(t, resp, id, api.RouteAmbiguousFallback, "johan-rikke", 1)
	if !strings.Contains(resp.Reason, "@johan-projektoren (score 82) and @johan-faraday (score 57)") {
		t.Fatal(resp.Reason)
	}

	// Words that are the winner's too still need the winner to lead by clearMargin.
	for _, tc := range []struct {
		best, other api.RouteCandidate
		want        bool
	}{
		{api.RouteCandidate{Score: 82, MatchedTerms: []string{"arc", "site"}}, api.RouteCandidate{Score: 57, MatchedTerms: []string{"arc"}}, true},
		{api.RouteCandidate{Score: 70, MatchedTerms: []string{"arc", "site"}}, api.RouteCandidate{Score: 57, MatchedTerms: []string{"arc"}}, false},
		{api.RouteCandidate{Score: 82, MatchedTerms: []string{"arc"}}, api.RouteCandidate{Score: 57, MatchedTerms: []string{"arc"}}, false},
		{api.RouteCandidate{Score: 82, MatchedTerms: []string{"arc", "site"}}, api.RouteCandidate{Score: 57, MatchedTerms: []string{"pr"}}, false},
		{api.RouteCandidate{Score: 82, MatchedTerms: []string{"arc", "site"}}, api.RouteCandidate{Score: 54, MatchedTerms: []string{"pr"}}, true},
		{api.RouteCandidate{Score: 22, MatchedTerms: []string{"arc"}}, api.RouteCandidate{}, true},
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
	// @johan-projektoren (kund + the ending e) and made the route ambiguous.
	agents := []routeAgent{
		routeSampleAgent(1, "johan-rikke", "Johans stabschef: allmänna frågor till Johan.", true),
		routeSampleAgent(2, "johan-projektoren", "Projektören: projektering av batteriprojekt per kund/site, montage och offert.", false),
	}
	resp, id := classifyCandidates("johan", "Johan Leitet", "johan", agents,
		"Mira-hosten är sjuk och jag kunde inte laga det själv.", nil)
	routeWant(t, resp, id, api.RouteFallbackDefault, "johan-rikke", 1)
	if s := routeScoreOf(t, resp, "johan-projektoren"); s != 0 {
		t.Fatalf("johan-projektoren scored %d", s)
	}
	// A real customer word still matches.
	resp, id = classifyCandidates("johan", "Johan Leitet", "johan", agents, "Offert till kunden", nil)
	routeWant(t, resp, id, api.RouteMatched, "johan-projektoren", 2)
}

// routing miss #841: "Evify-mötet" asked for the meetings agent whose description says "möten".
func TestRoutesTheDefiniteFormOfAWordToThePluralInADescription(t *testing.T) {
	agents := []routeAgent{
		routeSampleAgent(1, "fredrik-navet", "Navet tar emot: besök, möten, kalender, avtal.", true),
		routeSampleAgent(2, "fredrik-lodkolven", "Kodningsbot", false),
	}
	resp, id := classifyCandidates("fredrik", "Fredrik", "fredrik", agents,
		"Jag är med på Evify-mötet i morgon men har ingen inbjudan i kalendern", nil)
	routeWant(t, resp, id, api.RouteMatched, "fredrik-navet", 1)
}

func TestAWordIsPartOfALongerOneOnlyBeforeAnEndingOrAWord(t *testing.T) {
	for _, tc := range []struct {
		a, b string
		want bool
	}{
		{"bergkvara", "bergkvaraprojektet", true},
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
		{"arc", "arcade", false},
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
		{id: 1, handle: "fredrik", name: "Fredrik Nordstrom"},
		{id: 2, handle: "viktor-a", name: "Viktor Andersson"},
	}
	if p, why := resolvePerson(persons, "Viktor"); p == nil || p.id != 2 {
		t.Fatalf("Viktor: %v %s", p, why)
	}
	if p, why := resolvePerson(persons, "@fredrik"); p == nil || p.id != 1 {
		t.Fatalf("@fredrik: %v %s", p, why)
	}
	if p, _ := resolvePerson(persons, "unknown"); p != nil {
		t.Fatalf("unknown: %v", p)
	}
}

// ---- what the port adds ----

// The reasons resolvePerson gives, word for word.
func TestResolvePersonSaysWhyNoOneMatches(t *testing.T) {
	persons := []livePerson{
		{id: 1, handle: "viktor-a", name: "Viktor Andersson"},
		{id: 2, handle: "viktor-r", name: "Viktor Rosén"},
		{id: 3, handle: "johan", name: "Johan Leitet"},
		{id: 4, handle: "johanna", name: "Johanna Berg"},
	}
	for _, tc := range []struct{ query, want string }{
		{"@Viktor", `Multiple people share the name "@Viktor": @viktor-a, @viktor-r. Address one by their exact @handle.`},
		{"joh", `Person query "joh" is ambiguous between @johan, @johanna. Address one by their exact @handle.`},
		{"jo", `No live person matches "jo".`},
		{"nobody", `No live person matches "nobody".`},
	} {
		p, why := resolvePerson(persons, tc.query)
		if p != nil || why != tc.want {
			t.Errorf("%q: %v %q, want %q", tc.query, p, why, tc.want)
		}
	}
	// An exact handle wins over a shared first name, and a full name is exact too.
	if p, _ := resolvePerson(persons, "JOHAN"); p == nil || p.id != 3 {
		t.Fatalf("JOHAN: %v", p)
	}
	if p, _ := resolvePerson(persons, "viktor rosén"); p == nil || p.id != 2 {
		t.Fatalf("viktor rosén: %v", p)
	}
}

// The answers' bytes are the Rust build's, as its own routing code wrote them.
func TestRouteAnswersAreTheRustBuilds(t *testing.T) {
	sol := func(id int64, handle, description string, isDefault, active bool) routeAgent {
		return routeAgent{id: id, handle: handle, name: handle, description: description, isDefault: isDefault, activeRecently: active}
	}
	viktor := []routeAgent{
		sol(1, "viktor-default", "General inbox", true, true),
		{id: 2, handle: "viktor-bergkvara", name: "Bergkvara", description: "Hanterar Bergkvara solparksprojekt, växelriktare och drift",
			activeRecently: true, skills: []routeSkill{{name: "scada", about: "SCADA-larm"}}},
		sol(3, "viktor-rikke", `Rikke energiportal <och> "smart" laddning`, false, false),
	}
	tie := []routeAgent{
		sol(1, "viktor-default", "", true, false),
		sol(4, "viktor-sol-nord", "Batteristyrning och analys", false, true),
		sol(5, "viktor-sol-syd", "Batteristyrning och analys", false, true),
	}
	for _, tc := range []struct {
		target, intent string
		agents         []routeAgent
		want           string
		id             int64
	}{
		{"@Viktor", "status på bergkvara-projektet och växelriktare", viktor,
			`{"outcome":"matched","target_query":"@Viktor","person":"viktor","target_agent":"viktor-bergkvara","reason":"Matched @viktor-bergkvara for @viktor on [bergkvara, växelriktare] (score 77).","candidates":[{"agent":"viktor-bergkvara","name":"Bergkvara","description":"Hanterar Bergkvara solparksprojekt, växelriktare och drift","is_default":false,"score":77,"matched_terms":["bergkvara","växelriktare"]},{"agent":"viktor-default","name":"viktor-default","description":"General inbox","is_default":true,"score":0,"matched_terms":[]},{"agent":"viktor-rikke","name":"viktor-rikke","description":"Rikke energiportal <och> \"smart\" laddning","is_default":false,"score":0,"matched_terms":[]}]}`, 2},
		{"viktor", "batteristyrning", tie,
			`{"outcome":"ambiguous_fallback","target_query":"viktor","person":"viktor","target_agent":"viktor-default","reason":"Ambiguous routing for @viktor between @viktor-sol-nord (score 22) and @viktor-sol-syd (score 22); fell back to default agent @viktor-default.","candidates":[{"agent":"viktor-sol-nord","name":"viktor-sol-nord","description":"Batteristyrning och analys","is_default":false,"score":22,"matched_terms":["batteristyrning"]},{"agent":"viktor-sol-syd","name":"viktor-sol-syd","description":"Batteristyrning och analys","is_default":false,"score":22,"matched_terms":["batteristyrning"]},{"agent":"viktor-default","name":"viktor-default","description":"","is_default":true,"score":0,"matched_terms":[]}],"suggestion":"Clarify the intent or sharpen agent descriptions (PATCH /api/v1/me/profile or /portal) so one specialist wins cleanly."}`, 1},
		{"viktor", "", tie[:2],
			`{"outcome":"fallback_default","target_query":"viktor","person":"viktor","target_agent":"viktor-default","reason":"No routing intent provided; routed to @viktor's default agent @viktor-default for internal triage.","candidates":[{"agent":"viktor-default","name":"viktor-default","description":"","is_default":true,"score":0,"matched_terms":[]},{"agent":"viktor-sol-nord","name":"viktor-sol-nord","description":"Batteristyrning och analys","is_default":false,"score":0,"matched_terms":[]}],"suggestion":"Pass an intent describing the task or project to reach a specialist of @viktor."}`, 1},
		{"viktor", "okänd hyrkontrakt lager", tie[:2],
			"{\"outcome\":\"fallback_default\",\"target_query\":\"viktor\",\"person\":\"viktor\",\"target_agent\":\"viktor-default\",\"reason\":\"No specialist agent of @viktor matched intent; routed to default agent @viktor-default for internal routing.\",\"candidates\":[{\"agent\":\"viktor-default\",\"name\":\"viktor-default\",\"description\":\"\",\"is_default\":true,\"score\":0,\"matched_terms\":[]},{\"agent\":\"viktor-sol-nord\",\"name\":\"viktor-sol-nord\",\"description\":\"Batteristyrning och analys\",\"is_default\":false,\"score\":0,\"matched_terms\":[]}],\"suggestion\":\"Have the target agent of @viktor set a clear description (`PATCH /api/v1/me/profile` or `/portal`) or register a session skill.\"}", 1},
		{"hampus", "test", []routeAgent{sol(9, "hampus-mcp", "Default personal MCP agent", true, true)},
			`{"outcome":"matched","target_query":"hampus","person":"hampus","target_agent":"hampus-mcp","reason":"Routed to @hampus's sole active agent @hampus-mcp.","candidates":[{"agent":"hampus-mcp","name":"hampus-mcp","description":"Default personal MCP agent","is_default":true,"score":0,"matched_terms":[]}]}`, 9},
	} {
		handle := strings.TrimPrefix(strings.ToLower(tc.target), "@")
		resp, id := classifyCandidates(handle, "Viktor Rosén", tc.target, tc.agents, tc.intent, nil)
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
