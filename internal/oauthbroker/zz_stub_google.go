package oauthbroker

import (
	"net/http"

	"github.com/srcfl/myllra/internal/core"
	"github.com/srcfl/myllra/internal/extoauth"
)

const (
	DefaultIssuerURL = "https://accounts.google.com"
	DefaultAuthURL   = "https://accounts.google.com/o/oauth2/v2/auth"
	DefaultTokenURL  = "https://oauth2.googleapis.com/token"
	DefaultJWKSURL   = "https://www.googleapis.com/oauth2/v3/certs"
)

// Config is the broker's settings (MYLLRA_GOOGLE_*). ClientSecret prints as [hidden].
type Config struct {
	ClientID       string
	ClientSecret   *string
	AllowedDomains []string
	AutoProvision  bool
	IssuerURL      string
	AuthURL        string
	TokenURL       string
	JWKSURL        string
	PublicURL      string
}

// Broker is the authorization server.
type Broker struct {
	cfg Config
	svc *core.Service
}

// New makes a Broker.
func New(cfg Config, svc *core.Service) (*Broker, error) { panic("not ported: google") }

// CookieSecure reports whether cookies carry Secure (an https public URL).
func (b *Broker) CookieSecure() bool { panic("not ported: google") }

// ProtectedResourceMetadata is /.well-known/oauth-protected-resource with the broker on.
func (b *Broker) ProtectedResourceMetadata() extoauth.ProtectedResourceMetadata {
	panic("not ported: google")
}

// ResourceMetadataURL is the address of ProtectedResourceMetadata, for WWW-Authenticate.
func (b *Broker) ResourceMetadataURL() string { panic("not ported: google") }

// AuthorizationServerMetadata is GET /.well-known/oauth-authorization-server.
func (b *Broker) AuthorizationServerMetadata(w http.ResponseWriter, r *http.Request) error {
	panic("not ported: google")
}

// Register is POST /oauth/register.
func (b *Broker) Register(w http.ResponseWriter, r *http.Request) error { panic("not ported: google") }

// Authorize is GET /oauth/authorize.
func (b *Broker) Authorize(w http.ResponseWriter, r *http.Request) error { panic("not ported: google") }

// Callback is GET /oauth/callback.
func (b *Broker) Callback(w http.ResponseWriter, r *http.Request) error { panic("not ported: google") }

// Choose is POST /oauth/choose.
func (b *Broker) Choose(w http.ResponseWriter, r *http.Request) error { panic("not ported: google") }

// Token is POST /oauth/token.
func (b *Broker) Token(w http.ResponseWriter, r *http.Request) error { panic("not ported: google") }

// CLICallback is GET /oauth/cli-callback: the page that shows the CLI's copy code. It is served
// whether or not the broker is on. Its CSP hashes its inline script: keep the script's bytes.
func CLICallback(w http.ResponseWriter, r *http.Request) error { panic("not ported: google") }

// Session is a person signed in to the portal.
type Session struct {
	PersonID     int64
	PersonHandle string
	PersonName   string
	// CSRF is the token the portal's forms carry.
	CSRF string
}

// SessionFrom reads the portal session cookie (myllra_session, or the legacy myller_session).
func (b *Broker) SessionFrom(r *http.Request) (*Session, error) { panic("not ported: google") }
