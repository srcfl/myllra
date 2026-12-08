package web

import "net/http"

// The favicon and the two fonts the pages use, the latin subsets of Geist and JetBrains Mono under
// the SIL Open Font License (assets/fonts/LICENSE-*.txt).

// FaviconSVG is GET /favicon.svg.
func FaviconSVG(w http.ResponseWriter, r *http.Request) {
	serveAsset(w, "assets/favicon.svg", "image/svg+xml; charset=utf-8")
}

// FaviconICO is GET /favicon.ico.
func FaviconICO(w http.ResponseWriter, r *http.Request) {
	serveAsset(w, "assets/favicon.ico", "image/x-icon")
}

// FontGeist is GET /fonts/geist.woff2.
func FontGeist(w http.ResponseWriter, r *http.Request) {
	serveAsset(w, "assets/fonts/geist.woff2", "font/woff2")
}

// FontMono is GET /fonts/jetbrains-mono.woff2.
func FontMono(w http.ResponseWriter, r *http.Request) {
	serveAsset(w, "assets/fonts/jetbrains-mono.woff2", "font/woff2")
}

// AssetCacheControl is what the asset handlers ask for. The REST middleware sets no-store on
// every response but /healthz after the handler, as the Rust build did, so what goes on the wire
// is no-store; this stays so the handlers say the same as landing.rs.
const AssetCacheControl = "public, max-age=86400"

func serveAsset(w http.ResponseWriter, name, contentType string) {
	body, err := Assets.ReadFile(name)
	if err != nil {
		// The names above are embedded; a missing one is a build mistake.
		panic("web: asset not embedded: " + name)
	}
	h := w.Header()
	h.Set("Content-Type", contentType)
	h.Set("Cache-Control", AssetCacheControl)
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body)
}
