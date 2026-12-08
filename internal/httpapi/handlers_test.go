package httpapi

import (
	"bufio"
	"context"
	"net/http"
	"net/http/httptest"
	"strconv"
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

func TestLastEventID(t *testing.T) {
	for _, tc := range []struct {
		values []string
		want   string // "" for none
	}{
		{nil, ""},
		{[]string{"42"}, "42"},
		{[]string{" 42\t"}, "42"},
		{[]string{"-1"}, "-1"},
		{[]string{"+7"}, "7"},
		{[]string{"9223372036854775807"}, "9223372036854775807"},
		{[]string{"9223372036854775808"}, ""},
		{[]string{"4 2"}, ""},
		{[]string{"abc"}, ""},
		{[]string{""}, ""},
		// HeaderValue::to_str refuses anything but visible ASCII and tabs.
		{[]string{"42\xff"}, ""},
		// The first value counts.
		{[]string{"1", "2"}, "1"},
	} {
		h := http.Header{}
		for _, v := range tc.values {
			h.Add("Last-Event-ID", v)
		}
		got := ""
		if id := lastEventID(h); id != nil {
			got = strconv.FormatInt(*id, 10)
		}
		if got != tc.want {
			t.Errorf("%q: %q, want %q", tc.values, got, tc.want)
		}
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

func TestAQuietStreamGetsAComment(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		out := make(chan api.Message, 1)
		go func() {
			time.Sleep(50 * time.Millisecond)
			out <- api.Message{ID: 3, Mentions: []string{}}
			time.Sleep(50 * time.Millisecond)
			close(out)
		}()
		pump(r.Context(), w, out, 30*time.Millisecond)
	}))
	defer srv.Close()
	resp, err := http.Get(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	rd := bufio.NewReader(resp.Body)
	var lines []string
	for {
		l, err := rd.ReadString('\n')
		if err != nil {
			break
		}
		lines = append(lines, l)
	}
	text := strings.Join(lines, "")
	// A comment within 30 ms of silence, the event, and another comment before out is closed.
	first := strings.Index(text, ":\n\n")
	event := strings.Index(text, "id: 3\nevent: message\ndata: ")
	last := strings.LastIndex(text, ":\n\n")
	if first < 0 || event < first || last < event {
		t.Fatalf("%q", text)
	}
}

func TestPumpStopsWithTheClient(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	out := make(chan api.Message)
	done := make(chan struct{})
	go func() {
		pump(ctx, httptest.NewRecorder(), out, time.Hour)
		close(done)
	}()
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("pump went on after its context ended")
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
