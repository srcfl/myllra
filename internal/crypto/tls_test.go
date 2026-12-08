package crypto

import (
	"bytes"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/pem"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/srcfl/myllra/internal/jsonx"
)

// needsWire skips a test whose texts quote a path while jsonx.RustDebugString is still a stub:
// the wire unit ports it. Once wire is merged it skips nothing.
func needsWire(t *testing.T) {
	t.Helper()
	defer func() {
		if r := recover(); r != nil {
			if text, ok := r.(string); ok && strings.HasPrefix(text, "not ported:") {
				t.Skipf("jsonx.RustDebugString: %s", text)
			}
			panic(r)
		}
	}()
	jsonx.RustDebugString("x")
}

// selfSigned makes a certificate for localhost signed by key.
func selfSigned(t *testing.T, key any, public any) []byte {
	t.Helper()
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "localhost"},
		DNSNames:     []string{"localhost"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, public, key)
	if err != nil {
		t.Fatal(err)
	}
	return pemBlock("CERTIFICATE", der)
}

func pemBlock(label string, der []byte) []byte {
	return pem.EncodeToMemory(&pem.Block{Type: label, Bytes: der})
}

func pkcs8(t *testing.T, key any) []byte {
	t.Helper()
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return pemBlock("PRIVATE KEY", der)
}

func ecKey(t *testing.T) *ecdsa.PrivateKey {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return key
}

