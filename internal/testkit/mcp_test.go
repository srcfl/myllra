package testkit_test

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/srcfl/myllra/internal/testkit"
)

// CallTool sends what the Rust tests' mcp_call sent and gives the result.
func TestCallToolPostsAToolsCallAndGivesTheResult(t *testing.T) {
	var got string
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		got = r.Method + " " + r.URL.Path + " " + r.Header.Get("Authorization") + " " + string(body)
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"isError":false,"structuredContent":{"items":[]}}}`))
	}))
	defer target.Close()
	srv := &testkit.Server{URL: target.URL}

	result := srv.Agent("k").CallTool(t, "gate", map[string]any{"partner": "acme", "action": "list"})
	want := `POST /mcp Bearer k {"id":1,"jsonrpc":"2.0","method":"tools/call","params":{"arguments":{"action":"list","partner":"acme"},"name":"gate"}}`
	if got != want {
		t.Fatalf("sent %s\nwant %s", got, want)
	}
	if result.String() != `{"isError":false,"structuredContent":{"items":[]}}` {
		t.Fatalf("the result is %s", result)
	}
}
