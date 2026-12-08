package web

import "net/http"

// The pieces the portal's pages share with the landing page. Zero until unit http ports them.
const (
	LandingCSP   = ""
	HeadIconTags = ""
	BrandMarkSVG = ""
	BaseCSS      = ""
)

// Landing is GET /: the page, with the public URL in it.
func Landing(publicURL string) http.HandlerFunc { panic("not ported: http") }

// FaviconSVG, FaviconICO, FontGeist and FontMono serve the assets with their content types and
// cache headers.
func FaviconSVG(w http.ResponseWriter, r *http.Request) { panic("not ported: http") }
func FaviconICO(w http.ResponseWriter, r *http.Request) { panic("not ported: http") }
func FontGeist(w http.ResponseWriter, r *http.Request)  { panic("not ported: http") }
func FontMono(w http.ResponseWriter, r *http.Request)   { panic("not ported: http") }
