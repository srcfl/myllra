package server

import (
	"context"
	"log/slog"
	"net/netip"

	"github.com/srcfl/myllra/internal/api"
)

// FromLookup reads the configuration from the environment (every MYLLRA_ name also under its
// MYLLER_ name), with the Rust build's error texts.
func FromLookup(get api.Lookup) (Config, error) { panic("not ported: platform") }

// Check refuses a configuration the server cannot run with.
func (c *Config) Check() error { panic("not ported: platform") }

// String shows the configuration with every secret hidden.
func (c Config) String() string { panic("not ported: platform") }

// Running is a server that is listening.
type Running struct {
	// Addr is the address it really listens on.
	Addr netip.AddrPort
}

// Start runs the migrations, then listens. It returns once the socket is bound.
func Start(ctx context.Context, cfg Config, log *slog.Logger) (*Running, error) {
	panic("not ported: platform")
}

// Shutdown stops taking requests, lets the ones in flight finish (8 s, then cuts them off),
// answers held waits at once, stops the workers and closes the pool. Done within 10 seconds.
func (r *Running) Shutdown(ctx context.Context) { panic("not ported: platform") }

// Serve is myllra serve: logging from LOG_LEVEL, the configuration from the environment, Start,
// then wait for SIGINT or SIGTERM and Shutdown.
func Serve(ctx context.Context, get api.Lookup) error { panic("not ported: platform") }

// Migrate is myllra migrate: the migrations against DATABASE_URL, then exit.
func Migrate(ctx context.Context, get api.Lookup) error { panic("not ported: platform") }
