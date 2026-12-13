package httpapi

import (
	"net/http"
	"os"
	"slices"
	"strings"
	"testing"
)

// rustRoutes is the route list of the Rust router (src/server/http/mod.rs at the tag
// go-port-rust-oracle), each method and pattern in the order the file gave them, as
// testdata/rust_routes.txt holds it: "<METHOD> <pattern>" a line, ANY for any().
func rustRoutes(t *testing.T) [][2]string {
	src, err := os.ReadFile("testdata/rust_routes.txt")
	if err != nil {
		t.Fatal(err)
	}
	var out [][2]string
	for line := range strings.Lines(string(src)) {
		method, pattern, ok := strings.Cut(strings.TrimSuffix(line, "\n"), " ")
		if !ok {
			t.Fatalf("cannot read %q", line)
		}
		if method == "ANY" {
			method = ""
		}
		out = append(out, [2]string{method, pattern})
	}
	if len(out) < 90 {
		t.Fatalf("read only %d routes", len(out))
	}
	return out
}

// addedSinceThePort are the routes the Go build has that the Rust router did not.
var addedSinceThePort = map[[2]string]bool{
	{http.MethodGet, "/api/v1/version"}:                                    true,
	{http.MethodGet, "/api/v1/feed"}:                                       true,
	{http.MethodDelete, "/api/v1/channels/{channel}"}:                      true,
	{http.MethodDelete, "/api/v1/admin/channels/{channel}"}:                true,
	{http.MethodDelete, "/api/v1/agents/{handle}"}:                         true,
	{http.MethodPatch, "/api/v1/hooks/{id}"}:                               true,
	{http.MethodPut, "/api/v1/agents/{handle}/default"}:                    true,
	{http.MethodPost, "/api/v1/agents/{handle}/rename"}:                    true,
	{http.MethodGet, "/api/v1/channels/{channel}/files"}:                   true,
	{http.MethodPost, "/api/v1/channels/{channel}/files"}:                  true,
	{http.MethodGet, "/api/v1/files/{id}"}:                                 true,
	{http.MethodDelete, "/api/v1/files/{id}"}:                              true,
	{http.MethodGet, "/api/v1/files/{id}/content"}:                         true,
	{http.MethodDelete, "/api/v1/admin/files/{id}"}:                        true,
	{http.MethodGet, "/portal/files"}:                                      true,
	{http.MethodGet, "/portal/files/{id}"}:                                 true,
	{http.MethodPost, "/portal/files/upload"}:                              true,
	{http.MethodPost, "/portal/files/retention"}:                           true,
	{http.MethodGet, "/portal/files/{id}/remove"}:                          true,
	{http.MethodPost, "/portal/files/{id}/remove"}:                         true,
	{http.MethodGet, "/portal/overview"}:                                   true,
	{http.MethodGet, "/portal/channels"}:                                   true,
	{http.MethodGet, "/portal/channels/{channel}"}:                         true,
	{http.MethodGet, "/portal/activity"}:                                   true,
	{http.MethodGet, "/portal/ledger"}:                                     true,
	{http.MethodGet, "/api/v1/me/status"}:                                  true,
	{http.MethodPut, "/api/v1/me/status"}:                                  true,
	{http.MethodDelete, "/api/v1/me/status"}:                               true,
	{http.MethodGet, "/api/v1/channels/{channel}/file-retention"}:          true,
	{http.MethodPut, "/api/v1/channels/{channel}/file-retention"}:          true,
	{http.MethodDelete, "/api/v1/channels/{channel}/file-retention"}:       true,
	{http.MethodPut, "/api/v1/admin/channels/{channel}/file-retention"}:    true,
	{http.MethodDelete, "/api/v1/admin/channels/{channel}/file-retention"}: true,
}

// The table has every route of the Rust router, in its order, and besides them only the routes
// added since the port.
func TestTableIsTheRustRouter(t *testing.T) {
	want := rustRoutes(t)
	var got [][2]string
	for _, r := range table {
		// GET /mcp is in the table twice so that its stream is not buffered; it is one any() route.
		if r.pattern == "/mcp" && r.method != "" {
			continue
		}
		if addedSinceThePort[[2]string{r.method, r.pattern}] {
			continue
		}
		got = append(got, [2]string{r.method, r.pattern})
	}
	if !slices.Equal(got, want) {
		for i := range max(len(got), len(want)) {
			var g, w [2]string
			if i < len(got) {
				g = got[i]
			}
			if i < len(want) {
				w = want[i]
			}
			if g != w {
				t.Fatalf("route %d: the table has %q, the Rust router %q", i, g, w)
			}
		}
	}
}

// Only the event streams are left unbuffered and uncut.
func TestOnlyStreamsStream(t *testing.T) {
	var streams []string
	for _, r := range table {
		if r.stream {
			streams = append(streams, r.method+" "+r.pattern)
		}
	}
	if !slices.Equal(streams, []string{"GET /api/v1/stream", "GET /api/v1/feed", "GET /mcp"}) {
		t.Fatal(streams)
	}
}

