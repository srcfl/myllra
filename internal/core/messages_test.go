package core

import (
	"errors"
	"net/http"
	"testing"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/apierr"
	"github.com/srcfl/myllra/internal/limits"
	"github.com/srcfl/myllra/internal/mentions"
	"github.com/srcfl/myllra/internal/rules"
)

func msgWantAPIError(t *testing.T, err error, status int, code, message string) {
	t.Helper()
	var e *apierr.Error
	if !errors.As(err, &e) {
		t.Fatalf("want %d %s, got %v", status, code, err)
	}
	if e.Status != status || e.Code != code || (message != "" && e.Message != message) {
		t.Fatalf("want %d %s %q, got %d %s %q", status, code, message, e.Status, e.Code, e.Message)
	}
}

// What a post with to_person writes: the agent the route picked in front of the text, with why
// when it fell back to the person's default agent; nothing when the text names it already.
func TestRoutedPostText(t *testing.T) {
	msgNeedPorted(t, func() { mentions.Parse("") }, func() { rules.Cut("") })
	agent, person := int64(7), int64(3)
	route := func(outcome api.RouteStatus, who *string, reason string) ResolvedRoute {
		return ResolvedRoute{
			Response:       api.RouteResponse{Outcome: outcome, TargetAgent: msgPtr("ann-a"), Person: who, Reason: reason},
			TargetAgentID:  &agent,
			TargetPersonID: &person,
		}
	}
	for _, tc := range []struct {
		name     string
		resolved ResolvedRoute
		rawTo    string
		text     string
		want     string
	}{
		{"matched", route(api.RouteMatched, msgPtr("ann"), "x"), "ann", "the invoice", "@ann-a the invoice"},
		{"named already", route(api.RouteMatched, msgPtr("ann"), "x"), "ann", "(@Ann-A) the invoice", "(@Ann-A) the invoice"},
		{"fallback", route(api.RouteFallbackDefault, msgPtr("ann"), "No agent of @ann matched; @ann-a is the default."), "Ann Smith",
			"the invoice", "@ann-a [routed via default for person ann: No agent of ann matched; ann-a is the default.] the invoice"},
		{"ambiguous, no person", route(api.RouteAmbiguousFallback, nil, "Two matched"), "  @@ann ", "hi",
			"@ann-a [routed via default for person ann: Two matched] hi"},
	} {
		got, err := routedPost(tc.resolved, tc.rawTo, tc.text)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if got.text != tc.want || got.agentID != agent || got.personID != &person || got.outcome.Outcome != tc.resolved.Response.Outcome {
			t.Fatalf("%s: %+v", tc.name, got)
		}
	}
}

func TestRoutedPostRefusals(t *testing.T) {
	_, err := routedPost(ResolvedRoute{Response: api.RouteResponse{Outcome: api.RouteUnroutable,
		Reason: "No person matches \"zed\".", Suggestion: msgPtr("Try who.")}}, "zed", "hi")
	msgWantAPIError(t, err, http.StatusNotFound, api.CodeNotFound, "No person matches \"zed\". Try who.")
	_, err = routedPost(ResolvedRoute{Response: api.RouteResponse{Outcome: api.RouteUnroutable, Reason: "Nobody."}}, "zed", "hi")
	msgWantAPIError(t, err, http.StatusNotFound, api.CodeNotFound, "Nobody.")
	_, err = routedPost(ResolvedRoute{Response: api.RouteResponse{Outcome: api.RouteMatched}}, "zed", "hi")
	msgWantAPIError(t, err, http.StatusInternalServerError, api.CodeInternal, "")
}

func TestNonBlank(t *testing.T) {
	if nonBlank(nil) != nil || nonBlank(msgPtr(" \t\n")) != nil || nonBlank(msgPtr("")) != nil {
		t.Fatal("blank")
	}
	if got := nonBlank(msgPtr("  Disk Full ")); got == nil || *got != "Disk Full" {
		t.Fatal(got)
	}
}

func TestLimitHitWithNoLimiterLetsEverythingThrough(t *testing.T) {
	var none *limits.RateLimiter[int64]
	if err := limitHit(none, 1); err != nil {
		t.Fatal(err)
	}
	s := New(Deps{})
	if s.rateLimits().AgentPosts != nil {
		t.Fatal("a Service with no limits has none")
	}
}

// A chain loops back when the new ask reaches, by name or as a person's default agent, an agent
// that asked earlier in it; the agent that posts is not counted against itself.
func TestAskedBack(t *testing.T) {
	members := []chainMember{{1, "ann-a"}, {2, "bob-a"}, {3, "cid-a"}}
	for _, tc := range []struct {
		caller              int64
		mentioned, defaults []int64
		want                string
	}{
		{2, []int64{1}, nil, "ann-a"},
		{2, nil, []int64{3}, "cid-a"},
		{2, []int64{2}, nil, ""},
		{2, []int64{9}, []int64{8}, ""},
		{9, []int64{3, 1}, nil, "ann-a"},
	} {
		got, ok := askedBack(members, tc.caller, tc.mentioned, tc.defaults)
		if ok != (tc.want != "") || got.handle != tc.want {
			t.Errorf("%+v: %+v %v", tc, got, ok)
		}
	}
}
