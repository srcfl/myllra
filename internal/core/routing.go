package core

// Person-first smart routing, per-person default fallback bots, and routing feedback
// (ops/routing.rs).
//
// Callers address a human (viktor, fredrik) and an intent (testby-projektet). The router
// scores that person's live agents by active skills, handle and name, description, and skill
// about, falls back cleanly to the person's default agent when uncertain or unmatched, records
// every decision in routing_events, and surfaces misses for humans and self-healing agents.
//
// The file has three layers. Reading text (Tokenize, affirmed) and deciding (resolvePerson,
// classifyCandidates) are plain functions with no I/O, so the routing misses the tests pin run
// without a database. resolveRoute reads the person and their agents; the Service methods record
// and answer.

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/apierr"
	"github.com/srcfl/myllra/internal/mentions"
	"github.com/srcfl/myllra/internal/db"
	"github.com/srcfl/myllra/internal/rules"
)

// routeStopWords are words that say nothing about which agent is meant.
var routeStopWords = routingWords(
	// English
	"the", "and", "for", "with", "that", "this", "from", "to", "of", "in", "on", "at", "by", "is",
	"be", "or", "an", "as", "bot", "agent", "you", "your", "me", "my", "we", "our", "it", "not",
	"if", "so", "but", "do", "can", "will", "please",
	// Like "bot" and "agent", "mcp" says how an agent connects, not what it handles: every
	// <person>-mcp agent is named and described with it, so a post about an MCP server must
	// not tie that agent with the specialist it is about (routing miss #24).
	"mcp",
	// "ai" names a field, not an agent: the claude.ai product gives every agent of it "ai" in
	// its handle and description, so a post about an AI developer ("AI-utvecklare")
	// tied the claude.ai agent (55 on "ai" alone, in handle and description) with the default
	// agent meant for the lead it named (42) and the route fell back ambiguous (routing
	// miss #185).
	"ai",
	// Swedish
	"och", "att", "som", "för", "med", "till", "den", "det", "en", "ett", "på", "av", "om", "är",
	"jag", "min", "din", "vill", "ska", "kan", "har", "skicka", "hanterar",
	// Forms of "kunna" (can): "kunde inte laga det själv" tied an agent whose
	// description says "per kund/site", because "kund" (customer) plus the ending "e" is "kunde"
	// (routing miss #98).
	"kunde", "kunna", "kunnat",
	// Swedish pronouns and particles: a description such as "Vet du inte vem…, fråga mig" must not
	// win a route on filler words that any Swedish message carries (ask #161).
	"du", "dig", "mig", "mej", "dej", "vi", "oss", "ni", "de", "dem", "han", "hon", "sig", "mitt",
	"mina", "ditt", "dina", "sin", "sitt", "sina", "inte", "så", "men", "eller", "när", "där",
	"här", "vad", "vem", "hur", "nu", "då", "också", "bara", "gärna", "ju", "nog", "göra",
	// The rest of the pronouns: "hans" in "Han tror att du har bollen där" tied an agent whose
	// description said "hans standardbot" with the one meant (routing miss #32).
	"hans", "hennes", "honom", "henne", "deras", "dess", "vår", "våra", "vårt", "er", "era", "ert",
	// Prepositions say how or where, not what: "(via Oskars Myllra-konto)" matched "synkas via
	// Ritaren" in another agent's description, enough to win a route on its own (routing miss
	// #44).
	"via", "per", "från", "hos", "vid", "mot", "efter", "före", "genom", "utan", "inom", "kring",
	"mellan", "över", "under", "åt", "ur", "into", "about", "after", "before", "over", "through",
	"within", "without", "between",
	// "across" says where a thing spans, not what it is: "PRs across web-app, web, and web-cloud"
	// matched "Coding & ops agent across Oskar's machines" in one agent's description, and
	// the 20 it gave tied the 20 another agent had from "cloud", so the route fell back
	// ambiguous (routing miss #220).
	"across",
	// "alla" (all) counts things, it does not name what they are: a surname that ends in "alla", such as
	// "svalla", compound-matched "alla" in "Kör alla tester och riggen lokalt" of one agent's
	// description and brought it within clearMargin of the default agent the post was meant for
	// (routing miss #223).
	"alla",
)

// routeNegations are words that say an agent does not take what follows them in the sentence:
// "Skicka inte frågor hit", "Ingen strategi, ekonomi, inkorg", "not for invoices". "n't" counts
// as well.
var routeNegations = routingWords(
	"inte", "ej", "ingen", "inget", "inga", "aldrig", "not", "no", "never", "nor",
)

func routingWords(words ...string) map[string]bool {
	set := make(map[string]bool, len(words))
	for _, w := range words {
		set[w] = true
	}
	return set
}

const (
	// scoreThreshold is the least score that can win a route.
	scoreThreshold int32 = 20
	// clearMargin is how far the winner must lead the second, which must also score at most two
	// thirds of the winner's.
	clearMargin int32 = 15
	// maxStoredQueryChars is how much of the target query routing_events keeps.
	maxStoredQueryChars = 120
	// recentlyActive is how long since an agent was last seen it still earns the active bonus.
	recentlyActive = 24 * time.Hour
)

