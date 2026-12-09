package server

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/srcfl/myllra/internal/core"
)

func TestNewestRelease(t *testing.T) {
	for _, c := range []struct {
		name, body, want, fails string
		status                  int
	}{
		{"a release", `{"tag_name":"v0.13.0","draft":false,"prerelease":false,"body":"notes"}`, "0.13.0", "", 200},
		{"no v", `{"tag_name":"0.13.0"}`, "0.13.0", "", 200},
		{"a draft", `{"tag_name":"v0.14.0","draft":true}`, "", "draft", 200},
		{"a pre-release", `{"tag_name":"v0.14.0","prerelease":true}`, "", "pre-release", 200},
		{"a pre-release tag", `{"tag_name":"v0.14.0-rc.1"}`, "", "not a version", 200},
		{"not a version", `{"tag_name":"nightly"}`, "", "not a version", 200},
		{"not a release", `<html>`, "", "no release", 200},
		{"rate limited", `{"message":"API rate limit exceeded"}`, "", "answered 403", 403},
	} {
		t.Run(c.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if !strings.HasPrefix(r.Header.Get("User-Agent"), "myllra/") {
					t.Errorf("user agent %q", r.Header.Get("User-Agent"))
				}
				w.Header().Set("ETag", `"abc"`)
				w.WriteHeader(c.status)
				_, _ = io.WriteString(w, c.body)
			}))
			defer srv.Close()
			v, etag, err := newestRelease(context.Background(), srv.Client(), srv.URL, "")
			if c.fails != "" {
				if err == nil || !strings.Contains(err.Error(), c.fails) {
					t.Fatalf("%q %v", v, err)
				}
				return
			}
			if err != nil || v != c.want || etag != `"abc"` {
				t.Fatalf("%q %q %v", v, etag, err)
			}
		})
	}
}

// With the last ETag the read asks only for a change, and an unchanged answer keeps the release.
func TestNewestReleaseAsksOnlyForAChange(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("If-None-Match") == `"abc"` {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("ETag", `"abc"`)
		_, _ = io.WriteString(w, `{"tag_name":"v0.13.0"}`)
	}))
	defer srv.Close()
	v, etag, err := newestRelease(context.Background(), srv.Client(), srv.URL, `"abc"`)
	if err != nil || v != "" || etag != `"abc"` {
		t.Fatalf("%q %q %v", v, etag, err)
	}
}

// The watch reads the release at once and gives it to the policy; a failed read leaves it.
func TestWatchReleasesFeedsThePolicy(t *testing.T) {
	var fail atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if fail.Load() {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		_, _ = io.WriteString(w, `{"tag_name":"v9.8.7"}`)
	}))
	defer srv.Close()
	clients := &core.ClientPolicy{}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		watchReleases(srv.URL, clients, slog.New(slog.NewTextHandler(io.Discard, nil)))(ctx)
		close(done)
	}()
	deadline := time.Now().Add(5 * time.Second)
	for clients.Latest() != "9.8.7" {
		if time.Now().After(deadline) {
			t.Fatalf("latest is %s", clients.Latest())
		}
		time.Sleep(10 * time.Millisecond)
	}
	fail.Store(true)
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the watch did not stop")
	}
	if clients.Latest() != "9.8.7" {
		t.Fatal(clients.Latest())
	}
}
