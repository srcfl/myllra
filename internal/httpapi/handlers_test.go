package httpapi

import (
	"strings"
	"testing"
	"time"

	"github.com/srcfl/myllra/internal/api"
)

func TestPostAnswersWithTheStatusOfWhatHappened(t *testing.T) {
	pending, released := api.GatePending, api.GateStatus("released")
	for _, tc := range []struct {
		p    api.PostResponse
		want int
	}{
		{api.PostResponse{}, 201},
		{api.PostResponse{Duplicate: true}, 200},
		// A duplicate of a held post is still a duplicate.
		{api.PostResponse{Duplicate: true, Message: api.Message{GateStatus: &pending}}, 200},
		{api.PostResponse{Message: api.Message{GateStatus: &pending}}, 202},
		{api.PostResponse{Message: api.Message{GateStatus: &released}}, 201},
	} {
		if got := postStatus(tc.p); got != tc.want {
			t.Errorf("%+v: %d, want %d", tc.p, got, tc.want)
		}
	}
	if leaseStatus(api.LeaseResponse{}) != 201 || leaseStatus(api.LeaseResponse{Renewed: true}) != 200 {
		t.Error("a new lease is 201, a renewal 200")
	}
}

func TestAnEventIsFramedAsAxumFramedIt(t *testing.T) {
	when := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	m := api.Message{ID: 7, Channel: "general", Text: "two\nlines", CreatedAt: when, Mentions: []string{}}
	got := string(sseMessage(m))
	if !strings.HasPrefix(got, "id: 7\nevent: message\ndata: {") || !strings.HasSuffix(got, "}\n\n") {
		t.Fatalf("%q", got)
	}
	// One data line: the JSON escapes the text's line break.
	if strings.Count(got, "\n") != 4 || !strings.Contains(got, `"text":"two\nlines"`) {
		t.Fatalf("%q", got)
	}
}

func TestADisabledBrokerAnswersInOAuthsShape(t *testing.T) {
	s := testSurface(t, nil)
	for _, target := range []string{"/oauth/authorize?client_id=x", "/oauth/callback?code=y"} {
		w := do(s, "GET", target, nil)
		if w.Code != 404 || w.Body.String() != `{"error":"invalid_request","error_description":"Google OAuth broker is not enabled."}` {
			t.Errorf("%s: %d %s", target, w.Code, w.Body.String())
		}
	}
}
