package jose

import (
	"context"
	"crypto"
	"crypto/elliptic"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// keyServer serves a key set and counts the fetches. Its answer can be changed between them.
type keyServer struct {
	*httptest.Server
	mu      sync.Mutex
	status  int
	body    string
	fetches atomic.Int32
	// gate, when set, holds every answer until it is closed.
	gate chan struct{}
	// last are the headers of the last request.
	last http.Header
}

func newKeyServer(t *testing.T, body string) *keyServer {
	t.Helper()
	ks := &keyServer{status: http.StatusOK, body: body}
	ks.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ks.fetches.Add(1)
		ks.mu.Lock()
		status, body, gate := ks.status, ks.body, ks.gate
		ks.last = r.Header.Clone()
		ks.mu.Unlock()
		if gate != nil {
			<-gate
		}
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(ks.Close)
	return ks
}

func (ks *keyServer) answer(status int, body string) {
	ks.mu.Lock()
	ks.status, ks.body = status, body
	ks.mu.Unlock()
}

func setOf(t *testing.T, keys ...JWK) string {
	t.Helper()
	b, err := json.Marshal(JWKS{Keys: keys})
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// fakeClock is a clock tests move by hand.
type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Add(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

func TestCacheKeepsTheSetForItsTTL(t *testing.T) {
	ks := newKeyServer(t, setOf(t, JWK{Kty: "EC", Kid: ptr("a")}))
	clock := &fakeClock{now: time.Unix(1_700_000_000, 0)}
	c := &Cache{URL: ks.URL, now: clock.Now}
	ctx := context.Background()

	for range 3 {
		keys, err := c.Keys(ctx, "")
		if err != nil || len(keys) != 1 || *keys[0].Kid != "a" {
			t.Fatalf("keys %+v, %v", keys, err)
		}
	}
	if n := ks.fetches.Load(); n != 1 {
		t.Fatalf("%d fetches within the TTL, want 1", n)
	}
	// A kid the set has costs nothing; one it lacks fetches again, but not within a minute of
	// the last fetch.
	if _, err := c.Keys(ctx, "a"); err != nil || ks.fetches.Load() != 1 {
		t.Fatalf("a known kid fetched again (%d), %v", ks.fetches.Load(), err)
	}
	if keys, err := c.Keys(ctx, "b"); err != nil || len(keys) != 1 || ks.fetches.Load() != 1 {
		t.Fatalf("an unknown kid right after a fetch: %+v, %v, %d fetches", keys, err, ks.fetches.Load())
	}
	clock.Add(RefetchInterval - time.Second)
	if _, _ = c.Keys(ctx, "b"); ks.fetches.Load() != 1 {
		t.Fatalf("an unknown kid fetched within %v of the last fetch", RefetchInterval)
	}
	clock.Add(time.Second)
	if _, err := c.Keys(ctx, "b"); err != nil || ks.fetches.Load() != 2 {
		t.Fatalf("an unknown kid did not fetch again (%d), %v", ks.fetches.Load(), err)
	}
	if _, _ = c.Keys(ctx, "b"); ks.fetches.Load() != 2 {
		t.Fatalf("an unknown kid fetched twice in a row")
	}

	clock.Add(JWKSTTL - time.Second)
	if _, _ = c.Keys(ctx, ""); ks.fetches.Load() != 2 {
		t.Fatalf("fetched before the TTL ran out")
	}
	clock.Add(time.Second)
	if _, _ = c.Keys(ctx, ""); ks.fetches.Load() != 3 {
		t.Fatalf("did not fetch once the TTL ran out")
	}
	// Refresh fetches, but not within a minute of the last fetch: then it gives the set held.
	if keys, err := c.Refresh(ctx); err != nil || len(keys) != 1 || ks.fetches.Load() != 3 {
		t.Fatalf("refresh right after a fetch: %+v, %v, %d fetches", keys, err, ks.fetches.Load())
	}
	clock.Add(RefetchInterval)
	if _, err := c.Refresh(ctx); err != nil || ks.fetches.Load() != 4 {
		t.Fatalf("refresh fetched %d times, %v", ks.fetches.Load(), err)
	}
}

func TestCacheNeverKeepsAnEmptySet(t *testing.T) {
	ks := newKeyServer(t, `{"keys":[]}`)
	c := &Cache{URL: ks.URL}
	for range 3 {
		keys, err := c.Keys(context.Background(), "")
		if err != nil || len(keys) != 0 {
			t.Fatalf("keys %+v, %v", keys, err)
		}
	}
	if n := ks.fetches.Load(); n != 3 {
		t.Fatalf("%d fetches of an empty set, want 3", n)
	}
}

func TestCacheFailures(t *testing.T) {
	ks := newKeyServer(t, setOf(t, JWK{Kty: "EC", Kid: ptr("a")}))
	clock := &fakeClock{now: time.Unix(1_700_000_000, 0)}
	c := &Cache{URL: ks.URL, now: clock.Now}
	ctx := context.Background()
	if _, err := c.Keys(ctx, ""); err != nil {
		t.Fatal(err)
	}
	clock.Add(JWKSTTL)

	for _, f := range []struct {
		status int
		body   string
		want   FetchFailure
	}{
		{http.StatusInternalServerError, "{}", FetchStatus},
		{http.StatusNotFound, "", FetchStatus},
		{http.StatusOK, "not json", FetchJSON},
		{http.StatusOK, `{"keys":[{"kid":"a"}]}`, FetchJSON},
	} {
		ks.answer(f.status, f.body)
		_, err := c.Keys(ctx, "")
		if got := FetchFailureOf(err); got != f.want {
			t.Errorf("%d %q: failure %d (%v), want %d", f.status, f.body, got, err, f.want)
		}
		// A stale set is not used once a fetch fails, as in the Rust build.
		if _, err := c.Keys(ctx, ""); err == nil {
			t.Errorf("%d %q: the stale set came back", f.status, f.body)
		}
	}
	// A failed fetch does not spoil the next one.
	ks.answer(http.StatusOK, setOf(t, JWK{Kty: "EC", Kid: ptr("b")}))
	keys, err := c.Keys(ctx, "")
	if err != nil || *keys[0].Kid != "b" {
		t.Fatalf("after failures: %+v, %v", keys, err)
	}

	closed := httptest.NewServer(http.NotFoundHandler())
	closed.Close()
	_, err = (&Cache{URL: closed.URL}).Keys(ctx, "")
	if FetchFailureOf(err) != FetchUnreachable {
		t.Errorf("a closed server: %v", err)
	}
	_, err = (&Cache{URL: "::not a url"}).Keys(ctx, "")
	if FetchFailureOf(err) != FetchUnreachable {
		t.Errorf("a bad address: %v", err)
	}
	if FetchFailureOf(nil) != FetchOK || FetchFailureOf(context.Canceled) != FetchOK {
		t.Error("FetchFailureOf of nil or a context error is not FetchOK")
	}
}

// Callers that need the set at once share one fetch, and one that gives up does not fail the
// others.
func TestCacheSharesOneFetch(t *testing.T) {
	ks := newKeyServer(t, setOf(t, JWK{Kty: "EC", Kid: ptr("a")}))
	gate := make(chan struct{})
	ks.gate = gate
	c := &Cache{URL: ks.URL}

	quitter, quit := context.WithCancel(context.Background())
	quitErr := make(chan error, 1)
	go func() {
		_, err := c.Keys(quitter, "")
		quitErr <- err
	}()
	for ks.fetches.Load() == 0 {
		time.Sleep(time.Millisecond)
	}
	const waiters = 20
	var wg sync.WaitGroup
	errs := make(chan error, waiters)
	for range waiters {
		wg.Add(1)
		go func() {
			defer wg.Done()
			keys, err := c.Refresh(context.Background())
			if err == nil && len(keys) != 1 {
				err = errors.New("wrong keys")
			}
			errs <- err
		}()
	}
	quit()
	if err := <-quitErr; !errors.Is(err, context.Canceled) {
		t.Fatalf("the caller that gave up got %v", err)
	}
	time.Sleep(20 * time.Millisecond)
	close(gate)
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	if n := ks.fetches.Load(); n != 1 {
		t.Fatalf("%d fetches for %d callers at once, want 1", n, waiters+1)
	}
}

func TestClientSaysWhatItIs(t *testing.T) {
	ks := newKeyServer(t, `{"keys":[]}`)
	if _, err := (&Cache{URL: ks.URL, Client: NewClient()}).Keys(context.Background(), ""); err != nil {
		t.Fatal(err)
	}
	ks.mu.Lock()
	h := ks.last
	ks.mu.Unlock()
	if ua := h.Get("User-Agent"); !strings.HasPrefix(ua, "myllra/") || len(ua) <= len("myllra/") {
		t.Errorf("User-Agent %q", ua)
	}
	if a := h.Get("Accept"); a != "*/*" {
		t.Errorf("Accept %q", a)
	}
	if ae := h.Get("Accept-Encoding"); ae != "" {
		t.Errorf("Accept-Encoding %q", ae)
	}
}

// Cache.Verify fetches the set again once when no key verifies the token, at most once a
// minute: a key the issuer rotated in verifies after one more fetch, and tokens no key verifies
// are a miss after it, however many come.
func TestCacheVerifyFetchesOnceMoreOnAMiss(t *testing.T) {
	old := newECKey(t, elliptic.P256(), 32, crypto.SHA256)
	rotated := newECKey(t, elliptic.P256(), 32, crypto.SHA256)
	ks := newKeyServer(t, setOf(t, old.jwk("old", "P-256", "ES256")))
	clock := &fakeClock{now: time.Unix(1_700_000_000, 0)}
	c := &Cache{URL: ks.URL, now: clock.Now}
	ctx := context.Background()

	token := signJWT(t, map[string]any{"alg": "ES256", "kid": "new"}, map[string]any{"sub": "x"}, rotated.sign)
	if _, err := c.Keys(ctx, ""); err != nil {
		t.Fatal(err)
	}
	ks.answer(http.StatusOK, setOf(t, old.jwk("old", "P-256", "ES256"), rotated.jwk("new", "P-256", "ES256")))
	// Within a minute of the fetch, the set held is all there is.
	if _, err := c.Verify(ctx, token); !IsSignatureMiss(err) || ks.fetches.Load() != 1 {
		t.Fatalf("right after a fetch: %v, %d fetches", err, ks.fetches.Load())
	}
	clock.Add(RefetchInterval)
	if _, err := c.Verify(ctx, token); err != nil {
		t.Fatalf("after rotation: %v", err)
	}
	if n := ks.fetches.Load(); n != 2 {
		t.Fatalf("%d fetches, want 2", n)
	}
	// Now the set is fresh and holds the key: no fetch.
	if _, err := c.Verify(ctx, token); err != nil || ks.fetches.Load() != 2 {
		t.Fatalf("a fresh set fetched again (%d), %v", ks.fetches.Load(), err)
	}

	forged := signJWT(t, map[string]any{"alg": "ES256", "kid": "new"}, map[string]any{"sub": "y"}, old.sign)
	for range 50 {
		_, err := c.Verify(ctx, forged)
		if !IsSignatureMiss(err) || err.Error() != "Token signature could not be verified." {
			t.Fatalf("a token no key verifies: %v", err)
		}
	}
	if n := ks.fetches.Load(); n != 2 {
		t.Fatalf("%d fetches after forged tokens within a minute of the last fetch, want 2", n)
	}
	clock.Add(RefetchInterval)
	for range 50 {
		if _, err := c.Verify(ctx, forged); !IsSignatureMiss(err) {
			t.Fatalf("a token no key verifies: %v", err)
		}
	}
	if n := ks.fetches.Load(); n != 3 {
		t.Fatalf("%d fetches after forged tokens a minute later, want 3", n)
	}
	// A malformed token fetches nothing more than the set it needs.
	if _, err := c.Verify(ctx, "a.b"); err == nil || IsSignatureMiss(err) || ks.fetches.Load() != 3 {
		t.Fatalf("a malformed token: %v, %d fetches", err, ks.fetches.Load())
	}
	// The second fetch failing is a fetch failure, and it too waits a minute to be tried again:
	// meanwhile the set held, still within its TTL, answers.
	ks.answer(http.StatusBadGateway, "")
	clock.Add(RefetchInterval)
	if _, err := c.Verify(ctx, forged); FetchFailureOf(err) != FetchStatus {
		t.Fatalf("a failed second fetch: %v", err)
	}
	if _, err := c.Verify(ctx, forged); !IsSignatureMiss(err) || ks.fetches.Load() != 4 {
		t.Fatalf("after a failed second fetch: %v, %d fetches", err, ks.fetches.Load())
	}
	if _, err := c.Verify(ctx, token); err != nil {
		t.Fatalf("a good token after a failed second fetch: %v", err)
	}
}
