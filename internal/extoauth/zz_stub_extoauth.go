package extoauth

import (
	"context"
	"time"

	"github.com/srcfl/myllra/internal/core"
)

// DefaultMaxTokenAge is MYLLRA_OAUTH_MAX_TOKEN_AGE_SECS when unset.
const DefaultMaxTokenAge = 3600 * time.Second

// Config is the validator's settings. Secrets print as [hidden].
type Config struct {
	Issuer           string
	JWKSURL          *string
	IntrospectionURL *string
	ClientID         *string
	ClientSecret     *string
	// Audience is the expected aud / RFC 8707 resource; <public url>/mcp when unset.
	Audience       string
	MaxTokenAge    time.Duration
	PublicURL      string
	AllowedDomains []string
}

// ProtectedResourceMetadata is the RFC 9728 document at /.well-known/oauth-protected-resource.
type ProtectedResourceMetadata struct {
	Resource               string   `json:"resource"`
	AuthorizationServers   []string `json:"authorization_servers"`
	ScopesSupported        []string `json:"scopes_supported"`
	BearerMethodsSupported []string `json:"bearer_methods_supported"`
}

// Validator checks external tokens.
type Validator struct {
	cfg Config
	svc *core.Service
}

// New makes a Validator.
func New(cfg Config, svc *core.Service) (*Validator, error) { panic("not ported: extoauth") }

// Metadata is the protected resource metadata.
func (v *Validator) Metadata() ProtectedResourceMetadata { panic("not ported: extoauth") }

// ResourceMetadataURL is the address of Metadata, for WWW-Authenticate.
func (v *Validator) ResourceMetadataURL() string { panic("not ported: extoauth") }

// Authenticate turns a token into the caller: the person's agent named by agentHeader, else
// their default, provisioned when new.
func (v *Validator) Authenticate(ctx context.Context, token string, agentHeader *string, session string) (*core.Caller, error) {
	panic("not ported: extoauth")
}

// SupportedScopes are the scopes a token may carry.
func SupportedScopes() []string { panic("not ported: extoauth") }

// EmailDomain is the lower-case domain of an address.
func EmailDomain(email string) (string, bool) { panic("not ported: extoauth") }

// CheckEmailDomain refuses an address outside allowed (when allowed is not empty).
func CheckEmailDomain(email string, allowed []string) error { panic("not ported: extoauth") }