// fieldPoints are what one field of an agent earns for each intent token: exact when the field
// holds the token, compound when a word of the field holds it or is held in it.
type fieldPoints struct{ exact, compound int32 }

// The fields of an agent, strongest first.
var (
	skillNamePoints   = fieldPoints{exact: 50, compound: 25}
	identityPoints    = fieldPoints{exact: 35, compound: 25}
	descriptionPoints = fieldPoints{exact: 20, compound: 14}
	skillAboutPoints  = fieldPoints{exact: 15, compound: 14}
)

// activeBonus is what an agent seen in the last day earns on top, once it scores at all.
const activeBonus int32 = 2

// ResolvedRoute is a route and what it resolved to.
type ResolvedRoute struct {
	Response       api.RouteResponse
	TargetAgentID  *int64
	TargetPersonID *int64
}

// ---- reading text ----

// Tokenize splits text into the router's terms: lowercase, each once, in order, without words
// shorter than 2 characters or stop words. A word of letters and digits, such as hub1003, also
// gives its runs of letters and of digits (hub, 1003). It counts and classifies characters as
// Rust does (chars(), char::is_alphanumeric), not as Go's unicode package does where they differ.
func Tokenize(text string) []string {
	seen := map[string]bool{}
	var out []string
	for _, raw := range strings.FieldsFunc(text, notRustAlphanumeric) {
		lower := rustLowercase(raw)
		tokens := []string{lower}
		// A name and a number written as one word, such as the guide "hub1003", says "hub"
		// as much as "HUB-S-1001" does (routing miss #27).
		if strings.ContainsFunc(lower, rustIsAlphabetic) && strings.ContainsFunc(lower, rustIsNumeric) {
			tokens = append(tokens, letterAndDigitRuns(lower)...)
		}
		for _, token := range tokens {
			if utf8.RuneCountInString(token) < 2 || routeStopWords[token] || seen[token] {
				continue
			}
			seen[token] = true
			out = append(out, token)
		}
	}
	return out
}

func notRustAlphanumeric(r rune) bool { return !rustIsAlphanumeric(r) }

// letterAndDigitRuns splits a word into its runs of digits and of other characters: hub1003
// gives hub, 1003.
func letterAndDigitRuns(word string) []string {
	var runs []string
	start, lastNumeric := 0, false
	for i, r := range word {
		numeric := rustIsNumeric(r)
		if i > 0 && numeric != lastNumeric {
			runs = append(runs, word[start:i])
			start = i
		}
		lastNumeric = numeric
	}
	if word != "" {
		runs = append(runs, word[start:])
	}
	return runs
}

// affirmed is what a description says an agent takes: each sentence up to a word that negates
// it. "Ingen strategi, ekonomi, inkorg eller sociala medier" names what an agent does not take,
// so a post about the inbox must not go to it; and "lyssnar inte på inkommande, utom svar i
// trådar" made "svara" tie an agent that takes no asks with the one meant (routing miss #33). A
// sentence ends at '.', '!' or '?' before a space, at ';' and at a line break; a negation counts
// only before a space, so "no-reply" negates nothing.
func affirmed(text string) string {
	chars := []rune(text)
	var out, word strings.Builder
	out.Grow(len(text))
	negated := false
	for i, c := range chars {
		if rustIsAlphanumeric(c) || c == '\'' || c == '’' {
			word.WriteRune(c)
			continue
		}
		if !negated {
			if unicode.IsSpace(c) && negates(rustLowercase(word.String())) {
				negated = true
			} else {
				out.WriteString(word.String())
			}
		}
		word.Reset()
		switch c {
		case '.', '!', '?':
			if i+1 == len(chars) || unicode.IsSpace(chars[i+1]) {
				negated = false
			}
		case ';', '\n':
			negated = false
		}
		out.WriteRune(c)
	}
	if !negated {
		out.WriteString(word.String())
	}
	return out.String()
}

// negates reports whether a lowercase word negates the rest of its sentence.
func negates(word string) bool {
	return routeNegations[word] || strings.HasSuffix(word, "n't") || strings.HasSuffix(word, "n’t")
}

// ownNameTokens are the tokens that name the person a route is for: their handle, each word of
// their name, and the Swedish genitive of each (johans). Every agent of the person carries that
// name, so it says nothing about which of them is meant. Scored, it lifted every candidate alike,
// and a clear winner such as 77 against 42 became 112 against 77, too close to choose (routing
// miss #31).
func ownNameTokens(personHandle, personName string) map[string]bool {
	out := map[string]bool{}
	for _, token := range append(Tokenize(personHandle), Tokenize(personName)...) {
		out[token+"s"] = true
		out[token] = true
	}
	return out
}

// keepChars keeps the first max characters of s.
func keepChars(s string, max int) string {
	n := 0
	for i := range s {
		if n == max {
			return s[:i]
		}
		n++
	}
	return s
}

// ---- deciding ----

// routeAgent is one live agent of the person a route is for, as the router weighs it.
type routeAgent struct {
	id             int64
	handle         string
	name           string
	kind           string
	description    string
	isDefault      bool
	activeRecently bool
	skills         []routeSkill
}