// writeFiles writes name → content into a new directory and returns it.
func writeFiles(t *testing.T, files map[string][]byte) string {
	t.Helper()
	dir := t.TempDir()
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(dir, name), content, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// serverFor loads the server setting from a fresh certificate and key, and returns it with a
// pool that trusts the certificate.
func serverFor(t *testing.T, tls13Only bool) (*tls.Config, *x509.CertPool) {
	t.Helper()
	key := ecKey(t)
	cert := selfSigned(t, key, &key.PublicKey)
	dir := writeFiles(t, map[string][]byte{"cert.pem": cert, "key.pem": pkcs8(t, key)})
	config, err := ServerTLSConfig(filepath.Join(dir, "cert.pem"), filepath.Join(dir, "key.pem"), tls13Only)
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AppendCertsFromPEM(cert)
	return config, roots
}

// handshake runs both sides over a pipe and returns what the client saw.
func handshake(t *testing.T, server, client *tls.Config) (tls.ConnectionState, error) {
	t.Helper()
	serverEnd, clientEnd := net.Pipe()
	defer serverEnd.Close()
	defer clientEnd.Close()
	go func() {
		s := tls.Server(serverEnd, server)
		_ = s.Handshake()
		_ = s.Close()
	}()
	c := tls.Client(clientEnd, client)
	err := c.Handshake()
	return c.ConnectionState(), err
}

// crypto.rs tests::pqc_provider_prefers_x25519_mlkem768_first
func TestPQCProviderPrefersX25519MLKEM768First(t *testing.T) {
	want := []tls.CurveID{tls.X25519MLKEM768, tls.X25519, tls.CurveP256, tls.CurveP384}
	server, _ := serverFor(t, false)
	for _, config := range []*tls.Config{ClientTLSConfig(), server} {
		if !slices.Equal(config.CurvePreferences, want) {
			t.Fatalf("%v", config.CurvePreferences)
		}
	}
}

// A Go client and a Go server agree on X25519MLKEM768, TLS 1.3 and h2.
func TestTheHandshakeIsPostQuantum(t *testing.T) {
	server, roots := serverFor(t, false)
	client := ClientTLSConfig()
	client.RootCAs, client.ServerName, client.NextProtos = roots, "localhost", []string{"h2", "http/1.1"}
	state, err := handshake(t, server, client)
	if err != nil {
		t.Fatal(err)
	}
	if state.CurveID != tls.X25519MLKEM768 || state.Version != tls.VersionTLS13 || state.NegotiatedProtocol != "h2" {
		t.Fatalf("curve %s, version %x, ALPN %q", state.CurveID, state.Version, state.NegotiatedProtocol)
	}
}

func TestTLS13OnlyRefusesTLS12(t *testing.T) {
	for _, tls13Only := range []bool{false, true} {
		server, roots := serverFor(t, tls13Only)
		client := ClientTLSConfig()
		client.RootCAs, client.ServerName, client.MaxVersion = roots, "localhost", tls.VersionTLS12
		state, err := handshake(t, server, client)
		if tls13Only {
			if err == nil {
				t.Fatal("a TLS 1.2 client got through")
			}
			continue
		}
		if err != nil || state.Version != tls.VersionTLS12 || !slices.Contains(tls12Suites, state.CipherSuite) {
			t.Fatalf("%v: version %x, suite %s", err, state.Version, tls.CipherSuiteName(state.CipherSuite))
		}
	}
}

// Every key rustls loaded loads: RSA in PKCS #1 and #8, ECDSA in SEC 1 and PKCS #8, Ed25519.
func TestEveryKindOfKeyLoads(t *testing.T) {
	ec := ecKey(t)
	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	edPublic, edKey, _ := ed25519.GenerateKey(rand.Reader)
	sec1, _ := x509.MarshalECPrivateKey(ec)
	for name, pair := range map[string][2][]byte{
		"ecdsa pkcs8": {selfSigned(t, ec, &ec.PublicKey), pkcs8(t, ec)},
		"ecdsa sec1":  {selfSigned(t, ec, &ec.PublicKey), pemBlock("EC PRIVATE KEY", sec1)},
		"rsa pkcs1":   {selfSigned(t, rsaKey, &rsaKey.PublicKey), pemBlock("RSA PRIVATE KEY", x509.MarshalPKCS1PrivateKey(rsaKey))},
		"rsa pkcs8":   {selfSigned(t, rsaKey, &rsaKey.PublicKey), pkcs8(t, rsaKey)},
		"ed25519":     {selfSigned(t, edKey, edPublic), pkcs8(t, edKey)},
	} {
		dir := writeFiles(t, map[string][]byte{"cert.pem": pair[0], "key.pem": pair[1]})
		if _, err := ServerTLSConfig(filepath.Join(dir, "cert.pem"), filepath.Join(dir, "key.pem"), false); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	// An X25519 key cannot sign, so it is no server key.
	x, _ := ecdh.X25519().GenerateKey(rand.Reader)
	dir := writeFiles(t, map[string][]byte{"cert.pem": selfSigned(t, ec, &ec.PublicKey), "key.pem": pkcs8(t, x)})
	_, err = ServerTLSConfig(filepath.Join(dir, "cert.pem"), filepath.Join(dir, "key.pem"), false)
	if err == nil || !strings.HasSuffix(err.Error(), "failed to parse private key as RSA, ECDSA, or EdDSA") {
		t.Fatal(err)
	}
}

// myllra serve fails on the same files with the same line as the Rust build. The texts are the
// Rust build's (leaves-oracle's tls.load, run on these files with these names).
func TestLoadErrorsReadAsRust(t *testing.T) {
	needsWire(t)
	key, other := ecKey(t), ecKey(t)
	cert, keyPEM := selfSigned(t, key, &key.PublicKey), pkcs8(t, key)
	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	t.Chdir(writeFiles(t, map[string][]byte{
		"ec.crt":                cert,
		"ec.key":                keyPEM,
		"other.key":             pkcs8(t, other),
		"rsa1.key":              pemBlock("RSA PRIVATE KEY", x509.MarshalPKCS1PrivateKey(rsaKey)),
		"empty.pem":             nil,
		"garbage.pem":           []byte("hello\n"),
		"badb64.pem":            []byte("-----BEGIN CERTIFICATE-----\nnot base64!!\n-----END CERTIFICATE-----\n"),
		"noend.pem":             []byte("-----BEGIN CERTIFICATE-----\nMIIB\n"),
		"junkkey.pem":           []byte("-----BEGIN PRIVATE KEY-----\nAAAA\n-----END PRIVATE KEY-----\n"),
		"junkcert.pem":          []byte("-----BEGIN CERTIFICATE-----\nAAAA\n-----END CERTIFICATE-----\n"),
		"premature.pem":         []byte("-----BEGIN CERTIFICATE-----\nAA=AAAAA\n-----END CERTIFICATE-----\n"),
		"trailing.pem":          []byte("-----BEGIN CERTIFICATE-----\nAAAAA\n-----END CERTIFICATE-----\n"),
		"illegal.pem":           []byte("-----BEGIN CERTIFICATE----\nAAAA\n-----END CERTIFICATE-----\n"),
		"unknown-then-cert.pem": append([]byte("-----BEGIN FOO-----\n!!!\n-----END FOO-----\n"), cert...),
		"crlf.crt":              bytes.ReplaceAll(cert, []byte("\n"), []byte("\r\n")),
		"key-then-bad.pem":      append(append([]byte("junk before\n"), keyPEM...), "-----BEGIN CERTIFICATE-----\n!!\n"...),
		"begin-twice.pem":       append([]byte("-----BEGIN CERTIFICATE-----\nAAAA\n"), cert...),
	}))
	if err := os.Mkdir("adir", 0o700); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ cert, key, want string }{
		{"ec.crt", "ec.key", ""},
		{"missing.crt", "ec.key", `could not open TLS certificate "missing.crt": No such file or directory (os error 2)`},
		{"ec.crt", "missing.key", `could not open TLS private key "missing.key": No such file or directory (os error 2)`},
		{"adir", "ec.key", `could not parse TLS certificates from "adir": Is a directory (os error 21)`},
		{"ec.crt", "adir", `could not parse TLS private key from "adir": Is a directory (os error 21)`},
		{"empty.pem", "ec.key", `no certificates found in "empty.pem"`},
		{"garbage.pem", "ec.key", `no certificates found in "garbage.pem"`},
		{"badb64.pem", "ec.key", `could not parse TLS certificates from "badb64.pem": InvalidCharacter(33)`},
		{"noend.pem", "ec.key", `could not parse TLS certificates from "noend.pem": section end "CERTIFICATE" missing`},
		{"ec.key", "ec.key", `no certificates found in "ec.key"`},
		{"ec.crt", "ec.crt", `no private key found in "ec.crt"`},
		{"ec.crt", "empty.pem", `no private key found in "empty.pem"`},
		{"ec.crt", "junkkey.pem", "TLS certificate and private key do not match: unexpected error: failed to parse private key as RSA, ECDSA, or EdDSA"},
		{"ec.crt", "other.key", "TLS certificate and private key do not match: keys may not be consistent: KeyMismatch"},
		{"ec.crt", "rsa1.key", "TLS certificate and private key do not match: keys may not be consistent: KeyMismatch"},
		{"junkcert.pem", "ec.key", "TLS certificate and private key do not match: invalid peer certificate: BadEncoding"},
		{"ec.crt", "badb64.pem", `could not parse TLS private key from "badb64.pem": InvalidCharacter(33)`},
		{"ec.crt", "noend.pem", `could not parse TLS private key from "noend.pem": section end "CERTIFICATE" missing`},
		{"ec.crtä\a\"x", "ec.key", `could not open TLS certificate "ec.crtä\u{7}\"x": No such file or directory (os error 2)`},
		{"premature.pem", "ec.key", `could not parse TLS certificates from "premature.pem": PrematurePadding`},
		{"trailing.pem", "ec.key", `could not parse TLS certificates from "trailing.pem": InvalidTrailingPadding`},
		{"illegal.pem", "ec.key", `could not parse TLS certificates from "illegal.pem": illegal section start: "-----BEGIN CERTIFICATE----\n"`},
		{"unknown-then-cert.pem", "ec.key", ""},
		{"crlf.crt", "ec.key", ""},
		{"ec.crt", "key-then-bad.pem", ""},
		{"key-then-bad.pem", "ec.key", `could not parse TLS certificates from "key-then-bad.pem": section end "CERTIFICATE" missing`},
		{"begin-twice.pem", "ec.key", "TLS certificate and private key do not match: invalid peer certificate: BadEncoding"},
	} {
		_, err := ServerTLSConfig(c.cert, c.key, false)
		got := ""
		if err != nil {
			got = err.Error()
		}
		if got != c.want {
			t.Errorf("%s, %s:\n got %s\nwant %s", c.cert, c.key, got, c.want)
		}
	}
}

// The base64 inside a PEM section decodes as rustls-pki-types decodes it.
func TestPEMBase64(t *testing.T) {
	for n := range 70 {
		data := make([]byte, n)
		_, _ = rand.Read(data)
		text := base64.StdEncoding.EncodeToString(data)
		for _, spelled := range []string{text, strings.TrimRight(text, "="), wrap(text, 7), " \t" + wrap(text, 4) + "\r\n\v\f"} {
			got, err := decodePEMBase64([]byte(spelled))
			if err != nil || !bytes.Equal(got, data) {
				t.Fatalf("%q: %x, %v", spelled, got, err)
			}
		}
	}
	for in, want := range map[string]string{
		"AA!A": "InvalidCharacter(33)", "AA-A": "InvalidCharacter(45)", "AA_A": "InvalidCharacter(95)",
		"AA=AAAAA": "PrematurePadding", "A=AAAAAAAAAA": "PrematurePadding", "AAAA=AAAA": "PrematurePadding",
		"AAAAA": "InvalidTrailingPadding", "A": "InvalidTrailingPadding", "A===": "InvalidTrailingPadding",
		"AAA==": "PrematurePadding",
	} {
		if _, err := decodePEMBase64([]byte(in)); err == nil || err.Error() != want {
			t.Errorf("%q: got %v, want %s", in, err, want)
		}
	}
	// Bits past the last byte are not checked.
	if got, err := decodePEMBase64([]byte("AB==")); err != nil || !bytes.Equal(got, []byte{0}) {
		t.Fatal(got, err)
	}
}

func wrap(s string, width int) string {
	var out strings.Builder
	for len(s) > width {
		out.WriteString(s[:width] + "\n")
		s = s[width:]
	}
	out.WriteString(s)
	return out.String()
}
