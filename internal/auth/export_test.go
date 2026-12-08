package auth

import (
	"net/netip"

	"github.com/srcfl/myllra/internal/core"
)

// NewWithCounter is New with the failure counter passed in, for the tests outside the package.
func NewWithCounter(svc *core.Service, cfg Config, failures interface {
	Hit(netip.Addr) (uint64, bool)
}) *Authenticator {
	return newAuthenticator(svc, cfg, failures)
}
