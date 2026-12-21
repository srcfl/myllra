package oauthbroker

import (
	"context"
	"errors"
	"net/url"
	"strings"

	"github.com/srcfl/myllra/internal/db"
)

// CheckManagedClient accepts an opt-in public client with one exact HTTPS redirect.
// This is explicit configuration, not fallback registration for arbitrary IDs.
func CheckManagedClient(id, redirect string) error {
	if id == "" && redirect == "" {
		return nil
	}
	if id == "" || redirect == "" {
		return errors.New("set both MYLLRA_MANAGED_OAUTH_CLIENT_ID and MYLLRA_MANAGED_OAUTH_REDIRECT_URI")
	}
	if strings.TrimSpace(id) != id {
		return errors.New("managed OAuth client ID cannot have leading or trailing whitespace")
	}
	if err := cleanText(id, 128, "managed client ID", "invalid_client"); err != nil {
		return err
	}
	if err := validateRedirectURI(redirect); err != nil {
		return err
	}
	u, err := url.Parse(redirect)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" {
		return errors.New("managed OAuth redirect must be absolute HTTPS")
	}
	return nil
}

func (b *Broker) authorizeClient(ctx context.Context, id, redirect string) ([]string, bool, error) {
	if id != b.cfg.ManagedClientID {
		return clientRedirectURIs(ctx, b.db().Pool, id)
	}
	expected := b.cfg.ManagedRedirectURI
	if redirect != expected {
		// Avoid binding or modifying the database on a wrong callback.
		return []string{expected}, true, nil
	}
	tag, err := b.db().Pool.Exec(ctx, `
		insert into oauth_clients (client_id, client_name, redirect_uris, managed)
		values ($1, 'Managed MCP client', jsonb_build_array($2::text), true)
		on conflict (client_id) do update set managed = true
		where oauth_clients.redirect_uris = excluded.redirect_uris`, id, expected)
	if err != nil {
		return nil, false, err
	}
	if tag.RowsAffected() != 1 {
		return nil, false, badRequest("invalid_client", "Managed client ID conflicts with a different registered redirect.")
	}
	return []string{expected}, true, nil
}

func (b *Broker) ensureClientEnabled(ctx context.Context, q db.Querier, id, redirect string) error {
	var managed bool
	if err := q.QueryRow(ctx, "select managed from oauth_clients where client_id = $1", id).Scan(&managed); err != nil {
		return err
	}
	if managed && (id != b.cfg.ManagedClientID || (redirect != "" && redirect != b.cfg.ManagedRedirectURI)) {
		return badRequest("invalid_grant", "Managed client is no longer configured for this grant.")
	}
	return nil
}