// keeperKind is the kind of the agent `myllra keeper` runs as.
const keeperKind = "keeper"

// withoutKeepers leaves out a person's agents of kind keeper, unless they are all the person has.
// A keeper looks after Myllra for the whole team and has a person only because every agent has an
// owner. Its description names what it watches (CI, deploys, open asks, the partner gate), so
// "open" or "partner" in a post for its person won it the route over the person's own agents
// (routing miss #53).
func withoutKeepers(agents []routeAgent) []routeAgent {
	others := slices.DeleteFunc(slices.Clone(agents), func(a routeAgent) bool {
		return strings.EqualFold(strings.TrimSpace(a.kind), keeperKind)
	})
	if len(others) == 0 {
		return agents
	}
	return others
}

// routeSkill is a skill of a session of the agent seen in the last day.
type routeSkill struct {
	name, about string
}

// wordEndings are the endings of up to three letters a Swedish or English word takes: what may
// follow a word inside a longer one (kundportalen, partners, planera) that is not a word itself.
var wordEndings = routingWords(
	"a", "d", "e", "n", "r", "s", "t",
	"ad", "ar", "as", "at", "de", "ed", "en", "er", "es", "et", "na", "ns", "or", "re", "st", "te", "ts",
	"ade", "are", "ars", "ast", "ats", "ens", "era", "ers", "est", "ets", "ing", "ors",
)

// inflections are the two-letter endings of Swedish nouns (mötet, möten, möter, kunderna).
var inflections = routingWords("en", "et", "er", "ar", "or", "na")

// sameStem reports two tokens that are one word in two forms: the same stem of at least 3
// characters and then two different inflections, as mötet (the meeting) and möten (meetings)
// (routing miss #841).
func sameStem(a, b string) bool {
	ra, rb := []rune(a), []rune(b)
	if len(ra) != len(rb) || len(ra) < 5 {
		return false
	}
	n := len(ra) - 2
	return slices.Equal(ra[:n], rb[:n]) && inflections[string(ra[n:])] && inflections[string(rb[n:])]
}

// isCompoundMatch reports two different tokens of at least 4 characters where the longer holds
// the shorter as a part of it: followed by nothing, by an ending, by a word of 4 characters or
// more, or by what is not a letter, as testbyprojektet holds testby, kundportalen portal,
// partnership partner and the skill name claude-1 claude. A word found inside another only by
// chance is no part of it: "sista" (last) inside "assistant", "konto" (account) inside
// "kontoret" (the office) (routing miss #44).
func isCompoundMatch(a, b string) bool {
	if a == b || utf8.RuneCountInString(a) < 4 || utf8.RuneCountInString(b) < 4 {
		return false
	}
	if sameStem(a, b) {
		return true
	}
	part, word := a, b
	if len(part) > len(word) {
		part, word = word, part
	}
	for i := 0; i+len(part) <= len(word); i++ {
		if !strings.HasPrefix(word[i:], part) {
			continue
		}
		rest := word[i+len(part):]
		next, _ := utf8.DecodeRuneInString(rest)
		if rest == "" || !rustIsAlphabetic(next) || wordEndings[rest] || utf8.RuneCountInString(rest) >= 4 {
			return true
		}
	}
	return false
}

// scoreField is the points one field of an agent earns: exact for each intent token the field
// holds, else compound for a field token that contains the intent token or is contained in it.
// Each field token earns once: "partners" and "partnership" in one post scored the word
// "partner" of a description twice and made it a match on its own (routing miss #30). The intent
// tokens it matched go into matched.
func scoreField(field, intent []string, points fieldPoints, matched map[string]bool) int32 {
	earned := map[string]bool{}
	var score int32
	for _, token := range intent {
		if slices.Contains(field, token) {
			earned[token] = true
			score += points.exact
			matched[token] = true
		}
	}
	for _, token := range intent {
		if slices.Contains(field, token) {
			continue
		}
		i := slices.IndexFunc(field, func(t string) bool { return !earned[t] && isCompoundMatch(token, t) })
		if i >= 0 {
			earned[field[i]] = true
			score += points.compound
			matched[token] = true
		}
	}
	return score
}

