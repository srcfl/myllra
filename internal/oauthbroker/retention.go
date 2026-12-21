package oauthbroker

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/srcfl/myllra/internal/core"
	"github.com/srcfl/myllra/internal/db"
)

// What the broker keeps of a sign-in once it can never be used again, and for how long. Anyone
// may register a client and start a sign-in, so without this the tables would only grow.
// SPEC.md, "Limits & Security".
const (
	// PurgeEvery is how often the server deletes the rows that can no longer be used.
	PurgeEvery = 10 * time.Minute
	// PurgeBatch is the most rows one delete takes, so that no delete holds its locks for long.
	PurgeBatch = 1000
	// SpentGrace is how long a flow, a pick, a code or a portal session stays after it ran out:
	// one that comes back a little late still hears that it ran out, not that it is unknown.
	SpentGrace = time.Hour
	// FamilyGrace is how long a token family stays once none of its tokens is good any more.
	FamilyGrace = refreshTTL
	// UnusedClientAge is how old a registered client that never got a code gets before it goes.
	UnusedClientAge = 24 * time.Hour
)

const purgeEventSubscriptionsSQL = `delete from mcp_event_subscriptions where id in (
	select id from mcp_event_subscriptions where expires_at < $1
	order by expires_at limit $2 for update skip locked
)`

// Purged counts the rows one Purge deleted, table by table.
type Purged struct {
	Flows, Choices, Codes, Sessions, Tokens, Clients, EventSubscriptions int64
}

// Total is every row Purged counts.
func (p Purged) Total() int64 {
	return p.Flows + p.Choices + p.Codes + p.Sessions + p.Tokens + p.Clients + p.EventSubscriptions
}

// Purge deletes, as of now, what can never be used again:
//
//   - flows (oauth_flows), picks (oauth_agent_choices), codes and portal sessions SpentGrace
//     after they ran out, and codes SpentGrace after they were used;
//   - a token family FamilyGrace after the last of its tokens was revoked or ran out. While any
//     token of a family is good, all of it stays: a rotated refresh token used again revokes the
//     family (token.go), and that must keep working however old the rotated token is;
//   - a registered client UnusedClientAge after it registered when it never got a code, with
//     the flows that name it. A client that got one stays for good.
//
// Each delete takes at most batch rows and commits on its own, and runs again until it takes
// fewer. The audit log is never touched.
func Purge(ctx context.Context, d *db.DB, now time.Time, batch int) (Purged, error) {
	var n Purged
	// The mark goes on before any code or token goes, so a client keeps it.
	if err := markUsedClients(ctx, d.Pool); err != nil {
		return n, err
	}
	spent := now.Add(-SpentGrace)
	for _, step := range []struct {
		sql    string
		cutoff time.Time
		count  *int64
	}{
		{purgeFlowsSQL, spent, &n.Flows},
		{purgeChoicesSQL, spent, &n.Choices},
		{purgeCodesSQL, spent, &n.Codes},
		{purgeSessionsSQL, spent, &n.Sessions},
		{purgeEventSubscriptionsSQL, spent, &n.EventSubscriptions},
		{purgeTokensSQL, now.Add(-FamilyGrace), &n.Tokens},
	} {
		if err := inBatches(ctx, batch, step.count, func() (int64, error) {
			return purgeBatch(ctx, d.Pool, step.sql, step.cutoff, batch)
		}); err != nil {
			return n, err
		}
	}
	err := inBatches(ctx, batch, &n.Clients, func() (clients int64, err error) {
		var flows int64
		err = d.InTx(ctx, func(tx pgx.Tx) error {
			clients, flows, err = purgeUnusedClients(ctx, tx, now.Add(-UnusedClientAge), batch)
			return err
		})
		if err == nil {
			n.Flows += flows
		}
		return clients, err
	})
	return n, err
}

// inBatches runs one batch after another, adding what each took to count, until one takes fewer
// than batch rows or ctx ends.
func inBatches(ctx context.Context, batch int, count *int64, run func() (int64, error)) error {
	for {
		taken, err := run()
		if err != nil {
			return err
		}
		*count += taken
		if taken < int64(batch) {
			return nil
		}
		if err := ctx.Err(); err != nil {
			return err
		}
	}
}

// Purger is the server's worker that runs Purge every PurgeEvery, the first time PurgeEvery
// after the start, until ctx ends. It runs whether Google sign-in is on or not, since sessions
// and tokens outlive a restart with it off. A run that fails is logged, and the next one tries
// again.
func Purger(svc *core.Service) func(context.Context) {
	return func(ctx context.Context) {
		tick := time.NewTicker(PurgeEvery)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
			}
			n, err := Purge(ctx, svc.DB, svc.Now(), PurgeBatch)
			switch {
			case ctx.Err() != nil:
				return
			case err != nil:
				svc.Log.Warn("could not delete the sign-in rows that can no longer be used", "error", err.Error())
			case n.Total() > 0:
				svc.Log.Info("deleted the sign-in rows that can no longer be used",
					"flows", n.Flows, "choices", n.Choices, "codes", n.Codes, "sessions", n.Sessions,
					"tokens", n.Tokens, "clients", n.Clients)
			}
		}
	}
}
