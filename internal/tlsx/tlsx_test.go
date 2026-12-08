package tlsx

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// roots.pem holds as many certificates as its header says, and Roots trusts them.
func TestRootsAreTheWholeBundle(t *testing.T) {
	m := regexp.MustCompile(`carried them into the\n# Rust build of myllra: (\d+) roots`).FindSubmatch(rootsPEM)
	if m == nil {
		t.Fatal("roots.pem has no header that counts its roots")
	}
	want, _ := strconv.Atoi(string(m[1]))
	_, n, err := parseRoots(rootsPEM)
	if err != nil || n != want || n < 100 {
		t.Fatalf("%d roots of %d: %v", n, want, err)
	}
	// One whose name constraint is applied, and one that every Let's Encrypt chain ends in.
	for _, label := range []string{"Label: TUBITAK Kamu SM SSL Kok Sertifikasi - Surum 1\nPermitted-DNS-Subtrees: .tr\n", "Label: ISRG Root X1\n"} {
		if !bytes.Contains(rootsPEM, []byte("-----BEGIN CERTIFICATE-----\n"+label)) {
			t.Errorf("no %q", label)
		}
	}
	if !Roots().Equal(roots()) {
		t.Error("Roots is not the bundle")
	}
}

// Each call of Roots is a pool of its own: adding to one leaves the next as it was.
func TestRootsIsANewPoolEachTime(t *testing.T) {
	ca := newCA(t, "Added CA", nil)
	pool := Roots()
	pool.AddCert(ca.cert)
	leaf := ca.issue(t, []string{"a.example"})
	if _, err := leaf.Verify(x509.VerifyOptions{Roots: pool}); err != nil {
		t.Fatal(err)
	}
	if _, err := leaf.Verify(x509.VerifyOptions{Roots: Roots()}); err == nil {
		t.Fatal("a root added to one pool is in the next")
	}
}

func TestClientConfigTrustsTheBundleAndOffersHTTP1(t *testing.T) {
	c := ClientConfig()
	if c.RootCAs == nil || !c.RootCAs.Equal(roots()) {
		t.Error("RootCAs is not Mozilla's roots")
	}
	if !slices.Equal(c.NextProtos, []string{"http/1.1"}) || c.MinVersion != tls.VersionTLS12 {
		t.Errorf("ALPN %q, version %x", c.NextProtos, c.MinVersion)
	}
	want := []tls.CurveID{tls.X25519MLKEM768, tls.X25519, tls.CurveP256, tls.CurveP384}
	if !slices.Equal(c.CurvePreferences, want) || !slices.Equal(Config().CurvePreferences, want) {
		t.Errorf("%v", c.CurvePreferences)
	}
	// A new Config each time.
	c.NextProtos[0] = "h2"
	if ClientConfig().NextProtos[0] != "http/1.1" {
		t.Error("the configs share their ALPN")
	}
}

// What the system trusts does not count: a root that SSL_CERT_FILE names is no root of a
// client's, as in the Rust build, which never read the system's roots.
func TestTheSystemsRootsAreNotTrusted(t *testing.T) {
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	srv.Config.ErrorLog = log.New(io.Discard, "", 0) // the refused handshake
	srv.StartTLS()
	defer srv.Close()
	file := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(file, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SSL_CERT_FILE", file)
	t.Setenv("SSL_CERT_DIR", t.TempDir())
	// When this process has not read the system's roots before, it reads them now, from that
	// file, and the system would trust the server.
	if system, err := x509.SystemCertPool(); err == nil {
		if _, err := srv.Certificate().Verify(x509.VerifyOptions{Roots: system}); err != nil {
			t.Log("the system's roots were read before SSL_CERT_FILE was set:", err)
		}
	}

	hc := &http.Client{Transport: Transport(time.Second)}
	defer hc.CloseIdleConnections()
	_, err := hc.Get(srv.URL)
	if _, ok := errors.AsType[x509.UnknownAuthorityError](err); !ok {
		t.Fatalf("the server's certificate was not refused as unknown: %v", err)
	}
}

// Transport speaks as reqwest did: HTTP/1.1 even to a server that offers h2, no compression,
// and the proxy from the environment.
func TestTransportIsReqwests(t *testing.T) {
	var got *http.Request
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r
		_, _ = io.WriteString(w, "ok")
	}))
	// The server would rather speak h2, so it does unless the client offers http/1.1 alone.
	srv.EnableHTTP2 = true
	srv.TLS = &tls.Config{NextProtos: []string{"h2", "http/1.1"}}
	srv.StartTLS()
	defer srv.Close()
	tr := Transport(time.Second)
	if tr.Proxy == nil {
		t.Error("no proxy from the environment")
	}
	// Trust the test server on top of the setting.
	tr.TLSClientConfig.RootCAs.AddCert(srv.Certificate())
	hc := &http.Client{Transport: tr}
	defer hc.CloseIdleConnections()
	resp, err := hc.Get(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.Proto != "HTTP/1.1" || resp.TLS == nil || resp.TLS.NegotiatedProtocol != "http/1.1" {
		t.Fatalf("%s, ALPN %q", resp.Proto, resp.TLS.NegotiatedProtocol)
	}
	if got.Header.Get("Accept-Encoding") != "" {
		t.Fatalf("asked for compression: %v", got.Header)
	}
}