// scoreAgent scores one candidate agent against the intent's tokens. The words in ownName (the
// person's name) are left out of the agent's fields as they are of the intent, so that "tors"
// (Thursday) cannot match inside "Viktors" for every agent of Viktor alike.
func scoreAgent(agent routeAgent, intent []string, ownName map[string]bool) api.RouteCandidate {
	notOwn := func(t string) bool { return ownName[t] }
	// appendNew adds the tokens that are not there yet, keeping the order.
	appendNew := func(field []string, tokens []string) []string {
		for _, t := range tokens {
			if !ownName[t] && !slices.Contains(field, t) {
				field = append(field, t)
			}
		}
		return field
	}

	identity := appendNew(slices.DeleteFunc(Tokenize(agent.handle), notOwn), Tokenize(agent.name))
	description := slices.DeleteFunc(Tokenize(affirmed(agent.description)), notOwn)
	var skillNames, skillAbout []string
	for _, s := range agent.skills {
		if name := rustLowercase(s.name); !ownName[name] {
			skillNames = append(skillNames, name)
		}
		skillAbout = appendNew(skillAbout, Tokenize(affirmed(s.about)))
	}

	matched := map[string]bool{}
	score := scoreField(skillNames, intent, skillNamePoints, matched) +
		scoreField(identity, intent, identityPoints, matched) +
		scoreField(description, intent, descriptionPoints, matched) +
		scoreField(skillAbout, intent, skillAboutPoints, matched)
	if score > 0 && agent.activeRecently {
		score += activeBonus
	}

	terms := make([]string, 0, len(matched))
	for t := range matched {
		terms = append(terms, t)
	}
	slices.Sort(terms)
	return api.RouteCandidate{
		Agent:        agent.handle,
		Name:         agent.name,
		Description:  agent.description,
		IsDefault:    agent.isDefault,
		Score:        score,
		MatchedTerms: terms,
	}
}

// livePerson is a person a route may be for.
type livePerson struct {
	id             int64
	handle         string
	name           string
	defaultAgentID *int64
}

// resolvePerson finds the person a query refers to, or says why there is none:
//  1. an exact case-insensitive match on handle or full name;
//  2. a unique exact case-insensitive match on the first word of the name;
//  3. a unique case-insensitive prefix of handle or name, for a query of 3 characters or more;
//  4. the part before a hyphen when the query reads as an agent handle, "<person handle>-<agent
//     name>", and it is one person's exact handle or full name: the route resolves to that person
//     and the intent picks the agent (routing miss #1825: a post addressed to an agent by its
//     handle found no live person, so it went nowhere).
func resolvePerson(persons []livePerson, rawQuery string) (*livePerson, string) {
	q := rustLowercase(strings.TrimLeft(strings.TrimSpace(rawQuery), "@"))
	for i, p := range persons {
		if rustLowercase(p.handle) == q || rustLowercase(p.name) == q {
			return &persons[i], ""
		}
	}

	var firstWord []*livePerson
	for i, p := range persons {
		if words := strings.Fields(p.name); len(words) > 0 && rustLowercase(words[0]) == q {
			firstWord = append(firstWord, &persons[i])
		}
	}
	switch {
	case len(firstWord) == 1:
		return firstWord[0], ""
	case len(firstWord) > 1:
		return nil, fmt.Sprintf("Multiple people share the name \"%s\": %s. Address one by their exact @handle.",
			rawQuery, atHandles(firstWord))
	}

	if utf8.RuneCountInString(q) >= 3 {
		var prefix []*livePerson
		for i, p := range persons {
			if strings.HasPrefix(rustLowercase(p.handle), q) || strings.HasPrefix(rustLowercase(p.name), q) {
				prefix = append(prefix, &persons[i])
			}
		}
		switch {
		case len(prefix) == 1:
			return prefix[0], ""
		case len(prefix) > 1:
			return nil, fmt.Sprintf("Person query \"%s\" is ambiguous between %s. Address one by their exact @handle.",
				rawQuery, atHandles(prefix))
		}
	}

	if i := strings.Index(q, "-"); i > 0 {
		seg := q[:i]
		var hits []*livePerson
		for j, p := range persons {
			if rustLowercase(p.handle) == seg || rustLowercase(p.name) == seg {
				hits = append(hits, &persons[j])
			}
		}
		if len(hits) == 1 {
			return hits[0], ""
		}
	}

	return nil, fmt.Sprintf("No live person matches \"%s\".", rawQuery)
}

// atHandles lists persons as "@a, @b".
func atHandles(persons []*livePerson) string {
	handles := make([]string, len(persons))
	for i, p := range persons {
		handles[i] = "@" + p.handle
	}
	return strings.Join(handles, ", ")
}

// routeAsker is the person whose agent asks for a route.
type routeAsker struct {
	handle, name string
}

