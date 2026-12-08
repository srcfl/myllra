package web

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"github.com/srcfl/myllra/internal/testkit/golden"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

// installLine is mcp.InstallLine, which this package cannot import.
const installLine = `gh api repos/srcfl/myllra/contents/install.sh -H "Accept: application/vnd.github.raw" | sh`

// The pages in testdata are what the Rust build's GET / answered (landing.rs at v0.11.1, served
// by axum and read off the socket) for the same settings.
func TestLandingMatchesTheRustBuild(t *testing.T) {
	cases := []struct {
		golden string
		page   LandingPage
	}{
		{"landing_a.html", LandingPage{PublicURL: "http://myllra.test"}},
		{"landing_b.html", LandingPage{
			PublicURL:      "https://sourceful.myllra.io/",
			Google:         true,
			AllowedDomains: []string{"sourceful.energy", "example.com"},
		}},
		{"landing_c.html", LandingPage{PublicURL: "https://x.example", Google: true}},
		// Every value that reaches the page is escaped, the address too.
		{"landing_d.html", LandingPage{PublicURL: `http://a"b<c>&'d.test/`}},
		// An address without a scheme, and a domain that needs escaping in the note.
		{"landing_e.html", LandingPage{PublicURL: "localhost:8787", Google: true, AllowedDomains: []string{"a&b.example"}}},
	}
	for _, tc := range cases {
		t.Run(tc.golden, func(t *testing.T) {
			want, err := os.ReadFile("testdata/" + tc.golden)
			if err != nil {
				t.Fatal(err)
			}
			tc.page.InstallLine = installLine
			got := RenderLanding(tc.page)
			want = []byte(golden.AtVersion(string(want)))
			if got != string(want) {
				i := 0
				for i < len(got) && i < len(want) && got[i] == want[i] {
					i++
				}
				t.Fatalf("differs at byte %d:\ngot  %q\nwant %q", i, tail(got, i), tail(string(want), i))
			}
		})
	}
}

func tail(s string, i int) string {
	return s[i:min(len(s), i+120)]
}

// errors.rs, landing_page_serves_onboarding_html_without_a_key
func TestLandingServesTheOnboardingPage(t *testing.T) {
	h := Landing(LandingPage{PublicURL: "http://myllra.test", InstallLine: installLine})
	w := httptest.NewRecorder()
	h(w, httptest.NewRequest(http.MethodGet, "/", nil))
	if w.Code != http.StatusOK {
		t.Fatal(w.Code)
	}
	if got := w.Header().Get("Content-Security-Policy"); got != "default-src 'none'; style-src 'unsafe-inline'; font-src 'self'; img-src 'self' data:; form-action 'self'" {
		t.Fatalf("CSP %q", got)
	}
	if got := w.Header().Get("Content-Type"); got != "text/html; charset=utf-8" {
		t.Fatalf("content type %q", got)
	}
	html := w.Body.String()
	for _, want := range []string{
		"Connect the agent you", "https://myllra.io", "/fonts/geist.woff2", "/portal", "/mcp",
		"/favicon.svg", "<svg", strings.ReplaceAll(installLine, `"`, "&quot;"),
	} {
		if !strings.Contains(html, want) {
			t.Errorf("the page lacks %q", want)
		}
	}
}

// errors.rs, fonts_are_served_without_a_key and favicons_serve_svg_and_ico_without_a_key. The
// hashes are of the bytes the Rust build serves.
func TestAssets(t *testing.T) {
	cases := []struct {
		handler     http.HandlerFunc
		contentType string
		prefix      []byte
		sha256      string
	}{
		{FaviconSVG, "image/svg+xml; charset=utf-8", []byte("<svg"), "f7fbafa367a4087095dc34a5f7a8d7aec785f70c13373842c5c4ff9ba45eb21c"},
		{FaviconICO, "image/x-icon", []byte{0, 0, 1, 0}, "d145f870be84093de1c47572230c597cd1f7f05e823ee8b1c507b86686ebb295"},
		{FontGeist, "font/woff2", []byte("wOF2"), "19f9c92546aa300c312235e3125af1b81394d8db9a4bc4a425cd5b641d2d54e1"},
		{FontMono, "font/woff2", []byte("wOF2"), "18be452724bfdc236c074ca94a249a7f41a86752c7d04ab258ce9ed5651f6a7e"},
	}
	for _, tc := range cases {
		w := httptest.NewRecorder()
		tc.handler(w, httptest.NewRequest(http.MethodGet, "/", nil))
		if w.Code != http.StatusOK || w.Header().Get("Content-Type") != tc.contentType {
			t.Errorf("%s: %d %q", tc.contentType, w.Code, w.Header().Get("Content-Type"))
		}
		if w.Header().Get("Cache-Control") != AssetCacheControl {
			t.Errorf("%s: cache %q", tc.contentType, w.Header().Get("Cache-Control"))
		}
		if !bytes.HasPrefix(w.Body.Bytes(), tc.prefix) {
			t.Errorf("%s: body starts %q", tc.contentType, w.Body.Bytes()[:4])
		}
		if sum := sha256.Sum256(w.Body.Bytes()); hex.EncodeToString(sum[:]) != tc.sha256 {
			t.Errorf("%s: not the bytes the Rust build serves", tc.contentType)
		}
	}
}

// The portal's pages share these pieces; their bytes are the Rust build's.
func TestSharedPieces(t *testing.T) {
	if !strings.HasPrefix(BaseCSS, "\n@font-face { font-family: \"Geist\";") || !strings.HasSuffix(BaseCSS, "outline-offset: 2px; }\n") {
		t.Fatalf("BaseCSS %q", BaseCSS)
	}
	if !strings.HasPrefix(BrandMarkSVG, `<svg class="brand-mark" width="32"`) || !strings.HasSuffix(BrandMarkSVG, "</svg>") {
		t.Fatalf("BrandMarkSVG %q", BrandMarkSVG)
	}
	if HeadIconTags != `<link rel="icon" type="image/svg+xml" href="/favicon.svg"><link rel="icon" href="/favicon.ico" sizes="32x32"><meta name="theme-color" content="#0a0a0a">` {
		t.Fatalf("HeadIconTags %q", HeadIconTags)
	}
}
