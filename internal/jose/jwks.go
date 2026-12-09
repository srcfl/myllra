package jose

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/srcfl/myllra/internal/jsonx"
	"github.com/srcfl/myllra/internal/tlsx"
	"github.com/srcfl/myllra/internal/version"
)

// Timeouts of NewClient: the whole request, and the connection alone.
const (
	clientTimeout  = 10 * time.Second
	connectTimeout = 5 * time.Second
)

// defaultClient serves a Cache that was given no Client.
var defaultClient = sync.OnceValue(NewClient)

// NewClient is the HTTP client for an identity provider (its key set, discovery document,
// introspection and token endpoints), as the Rust build's reqwest client was (tlsx.Transport:
// Mozilla's roots alone, HTTP/1.1, no compression, proxies from the environment): it gives up
// after 10 seconds (5 to connect), says it is myllra/<version> and accepts */*.
func NewClient() *http.Client {
	return &http.Client{Timeout: clientTimeout, Transport: idpTransport{next: tlsx.Transport(connectTimeout)}}
}

type idpTransport struct{ next http.RoundTripper }

func (t idpTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("User-Agent", "myllra/"+version.Version)
	if r.Header.Get("Accept") == "" {
		r.Header.Set("Accept", "*/*")
	}
	return t.next.RoundTrip(r)
}

// FetchFailure is how fetching a document from an identity provider failed.
type FetchFailure int

const (
	// FetchOK is no fetch failure (nil, or some other error such as a context that ended).
	FetchOK FetchFailure = iota
	// FetchUnreachable is a request that failed: no connection, a timeout.
	FetchUnreachable
	// FetchStatus is an answer that was not 2xx.
	FetchStatus
	// FetchJSON is a body that could not be read, or is not the document asked for.
	FetchJSON
)

// fetchError is a failed fetch. Its text names the address and the cause, never a token: it is
// for the log, and each caller answers with its own words.
type fetchError struct {
	failure FetchFailure
	err     error
}

func (e *fetchError) Error() string { return e.err.Error() }
func (e *fetchError) Unwrap() error { return e.err }

// FetchFailureOf reports how err from Fetch, Keys, Refresh or Cache.Verify failed to fetch.
func FetchFailureOf(err error) FetchFailure {
	var fe *fetchError
	if errors.As(err, &fe) {
		return fe.failure
	}
	return FetchOK
}

// Fetch sends req with client and reads the whole answer: a request that fails is
// FetchUnreachable, an answer that is not 2xx is FetchStatus, and a body that cannot be read to
// its end is FetchJSON, as reqwest's json() counted it. A context that ended is returned as it
// is.
func Fetch(client *http.Client, req *http.Request) ([]byte, error) {
	resp, err := client.Do(req)
	if err != nil {
		if ctxErr := req.Context().Err(); ctxErr != nil {
			return nil, ctxErr
		}
		return nil, &fetchError{failure: FetchUnreachable, err: err}
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return nil, &fetchError{failure: FetchStatus,
			err: fmt.Errorf("%s %s answered %s", req.Method, req.URL.Redacted(), resp.Status)}
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		if ctxErr := req.Context().Err(); ctxErr != nil {
			return nil, ctxErr
		}
		return nil, &fetchError{failure: FetchJSON, err: fmt.Errorf("read the answer of %s: %w", req.URL.Redacted(), err)}
	}
	return body, nil
}

// RefetchInterval is the least time between two fetches of a key set that a token the set
// cannot verify asks for (a kid it lacks, a signature no key of it verifies). The issuer may
// have rotated its keys, so such a token fetches the set again, but tokens signed with keys
// the issuer never had would otherwise cost it one request each.
const RefetchInterval = time.Minute

// Cache fetches a key set over HTTP and keeps it for JWKSTTL, fetching again early, at most
// once per RefetchInterval, when a token names a kid it does not hold or no key verifies it. A
// set with no keys is never kept. Callers that need the set at once share one fetch, so a set
// that runs out under load costs the identity provider one request, not one per request in
// flight.
type Cache struct {
	URL string
	// Client is NewClient() when nil.
	Client *http.Client

	mu      sync.Mutex
	keys    []JWK
	fetched time.Time
	// began is when the last fetch began, whether it worked or not.
	began    time.Time
	inflight *fetchCall
	// now is the clock; nil means time.Now. Tests set it.
	now func() time.Time
}