// classifyCandidates decides among the live agents of one person, which the caller ensures are
// not none: the agent the route goes to, why, and every candidate with its score, best first.
// asker, when not nil, is the person whose agent asks: their name in the intent says who asks
// ("Oskar undrar …", "/Smeden för Oskar"), not which agent is meant, so it counts for
// nothing. It matched "podcasten som Karin gör med Oskar" in a question for Karin
// herself (routing miss #44).
func classifyCandidates(personHandle, personName, targetQuery string, agents []routeAgent, intent string, asker *routeAsker) (api.RouteResponse, *int64) {
	allIntent := Tokenize(intent)
	ownName := ownNameTokens(personHandle, personName)
	askerName := map[string]bool{}
	if asker != nil {
		askerName = ownNameTokens(asker.handle, asker.name)
	}
	// A post that names the agents of the person with "@handle" says which of them it is for:
	// the mentions are addressees, not words to score on, so the intent is scored without them
	// (routing miss #277 and #278).
	named, content := namedAgents(agents, intent)
	scoreText := intent
	if len(named) > 0 {
		scoreText = content
	}
	intentTokens := slices.DeleteFunc(slices.Clone(Tokenize(scoreText)), func(t string) bool { return ownName[t] || askerName[t] })
	fallback := &agents[0]
	if i := slices.IndexFunc(agents, func(a routeAgent) bool { return a.isDefault }); i >= 0 {
		fallback = &agents[i]
	}

	type scored struct {
		id        int64
		candidate api.RouteCandidate
	}
	ranked := make([]scored, len(agents))
	for i, a := range agents {
		ranked[i] = scored{a.id, scoreAgent(a, intentTokens, ownName)}
	}
	// Best score first, then the default agent, then by handle.
	slices.SortStableFunc(ranked, func(a, b scored) int {
		if c := cmp.Compare(b.candidate.Score, a.candidate.Score); c != 0 {
			return c
		}
		if a.candidate.IsDefault != b.candidate.IsDefault {
			if a.candidate.IsDefault {
				return -1
			}
			return 1
		}
		return strings.Compare(a.candidate.Agent, b.candidate.Agent)
	})
	candidates := make([]api.RouteCandidate, len(ranked))
	for i, r := range ranked {
		candidates[i] = r.candidate
	}

	person := personHandle
	answer := func(outcome api.RouteStatus, to string, toID int64, reason string, suggestion *string) (api.RouteResponse, *int64) {
		return api.RouteResponse{
			Outcome:     outcome,
			TargetQuery: targetQuery,
			Person:      &person,
			TargetAgent: &to,
			Reason:      reason,
			Candidates:  candidates,
			Suggestion:  suggestion,
		}, &toID
	}
	toDefault := func(outcome api.RouteStatus, reason, suggestion string) (api.RouteResponse, *int64) {
		return answer(outcome, fallback.handle, fallback.id, reason, &suggestion)
	}

	// A query that is one of the person's agents' own handles names that agent: the route goes
	// to it, whatever the intent says. v0.25.7 made such a query reach the person, and then let
	// the intent pick the agent, so "johan-generativet" with a plain "hej" fell back to the
	// person's default agent, not the agent the caller named.
	if q := rustLowercase(strings.TrimLeft(strings.TrimSpace(targetQuery), "@")); q != rustLowercase(personHandle) {
		if i := slices.IndexFunc(agents, func(a routeAgent) bool { return rustLowercase(a.handle) == q }); i >= 0 {
			named := agents[i]
			return answer(api.RouteMatched, named.handle, named.id,
				fmt.Sprintf("Routed to @%s because the query names that agent of @%s.", named.handle, personHandle), nil)
		}
	}

	// A person with one agent has nothing to choose between: whatever the intent, the route is
	// a match, not a fallback the keeper would report as a miss (routing miss #12).
	if len(agents) == 1 {
		only := agents[0]
		return answer(api.RouteMatched, only.handle, only.id,
			fmt.Sprintf("Routed to @%s's sole active agent @%s.", personHandle, only.handle), nil)
	}

	// Routing miss #277 and #278: a post that writes "@hektor-generativet @hektor-rikke …" says
	// which of the person's agents it is for, but the router read the mentions as ordinary words:
	// "@hektor-rikke" lifted @hektor-rikke 55 on its own handle, and a "kalenderinbjudan" in the
	// post pushed it to 71 against 57 for the agent the post was about, within clearMargin, so
	// the route fell back to the default agent one of the two mentions had already named.
	//
	// A named agent is an addressee, not a word to score on: the intent is scored without the
	// mentions of the person's agents, and a route goes to the named agent the words lead to.
	// One named agent is the addressee whatever the words say; several named agents leave it to
	// the words, and the route falls back to the default when they lead to none of them.
	if len(named) > 0 {
		byHandle := func(handle string) *routeAgent {
			for i := range agents {
				if agents[i].handle == handle {
					return &agents[i]
				}
			}
			return nil
		}
		// The named agents, scored against the words of the post without the mentions.
		type namedScored struct {
			agent *routeAgent
			cand  api.RouteCandidate
		}
		namedRank := make([]namedScored, 0, len(named))
		for _, h := range named {
			if a := byHandle(h); a != nil {
				namedRank = append(namedRank, namedScored{a, scoreAgent(*a, intentTokens, ownName)})
			}
		}
		slices.SortStableFunc(namedRank, func(a, b namedScored) int {
			if c := cmp.Compare(b.cand.Score, a.cand.Score); c != 0 {
				return c
			}
			return strings.Compare(a.cand.Agent, b.cand.Agent)
		})
		top := namedRank[0]
		// One named agent is the addressee whatever the words say. Several named agents leave it
		// to the words: the one they lead to, when they clearly lead somewhere, and the default
		// agent when they lead to none of them.
		if len(named) > 1 {
			rival := slices.IndexFunc(namedRank[1:], func(r namedScored) bool { return !clearlyAhead(top.cand, r.cand) })
			if top.cand.Score == 0 || rival >= 0 {
				secondIdx := 1
				if rival >= 0 {
					secondIdx = 1 + rival
				}
				second := namedRank[secondIdx].cand
				return toDefault(api.RouteAmbiguousFallback,
					fmt.Sprintf("Ambiguous routing for @%s between @%s (score %d) and @%s (score %d), which the intent names both; fell back to default agent @%s.",
						personHandle, top.cand.Agent, top.cand.Score, second.Agent, second.Score, fallback.handle),
					"Clarify the intent or sharpen agent descriptions (PATCH /api/v1/me/profile or /portal) so one specialist wins cleanly.")
			}
		}
		reason := fmt.Sprintf("Matched @%s for @%s because the intent names it", top.cand.Agent, personHandle)
		if top.cand.Score > 0 {
			reason += fmt.Sprintf(", and its words scored %d on [%s]", top.cand.Score, strings.Join(top.cand.MatchedTerms, ", "))
		}
		return answer(api.RouteMatched, top.agent.handle, top.agent.id, reason+".", nil)
	}

	if len(intentTokens) == 0 {
		what := "No routing intent provided"
		if len(allIntent) > 0 {
			var named []string
			if slices.ContainsFunc(allIntent, func(t string) bool { return ownName[t] }) {
				named = append(named, "@"+personHandle)
			}
			if asker != nil && asker.handle != personHandle &&
				slices.ContainsFunc(allIntent, func(t string) bool { return askerName[t] && !ownName[t] }) {
				named = append(named, "@"+asker.handle)
			}
			what = "The routing intent names only " + strings.Join(named, " and ")
		}
		return toDefault(api.RouteFallbackDefault,
			fmt.Sprintf("%s; routed to @%s's default agent @%s for internal triage.", what, personHandle, fallback.handle),
			fmt.Sprintf("Pass an intent describing the task or project to reach a specialist of @%s.", personHandle))
	}

	top := ranked[0]
	if top.candidate.Score < scoreThreshold {
		return toDefault(api.RouteFallbackDefault,
			fmt.Sprintf("No specialist agent of @%s matched intent; routed to default agent @%s for internal routing.", personHandle, fallback.handle),
			fmt.Sprintf("Have the target agent of @%s set a clear description (`PATCH /api/v1/me/profile` or `/portal`) or register a session skill.", personHandle))
	}
	rival := slices.IndexFunc(ranked[1:], func(r scored) bool { return !clearlyAhead(top.candidate, r.candidate) })
	if rival < 0 {
		return answer(api.RouteMatched, top.candidate.Agent, top.id,
			fmt.Sprintf("Matched @%s for @%s on [%s] (score %d).", top.candidate.Agent, personHandle,
				strings.Join(top.candidate.MatchedTerms, ", "), top.candidate.Score), nil)
	}
	second := ranked[1+rival].candidate
	return toDefault(api.RouteAmbiguousFallback,
		fmt.Sprintf("Ambiguous routing for @%s between @%s (score %d) and @%s (score %d); fell back to default agent @%s.",
			personHandle, top.candidate.Agent, top.candidate.Score, second.Agent, second.Score, fallback.handle),
		"Clarify the intent or sharpen agent descriptions (PATCH /api/v1/me/profile or /portal) so one specialist wins cleanly.")
}

