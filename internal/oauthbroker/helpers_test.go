package oauthbroker

import (
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/srcfl/myllra/internal/web"
)

// ported runs f, and skips the test when f reaches a function that another unit has not ported
// yet (its stub panics with "not ported: ...").
func ported(t *testing.T, f func()) {
	t.Helper()
	defer func() {
		if r := recover(); r != nil {
			if s, ok := r.(string); ok && strings.HasPrefix(s, "not ported") {
				t.Skip(s)
			}
			panic(r)
		}
	}()
	f()
}

// page is a response the Rust build gave, from testdata: <name>.html is the body, <name>.meta
// its status, Content-Type and Content-Security-Policy, one to a line.
type page struct {
	status      int
	contentType string
	csp         string
	body        string
}

// goldenPage reads a page the Rust build rendered. The pages hold the landing page's shared
// pieces (web.HeadIconTags, BrandMarkSVG, BaseCSS, LandingCSP) as the Rust build had them,
// kept in testdata/web_*.txt. Each is put back as package web has it, so the comparison holds
// both while web's constants are not yet ported and once they are (then it changes nothing).
func goldenPage(t *testing.T, name string) page {
	t.Helper()
	read := func(file string) string {
		b, err := os.ReadFile(filepath.Join("testdata", file))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	swap := strings.NewReplacer(
		read("web_head_icons.txt"), web.HeadIconTags,
		read("web_brand_mark.txt"), web.BrandMarkSVG,
		read("web_base_css.txt"), web.BaseCSS,
	)
	meta := strings.Split(read(name+".meta"), "\n")
	status, err := strconv.Atoi(meta[0])
	if err != nil {
		t.Fatal(err)
	}
	csp, cut := strings.CutPrefix(meta[2], read("web_landing_csp.txt"))
	if !cut {
		t.Fatalf("%s: the CSP %q does not start with the landing page's", name, meta[2])
	}
	return page{status: status, contentType: meta[1], csp: web.LandingCSP + csp, body: swap.Replace(read(name + ".html"))}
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
