package testkit_test

import (
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/srcfl/myllra/internal/testkit"
)

func TestAReceiverKeepsEachPostAndAnswersInTurn(t *testing.T) {
	rx := testkit.StartReceiver(t, "/in")
	if !strings.HasPrefix(rx.URL, "http://127.0.0.1:") || !strings.HasSuffix(rx.URL, "/in") {
		t.Fatalf("the address is %s", rx.URL)
	}
	rx.Answer(500, 503)
	post := func(url, body string) int {
		t.Helper()
		res, err := http.Post(url, "application/json", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		_ = res.Body.Close()
		return res.StatusCode
	}
	var statuses []int
	for _, body := range []string{`{"n":1}`, `{"n":2}`, `{"n":3}`} {
		statuses = append(statuses, post(rx.URL, body))
	}
	if want := []int{500, 503, 200}; !slices.Equal(statuses, want) {
		t.Fatalf("answered %v, want %v", statuses, want)
	}
	// Another path, or another method, is not kept.
	if got := post(strings.TrimSuffix(rx.URL, "/in")+"/other", "{}"); got != http.StatusNotFound {
		t.Fatalf("another path is answered %d", got)
	}
	res, err := http.Get(rx.URL)
	if err != nil {
		t.Fatal(err)
	}
	_ = res.Body.Close()
	if res.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("a GET is answered %d", res.StatusCode)
	}

	if rx.Count() != 3 || len(rx.Got()) != 3 {
		t.Fatalf("kept %d posts", rx.Count())
	}
	var second struct{ N int }
	got := rx.Nth(t, 2, time.Second)
	got.JSON(t, &second)
	if second.N != 2 || got.Header.Get("Content-Type") != "application/json" {
		t.Fatalf("post 2 is %s with %v", got.Body, got.Header)
	}
}

func TestNthWaitsForAPostToCome(t *testing.T) {
	rx := testkit.StartReceiver(t, "/in")
	go func() {
		time.Sleep(50 * time.Millisecond)
		if res, err := http.Post(rx.URL, "text/plain", strings.NewReader("late")); err == nil {
			_ = res.Body.Close()
		}
	}()
	if got := rx.Nth(t, 1, 5*time.Second); string(got.Body) != "late" {
		t.Fatalf("got %q", got.Body)
	}
}

func TestAtOnceSendsTogetherAndAnswersInOrder(t *testing.T) {
	// Each request waits for the other: sent one after the other, the first would time out.
	both := make(chan struct{}, 2)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		both <- struct{}{}
		deadline := time.After(5 * time.Second)
		for len(both) < 2 {
			select {
			case <-deadline:
				w.WriteHeader(http.StatusGatewayTimeout)
				return
			case <-time.After(5 * time.Millisecond):
			}
		}
		if r.URL.Path == "/a" {
			w.WriteHeader(http.StatusCreated)
			return
		}
		http.Redirect(w, r, "/a", http.StatusSeeOther)
	}))
	defer srv.Close()
	a, _ := http.NewRequest(http.MethodPost, srv.URL+"/a", nil)
	b, _ := http.NewRequest(http.MethodPost, srv.URL+"/b", nil)
	got := testkit.AtOnce(t, a, b)
	if got[0].Status != http.StatusCreated || got[1].Status != http.StatusSeeOther {
		t.Fatalf("answered %d and %d", got[0].Status, got[1].Status)
	}
}
