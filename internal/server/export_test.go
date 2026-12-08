package server

import (
	"context"
	"crypto/tls"
	"log/slog"
	"net"
	"net/http"

	"github.com/srcfl/myllra/internal/core"
)

// StartWith is Start with the HTTP surface and the workers made by build instead of the real
// transports, for tests of the platform alone.
func StartWith(ctx context.Context, cfg Config, log *slog.Logger,
	build func(Config, core.Deps) (http.Handler, []func(context.Context), error)) (*Running, error) {
	return start(ctx, cfg, log, func(cfg Config, deps core.Deps) (app, error) {
		handler, workers, err := build(cfg, deps)
		return app{handler: handler, workers: workers}, err
	})
}

// NewTLSListener is the listener that does the TLS handshakes.
func NewTLSListener(inner net.Listener, config *tls.Config, log *slog.Logger) net.Listener {
	return newTLSListener(inner, config, log)
}