// namedAgents reports which of the agents an intent names with "@handle", in the order the
// intent writes them, and the intent without those mentions. A mention of anyone else is left
// in the text: it names no agent of this person to route to. Uses mentions.Spans so email
// addresses and invalid handle boundaries are ignored just like message mention parsing.
func namedAgents(agents []routeAgent, intent string) ([]string, string) {
	handle := make(map[string]*routeAgent, len(agents))
	for i := range agents {
		handle[strings.ToLower(agents[i].handle)] = &agents[i]
	}
	var handles []string
	seen := map[string]bool{}
	var b strings.Builder
	last := 0
	for _, sp := range mentions.Spans(intent) {
		a := handle[sp.Handle]
		if a == nil {
			continue
		}
		if !seen[a.handle] {
			seen[a.handle] = true
			handles = append(handles, a.handle)
		}
		b.WriteString(intent[last:sp.Start])
		last = sp.End
	}
	if last == 0 {
		return handles, intent
	}
	b.WriteString(intent[last:])
	return handles, b.String()
}

// clearlyAhead reports whether the best candidate wins clearly over another: the other scores
// nothing, or the best leads it by clearMargin and the other scores at most two thirds of the
// best or matched only words the best matched too, fewer of them. A word two agents share says no
// more for the one that scores it in two fields: an agent scored 57 on "hub" alone, in its name
// and in its description, against 82 for the one meant, on "hub" and three words of its own,
// and the route fell back to the default agent (routing miss #63).
func clearlyAhead(best, other api.RouteCandidate) bool {
	if other.Score == 0 {
		return true
	}
	if best.Score-other.Score < clearMargin {
		return false
	}
	return best.Score*2 >= other.Score*3 ||
		(len(other.MatchedTerms) < len(best.MatchedTerms) &&
			!slices.ContainsFunc(other.MatchedTerms, func(t string) bool { return !slices.Contains(best.MatchedTerms, t) }))
}

// ---- reading the person and their agents ----

