// Command myllra-web serves Myllra's web app and stands between it and a Myllra server.
// pwa/README.md says how to set it up.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/srcfl/myllra/internal/version"
	"github.com/srcfl/myllra/pwa/gateway"
	"github.com/srcfl/myllra/pwa/push"
	"github.com/srcfl/myllra/pwa/web"
)

const usage = `myllra-web serves Myllra's web app.

  myllra-web serve      serve, with the settings in pwa/README.md; so does no command at all
  myllra-web vapid      make a key pair for notifications
  myllra-web version    show the version
`

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Args[1:], os.Getenv, os.Stdout, os.Stderr); err != nil {
		fmt.Fprintln(os.Stderr, "myllra-web:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string, env func(string) string, out, logs io.Writer) error {
	switch {
	case len(args) == 0, args[0] == "serve":
		return serve(ctx, env, logs)
	case args[0] == "version":
		_, err := fmt.Fprintln(out, "myllra-web", version.Version)
		return err
	case args[0] == "vapid":
		private, public, err := push.NewVapidKey()
		if err != nil {
			return err
		}
		_, err = fmt.Fprintf(out, "Keep the private key secret, and keep it: with another one every device must turn notifications on again.\n\n"+
			"MYLLRA_WEB_VAPID_PRIVATE_KEY=%s\n\nThe public key, which the gateway works out by itself: %s\n", private, public)
		return err
	case args[0] == "help", args[0] == "-h", args[0] == "--help":
		_, err := fmt.Fprint(out, usage)
		return err
	}
	return errors.New("unknown command; myllra-web help lists them")
}

func serve(ctx context.Context, env func(string) string, logs io.Writer) error {
	cfg, err := gateway.FromEnv(env)
	if err != nil {
		return err
	}
	cfg.Log = slog.New(slog.NewJSONHandler(logs, nil))
	if app, ok := web.Built(); ok {
		cfg.App = app
	}
	handler, err := gateway.New(cfg)
	if err != nil {
		return err
	}
	l, err := net.Listen("tcp", cfg.Listen)
	if err != nil {
		return err
	}
	// The feeds end with this context, so that a stop does not wait for them.
	feeds, end := context.WithCancel(context.Background())
	defer end()
	srv := &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       2 * time.Minute,
		MaxHeaderBytes:    32 << 10,
		BaseContext:       func(net.Listener) context.Context { return feeds },
		ErrorLog:          slog.NewLogLogger(cfg.Log.Handler(), slog.LevelWarn),
	}
	cfg.Log.Info("myllra-web is up", "address", l.Addr().String(), "public_url", cfg.Public, "upstream", cfg.Upstream,
		"app", cfg.App != nil, "push", cfg.Push != nil, "key_login", cfg.KeyLogin, "version", version.Version)
	done := make(chan error, 1)
	go func() { done <- srv.Serve(l) }()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
	}
	end()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return srv.Shutdown(ctx)
}