// fetchCall is one fetch that callers wait on together.
type fetchCall struct {
	done chan struct{}
	keys []JWK
	err  error
}

// Keys returns the key set, fetching it when it is stale or empty, or when it lacks kid (when
// kid is not empty) and no fetch began in the last RefetchInterval.
func (c *Cache) Keys(ctx context.Context, kid string) ([]JWK, error) {
	c.mu.Lock()
	fresh := len(c.keys) > 0 && c.clock().Sub(c.fetched) < JWKSTTL &&
		(kid == "" || c.recentLocked() ||
			slices.ContainsFunc(c.keys, func(k JWK) bool { return k.Kid != nil && *k.Kid == kid }))
	keys := c.keys
	c.mu.Unlock()
	if fresh {
		return slices.Clone(keys), nil
	}
	return c.fetch(ctx)
}

// Refresh fetches the key set again, as when no key of it verified a token, keeps it, and
// returns it. A fetch already under way when it is called counts as that fetch. When a fetch
// began less than RefetchInterval ago and the cache holds a set, that set is returned as it is
// and nothing is fetched.
func (c *Cache) Refresh(ctx context.Context) ([]JWK, error) {
	c.mu.Lock()
	held := c.inflight == nil && len(c.keys) > 0 && c.recentLocked()
	keys := c.keys
	c.mu.Unlock()
	if held {
		return slices.Clone(keys), nil
	}
	return c.fetch(ctx)
}

// recentLocked reports whether a fetch began less than RefetchInterval ago. c.mu is held.
func (c *Cache) recentLocked() bool {
	return !c.began.IsZero() && c.clock().Sub(c.began) < RefetchInterval
}

// Verify checks token against the key set, and when no key verifies it (IsSignatureMiss),
// fetches the set once more (Refresh, so at most once per RefetchInterval), since the identity
// provider may have rotated its keys, and tries again. An error is a *VerifyError, or a failed
// fetch (FetchFailureOf).
func (c *Cache) Verify(ctx context.Context, token string) (jsonx.Value, error) {
	keys, err := c.Keys(ctx, "")
	if err != nil {
		return jsonx.Value{}, err
	}
	payload, err := Verify(token, keys)
	if !IsSignatureMiss(err) {
		return payload, err
	}
	if keys, err = c.Refresh(ctx); err != nil {
		return jsonx.Value{}, err
	}
	return Verify(token, keys)
}

// fetch joins the fetch under way, or starts one. The fetch runs apart from ctx, bounded by
// clientTimeout (10 s), so a caller that gives up does not fail the others waiting on it.
func (c *Cache) fetch(ctx context.Context) ([]JWK, error) {
	c.mu.Lock()
	call := c.inflight
	if call == nil {
		call = &fetchCall{done: make(chan struct{})}
		c.inflight = call
		c.began = c.clock()
		go c.run(context.WithoutCancel(ctx), call)
	}
	c.mu.Unlock()
	select {
	case <-call.done:
		return slices.Clone(call.keys), call.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (c *Cache) run(ctx context.Context, call *fetchCall) {
	ctx, cancel := context.WithTimeout(ctx, clientTimeout)
	defer cancel()
	keys, err := c.get(ctx)
	c.mu.Lock()
	if err == nil {
		c.keys = keys
		c.fetched = c.clock()
	}
	c.inflight = nil
	c.mu.Unlock()
	call.keys, call.err = keys, err
	close(call.done)
}

func (c *Cache) get(ctx context.Context) ([]JWK, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.URL, nil)
	if err != nil {
		return nil, &fetchError{failure: FetchUnreachable, err: fmt.Errorf("the key set address: %w", err)}
	}
	client := c.Client
	if client == nil {
		client = defaultClient()
	}
	body, err := Fetch(client, req)
	if err != nil {
		if FetchFailureOf(err) == FetchOK {
			// The fetch's own deadline ran out: to the callers that is a request that failed.
			err = &fetchError{failure: FetchUnreachable, err: fmt.Errorf("fetch the key set at %s: %w", req.URL.Redacted(), err)}
		}
		return nil, err
	}
	var set JWKS
	if err := set.UnmarshalJSON(body); err != nil {
		return nil, &fetchError{failure: FetchJSON, err: fmt.Errorf("the key set at %s: %w", req.URL.Redacted(), err)}
	}
	return set.Keys, nil
}

func (c *Cache) clock() time.Time {
	if c.now != nil {
		return c.now()
	}
	return time.Now()
}
