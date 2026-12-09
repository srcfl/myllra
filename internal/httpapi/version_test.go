package httpapi

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/core"
	"github.com/srcfl/myllra/internal/version"
)

// Every answer, a refusal and a page included, says the newest release, the oldest supported
// one and, when the server knows it, its address.
func TestEveryAnswerTellsClientsTheirVersion(t *testing.T) {
	s := testSurface(t, nil)
	s.svc.Clients = &core.ClientPolicy{Min: "0.5.0", Pinned: "9.1.0", Canonical: "https://myllra.example"}
	srv := serveSurface(t, s)
	for _, path := range []string{"/healthz", "/", "/api/v1/version", "/api/v1/who", "/no-such-page"} {
		resp, err := http.Get(srv.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		for name, want := range map[string]string{
			api.ClientLatestHeader:  "9.1.0",
			api.ClientMinHeader:     "0.5.0",
			api.CanonicalURLHeader:  "https://myllra.example",
			api.ServerVersionHeader: version.Version,
		} {
			if got := resp.Header.Get(name); got != want {
				t.Errorf("%s %d: %s is %q, want %q", path, resp.StatusCode, name, got, want)
			}
		}
	}
}

// Without settings the newest release is this build, the oldest supported is the first myllra,
// and the server names no address.
func TestTheDefaultsNameNoAddress(t *testing.T) {
	srv := serveSurface(t, testSurface(t, nil))
	resp, err := http.Get(srv.URL + "/api/v1/version")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d", resp.StatusCode)
	}
	if v := resp.Header.Values(api.CanonicalURLHeader); len(v) != 0 {
		t.Errorf("named an address: %q", v)
	}
	if got := resp.Header.Get(api.ClientLatestHeader); got != version.Version {
		t.Errorf("latest %q", got)
	}
	var info map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&info); err != nil {
		t.Fatal(err)
	}
	want := map[string]any{"server": version.Version, "latest": version.Version, "min": core.DefaultMinClient,
		"canonical_url": nil, "command": "myllra update"}
	if len(info) != len(want) {
		t.Errorf("got %v, want %v", info, want)
	}
	for k, v := range want {
		if info[k] != v {
			t.Errorf("%s is %v, want %v", k, info[k], v)
		}
	}
}

// GET /api/v1/version needs no key and says what the policy says.
func TestVersionNeedsNoKey(t *testing.T) {
	s := testSurface(t, nil)
	s.svc.Clients = &core.ClientPolicy{Pinned: "9.1.0", Canonical: "https://myllra.example"}
	srv := serveSurface(t, s)
	resp, err := http.Get(srv.URL + "/api/v1/version")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var info api.VersionInfo
	if err := json.NewDecoder(resp.Body).Decode(&info); err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK || info.Server != version.Version || info.Latest != "9.1.0" ||
		info.Min != core.DefaultMinClient || info.CanonicalURL == nil || *info.CanonicalURL != "https://myllra.example" ||
		info.Command != "myllra update" {
		t.Fatalf("%d %+v", resp.StatusCode, info)
	}
	if got := resp.Header.Get("Cache-Control"); got != "no-store" {
		t.Errorf("cache-control %q", got)
	}
}