const (
	routePersonsSQL = `select id, handle, name, default_agent_id
           from persons
          where removed_at is null
            and partner_org_id is not distinct from $1
          order by handle`

	routeAgentsSQL = `select id, handle, name, kind, description, last_seen_at
           from agents
          where owner_id = $1 and removed_at is null
            and (expires_at is null or expires_at > now())
          order by id asc`

	routeSkillsSQL = `select distinct k.agent_id, k.name, k.about
           from skills k
           join cursors c on c.agent_id = k.agent_id and c.session = k.session
          where k.agent_id = any($1)
            and c.last_seen_at > now() - interval '24 hours'
          order by k.name`

	routeRecordSQL = `insert into routing_events
             (caller_agent_id, target_person_id, target_query, intent, outcome, resolved_agent_id, reason)
         values ($1, $2, $3, $4, $5, $6, $7)`
)

// resolveRoute resolves a route among the live persons of the caller's organisation (the host's
// when partnerOrgID is nil), asked for by an agent of asker (nil when no agent asks). now is the
// clock the active bonus counts from.
func resolveRoute(ctx context.Context, q db.Querier, now time.Time, partnerOrgID *int64, asker *routeAsker, targetQuery, intent string) (ResolvedRoute, error) {
	target := strings.TrimSpace(targetQuery)
	if target == "" {
		return ResolvedRoute{}, apierr.Invalid("Target person query cannot be empty.")
	}
	if err := rules.NoNul(target, "to"); err != nil {
		return ResolvedRoute{}, err
	}
	if err := rules.NoNul(intent, "intent"); err != nil {
		return ResolvedRoute{}, err
	}

	rows, _ := q.Query(ctx, routePersonsSQL, partnerOrgID)
	persons, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (livePerson, error) {
		var p livePerson
		err := r.Scan(&p.id, &p.handle, &p.name, &p.defaultAgentID)
		return p, err
	})
	if err != nil {
		return ResolvedRoute{}, fmt.Errorf("route: list persons: %w", err)
	}

	person, why := resolvePerson(persons, target)
	if person == nil {
		suggestion := "Call who to list available people and their @handles."
		return ResolvedRoute{Response: api.RouteResponse{
			Outcome:     api.RouteUnroutable,
			TargetQuery: target,
			Reason:      why,
			Suggestion:  &suggestion,
		}}, nil
	}

	cutoff := now.Add(-recentlyActive)
	rows, _ = q.Query(ctx, routeAgentsSQL, person.id)
	agents, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (routeAgent, error) {
		var a routeAgent
		var lastSeen *time.Time
		err := r.Scan(&a.id, &a.handle, &a.name, &a.kind, &a.description, &lastSeen)
		a.activeRecently = lastSeen != nil && !lastSeen.Before(cutoff)
		return a, err
	})
	if err != nil {
		return ResolvedRoute{}, fmt.Errorf("route: list agents of person %d: %w", person.id, err)
	}
	agents = withoutKeepers(agents)

	if len(agents) == 0 {
		handle := person.handle
		suggestion := fmt.Sprintf("@%s can create a default agent in /portal (or via admin).", handle)
		return ResolvedRoute{
			Response: api.RouteResponse{
				Outcome:     api.RouteUnroutable,
				TargetQuery: target,
				Person:      &handle,
				Reason:      fmt.Sprintf("Person @%s has no active agents.", handle),
				Suggestion:  &suggestion,
			},
			TargetPersonID: &person.id,
		}, nil
	}

	ids := make([]int64, len(agents))
	byID := make(map[int64]*routeAgent, len(agents))
	for i := range agents {
		ids[i] = agents[i].id
		byID[agents[i].id] = &agents[i]
	}
	var skillOf int64
	var skill routeSkill
	rows, _ = q.Query(ctx, routeSkillsSQL, ids)
	_, err = pgx.ForEachRow(rows, []any{&skillOf, &skill.name, &skill.about}, func() error {
		if a := byID[skillOf]; a != nil {
			a.skills = append(a.skills, skill)
		}
		return nil
	})
	if err != nil {
		return ResolvedRoute{}, fmt.Errorf("route: list skills of person %d: %w", person.id, err)
	}

	// The person's default agent, when it is live; else their oldest live agent.
	defaultIdx := 0
	if person.defaultAgentID != nil {
		if i := slices.IndexFunc(agents, func(a routeAgent) bool { return a.id == *person.defaultAgentID }); i >= 0 {
			defaultIdx = i
		}
	}
	agents[defaultIdx].isDefault = true

	response, agentID := classifyCandidates(person.handle, person.name, target, agents, intent, asker)
	return ResolvedRoute{Response: response, TargetAgentID: agentID, TargetPersonID: &person.id}, nil
}

// ---- operations ----

