package oauthbroker

import (
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// page is a response the Rust build gave, from testdata: <name>.html is the body, <name>.meta
// its status, Content-Type and Content-Security-Policy, one to a line.
type page struct {
	status      int
	contentType string
	csp         string
	body        string
}

// goldenPage reads a page the Rust build rendered.
func goldenPage(t *testing.T, name string) page {
	t.Helper()
	read := func(file string) string {
		b, err := os.ReadFile(filepath.Join("testdata", file))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	meta := strings.Split(read(name+".meta"), "\n")
	status, err := strconv.Atoi(meta[0])
	if err != nil {
		t.Fatal(err)
	}
	return page{status: status, contentType: meta[1], csp: meta[2], body: read(name + ".html")}
}

// samePage compares a response with a page the Rust build gave, byte for byte.
func samePage(t *testing.T, name string, rec *httptest.ResponseRecorder) {
	t.Helper()
	want := goldenPage(t, name)
	if rec.Code != want.status {
		t.Errorf("%s: status %d, want %d", name, rec.Code, want.status)
	}
	h := rec.Header()
	if got := h.Get("Content-Type"); got != want.contentType {
		t.Errorf("%s: Content-Type %q, want %q", name, got, want.contentType)
	}
	if got := h.Get("Content-Security-Policy"); got != want.csp {
		t.Errorf("%s: CSP %q, want %q", name, got, want.csp)
	}
	if got := h.Get("Content-Length"); got != strconv.Itoa(rec.Body.Len()) {
		t.Errorf("%s: Content-Length %q for %d bytes", name, got, rec.Body.Len())
	}
	if got := rec.Body.String(); got != want.body {
		t.Errorf("%s: the page differs from the Rust build's at byte %d:\n got: %s\nwant: %s",
			name, firstDiff(got, want.body), around(got, firstDiff(got, want.body)), around(want.body, firstDiff(got, want.body)))
	}
}

func firstDiff(a, b string) int {
	n := min(len(a), len(b))
	for i := 0; i < n; i++ {
		if a[i] != b[i] {
			return i
		}
	}
	return n
}

func around(s string, i int) string {
	return strings.ToValidUTF8(s[max(0, i-80):min(len(s), i+80)], "?")
}
