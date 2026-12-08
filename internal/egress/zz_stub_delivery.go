package egress

import (
	"net/http"
	"net/netip"
	"net/url"
	"time"
)

const (
	// PostTimeout bounds one post.
	PostTimeout = 10 * time.Second
	// MaxURLChars is the longest address the server takes.
	MaxURLChars = 2000
	// Webhook and Notify name the address in CheckURL's messages.
	Webhook = "webhook address"
	Notify  = "notify address"
)

// CheckURL checks an address someone gives the server; what names it in the error text. local
// allows http and addresses that are not public.
func CheckURL(raw string, local bool, what string) (*url.URL, error) {
	panic("not ported: delivery")
}

// IsPublic reports whether ip may be reached from the server: not loopback, private, link
// local, shared, documentation, multicast or otherwise reserved.
func IsPublic(ip netip.Addr) bool { panic("not ported: delivery") }

// NewClient makes the guarded client: dial-time public-address check unless local, no
// redirects, no proxy, PostTimeout, TLS from crypto.ClientTLSConfig.
func NewClient(local bool) (*http.Client, error) { panic("not ported: delivery") }
