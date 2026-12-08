package portal

import (
	"net/http"

	"github.com/srcfl/myllra/internal/core"
	"github.com/srcfl/myllra/internal/oauthbroker"
)

// Portal serves the portal routes.
type Portal struct {
	broker *oauthbroker.Broker
	svc    *core.Service
}

// New makes the portal; broker may be nil, and then every route answers as with Google off.
func New(broker *oauthbroker.Broker, svc *core.Service) *Portal { panic("not ported: google") }

// Page is GET /portal.
func (p *Portal) Page(w http.ResponseWriter, r *http.Request) error { panic("not ported: google") }

// Login is GET /portal/login.
func (p *Portal) Login(w http.ResponseWriter, r *http.Request) error { panic("not ported: google") }

// Logout is POST /portal/logout.
func (p *Portal) Logout(w http.ResponseWriter, r *http.Request) error { panic("not ported: google") }

// CreateAgent is POST /portal/agents.
func (p *Portal) CreateAgent(w http.ResponseWriter, r *http.Request) error {
	panic("not ported: google")
}

// UpdateDescription is POST /portal/agents/{handle}/description.
func (p *Portal) UpdateDescription(w http.ResponseWriter, r *http.Request) error {
	panic("not ported: google")
}

// SetDefaultAgent is POST /portal/agents/{handle}/default.
func (p *Portal) SetDefaultAgent(w http.ResponseWriter, r *http.Request) error {
	panic("not ported: google")
}

// CreateKey is POST /portal/agents/{handle}/keys.
func (p *Portal) CreateKey(w http.ResponseWriter, r *http.Request) error {
	panic("not ported: google")
}

// RemoveAgent is POST /portal/agents/{handle}/remove.
func (p *Portal) RemoveAgent(w http.ResponseWriter, r *http.Request) error {
	panic("not ported: google")
}

// AckAsk is POST /portal/asks/{id}/ack.
func (p *Portal) AckAsk(w http.ResponseWriter, r *http.Request) error { panic("not ported: google") }

// SetNotify is POST /portal/notify.
func (p *Portal) SetNotify(w http.ResponseWriter, r *http.Request) error {
	panic("not ported: google")
}
