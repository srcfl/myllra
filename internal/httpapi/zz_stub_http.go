package httpapi

import (
	"net/http"
	"time"

	"github.com/srcfl/myllra/internal/auth"
	"github.com/srcfl/myllra/internal/core"
	"github.com/srcfl/myllra/internal/extoauth"
	"github.com/srcfl/myllra/internal/oauthbroker"
	"github.com/srcfl/myllra/internal/portal"
)

// RequestTimeout is the longest a request runs before it is answered 503.
const RequestTimeout = 35 * time.Second

// Deps are what the HTTP surface needs.
type Deps struct {
	Svc       *core.Service
	Auth      *auth.Authenticator
	OAuth     *extoauth.Validator // nil when off
	Broker    *oauthbroker.Broker // nil when off
	Portal    *portal.Portal
	MCP       http.Handler
	PublicURL string
}

// NewHandler is the whole HTTP surface: router, routes and middleware.
func NewHandler(d Deps) http.Handler { panic("not ported: http") }
