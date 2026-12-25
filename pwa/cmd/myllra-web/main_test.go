package main

import (
	"bytes"
	"context"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/srcfl/myllra/internal/version"
	"github.com/srcfl/myllra/pwa/push"
)

func env(values map[string]string) func(string) string {
	return func(name string) string { return values[name] }
}

// logs is a writer two goroutines may share.
type logs struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *logs) Write(p []byte) (int, error) { l.mu.Lock(); defer l.mu.Unlock(); return l.b.Write(p) }
func (l *logs) String() string              { l.mu.Lock(); defer l.mu.Unlock(); return l.b.String() }

func TestServesUntilItIsStopped(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	_, port, _ := net.SplitHostPort(l.Addr().String())
	l.Close()
	secret := strings.Repeat("a secret ", 5)
	for _, args := range [][]string{nil, {"serve"}} {
		ctx, stop := context.WithCancel(t.Context())
		var log logs
		done := make(chan error, 1)
		go func() {
			done <- run(ctx, args, env(map[string]string{
				"MYLLRA_WEB_UPSTREAM": "http://127.0.0.1:1", "MYLLRA_WEB_PUBLIC_URL": "http://127.0.0.1:" + port,
				"MYLLRA_WEB_SECRET": secret, "MYLLRA_WEB_BIND": "127.0.0.1", "PORT": port,
			}), io.Discard, &log)
		}()
		status := 0
		for range 100 {
			if resp, err := http.Get("http://127.0.0.1:" + port + "/healthz"); err == nil {
				resp.Body.Close()
				status = resp.StatusCode
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
		stop()
		if err := <-done; err != nil || status != http.StatusOK {
			t.Errorf("%v: HTTP %d, %v\n%s", args, status, err, log.String())
		}
		if strings.Contains(log.String(), secret) {
			t.Error("the log has the secret")
		}
	}
}

func TestCommands(t *testing.T) {
	var out bytes.Buffer
	if err := run(t.Context(), []string{"version"}, env(nil), &out, io.Discard); err != nil || out.String() != "myllra-web "+version.Version+"\n" {
		t.Errorf("%q %v", out.String(), err)
	}
	out.Reset()
	if err := run(t.Context(), []string{"vapid"}, env(nil), &out, io.Discard); err != nil {
		t.Fatal(err)
	}
	// What it prints is what the gateway takes.
	_, rest, _ := strings.Cut(out.String(), "MYLLRA_WEB_VAPID_PRIVATE_KEY=")
	private, _, _ := strings.Cut(rest, "\n")
	v, err := push.NewVapid(private, "https://example.com")
	if err != nil || !strings.Contains(out.String(), v.PublicKey()) {
		t.Errorf("%v", err)
	}
	if err := run(t.Context(), []string{"nonsense"}, env(nil), io.Discard, io.Discard); err == nil {
		t.Error("took an unknown command")
	}
	if err := run(t.Context(), nil, env(nil), io.Discard, io.Discard); err == nil || !strings.Contains(err.Error(), "MYLLRA_WEB_UPSTREAM") {
		t.Errorf("without settings: %v", err)
	}
}
