package main

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"encoding/base64"
	"encoding/pem"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

// The roots.pem in the tree is what genroots writes from the webpki-roots it names, when that
// crate is in Cargo's registry on this machine, and that is the webpki-roots the Rust build
// locks.
func TestRootsPEMIsWebpkiRoots(t *testing.T) {
	committed, err := os.ReadFile("../roots.pem")
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`as webpki-roots (\S+) carried them`).FindSubmatch(committed)
	if m == nil {
		t.Fatal("roots.pem does not name its webpki-roots")
	}
	version := string(m[1])
	if lock, err := os.ReadFile("../../../Cargo.lock"); err == nil &&
		!bytes.Contains(lock, []byte("name = \"webpki-roots\"\nversion = \""+version+"\"")) {
		t.Errorf("Cargo.lock has no webpki-roots %s: write roots.pem again from the one it has", version)
	}
	home := os.Getenv("CARGO_HOME")
	if home == "" {
		dir, err := os.UserHomeDir()
		if err != nil {
			t.Skip("no home folder")
		}
		home = filepath.Join(dir, ".cargo")
	}
	crates, _ := filepath.Glob(filepath.Join(home, "registry", "src", "*", "webpki-roots-"+version))
	if len(crates) == 0 {
		t.Skipf("webpki-roots %s is not in Cargo's registry here", version)
	}
	var out bytes.Buffer
	if err := run(crates[0], &out); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(out.Bytes(), committed) {
		t.Fatalf("roots.pem is not what genroots writes from %s", crates[0])
	}
}

// A lib.rs entry as webpki-roots writes it, for a certificate of our own.
func entry(t *testing.T, label string, cert *x509.Certificate, subject, spki, constraints []byte) string {
	t.Helper()
	var comment strings.Builder
	fmt.Fprintf(&comment, "  /*\n   * Issuer: CN=x\n   * Label: %q\n   * -----BEGIN CERTIFICATE-----\n", label)
	b64 := base64.StdEncoding.EncodeToString(cert.Raw)
	for len(b64) > 64 {
		fmt.Fprintf(&comment, "   * %s\n", b64[:64])
		b64 = b64[64:]
	}
	fmt.Fprintf(&comment, "   * %s\n   * -----END CERTIFICATE-----\n   */\n", b64)
	nc := "None"
	if constraints != nil {
		nc = `Some(Der::from_slice(b"` + rustEscape(constraints) + `"))`
	}
	return comment.String() + "  TrustAnchor {\n    subject: Der::from_slice(b\"" + rustEscape(subject) +
		"\"),\n    subject_public_key_info: Der::from_slice(b\"" + rustEscape(spki) +
		"\"),\n    name_constraints: " + nc + "\n  },\n\n"
}

// rustEscape writes bytes as the inside of a Rust byte string, as webpki-roots' generator does.
func rustEscape(b []byte) string {
	var s strings.Builder
	for _, c := range b {
		switch {
		case c == '\n':
			s.WriteString(`\n`)
		case c == '\r':
			s.WriteString(`\r`)
		case c == '\t':
			s.WriteString(`\t`)
		case c == '"' || c == '\\' || c == '\'':
			s.WriteByte('\\')
			s.WriteByte(c)
		case c >= 0x20 && c < 0x7f:
			s.WriteByte(c)
		default:
			fmt.Fprintf(&s, `\x%02x`, c)
		}
	}
	return s.String()
}

func inside(t *testing.T, der []byte) []byte {
	t.Helper()
	var outer asn1.RawValue
	if _, err := asn1.Unmarshal(der, &outer); err != nil {
		t.Fatal(err)
	}
	return outer.Bytes
}

func selfSigned(t *testing.T, name string) *x509.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: name, Organization: []string{`Quote " and \ back`}},
		NotBefore: time.Now(), NotAfter: time.Now().Add(time.Hour), IsCA: true, BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return cert
}

const head = "use pki_types::{Der, TrustAnchor};\n\npub const TLS_SERVER_ROOTS: &[TrustAnchor<'static>] = &[\n"

