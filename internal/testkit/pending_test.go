package testkit_test

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/srcfl/myllra/internal/testkit"
)

// Requests begun one after the other are in flight at once, each with its body as Begin was
// given it, and each answer comes back to the request it belongs to.
func TestBegunRequestsAreInFlightAtOnce(t *testing.T) {
	var arrived sync.WaitGroup
	arrived.Add(3)
	all := make(chan struct{})
	go func() { arrived.Wait(); close(all) }()
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		arrived.Done()
		select {
		case <-all:
		case <-time.After(10 * time.Second):
			http.Error(w, "the other requests never came", http.StatusGatewayTimeout)
			return
		}
		body, _ := io.ReadAll(r.Body)
		fmt.Fprintf(w, `{"method":%q,"body":%q,"type":%q}`, r.Method, body, r.Header.Get("Content-Type"))
	}))
	defer target.Close()
	srv := &testkit.Server{URL: target.URL}

	asJSON := srv.Anon().Begin(t, http.MethodPost, "leases", map[string]any{"resource": "db-1"})
	if asJSON.Done() {
		t.Fatal("an answer came before the other requests were sent")
	}
	asIs := srv.Anon().Begin(t, http.MethodPatch, "leases", []byte(`{"resource" : 1}`))
	none := srv.Anon().Begin(t, http.MethodGet, "leases", nil)
	for _, c := range []struct {
		p    *testkit.Pending
		want string
	}{
		{none, `{"body":"","method":"GET","type":""}`},
		{asIs, `{"body":"{\"resource\" : 1}","method":"PATCH","type":"application/json"}`},
		{asJSON, `{"body":"{\"resource\":\"db-1\"}","method":"POST","type":"application/json"}`},
	} {
		if got := c.p.Await(t).Expect(t, http.StatusOK).Value(t).String(); got != c.want {
			t.Fatalf("came back as %s, not %s", got, c.want)
		}
		if !c.p.Done() {
			t.Fatal("not done after its answer came")
		}
	}
}

// failure records what Await would have failed the test with.
type failure struct {
	testing.TB
	said string
}

func (f *failure) Helper()           {}
func (f *failure) Fatal(args ...any) { f.said = fmt.Sprint(args...) }

func TestARequestThatReachesNoServerFailsAwait(t *testing.T) {
	target := httptest.NewServer(http.NotFoundHandler())
	srv := &testkit.Server{URL: target.URL}
	target.Close()
	pending := srv.Anon().Begin(t, http.MethodGet, "me", nil)
	f := &failure{TB: t}
	pending.Await(f)
	if !strings.HasPrefix(f.said, "the request reaches the server: ") {
		t.Fatalf("Await said %q", f.said)
	}
}
