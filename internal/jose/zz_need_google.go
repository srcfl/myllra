package jose

import "context"

// What the Google broker (oauthbroker) needs of this package beyond its stub, until unit
// extoauth ports it. Both callers word a failure in their own way ("Could not reach the Google
// JWKS endpoint." against "Could not reach the OAuth JWKS endpoint."), and both fetch the set
// again when no key verifies a token (Rust's JwtVerifyError::SignatureMiss), so the shape of a
// failure has to be readable here.
//
// The broker calls Keys(ctx, "") for the set as it is cached (fetched only when it is empty or
// older than JWKSTTL), Verify, and on IsSignatureMiss, Refresh and Verify once more.

// IsSignatureMiss reports whether err from Verify means that no key of the set verified the
// signature, as opposed to a malformed token or an unsupported algorithm. Any other error from
// Verify is a *VerifyError whose Reason is the Rust 401 text ("Malformed bearer token.", ...).
func IsSignatureMiss(err error) bool { panic("not ported: needed by google") }

// FetchFailure is how fetching a key set failed.
type FetchFailure int

const (
	// FetchOK is no fetch failure (nil, or some other error such as a context that ended).
	FetchOK FetchFailure = iota
	// FetchUnreachable is a request that failed: no connection, a timeout.
	FetchUnreachable
	// FetchStatus is an answer that was not 2xx.
	FetchStatus
	// FetchJSON is a body that is not a key set.
	FetchJSON
)

// FetchFailureOf reports how err from Keys or Refresh failed.
func FetchFailureOf(err error) FetchFailure { panic("not ported: needed by google") }

// Refresh fetches the key set now, whatever the cache holds, keeps it, and returns it.
func (c *Cache) Refresh(ctx context.Context) ([]JWK, error) { panic("not ported: needed by google") }
