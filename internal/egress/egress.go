package egress

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/srcfl/myllra/internal/tlsx"
	"github.com/srcfl/myllra/internal/version"
)

const (
	// PostTimeout bounds one post: a post with no answer by then has failed.
	PostTimeout = 10 * time.Second
	// ConnectTimeout bounds finding the host, connecting and the TLS handshake.
	ConnectTimeout = 5 * time.Second
	// MaxURLChars is the longest address the server takes.
	MaxURLChars = 2000
	// Webhook and Notify name the address in CheckURL's messages.
	Webhook = "webhook address"
	Notify  = "notify address"
)

// ---- which addresses ------------------------------------------------------------------------

// Address is an address that passed CheckURL.
type Address struct {
	href string
	// scheme, hostport and target are what a request to it needs: hostport has the port only
	// when it is not the scheme's own, and target is the path and query as written.
	scheme, hostport, path, query string
}

// String is the address as the URL Standard writes it (the Rust url crate's to_string), which is
// what the server stores and shows back.
func (a *Address) String() string { return a.href }

// LogValue keeps the address out of the log: a webhook's address may hold a token.
func (a *Address) LogValue() slog.Value { return slog.StringValue("[address hidden]") }

// NewRequest makes a request to the address that sends its path and query exactly as the URL
// Standard writes them; net/url would escape a few characters the standard leaves alone.
func (a *Address) NewRequest(ctx context.Context, method string, body io.Reader) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, method, a.scheme+"://"+a.hostport+"/", body)
	if err != nil {
		return nil, err
	}
	if !strings.HasPrefix(a.path, "//") {
		// The request line carries Opaque as it is.
		req.URL.Opaque = a.path
	} else if decoded, err := url.PathUnescape(a.path); err == nil {
		// As Opaque, a path that starts with // would read as a host.
		req.URL.Path, req.URL.RawPath = decoded, a.path
	} else {
		req.URL.Path = a.path
	}
	req.URL.RawQuery = strings.TrimPrefix(a.query, "?")
	req.URL.ForceQuery = a.query == "?"
	return req, nil
}

// CheckURL checks an address the server posts to: a webhook's, or a person's notify address.
// Without local it must be https and must not name this machine or a private network; with
// local (MYLLRA_WEBHOOKS_LOCAL), http and any host will do. what names the address in the error,
// which is a sentence for the caller: Webhook or Notify.
func CheckURL(raw string, local bool, what string) (*Address, error) {
	if utf8.RuneCountInString(raw) > MaxURLChars {
		return nil, fmt.Errorf("A %s has at most %d characters.", what, MaxURLChars)
	}
	u, err := parseURL(raw)
	if err != nil {
		return nil, fmt.Errorf("The %s is not a URL: %v.", what, err)
	}
	switch {
	case u.scheme == "https":
	case u.scheme == "http" && local:
	case local:
		return nil, fmt.Errorf("A %s starts with https:// or http://.", what)
	default:
		return nil, fmt.Errorf("A %s starts with https://.", what)
	}
	if u.credentials {
		return nil, fmt.Errorf("A %s holds no user name or password.", what)
	}
	if u.host == "" {
		return nil, fmt.Errorf("A %s names a host.", what)
	}
	if !local {
		var refused bool
		if u.ip.IsValid() {
			refused = !IsPublic(u.ip)
		} else {
			name := strings.ToLower(strings.TrimRight(u.host, "."))
			refused = name == "localhost" || strings.HasSuffix(name, ".localhost")
		}
		if refused {
			return nil, fmt.Errorf("A %s must reach a public host, not this machine or a private network.", what)
		}
	}
	hostport := u.host
	if u.port != "" {
		hostport += ":" + u.port
	}
	return &Address{href: u.href(), scheme: u.scheme, hostport: hostport, path: u.path, query: u.query}, nil
}