// A root that Mozilla limits to some DNS subtrees vouches only for chains whose DNS names all
// lie in them, as webpki checked: the end entity's and the intermediates'.
func TestAConstrainedRootVouchesOnlyForItsSubtrees(t *testing.T) {
	ca := newCA(t, "Constrained CA", nil)
	data := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Headers: map[string]string{
		headerLabel: "Constrained CA", headerPermitted: ".example, exact.test",
	}, Bytes: ca.cert.Raw})
	pool, n, err := parseRoots(data)
	if err != nil || n != 1 {
		t.Fatal(n, err)
	}
	verify := func(leaf *x509.Certificate, intermediates ...*x509.Certificate) error {
		inter := x509.NewCertPool()
		for _, c := range intermediates {
			inter.AddCert(c)
		}
		_, err := leaf.Verify(x509.VerifyOptions{Roots: pool, Intermediates: inter})
		return err
	}
	for _, c := range []struct {
		names []string
		ok    bool
	}{
		{[]string{"a.example"}, true},
		{[]string{"A.B.EXAMPLE"}, true},
		{[]string{"*.x.example"}, true},
		{[]string{"exact.test", "www.exact.test", "a.example"}, true},
		{nil, true}, // only an IP address, which the constraint does not limit
		{[]string{"example"}, false},
		{[]string{"badexample"}, false},
		{[]string{"notexact.test"}, false},
		{[]string{"a.example", "b.other"}, false},
		{[]string{"a.example."}, false},
	} {
		leaf := ca.issue(t, c.names)
		if err := verify(leaf); (err == nil) != c.ok {
			t.Errorf("%q: %v", c.names, err)
		}
	}

	// An intermediate with a name outside spoils the chain below it.
	for _, c := range []struct {
		names []string
		ok    bool
	}{{nil, true}, {[]string{"ca.example"}, true}, {[]string{"ca.other"}, false}} {
		mid := ca.issueCA(t, c.names)
		if err := verify(mid.issue(t, []string{"a.example"}), mid.cert); (err == nil) != c.ok {
			t.Errorf("an intermediate named %q: %v", c.names, err)
		}
	}
}

