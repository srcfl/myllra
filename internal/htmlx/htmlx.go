// Package htmlx is the one HTML escaper (the Rust build had three identical copies: landing.rs,
// google_oauth.rs and cli/oauth.rs). html.EscapeString cannot stand in for it: it writes " as
// &#34;, where the pages have always had &quot;.
package htmlx

import "strings"

var escaper = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", `"`, "&quot;", "'", "&#39;")

// Escape escapes & < > " and ' for HTML text and attribute values.
func Escape(s string) string { return escaper.Replace(s) }
