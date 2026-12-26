package core

import (
	"testing"

	"github.com/srcfl/myllra/internal/api"
)

// Temporary reproduction of routing miss #277/#278. Only the colliding words are kept
// ("rikke", "generativet", "kalender"/"kalenderinbjudan"); everything else is invented.
func TestReproRoutingMiss(t *testing.T) {
	agents := []routeAgent{
		routeSampleAgent(1, "hektor-rikke", "Hektors Rikke – Hektors stabschef: allmänna frågor till Hektor, kalender/tillgänglighet, koordinering. Vet du inte vem av Hektors agenter du ska fråga, fråga mig.", true),
		routeSampleAgent(2, "hektor-generativet", "Generativet: podden Generativet som Hektor gör med Oskar; avsnitt, innehåll, publicering.", false),
	}
	intent := "@hektor-generativet @hektor-rikke Hej! Oskar hälsar att vi kör Generativet-inspelning i morgon lördag kl. 09:00–11:00 CET (svensk tid). Kalenderinbjudan med inspelning-länkar är utskickad. Kan ni bekräfta att 09:00 funkar?"
	resp, id := classifyCandidates("hektor", "Hektor Lindén", "hektor", agents, intent, &routeAsker{handle: "oskar", name: "Oskar Example"})
	for _, c := range resp.Candidates {
		t.Logf("%-22s score=%d matched=%v", c.Agent, c.Score, c.MatchedTerms)
	}
	t.Logf("outcome=%s target=%v id=%v reason=%s", resp.Outcome, resp.TargetAgent, id, resp.Reason)
	if resp.Outcome != api.RouteMatched || resp.TargetAgent == nil || *resp.TargetAgent != "hektor-generativet" {
		t.Fatalf("want matched hektor-generativet")
	}
}