// webpki's own cases (presented_matches_constraint_test, permitted), where an error is no match.
func TestInSubtreeIsWebpkis(t *testing.T) {
	for _, c := range []struct {
		name, subtree string
		in            bool
	}{
		{".", "", false},
		{"www.example.com.", "", false},
		{"www.example.com.", "www.example.com.", false},
		{"", "", false},
		{"example.com", "", true},
		{"*.example.com", "", true},
		{"www.example.com", ".example.com", true},
		{"www.example.com", ".EXAMPLE.COM", true},
		{"www.example.com", ".axample.com", false},
		{"www.example.com", ".xample.com", false},
		{"www.example.com", ".exampl.com", false},
		{"badexample.com", ".example.com", false},
		{"www.example.com", "example.com", true},
		{"www.example.com", "EXAMPLE.COM", true},
		{"www.example.com", "axample.com", false},
		{"www.example.com", "xample.com", false},
		{"www.example.com", "exampl.com", false},
		{"badexample.com", "example.com", false},
		{"*.example.com", ".example.com", true},
		{"*.example.com", "example.com", true},
		{"*.example.com", "www.example.com", false},
		{"*.example.com", "www.EXAMPLE.COM", false},
		{"*.example.com", "www.axample.com", false},
		{"*.example.com", ".xample.com", false},
		{"*.example.com", "xample.com", false},
		{"*.example.com", ".exampl.com", false},
		{"*.example.com", "exampl.com", false},
		{"www.example.com", "www.example.com", true},
		// And the one Mozilla's list uses.
		{"kamu.gov.tr", ".tr", true},
		{"tr", ".tr", false},
		{"example.com", ".tr", false},
	} {
		if got := inSubtree(c.name, c.subtree); got != c.in {
			t.Errorf("%q in %q: %v", c.name, c.subtree, got)
		}
	}
	// The subtrees webpki refuses as constraints are refused when read.
	for _, subtree := range []string{"", ".", "example.com.", "*.example.com"} {
		if validSubtree(subtree) {
			t.Errorf("%q", subtree)
		}
	}
}

// Anything roots.pem could say that parseRoots does not apply is refused, so no root is ever
// trusted for more than webpki trusted it.
func TestParseRootsRefusesWhatItCannotApply(t *testing.T) {
	ca := newCA(t, "CA", nil)
	block := func(headers map[string]string) []byte {
		return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Headers: headers, Bytes: ca.cert.Raw})
	}
	for name, data := range map[string][]byte{
		"nothing":            nil,
		"another header":     block(map[string]string{"Excluded-DNS-Subtrees": ".example"}),
		"no subtree":         block(map[string]string{headerPermitted: ""}),
		"a wildcard subtree": block(map[string]string{headerPermitted: "*.example"}),
		"another block":      pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: []byte{1}}),
		"no certificate":     pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: []byte{1}}),
	} {
		if _, _, err := parseRoots(data); err == nil {
			t.Errorf("%s: read", name)
		}
	}
	if _, n, err := parseRoots(append([]byte("# a comment\n\n"), block(map[string]string{headerLabel: "CA"})...)); err != nil || n != 1 {
		t.Fatal(n, err)
	}
}

// ---- test certificates ----------------------------------------------------------------------

type testCA struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
}

var serial int64

func newKey(t *testing.T) *ecdsa.PrivateKey {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return key
}

func create(t *testing.T, template *x509.Certificate, parent *testCA, key *ecdsa.PrivateKey) *x509.Certificate {
	t.Helper()
	serial++
	template.SerialNumber = big.NewInt(serial)
	template.NotBefore, template.NotAfter = time.Now().Add(-time.Hour), time.Now().Add(time.Hour)
	issuer, signer := template, key
	if parent != nil {
		issuer, signer = parent.cert, parent.key
	}
	der, err := x509.CreateCertificate(rand.Reader, template, issuer, &key.PublicKey, signer)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return cert
}

// newCA is a CA named name, self-signed, or signed by parent.
func newCA(t *testing.T, name string, parent *testCA) *testCA {
	t.Helper()
	key := newKey(t)
	return &testCA{cert: create(t, &x509.Certificate{
		Subject: pkix.Name{CommonName: name}, IsCA: true, BasicConstraintsValid: true,
		KeyUsage: x509.KeyUsageCertSign,
	}, parent, key), key: key}
}

// issueCA is an intermediate CA under ca with these DNS names.
func (ca *testCA) issueCA(t *testing.T, names []string) *testCA {
	t.Helper()
	key := newKey(t)
	return &testCA{cert: create(t, &x509.Certificate{
		Subject: pkix.Name{CommonName: "Intermediate " + strings.Join(names, " ")}, IsCA: true,
		BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign, DNSNames: names,
	}, ca, key), key: key}
}

// issue is an end entity under ca with these DNS names and the address 127.0.0.1.
func (ca *testCA) issue(t *testing.T, names []string) *x509.Certificate {
	t.Helper()
	return create(t, &x509.Certificate{
		Subject: pkix.Name{CommonName: "leaf"}, DNSNames: names, IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1)},
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}, ca, newKey(t))
}