// IsPublic reports whether ip may be reached from the server: not loopback, private, link
// local, shared, documentation, multicast or otherwise reserved. An IPv4 address mapped into
// IPv6 is judged as the IPv4 address it holds.
func IsPublic(ip netip.Addr) bool {
	ip = ip.WithZone("")
	if ip.Is4In6() {
		ip = ip.Unmap()
	}
	if ip.Is4() {
		return publicV4(ip.As4())
	}
	return publicV6(ip)
}

func publicV4(ip [4]byte) bool {
	a, b, c := ip[0], ip[1], ip[2]
	return !(a == 0 || // 0.0.0.0/8, this network, 0.0.0.0 among it
		a == 127 || // loopback
		a == 10 || (a == 172 && b&0xf0 == 16) || (a == 192 && b == 168) || // private
		(a == 169 && b == 254) || // link local
		a >= 224 || // multicast 224/4, reserved 240/4 and broadcast
		(a == 192 && b == 0 && c == 2) || (a == 198 && b == 51 && c == 100) || (a == 203 && b == 0 && c == 113) || // documentation
		(a == 100 && b&0xc0 == 64) || // 100.64.0.0/10, shared address space: carrier NAT, and Tailscale
		(a == 192 && b == 0 && c == 0) || // IETF protocol assignments
		(a == 198 && b&0xfe == 18)) // 198.18.0.0/15, for benchmarks
}

func publicV6(ip netip.Addr) bool {
	b := ip.As16()
	s0 := uint16(b[0])<<8 | uint16(b[1])
	s1 := uint16(b[2])<<8 | uint16(b[3])
	return !(ip.IsUnspecified() || ip.IsLoopback() || ip.IsMulticast() ||
		s0&0xfe00 == 0xfc00 || // fc00::/7, unique local
		s0&0xffc0 == 0xfe80 || s0&0xffc0 == 0xfec0 || // fe80::/10 link local, fec0::/10 the old site local
		(s0 == 0x2001 && s1 == 0x0db8) || // 2001:db8::/32, documentation
		(s0 == 0x0064 && s1 == 0xff9b) || // 64:ff9b::/96 and 64:ff9b:1::/48 lead to IPv4 that may be private
		[12]byte(b[:12]) == [12]byte{}) // ::/96, the old IPv4-compatible form
}

// ---- the client -----------------------------------------------------------------------------

// errNotPublic is a host that has no address the server may post to.
var errNotPublic = errors.New("the host has no public address")

// connectError is a failure to find the host, connect to it or agree on TLS.
type connectError struct{ err error }

func (e *connectError) Error() string { return e.err.Error() }
func (e *connectError) Unwrap() error { return e.err }

// NewClient makes the client that posts to addresses others gave the server. Unless local, it
// connects only to public addresses, checking each name every time it connects, so a name that
// later points inward gets nowhere. It follows no redirect (a 3xx is the answer) and uses no
// proxy, so neither can lead it around that check. It speaks HTTP/1.1, as the Rust build's
// client did, sends Accept: */* and User-Agent: myllra/<version> unless a request sets its own,
// and gives up on a post after PostTimeout. TLS comes from tlsx.ClientConfig, so it trusts
// Mozilla's roots alone as the Rust build did, made at the first https post. The error is always
// nil; the Rust build's could fail to make its client.
func NewClient(local bool) (*http.Client, error) {
	return newClient(local, PostTimeout, ConnectTimeout), nil
}

func newClient(local bool, timeout, connect time.Duration) *http.Client {
	d := &dialer{local: local, connect: connect, tlsConfig: sync.OnceValue(tlsx.ClientConfig)}
	transport := &http.Transport{
		Proxy:          nil,
		DialContext:    d.plain,
		DialTLSContext: d.tls,
		// An empty map switches HTTP/2 off.
		TLSNextProto:       map[string]func(string, *tls.Conn) http.RoundTripper{},
		DisableCompression: true,
		IdleConnTimeout:    90 * time.Second,
	}
	return &http.Client{
		Transport:     defaultHeaders{transport},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Timeout:       timeout,
	}
}

type dialer struct {
	local     bool
	connect   time.Duration
	tlsConfig func() *tls.Config
}