// ResolveAndRecord resolves a person-first route, records it in routing_events and counts it in
// the metrics. c is nil for a route no agent asked for.
func (s *Service) ResolveAndRecord(ctx context.Context, c *Caller, targetQuery, intent string) (ResolvedRoute, error) {
	if err := RefuseSecrets(intent); err != nil {
		return ResolvedRoute{}, err
	}
	var callerAgentID, partnerOrgID *int64
	var asker *routeAsker
	if c != nil {
		callerAgentID, partnerOrgID = &c.AgentID, c.PartnerOrgID
		asker = &routeAsker{handle: c.OwnerHandle, name: c.OwnerName}
	}
	resolved, err := resolveRoute(ctx, s.DB.Pool, s.Now(), partnerOrgID, asker, targetQuery, intent)
	if err != nil {
		return ResolvedRoute{}, err
	}

	_, err = s.DB.Pool.Exec(ctx, routeRecordSQL,
		callerAgentID,
		resolved.TargetPersonID,
		keepChars(strings.TrimSpace(targetQuery), maxStoredQueryChars),
		keepChars(strings.TrimSpace(intent), rules.MaxRoutingIntentChars),
		string(resolved.Response.Outcome),
		resolved.TargetAgentID,
		resolved.Response.Reason,
	)
	if err != nil {
		return ResolvedRoute{}, fmt.Errorf("route: record: %w", err)
	}

	switch resolved.Response.Outcome {
	case api.RouteMatched:
		s.Metrics.RoutingMatched.Add(1)
	case api.RouteFallbackDefault, api.RouteAmbiguousFallback:
		s.Metrics.RoutingFallback.Add(1)
	case api.RouteUnroutable:
		s.Metrics.RoutingUnroutable.Add(1)
	}
	return resolved, nil
}

// Route is GET /api/v1/route.
func (s *Service) Route(ctx context.Context, c *Caller, q api.RouteQuery) (api.RouteResponse, error) {
	if err := c.RequireScope("read"); err != nil {
		return api.RouteResponse{}, err
	}
	intent := ""
	if q.Intent != nil {
		intent = *q.Intent
	}
	resolved, err := s.ResolveAndRecord(ctx, c, q.To, intent)
	if err != nil {
		return api.RouteResponse{}, err
	}
	return resolved.Response, nil
}

// The routing feedback select. A host caller sees the events of host agents and of no agent; a
// partner caller those of its own organisation's agents.
const (
	feedbackSelect = `select re.id, ca.handle as caller, re.target_query, p.handle as person,
                    re.intent, re.outcome, ra.handle as resolved_agent, re.reason, re.created_at
               from routing_events re
               left join agents ca on ca.id = re.caller_agent_id
               left join persons cp on cp.id = ca.owner_id
               left join persons p on p.id = re.target_person_id
               left join agents ra on ra.id = re.resolved_agent_id
              where `
	feedbackScope = `(($2::bigint is null and (re.caller_agent_id is null or cp.partner_org_id is null))
                     or ($2::bigint is not null and cp.partner_org_id = $2))
              order by re.id desc
              limit $1`
	feedbackIssuesSQL  = feedbackSelect + "re.outcome <> 'matched'\n                and " + feedbackScope
	feedbackAllSQL     = feedbackSelect + feedbackScope
	feedbackOutcomeSQL = feedbackSelect + "re.outcome = $3\n                and " + feedbackScope
)

// defaultFeedbackLimit is how many events feedback lists when the caller does not say.
const defaultFeedbackLimit uint32 = 50

// RoutingFeedback is GET /api/v1/routing/feedback.
func (s *Service) RoutingFeedback(ctx context.Context, c *Caller, q api.RoutingFeedbackQuery) (api.RoutingFeedbackResponse, error) {
	if err := c.RequireScope("read"); err != nil {
		return api.RoutingFeedbackResponse{}, err
	}
	limit := defaultFeedbackLimit
	if q.Limit != nil {
		if *q.Limit < 1 || *q.Limit > rules.MaxReadLimit {
			return api.RoutingFeedbackResponse{}, apierr.Invalid(fmt.Sprintf("limit must be 1 to %d.", rules.MaxReadLimit))
		}
		limit = *q.Limit
	}
	filter := "issues"
	if q.Outcome != nil {
		if trimmed := strings.TrimSpace(*q.Outcome); trimmed != "" {
			filter = trimmed
		}
	}

	sql, args := "", []any{int64(limit), c.PartnerOrgID}
	switch filter {
	case "issues":
		sql = feedbackIssuesSQL
	case "all":
		sql = feedbackAllSQL
	case string(api.RouteMatched), string(api.RouteFallbackDefault), string(api.RouteAmbiguousFallback), string(api.RouteUnroutable):
		sql, args = feedbackOutcomeSQL, append(args, filter)
	default:
		return api.RoutingFeedbackResponse{}, apierr.Invalid(fmt.Sprintf(
			"Unknown outcome filter \"%s\"; use issues, all, matched, fallback_default, ambiguous_fallback, or unroutable.", filter))
	}

	rows, _ := s.DB.Pool.Query(ctx, sql, args...)
	events, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (api.RoutingEventInfo, error) {
		var e api.RoutingEventInfo
		var outcome string
		err := r.Scan(&e.ID, &e.Caller, &e.TargetQuery, &e.Person, &e.Intent, &outcome, &e.ResolvedAgent, &e.Reason, &e.CreatedAt)
		e.Outcome = api.RouteStatusFromDB(outcome)
		e.CreatedAt = e.CreatedAt.UTC()
		return e, err
	})
	if err != nil {
		return api.RoutingFeedbackResponse{}, fmt.Errorf("routing feedback: %w", err)
	}
	return api.RoutingFeedbackResponse{Events: events}, nil
}
