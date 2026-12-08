// Package tlsx is TLS as the Rust build had it through rustls, for both ends: the key exchanges
// and suites (Config), and for every outgoing HTTPS client the roots it trusts (Roots), its TLS
// setting (ClientConfig) and the HTTP transport it starts from (Transport).
//
// The Rust build's reqwest carried Mozilla's root list in the binary (webpki-roots) and never
// read the system's. So does this package: roots.pem is that list, and a client trusts nothing
// else. A host with no CA bundle at all (a FROM scratch image, Alpine without ca-certificates)
// still reaches every public HTTPS server, and a root added to the system store, or named by
// SSL_CERT_FILE or SSL_CERT_DIR, is not trusted, as before.
package tlsx

import (
	"crypto/tls"
	"net"
	"net/http"
	"time"
)

// curves are the key exchanges the Rust build's rustls offered (aws-lc-rs with
// prefer-post-quantum): the hybrid X25519MLKEM768 first, then X25519, P-256 and P-384. Go picks
// among them in its own order, which also puts X25519MLKEM768 first; listing them keeps out the
// other hybrids Go 1.26 adds by default.
var curves = []tls.CurveID{tls.X25519MLKEM768, tls.X25519, tls.CurveP256, tls.CurveP384}

// tls12Suites are rustls' TLS 1.2 suites: ECDHE with AES-GCM or ChaCha20-Poly1305 only. TLS 1.3
// suites are not configurable in Go, and its three are rustls' three.
var tls12Suites = []uint16{
	tls.TLS_ECDHE_ECDSA_WITH_AES_256_GCM_SHA384,
	tls.TLS_ECDHE_ECDSA_WITH_AES_128_GCM_SHA256,
	tls.TLS_ECDHE_ECDSA_WITH_CHACHA20_POLY1305_SHA256,
	tls.TLS_ECDHE_RSA_WITH_AES_256_GCM_SHA384,
	tls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256,
	tls.TLS_ECDHE_RSA_WITH_CHACHA20_POLY1305_SHA256,
}

// Config is rustls' setting, for either end: TLS 1.2 and 1.3, the rustls key exchanges with
// X25519MLKEM768 preferred, and rustls' TLS 1.2 suites. It has no roots and no certificates.
// Each call returns a new Config.
func Config() *tls.Config {
	return &tls.Config{
		MinVersion:       tls.VersionTLS12,
		CurvePreferences: curves,
		CipherSuites:     tls12Suites,
	}
}

// ClientConfig is the TLS setting of every outgoing HTTPS client: Config, Mozilla's roots
// alone (Roots), and ALPN http/1.1 only, as reqwest offered without its http2 feature. Each call
// returns a new Config.
func ClientConfig() *tls.Config {
	c := Config()
	c.RootCAs = Roots()
	c.NextProtos = []string{"http/1.1"}
	return c
}

// Transport is the HTTP transport an outgoing client starts from, set as the Rust build's
// reqwest was (rustls with webpki-roots; no http2, gzip or brotli feature): TLS from
// ClientConfig, HTTP/1.1 only, no compression asked for, and the proxy from the environment.
// connect, unless 0, bounds making the TCP connection, as reqwest's connect_timeout did. The
// rest is http.DefaultTransport's. Each call returns a new Transport with its own connections;
// set its other fields before its first request.
func Transport(connect time.Duration) *http.Transport {
	t := http.DefaultTransport.(*http.Transport).Clone()
	if connect > 0 {
		t.DialContext = (&net.Dialer{Timeout: connect, KeepAlive: 30 * time.Second}).DialContext
	}
	t.TLSClientConfig = ClientConfig()
	t.DisableCompression = true
	t.ForceAttemptHTTP2 = false
	var http1 http.Protocols
	http1.SetHTTP1(true)
	t.Protocols = &http1
	return t
}