func (d *dialer) plain(ctx context.Context, network, addr string) (net.Conn, error) {
	ctx, cancel := context.WithTimeout(ctx, d.connect)
	defer cancel()
	return d.dial(ctx, network, addr)
}

func (d *dialer) tls(ctx context.Context, network, addr string) (net.Conn, error) {
	ctx, cancel := context.WithTimeout(ctx, d.connect)
	defer cancel()
	conn, err := d.dial(ctx, network, addr)
	if err != nil {
		return nil, err
	}
	host, _, _ := net.SplitHostPort(addr)
	// ClientConfig offers ALPN http/1.1 alone.
	config := d.tlsConfig().Clone()
	config.ServerName = host
	tc := tls.Client(conn, config)
	if err := tc.HandshakeContext(ctx); err != nil {
		_ = conn.Close()
		return nil, &connectError{err}
	}
	return tc, nil
}

// dial finds the host's addresses, keeps the public ones unless local, and connects to the first
// that answers (firstToAnswer).
func (d *dialer) dial(ctx context.Context, network, addr string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, &connectError{err}
	}
	var ips []netip.Addr
	if ip, err := netip.ParseAddr(host); err == nil {
		ips = []netip.Addr{ip}
	} else if ips, err = net.DefaultResolver.LookupNetIP(ctx, "ip", host); err != nil {
		return nil, &connectError{err}
	}
	if !d.local {
		ips = slices.DeleteFunc(ips, func(ip netip.Addr) bool { return !IsPublic(ip) })
		if len(ips) == 0 {
			return nil, &connectError{errNotPublic}
		}
	}
	var nd net.Dialer
	return firstToAnswer(ctx, ips, func(ctx context.Context, ip netip.Addr) (net.Conn, error) {
		return nd.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
	})
}

// leastTry is the least time an address gets to answer, if that much is left: what net.Dialer
// gives each address of a name.
const leastTry = 2 * time.Second

// firstToAnswer connects to ips one after the other and gives the first connection. Each address
// gets an equal share of the time ctx has left, so that one that never answers leaves time for the
// next. If none answers, the error is the first address's.
func firstToAnswer(ctx context.Context, ips []netip.Addr, connect func(context.Context, netip.Addr) (net.Conn, error)) (net.Conn, error) {
	var first error
	for i, ip := range ips {
		try, cancel := ctx, context.CancelFunc(func() {})
		if end, ok := ctx.Deadline(); ok {
			share := time.Until(end) / time.Duration(len(ips)-i)
			try, cancel = context.WithTimeout(ctx, max(share, leastTry))
		}
		conn, err := connect(try, ip)
		cancel()
		if err == nil {
			return conn, nil
		}
		if first == nil {
			first = err
		}
		if ctx.Err() != nil {
			break
		}
	}
	return nil, &connectError{first}
}

// defaultHeaders adds the headers reqwest's client added to every request.
type defaultHeaders struct{ next http.RoundTripper }

func (t defaultHeaders) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Header.Get("Accept") == "" || r.Header.Get("User-Agent") == "" {
		r = r.Clone(r.Context())
		if r.Header.Get("Accept") == "" {
			r.Header.Set("Accept", "*/*")
		}
		if r.Header.Get("User-Agent") == "" {
			r.Header.Set("User-Agent", "myllra/"+version.Version)
		}
	}
	return t.next.RoundTrip(r)
}

// Reason is a short reason why a post failed, for a webhook's last_error: never the address and
// never what came back.
func Reason(err error) string {
	switch {
	case errors.Is(err, errNotPublic):
		return "the host has no public address"
	case timedOut(err):
		return fmt.Sprintf("no answer within %d s", PostTimeout/time.Second)
	case errors.As(err, new(*connectError)):
		return "could not connect"
	default:
		return "could not post"
	}
}

// timedOut reports whether any error in err's chain is a timeout.
func timedOut(err error) bool {
	for err != nil {
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, os.ErrDeadlineExceeded) {
			return true
		}
		if t, ok := err.(interface{ Timeout() bool }); ok && t.Timeout() {
			return true
		}
		err = errors.Unwrap(err)
	}
	return false
}