func TestAllowListsTheMethodsInTableOrder(t *testing.T) {
	rt := newRouter(table)
	for path, want := range map[string]string{
		"/":                                  "GET,HEAD",
		"/api/v1/me":                         "GET,HEAD",
		"/api/v1/ack":                        "POST",
		"/api/v1/channels":                   "GET,HEAD,POST",
		"/api/v1/me/follow-all":              "PUT,DELETE",
		"/api/v1/channels/x/messages":        "GET,HEAD,POST",
		"/api/v1/channels/x":                 "PATCH,DELETE",
		"/api/v1/admin/channels/c":           "DELETE",
		"/api/v1/agents/x/keys/1":            "DELETE",
		"/api/v1/admin/channels/c/members/a": "PUT,DELETE",
		"/api/v1/me/skills/x":                "PUT,DELETE",
		"/api/v1/me/status":                  "GET,HEAD,PUT,DELETE",
		"/in/x":                              "POST",
	} {
		f := rt.lookup("TRACE", path)
		if f.res == nil || f.route != nil || f.res.allow != want {
			t.Errorf("%s: %+v", path, f)
		}
	}
	if f := rt.lookup("OPTIONS", "/mcp"); f.route == nil || f.route.method != "" {
		t.Error("/mcp takes every method")
	}
}

func TestLookup(t *testing.T) {
	nop := func(*surface, http.ResponseWriter, *http.Request) error { return nil }
	rt := newRouter([]route{
		{method: "GET", pattern: "/a/b", handle: nop},
		{method: "GET", pattern: "/a/{x}", handle: nop},
		{method: "GET", pattern: "/a/b/c", handle: nop},
		{method: "POST", pattern: "/a/{x}/d", handle: nop},
		{method: "GET", pattern: "/m/{x}/n/{y}", handle: nop},
		{method: "", pattern: "/any", handle: nop},
		{method: "GET", pattern: "/any", stream: true, handle: nop},
		{method: "GET", pattern: "/", handle: nop},
	})
	cases := []struct {
		method, path, pattern string
		params                []string
		routed                bool
	}{
		{"GET", "/", "/", nil, true},
		{"GET", "", "/", nil, true},
		{"GET", "/a/b", "/a/b", nil, true},
		{"GET", "/a/c", "/a/{x}", []string{"x", "c"}, true},
		// The static branch leads nowhere for /a/b/d; the parameter takes b.
		{"POST", "/a/b/d", "/a/{x}/d", []string{"x", "b"}, true},
		{"GET", "/a/b/d", "/a/{x}/d", []string{"x", "b"}, false},
		// Empty between two slashes, but never at the end.
		{"POST", "/a//d", "/a/{x}/d", []string{"x", ""}, true},
		{"GET", "/a/", "", nil, false},
		{"GET", "/m//n/2", "/m/{x}/n/{y}", []string{"x", "", "y", "2"}, true},
		{"GET", "/m/1/n/", "", nil, false},
		{"GET", "/m/1/n/2", "/m/{x}/n/{y}", []string{"x", "1", "y", "2"}, true},
		{"GET", "/m/a%2Fb/n/2", "/m/{x}/n/{y}", []string{"x", "a%2Fb", "y", "2"}, true},
		// No cleaning, no decoding before matching: these are other paths.
		{"GET", "/a/b/", "", nil, false},
		{"GET", "//a/b", "", nil, false},
		{"GET", "/a/./b", "", nil, false},
		{"GET", "/%61/b", "", nil, false},
		{"GET", "*", "", nil, false},
		// HEAD runs GET; any() takes the rest.
		{"HEAD", "/a/b", "/a/b", nil, true},
		{"HEAD", "/any", "/any", nil, true},
		{"DELETE", "/any", "/any", nil, true},
	}
	for _, tc := range cases {
		f := rt.lookup(tc.method, tc.path)
		pattern := ""
		if f.res != nil {
			pattern = f.res.pattern
		}
		if pattern != tc.pattern || (f.route != nil) != tc.routed {
			t.Errorf("%s %q: pattern %q routed %v", tc.method, tc.path, pattern, f.route != nil)
			continue
		}
		if tc.routed && !slices.Equal(f.params, tc.params) {
			t.Errorf("%s %q: params %q", tc.method, tc.path, f.params)
		}
	}
	if f := rt.lookup("HEAD", "/any"); f.route.stream != true {
		t.Error("HEAD /any runs the GET route, which streams")
	}
	if f := rt.lookup("POST", "/any"); f.route.stream {
		t.Error("POST /any runs the any() route")
	}
}

// A parameter is decoded when it is handed over, once, as percent_encoding::percent_decode
// did; one that is not UTF-8 waits for the handler.
func TestPathValuesAreDecodedOnce(t *testing.T) {
	for raw, want := range map[string]string{
		"plain":  "plain",
		"a%2Fb":  "a/b",
		"a%2fb":  "a/b",
		"%00":    "\x00",
		"%FF":    "\xff",
		"%C3%A5": "å",
		"%zz":    "%zz",
		"%4":     "%4",
		"%":      "%",
		"100%":   "100%",
		"a+b":    "a+b",
		"%%41":   "%A",
		"%e2%82": "\xe2\x82",
		"%2531":  "%31",
		"%252F":  "%2F",
	} {
		r, _ := http.NewRequest("GET", "/", nil)
		setPathValues(r, []string{"id", raw})
		if got := r.PathValue("id"); got != want {
			t.Errorf("%q: %q, want %q", raw, got, want)
		}
	}
	r, _ := http.NewRequest("GET", "/", nil)
	setPathValues(r, []string{"channel", "a%2Fb", "id", "%FF"})
	if r.PathValue("channel") != "a/b" || r.PathValue("id") != "\xff" {
		t.Fatal(r.PathValue("channel"), r.PathValue("id"))
	}
}