func TestGenerateWritesEachRootWithItsConstraints(t *testing.T) {
	a, b := selfSigned(t, "Root A"), selfSigned(t, "Root B")
	// Permitted subtrees .tr and example.com: [0] { SEQUENCE { [2] ".tr" }, SEQUENCE { [2] "example.com" } }.
	constraints := []byte("\xa0\x16\x30\x05\x82\x03.tr\x30\x0d\x82\x0bexample.com")
	src := head + entry(t, "Root A", a, inside(t, a.RawSubject), inside(t, a.RawSubjectPublicKeyInfo), nil) +
		entry(t, "Root B", b, inside(t, b.RawSubject), inside(t, b.RawSubjectPublicKeyInfo), constraints) + "];\n"
	out, err := generate("9.9.9", []byte(src))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.HasPrefix(out, []byte("# Mozilla's root certificates for TLS servers, as webpki-roots 9.9.9 carried them into the\n# Rust build of myllra: 2 roots.")) {
		t.Fatalf("%s", out)
	}
	var blocks []*pem.Block
	for rest := out; ; {
		var block *pem.Block
		if block, rest = pem.Decode(rest); block == nil {
			break
		}
		blocks = append(blocks, block)
	}
	if len(blocks) != 2 || !bytes.Equal(blocks[0].Bytes, a.Raw) || !bytes.Equal(blocks[1].Bytes, b.Raw) {
		t.Fatalf("%d blocks", len(blocks))
	}
	if h := blocks[0].Headers; len(h) != 1 || h[headerLabel] != "Root A" {
		t.Errorf("%v", h)
	}
	if h := blocks[1].Headers; len(h) != 2 || h[headerLabel] != "Root B" || h[headerPermitted] != ".tr, example.com" {
		t.Errorf("%v", h)
	}
}

// genroots writes nothing it cannot carry over exactly.
func TestGenerateRefusesWhatItCannotCarry(t *testing.T) {
	a, b := selfSigned(t, "Root A"), selfSigned(t, "Root B")
	subject, spki := inside(t, a.RawSubject), inside(t, a.RawSubjectPublicKeyInfo)
	for name, src := range map[string]string{
		"no roots":               head + "];\n",
		"another subject":        head + entry(t, "A", a, inside(t, b.RawSubject), spki, nil) + "];\n",
		"another key":            head + entry(t, "A", a, subject, inside(t, b.RawSubjectPublicKeyInfo), nil) + "];\n",
		"excluded subtrees":      head + entry(t, "A", a, subject, spki, []byte("\xa1\x07\x30\x05\x82\x03.tr")) + "];\n",
		"an IP subtree":          head + entry(t, "A", a, subject, spki, []byte("\xa0\x0a\x30\x08\x87\x06\x0a\x00\x00\x00\xff\x00")) + "];\n",
		"an absolute subtree":    head + entry(t, "A", a, subject, spki, []byte("\xa0\x08\x30\x06\x82\x04.tr.")) + "];\n",
		"an anchor with no cert": head + "  TrustAnchor {\n    subject: Der::from_slice(b\"\"),\n    subject_public_key_info: Der::from_slice(b\"\"),\n    name_constraints: None\n  },\n];\n",
	} {
		if out, err := generate("1", []byte(src)); err == nil {
			t.Errorf("%s: wrote %d bytes", name, len(out))
		}
	}
}

func TestUnescapeReadsRustByteStrings(t *testing.T) {
	all := make([]byte, 256)
	for i := range all {
		all[i] = byte(i)
	}
	if got, err := unescape([]byte(rustEscape(all))); err != nil || !bytes.Equal(got, all) {
		t.Fatal(got, err)
	}
	if got, err := unescape([]byte(`\0\'a`)); err != nil || string(got) != "\x00'a" {
		t.Fatal(got, err)
	}
	for _, bad := range []string{`\`, `\x4`, `\xzz`, `\q`} {
		if _, err := unescape([]byte(bad)); err == nil {
			t.Errorf("%q", bad)
		}
	}
}
