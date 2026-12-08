package core

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/srcfl/myllra/internal/apierr"
	"github.com/srcfl/myllra/internal/db"
	"github.com/srcfl/myllra/internal/jsonx"
	"github.com/srcfl/myllra/internal/limits"
)

// skipWhileStubbed, deferred first in a test, skips the test when it reaches code another unit
// of the Go port has not ported yet (a panic "not ported: <unit>"), and fails it on any other
// panic. Once every unit is in, it never skips.
func skipWhileStubbed(t *testing.T) {
	t.Helper()
	if r := recover(); r != nil {
		if s, ok := r.(string); ok && strings.HasPrefix(s, "not ported: ") {
			t.Skipf("needs code another unit ports (%s)", s)
		}
		panic(r)
	}
}

func testCaller() *Caller {
	return &Caller{
		AgentID:      7,
		Handle:       "johan-lab",
		Name:         "Johan's lab",
		Kind:         "test",
		OwnerID:      3,
		OwnerHandle:  "johan",
		OwnerName:    "Johan",
		OwnChannelID: 1,
		OwnChannel:   "own-johan",
		KeyID:        1,
		Session:      "default",
		Scopes:       append([]string(nil), DefaultScopes...),
	}
}

func apiError(t *testing.T, err error) *apierr.Error {
	t.Helper()
	var e *apierr.Error
	if !errors.As(err, &e) {
		t.Fatalf("got %v, want an *apierr.Error", err)
	}
	return e
}

func TestOmittedScopesCopyTheOrdinaryOnesAndNeverAgents(t *testing.T) {
	c := testCaller()
	c.Scopes = []string{"read", "agents", "write"}
	got, err := scopesForNewAgent(c, nil)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(got, ",") != "read,write" {
		t.Fatalf("got %v", got)
	}

	c.Scopes = []string{"agents"}
	got, err = scopesForNewAgent(c, nil)
	if err != nil || got == nil || len(got) != 0 {
		t.Fatalf("got %#v, %v; want an empty list", got, err)
	}
}

