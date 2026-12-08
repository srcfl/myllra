package server

import (
	"net/netip"
	"time"

	"github.com/srcfl/myllra/internal/extoauth"
	"github.com/srcfl/myllra/internal/limits"
	"github.com/srcfl/myllra/internal/oauthbroker"
)

const (
	// MinAdminTokenChars is the shortest admin token the server takes.
	MinAdminTokenChars = 32
	// DefaultPort is PORT when unset.
	DefaultPort = 8787
	// DrainTimeout is how long requests in flight may run after a stop; CloseTimeout how long
	// the pool may take to close.
	DrainTimeout = 8 * time.Second
	CloseTimeout = 1 * time.Second
)

// Config is how the server runs. String hides every secret (the admin token, the encryption key,
// client secrets, the database password).
type Config struct {
	DatabaseURL string
	// Bind is the address to listen on. Port 0 picks a free port; tests use that.
	Bind netip.AddrPort
	// AdminToken switches the admin API on; nil leaves it off.
	AdminToken *string
	// PublicURL is the address clients reach the server at, without a trailing slash.
	PublicURL string
	// PoolSize is the number of database connections for requests; nil means db.DefaultPoolSize.
	PoolSize *uint32
	// WebhooksLocal lets webhooks use http and reach this machine and private networks.
	WebhooksLocal bool
	// EncryptionKey is MYLLRA_ENCRYPTION_KEY: the master key for webhook secrets at rest.
	EncryptionKey *string
	TLSCert       *string
	TLSKey        *string
	TLS13Only     bool
	TrustProxy    bool
	// AllowedOrigins are further browser origins for /mcp.
	AllowedOrigins []string
	AuthFailLimit  int

	OAuthIssuer           *string
	OAuthJWKSURL          *string
	OAuthIntrospectionURL *string
	OAuthClientID         *string
	OAuthClientSecret     *string
	OAuthAudience         *string
	OAuthMaxTokenAgeSecs  uint64
	OAuthAllowedDomains   []string

	GoogleClientID       *string
	GoogleClientSecret   *string
	GoogleAllowedDomains []string
	GoogleAutoProvision  bool
	GoogleIssuerURL      string
	GoogleAuthURL        string
	GoogleTokenURL       string
	GoogleJWKSURL        string
}

// DefaultConfig is Config::default().
func DefaultConfig() Config {
	return Config{
		Bind:                 netip.AddrPortFrom(netip.IPv4Unspecified(), DefaultPort),
		PublicURL:            "http://localhost:8787",
		AuthFailLimit:        limits.DefaultAuthFailPerMinute,
		OAuthMaxTokenAgeSecs: uint64(extoauth.DefaultMaxTokenAge / time.Second),
		GoogleAutoProvision:  true,
		GoogleIssuerURL:      oauthbroker.DefaultIssuerURL,
		GoogleAuthURL:        oauthbroker.DefaultAuthURL,
		GoogleTokenURL:       oauthbroker.DefaultTokenURL,
		GoogleJWKSURL:        oauthbroker.DefaultJWKSURL,
	}
}
