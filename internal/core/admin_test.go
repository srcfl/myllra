package core

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/srcfl/myllra/internal/api"
)

func TestTheSessionLimitIsOneToAThousand(t *testing.T) {
	// No database: the limit is checked first.
	for _, limit := range []uint32{0, 1001} {
		_, err := (&Service{}).AdminSessions(context.Background(), Admin{}, api.AdminSessionsQuery{Limit: &limit})
		if e := apiError(t, err); e.Status != http.StatusBadRequest || e.Message != "limit must be 1 to 1000." {
			t.Fatalf("limit %d: got %d %q", limit, e.Status, e.Message)
		}
	}
}

func TestAMergeIntoThemselvesIsRefused(t *testing.T) {
	defer skipWhileStubbed(t)
	_, err := (&Service{}).AdminMergePerson(context.Background(), Admin{}, "ann", api.MergePersonRequest{Into: "ann"})
	if e := apiError(t, err); e.Status != http.StatusBadRequest || e.Message != "A person cannot be merged into themselves." {
		t.Fatalf("got %d %q", e.Status, e.Message)
	}
}

func TestTheAdminGivesDefaultScopesAndAPartnerAgentTheMinimalOnes(t *testing.T) {
	hour := time.Now().Add(time.Hour)
	host, err := adminAgentScopes(api.CreateAgentRequest{}, false)
	if err != nil || strings.Join(host, ",") != "read,write,hooks,channels" {
		t.Fatalf("host: got %v, %v", host, err)
	}
	host[0] = "changed"
	if DefaultScopes[0] != "read" {
		t.Fatal("the defaults were shared, not copied")
	}
	// The admin may give any known scope, duplicates and all.
	named, err := adminAgentScopes(api.CreateAgentRequest{Scopes: &[]string{"agents", "read", "read"}}, false)
	if err != nil || strings.Join(named, ",") != "agents,read,read" {
		t.Fatalf("named: got %v, %v", named, err)
	}

	partner, err := adminAgentScopes(api.CreateAgentRequest{ExpiresAt: &hour}, true)
	if err != nil || strings.Join(partner, ",") != "read,write" {
		t.Fatalf("partner: got %v, %v", partner, err)
	}
	_, err = adminAgentScopes(api.CreateAgentRequest{}, true)
	if e := apiError(t, err); e.Message != "Partner agents must have expires_at set in the future." {
		t.Fatalf("got %q", e.Message)
	}
	_, err = adminAgentScopes(api.CreateAgentRequest{ExpiresAt: &hour, Scopes: &[]string{"read", "hooks"}}, true)
	if e := apiError(t, err); e.Status != http.StatusBadRequest ||
		e.Message != `Partner agents may only hold minimal scopes (read, write); "hooks" is not allowed.` {
		t.Fatalf("got %q", e.Message)
	}
}
