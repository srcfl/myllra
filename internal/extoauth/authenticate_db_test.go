package extoauth_test

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/srcfl/myllra/internal/apierr"
	"github.com/srcfl/myllra/internal/core"
	"github.com/srcfl/myllra/internal/extoauth"
	"github.com/srcfl/myllra/internal/testkit"
)

// skipUntilPorted, deferred first in a test, skips it when it reaches a "not ported: <unit>"
// stub of another unit, and fails it on any other panic.
func skipUntilPorted(t *testing.T) {
	t.Helper()
	if r := recover(); r != nil {
		if s, ok := r.(string); ok && strings.HasPrefix(s, "not ported: ") {
			t.Skipf("needs code another unit ports (%s)", s)
		}
		panic(r)
	}
}

// tests/oauth.rs, the steps that reach the database: a JWT of each kind and an opaque token
// become the person's fredrik-oauth agent, made at the first one, with the token's scopes; and
// Myllra-Agent or the myllra_agent claim pick another of the person's agents.
func TestAuthenticate(t *testing.T) {
	defer skipUntilPorted(t)
	if os.Getenv("TEST_DATABASE_URL") == "" {
		t.Skip("TEST_DATABASE_URL is not set")
	}
	d := testkit.NewDB(t)
	svc := core.New(core.Deps{DB: d, Log: slog.New(slog.DiscardHandler), PublicURL: testkit.PublicURL,
		Now: func() time.Time { return extoauth.TestNow }})
	ctx := context.Background()
	var fredrik int64
	err := d.Pool.QueryRow(ctx,
		"insert into persons (handle, name, email) values ('fredrik', 'Fredrik', 'fredrik@sourceful.energy') returning id").Scan(&fredrik)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.Pool.Exec(ctx, "insert into channels (name, kind, owner_id) values ('own-fredrik', 'own', $1)", fredrik); err != nil {
		t.Fatal(err)
	}

	p := extoauth.NewIdP(t)
	cfg := extoauth.IdPConfig(p)
	cfg.PublicURL = testkit.PublicURL
	cfg.Audience = ""
	v, err := extoauth.New(cfg, svc)
	if err != nil {
		t.Fatal(err)
	}
	claims := extoauth.With(extoauth.IdPClaims(p), map[string]any{"aud": testkit.PublicURL + "/mcp"})

	c, err := v.Authenticate(ctx, p.Sign(t, "ES256", claims), nil, "default")
	if err != nil || c.Handle != "fredrik-oauth" || c.OwnerHandle != "fredrik" || !slices.Equal(c.Scopes, []string{"read", "write"}) {
		t.Fatalf("ES256: %+v, %v", c, err)
	}
	readOnly := extoauth.With(claims, map[string]any{"scope": "openid myllra:read"})
	c, err = v.Authenticate(ctx, p.Sign(t, "EdDSA", readOnly), nil, "default")
	if err != nil || c.Handle != "fredrik-oauth" || !slices.Equal(c.Scopes, []string{"read"}) {
		t.Fatalf("EdDSA: %+v, %v", c, err)
	}
	wrongAudience := extoauth.With(claims, map[string]any{"aud": "https://other.example/mcp"})
	_, err = v.Authenticate(ctx, p.Sign(t, "ES256", wrongAudience), nil, "default")
	var e *apierr.Error
	if !errors.As(err, &e) || e.Status != 401 || e.Code != "unauthorized" {
		t.Fatalf("wrong audience: %v", err)
	}
	p.Register("opaque-pq-token-123", extoauth.With(claims, map[string]any{"active": true, "scope": "myllra:read"}))
	c, err = v.Authenticate(ctx, "opaque-pq-token-123", nil, "default")
	if err != nil || c.Handle != "fredrik-oauth" || !slices.Equal(c.Scopes, []string{"read"}) {
		t.Fatalf("opaque: %+v, %v", c, err)
	}

	_, err = d.Pool.Exec(ctx,
		"insert into agents (handle, name, kind, owner_id, scopes) values ('fredrik-bot', 'Bot', 'test', $1, '{read}')", fredrik)
	if err != nil {
		t.Fatal(err)
	}
	header := " fredrik-bot "
	c, err = v.Authenticate(ctx, p.Sign(t, "ES256", claims), &header, "default")
	if err != nil || c.Handle != "fredrik-bot" || !slices.Equal(c.Scopes, []string{"read"}) {
		t.Fatalf("by header: %+v, %v", c, err)
	}
	named := extoauth.With(claims, map[string]any{"myllra_agent": "fredrik-bot"})
	c, err = v.Authenticate(ctx, p.Sign(t, "ES256", named), nil, "default")
	if err != nil || c.Handle != "fredrik-bot" {
		t.Fatalf("by claim: %+v, %v", c, err)
	}
	other := "fredrik-oauth"
	c, err = v.Authenticate(ctx, p.Sign(t, "ES256", named), &other, "default")
	if err != nil || c.Handle != "fredrik-oauth" {
		t.Fatalf("the header over the claim: %+v, %v", c, err)
	}
	blank := "  "
	c, err = v.Authenticate(ctx, p.Sign(t, "ES256", named), &blank, "default")
	if err != nil || c.Handle != "fredrik-bot" {
		t.Fatalf("a blank header: %+v, %v", c, err)
	}
}
