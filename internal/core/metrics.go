package core

import (
	"strconv"
	"strings"

	"github.com/srcfl/myllra/internal/limits"
)

// GET /api/v1/admin/metrics, in Prometheus' text exposition format (version 0.0.4). The names,
// the HELP and TYPE lines and their order are what dashboards and alerts were written against:
// keep them as they are.

// metricsSnapshot is what the metrics say, read at one moment.
type metricsSnapshot struct {
	activeWaiters     int64
	activeStreams     int
	requests          uint64
	authRateLimited   uint64
	webhookDeliveries uint64
	webhookFailures   uint64
	routingMatched    uint64
	routingFallback   uint64
	routingUnroutable uint64
	// denied is myllra_agent_mgmt_denied_total, one series per change and reason, in the order
	// of the changes and then of the reasons.
	denied   []deniedSeries
	poolOpen int64
	poolIdle int64
}

// deniedSeries is one series of myllra_agent_mgmt_denied_total.
type deniedSeries struct {
	action, reason string
	count          uint64
}

// metricChanges and metricDenials are every change and every reason, in the Rust enums' order, which
// is the order the series are printed in.
var (
	metricChanges = []limits.AgentChange{limits.ChangeCreate, limits.ChangeDescribe, limits.ChangeMintKey, limits.ChangeRevokeKey}
	metricDenials = []limits.Denial{limits.DenialForbidden, limits.DenialRateLimited}
)

// AdminMetrics is GET /api/v1/admin/metrics: the Prometheus text.
func (s *Service) AdminMetrics(_ Admin) string {
	return s.metricsSnapshot().text()
}

func (s *Service) metricsSnapshot() metricsSnapshot {
	m := s.Metrics
	snap := metricsSnapshot{
		activeWaiters:     m.ActiveWaiters.Load(),
		requests:          m.TotalRequests.Load(),
		authRateLimited:   m.AuthRateLimited.Load(),
		webhookDeliveries: m.WebhookDeliveries.Load(),
		webhookFailures:   m.WebhookFailures.Load(),
		routingMatched:    m.RoutingMatched.Load(),
		routingFallback:   m.RoutingFallback.Load(),
		routingUnroutable: m.RoutingUnroutable.Load(),
	}
	if s.Limits != nil && s.Limits.Streams != nil {
		snap.activeStreams = s.Limits.Streams.TotalActive()
	}
	for _, change := range metricChanges {
		for _, denial := range metricDenials {
			snap.denied = append(snap.denied, deniedSeries{
				action: change.Label(),
				reason: denial.Label(),
				count:  m.Denied(change, denial),
			})
		}
	}
	if s.DB != nil && s.DB.Pool != nil {
		stat := s.DB.Pool.Stat()
		snap.poolOpen = int64(stat.TotalConns())
		snap.poolIdle = int64(stat.IdleConns())
	}
	return snap
}

// text prints the snapshot as the Rust build did, byte for byte.
func (m metricsSnapshot) text() string {
	var b strings.Builder
	metric := func(name, help, kind, value string) {
		b.WriteString("# HELP " + name + " " + help + "\n")
		b.WriteString("# TYPE " + name + " " + kind + "\n")
		b.WriteString(name + " " + value + "\n")
	}
	u := func(n uint64) string { return strconv.FormatUint(n, 10) }
	i := func(n int64) string { return strconv.FormatInt(n, 10) }

	metric("myllra_active_waiters", "Number of held wait calls.", "gauge", i(m.activeWaiters))
	metric("myllra_active_streams", "Number of active SSE streams.", "gauge", strconv.Itoa(m.activeStreams))
	metric("myllra_requests_total", "Total HTTP requests handled.", "counter", u(m.requests))
	metric("myllra_auth_rate_limited_total", "Total requests rejected by IP auth-failure rate limit.", "counter", u(m.authRateLimited))
	metric("myllra_webhook_deliveries_total", "Successful outgoing webhook deliveries.", "counter", u(m.webhookDeliveries))
	metric("myllra_webhook_failures_total", "Failed outgoing webhook deliveries.", "counter", u(m.webhookFailures))
	metric("myllra_routing_matched_total", "Direct person-first route matches.", "counter", u(m.routingMatched))
	metric("myllra_routing_fallback_total", "Person-first routes that fell back to a default bot.", "counter", u(m.routingFallback))
	metric("myllra_routing_unroutable_total", "Person-first routes that could not be resolved.", "counter", u(m.routingUnroutable))

	b.WriteString("# HELP myllra_agent_mgmt_denied_total Agent-management changes refused, by change and reason.\n")
	b.WriteString("# TYPE myllra_agent_mgmt_denied_total counter\n")
	for _, d := range m.denied {
		b.WriteString(`myllra_agent_mgmt_denied_total{action="` + d.action + `",reason="` + d.reason + `"} ` + u(d.count) + "\n")
	}

	metric("myllra_db_pool_connections", "Open Postgres pool connections.", "gauge", i(m.poolOpen))
	metric("myllra_db_pool_idle", "Idle Postgres pool connections.", "gauge", i(m.poolIdle))
	return b.String()
}
