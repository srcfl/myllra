package jose

import (
	"context"
	"net/http"
	"time"

	"github.com/srcfl/myllra/internal/jsonx"
)

const (
	// JWKSTTL is how long a fetched key set is used before it is fetched again.
	JWKSTTL = 300 * time.Second
	// ClockSkew is how far exp, nbf and iat may be off.
	ClockSkew = 30 * time.Second
)

// JWK is one key of a key set.
type JWK struct {
	Kty string  `json:"kty"`
	Kid *string `json:"kid,omitempty"`
	Alg *string `json:"alg,omitempty"`
	Use *string `json:"use,omitempty"`
	Crv *string `json:"crv,omitempty"`
	X   *string `json:"x,omitempty"`
	Y   *string `json:"y,omitempty"`
	N   *string `json:"n,omitempty"`
	E   *string `json:"e,omitempty"`
}

// JWKS is a key set.
type JWKS struct {
	Keys []JWK `json:"keys"`
}

// Header is a JWS header.
type Header struct {
	Alg string  `json:"alg"`
	Kid *string `json:"kid,omitempty"`
	Typ *string `json:"typ,omitempty"`
}

// VerifyError says why a token did not verify. Its text never holds the token.
type VerifyError struct{ Reason string }

func (e *VerifyError) Error() string { return e.Reason }

// IsSupportedAlg reports whether alg is one this package verifies.
func IsSupportedAlg(alg string) bool { panic("not ported: extoauth") }

// Verify checks a compact JWS against keys and returns its payload. It checks only the
// signature; claims are the caller's.
func Verify(token string, keys []JWK) (jsonx.Value, error) { panic("not ported: extoauth") }

// Cache fetches a key set over HTTP and keeps it for JWKSTTL, fetching again early when a token
// names a kid it does not hold.
type Cache struct {
	URL    string
	Client *http.Client
}

// Keys returns the key set, fetching it when it is stale or lacks kid.
func (c *Cache) Keys(ctx context.Context, kid string) ([]JWK, error) { panic("not ported: extoauth") }