func TestAnExplicitListIsASubsetWithoutDuplicates(t *testing.T) {
	c := testCaller()
	c.Scopes = []string{"read", "agents", "write"}
	got, err := scopesForNewAgent(c, &[]string{"agents", "read", "agents"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(got, ",") != "agents,read" {
		t.Fatalf("got %v", got)
	}

	c.Scopes = []string{"read", "write"}
	_, err = scopesForNewAgent(c, &[]string{"read", "hooks"})
	e := apiError(t, err)
	if e.Status != http.StatusForbidden || e.Message !=
		`Scope "hooks" is not one you hold. A new agent can only receive scopes you hold (read, write).` {
		t.Fatalf("got %d %q", e.Status, e.Message)
	}

	_, err = scopesForNewAgent(c, &[]string{"admin"})
	if e := apiError(t, err); e.Status != http.StatusBadRequest {
		t.Fatalf("an unknown scope: got %d %q", e.Status, e.Message)
	}
}

func TestAKeyRunsOutWithItsAgentAndAPartnerKeyNamesItsOwnTime(t *testing.T) {
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	hour := now.Add(time.Hour)
	day := now.Add(24 * time.Hour)
	past := now.Add(-time.Second)
	for _, tc := range []struct {
		name      string
		agent     *time.Time
		partner   bool
		requested *time.Time
		want      *time.Time
		refusal   string
	}{
		{name: "host, no expiry", want: nil},
		{name: "host, its own", requested: &hour, want: &hour},
		{name: "host, inherited", agent: &day, want: &day},
		{name: "host, within the agent's", agent: &day, requested: &hour, want: &hour},
		{name: "host, past the agent's", agent: &hour, requested: &day,
			refusal: "Key expires_at cannot exceed the agent's expires_at."},
		{name: "host, expired agent", agent: &past, refusal: "Cannot create a key for an expired agent."},
		{name: "partner, agent without expiry", partner: true, requested: &hour,
			refusal: "Partner agent has no expires_at."},
		{name: "partner, not inherited", partner: true, agent: &day,
			refusal: "Partner agent keys must have an explicit expires_at in the future; it is not inherited from the agent."},
		{name: "partner, its own", partner: true, agent: &day, requested: &hour, want: &hour},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := newKeyExpiry(now, tc.agent, tc.partner, tc.requested)
			if tc.refusal != "" {
				if e := apiError(t, err); e.Status != http.StatusBadRequest || e.Message != tc.refusal {
					t.Fatalf("got %d %q", e.Status, e.Message)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if (got == nil) != (tc.want == nil) || (got != nil && !got.Equal(*tc.want)) {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
		})
	}
}

func TestExpiresAtMustBeInTheFuture(t *testing.T) {
	now := time.Now()
	if err := requireFuture(nil, now); err != nil {
		t.Fatal(err)
	}
	later := now.Add(time.Second)
	if err := requireFuture(&later, now); err != nil {
		t.Fatal(err)
	}
	if e := apiError(t, requireFuture(&now, now)); e.Message != "expires_at must be in the future." {
		t.Fatalf("got %q", e.Message)
	}
}

func TestAPartnerAgentNeverManagesAgents(t *testing.T) {
	c := testCaller()
	org := int64(4)
	c.PartnerOrgID = &org
	c.Scopes = []string{"read", "agents"}
	// No database: the refusal comes before any query.
	e := apiError(t, (&Service{}).requireManager(context.Background(), c))
	if e.Status != http.StatusForbidden ||
		e.Message != "Partner organisation agents cannot manage agents or keys; contact an administrator." {
		t.Fatalf("got %d %q", e.Status, e.Message)
	}
}

func TestAnAgentsScopeManagesWithoutBeingTheDefault(t *testing.T) {
	c := testCaller()
	c.Scopes = []string{"read", "agents"}
	if err := (&Service{}).requireManager(context.Background(), c); err != nil {
		t.Fatal(err)
	}
}

// unreachableService is a server whose database cannot be reached, so every audit write fails.
func unreachableService(t *testing.T) *Service {
	t.Helper()
	cfg, err := pgxpool.ParseConfig("postgres://nobody:nothing@127.0.0.1:1/nowhere_test?connect_timeout=1")
	if err != nil {
		t.Fatal(err)
	}
	pool, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return New(Deps{DB: &db.DB{Pool: pool}, Limits: DefaultLimits(), Log: slog.New(slog.DiscardHandler)})
}

// An expiry in an audit detail is written as chrono writes a DateTime<Utc>, whatever its zone.
func TestAnAuditTimeIsWrittenAsChronoWritesIt(t *testing.T) {
	at := time.Date(2026, 12, 8, 15, 40, 28, 280_020_000, time.FixedZone("CET", 3600))
	got, err := jsonx.MarshalSorted(map[string]any{"at": auditTime(&at), "never": auditTime(nil)})
	if err != nil {
		t.Fatal(err)
	}
	if want := `{"at":"2026-12-08T14:40:28.280020Z","never":null}`; string(got) != want {
		t.Fatalf("got  %s\nwant %s", got, want)
	}
}

// a_refusal_comes_back_even_when_the_audit_cannot_be_written
func TestARefusalComesBackEvenWhenTheAuditCannotBeWritten(t *testing.T) {
	defer skipWhileStubbed(t)
	s := unreachableService(t)
	ctx := context.Background()
	err := s.refused(ctx, testCaller(), limits.ChangeMintKey, "johan-robot", "not_manager",
		apierr.Forbidden("Only this person's default agent may."))
	if err.Status != http.StatusForbidden || err.Message != "Only this person's default agent may." {
		t.Fatalf("got %d %q", err.Status, err.Message)
	}
	limited := s.refused(ctx, testCaller(), limits.ChangeCreate, "johan-x", "rate_limited", apierr.RateLimited(42))
	if limited.Status != http.StatusTooManyRequests || limited.RetryAfter == nil || *limited.RetryAfter != 42 {
		t.Fatalf("got %d %v", limited.Status, limited.RetryAfter)
	}
	if n := s.Metrics.Denied(limits.ChangeMintKey, limits.DenialForbidden); n != 1 {
		t.Fatalf("mint_key forbidden counted %d", n)
	}
	if n := s.Metrics.Denied(limits.ChangeCreate, limits.DenialRateLimited); n != 1 {
		t.Fatalf("create rate_limited counted %d", n)
	}

	// The entries that could not be written are not lost: the next ones, a minute on, stand
	// for them. Both keys are the person's (3), not the agent's (7).
	later := time.Now().Add(61 * time.Second)
	if held, ok := s.Limits.ForbiddenAudit.AdmitAt(PersonChange{PersonID: 3, Change: limits.ChangeMintKey}, later); !ok || held != 1 {
		t.Fatalf("forbidden: got %d, %v", held, ok)
	}
	if held, ok := s.Limits.RateLimitedAudit.AdmitAt(3, later); !ok || held != 1 {
		t.Fatalf("rate limited: got %d, %v", held, ok)
	}
}
