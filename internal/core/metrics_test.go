package core

import (
	"strings"
	"testing"

	"github.com/srcfl/myllra/internal/limits"
)

// The metrics text, byte for byte as ops/admin.rs metrics printed it for these numbers.
const wantMetrics = `# HELP myllra_active_waiters Number of held wait calls.
# TYPE myllra_active_waiters gauge
myllra_active_waiters 3
# HELP myllra_active_streams Number of active SSE streams.
# TYPE myllra_active_streams gauge
myllra_active_streams 2
# HELP myllra_requests_total Total HTTP requests handled.
# TYPE myllra_requests_total counter
myllra_requests_total 1234
# HELP myllra_auth_rate_limited_total Total requests rejected by IP auth-failure rate limit.
# TYPE myllra_auth_rate_limited_total counter
myllra_auth_rate_limited_total 5
# HELP myllra_webhook_deliveries_total Successful outgoing webhook deliveries.
# TYPE myllra_webhook_deliveries_total counter
myllra_webhook_deliveries_total 6
# HELP myllra_webhook_failures_total Failed outgoing webhook deliveries.
# TYPE myllra_webhook_failures_total counter
myllra_webhook_failures_total 7
# HELP myllra_routing_matched_total Direct person-first route matches.
# TYPE myllra_routing_matched_total counter
myllra_routing_matched_total 8
# HELP myllra_routing_fallback_total Person-first routes that fell back to a default bot.
# TYPE myllra_routing_fallback_total counter
myllra_routing_fallback_total 9
# HELP myllra_routing_unroutable_total Person-first routes that could not be resolved.
# TYPE myllra_routing_unroutable_total counter
myllra_routing_unroutable_total 10
# HELP myllra_agent_mgmt_denied_total Agent-management changes refused, by change and reason.
# TYPE myllra_agent_mgmt_denied_total counter
myllra_agent_mgmt_denied_total{action="create",reason="forbidden"} 13
myllra_agent_mgmt_denied_total{action="create",reason="rate_limited"} 0
myllra_agent_mgmt_denied_total{action="describe",reason="forbidden"} 1
myllra_agent_mgmt_denied_total{action="describe",reason="rate_limited"} 3
myllra_agent_mgmt_denied_total{action="mint_key",reason="forbidden"} 4
myllra_agent_mgmt_denied_total{action="mint_key",reason="rate_limited"} 1
myllra_agent_mgmt_denied_total{action="revoke_key",reason="forbidden"} 1
myllra_agent_mgmt_denied_total{action="revoke_key",reason="rate_limited"} 0
# HELP myllra_db_pool_connections Open Postgres pool connections.
# TYPE myllra_db_pool_connections gauge
myllra_db_pool_connections 4
# HELP myllra_db_pool_idle Idle Postgres pool connections.
# TYPE myllra_db_pool_idle gauge
myllra_db_pool_idle 3
`

func TestTheMetricsTextIsTheRustBuilds(t *testing.T) {
	snap := metricsSnapshot{
		activeWaiters:     3,
		activeStreams:     2,
		requests:          1234,
		authRateLimited:   5,
		webhookDeliveries: 6,
		webhookFailures:   7,
		routingMatched:    8,
		routingFallback:   9,
		routingUnroutable: 10,
		denied: []deniedSeries{
			{"create", "forbidden", 13}, {"create", "rate_limited", 0},
			{"describe", "forbidden", 1}, {"describe", "rate_limited", 3},
			{"mint_key", "forbidden", 4}, {"mint_key", "rate_limited", 1},
			{"revoke_key", "forbidden", 1}, {"revoke_key", "rate_limited", 0},
		},
		poolOpen: 4,
		poolIdle: 3,
	}
	if got := snap.text(); got != wantMetrics {
		t.Fatalf("got\n%s\nwant\n%s", got, wantMetrics)
	}
}

func TestEveryRefusedChangeHasASeries(t *testing.T) {
	s := New(Deps{Limits: DefaultLimits()})
	s.Metrics.CountDenied(limits.ChangeMintKey, limits.DenialRateLimited)
	s.Metrics.TotalRequests.Add(2)
	snap := s.metricsSnapshot()
	if len(snap.denied) != 2*len(limits.AgentChanges) {
		t.Fatalf("got %d series", len(snap.denied))
	}
	var labels []string
	for _, d := range snap.denied {
		labels = append(labels, d.action+"/"+d.reason)
		if d.action == "mint_key" && d.reason == "rate_limited" && d.count != 1 {
			t.Fatalf("mint_key/rate_limited is %d", d.count)
		}
	}
	want := "create/forbidden create/rate_limited describe/forbidden describe/rate_limited " +
		"mint_key/forbidden mint_key/rate_limited revoke_key/forbidden revoke_key/rate_limited " +
		"update/forbidden update/rate_limited remove/forbidden remove/rate_limited " +
		"set_default/forbidden set_default/rate_limited rename/forbidden rename/rate_limited"
	if got := strings.Join(labels, " "); got != want {
		t.Fatalf("got %s", got)
	}
	if snap.requests != 2 || snap.poolOpen != 0 {
		t.Fatalf("got %+v", snap)
	}
}
