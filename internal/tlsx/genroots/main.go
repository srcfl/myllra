// Command genroots writes internal/tlsx/roots.pem from the source of the webpki-roots crate:
// Mozilla's root certificates for TLS servers, which the Rust build of myllra carried in its
// binary (reqwest's rustls-tls-webpki-roots) and trusted alone.
//
//	go run ./internal/tlsx/genroots <webpki-roots crate folder> > internal/tlsx/roots.pem
//
// The crate folder needs no Rust: it is the unpacked .crate file, a gzipped tar, from
// https://static.crates.io/crates/webpki-roots/webpki-roots-<version>.crate.
//
// The crate's src/lib.rs holds each root twice: the certificate, in a comment, and the trust
// anchor webpki used (subject, public key, Mozilla's name constraints). genroots writes each
// certificate whose subject and key are those of its anchor, in the crate's order, with its
// label and the constraints as PEM headers. It stops on anything it cannot carry over exactly,
// such as an anchor without a certificate or a constraint other than permitted DNS names.
package main

import (
	"bytes"
	"crypto/x509"
	"encoding/asn1"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

func main() {
	if len(os.Args) != 2 {
		fmt.Fprintln(os.Stderr, "usage: genroots <webpki-roots crate folder> > internal/tlsx/roots.pem")
		os.Exit(2)
	}
	if err := run(os.Args[1], os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "genroots:", err)
		os.Exit(1)
	}
}

func run(crate string, w io.Writer) error {
	manifest, err := os.ReadFile(filepath.Join(crate, "Cargo.toml"))
	if err != nil {
		return err
	}
	version, err := crateVersion(manifest)
	if err != nil {
		return err
	}
	src, err := os.ReadFile(filepath.Join(crate, "src", "lib.rs"))
	if err != nil {
		return err
	}
	out, err := generate(version, src)
	if err != nil {
		return err
	}
	_, err = w.Write(out)
	return err
}

// PEM headers of roots.pem; internal/tlsx reads them.
const (
	headerLabel     = "Label"
	headerPermitted = "Permitted-DNS-Subtrees"
)

// root is one entry of TLS_SERVER_ROOTS.
type root struct {
	label     string
	der       []byte
	permitted []string
}

// generate is roots.pem for the lib.rs of webpki-roots version.
func generate(version string, src []byte) ([]byte, error) {
	roots, err := parseRoots(src)
	if err != nil {
		return nil, err
	}
	var b bytes.Buffer
	fmt.Fprintf(&b, `# Mozilla's root certificates for TLS servers, as webpki-roots %s carried them into the
# Rust build of myllra: %d roots. internal/tlsx trusts these and no others.
#
# Written by internal/tlsx/genroots from the crate's src/lib.rs; do not edit it by hand.
# %s: the names below the root must lie in these DNS subtrees, as
# Mozilla constrains it. The data is under the CDLA-Permissive-2.0 (LICENSE-roots).

`, version, len(roots), headerPermitted)
	for _, r := range roots {
		headers := map[string]string{headerLabel: r.label}
		if len(r.permitted) > 0 {
			headers[headerPermitted] = strings.Join(r.permitted, ", ")
		}
		if err := pem.Encode(&b, &pem.Block{Type: "CERTIFICATE", Headers: headers, Bytes: r.der}); err != nil {
			return nil, err
		}
	}
	return b.Bytes(), nil
}

var (
	versionRe = regexp.MustCompile(`(?m)^name = "webpki-roots"\s*\nversion = "([^"]+)"`)
	// One root: its comment, then its anchor.
	entryRe = regexp.MustCompile(`(?s)/\*(.*?)\*/\s*TrustAnchor \{\s*` +
		`subject: Der::from_slice\(b"((?:[^"\\]|\\.)*)"\),\s*` +
		`subject_public_key_info: Der::from_slice\(b"((?:[^"\\]|\\.)*)"\),\s*` +
		`name_constraints: (?:None|Some\(Der::from_slice\(b"((?:[^"\\]|\\.)*)"\)\)),?\s*\}`)
	labelRe = regexp.MustCompile(`(?m)^\s*\* Label: "(.*)"\s*$`)
	pemRe   = regexp.MustCompile(`(?s)-----BEGIN CERTIFICATE-----(.*?)-----END CERTIFICATE-----`)
)

func crateVersion(manifest []byte) (string, error) {
	m := versionRe.FindSubmatch(manifest)
	if m == nil {
		return "", errors.New("Cargo.toml is not that of webpki-roots")
	}
	return string(m[1]), nil
}

func parseRoots(src []byte) ([]root, error) {
	anchors := bytes.Count(src, []byte("TrustAnchor {"))
	matches := entryRe.FindAllSubmatch(src, -1)
	if anchors == 0 || len(matches) != anchors {
		return nil, fmt.Errorf("read %d roots of the %d trust anchors in lib.rs", len(matches), anchors)
	}
	roots := make([]root, 0, len(matches))
	for _, m := range matches {
		r, err := parseRoot(m[1], m[2], m[3], m[4])
		if err != nil {
			return nil, err
		}
		roots = append(roots, r)
	}
	return roots, nil
}

// parseRoot reads one root from its comment and the byte strings of its anchor.
func parseRoot(comment, subject, spki, constraints []byte) (root, error) {
	label := labelRe.FindSubmatch(comment)
	if label == nil {
		return root{}, fmt.Errorf("a root without a label: %.80s", comment)
	}
	r := root{label: string(label[1])}
	block := pemRe.FindSubmatch(comment)
	if block == nil {
		return root{}, fmt.Errorf("%s: no certificate in its comment", r.label)
	}
	var b64 strings.Builder
	for line := range strings.Lines(string(block[1])) {
		b64.WriteString(strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line), "*")))
	}
	p, _ := pem.Decode([]byte("-----BEGIN CERTIFICATE-----\n" + b64.String() + "\n-----END CERTIFICATE-----\n"))
	if p == nil {
		return root{}, fmt.Errorf("%s: the certificate is not base64", r.label)
	}
	cert, err := x509.ParseCertificate(p.Bytes)
	if err != nil {
		return root{}, fmt.Errorf("%s: %w", r.label, err)
	}
	r.der = cert.Raw

	// The anchor holds the insides of the subject and key SEQUENCEs.
	for _, part := range []struct {
		name         string
		escaped, der []byte
	}{{"subject", subject, cert.RawSubject}, {"public key", spki, cert.RawSubjectPublicKeyInfo}} {
		want, err := unescape(part.escaped)
		if err != nil {
			return root{}, fmt.Errorf("%s: its %s: %w", r.label, part.name, err)
		}
		var outer asn1.RawValue
		if _, err := asn1.Unmarshal(part.der, &outer); err != nil || !bytes.Equal(outer.Bytes, want) {
			return root{}, fmt.Errorf("%s: the certificate's %s is not its anchor's", r.label, part.name)
		}
	}
	if constraints != nil {
		der, err := unescape(constraints)
		if err != nil {
			return root{}, fmt.Errorf("%s: its name constraints: %w", r.label, err)
		}
		if r.permitted, err = permittedDNS(der); err != nil {
			return root{}, fmt.Errorf("%s: %w", r.label, err)
		}
	}
	return r, nil
}

// permittedDNS reads the insides of a NameConstraints SEQUENCE that holds only permitted
// subtrees of DNS names, the one kind internal/tlsx applies.
func permittedDNS(der []byte) ([]string, error) {
	var permitted asn1.RawValue
	rest, err := asn1.Unmarshal(der, &permitted)
	if err != nil || len(rest) > 0 || permitted.Class != asn1.ClassContextSpecific || permitted.Tag != 0 || !permitted.IsCompound {
		return nil, errors.New("name constraints other than permitted subtrees")
	}
	var names []string
	for inner := permitted.Bytes; len(inner) > 0; {
		var subtree asn1.RawValue
		if inner, err = asn1.Unmarshal(inner, &subtree); err != nil || subtree.Tag != asn1.TagSequence {
			return nil, errors.New("a permitted subtree that is not a GeneralSubtree")
		}
		var name asn1.RawValue
		rest, err := asn1.Unmarshal(subtree.Bytes, &name)
		if err != nil || len(rest) > 0 || name.Class != asn1.ClassContextSpecific || name.Tag != 2 || name.IsCompound {
			return nil, errors.New("a permitted subtree that is not a DNS name, or has a minimum or maximum")
		}
		// Not one webpki would refuse (empty, absolute, a wildcard), nor one a header cannot hold.
		if s := string(name.Bytes); s == "" || strings.HasSuffix(s, ".") || strings.ContainsAny(s, "*, \t\r\n") {
			return nil, fmt.Errorf("the DNS subtree %q", name.Bytes)
		}
		names = append(names, string(name.Bytes))
	}
	if len(names) == 0 {
		return nil, errors.New("empty permitted subtrees")
	}
	return names, nil
}

// unescape reads the inside of a Rust byte string literal, b"...".
func unescape(s []byte) ([]byte, error) {
	out := make([]byte, 0, len(s))
	for i := 0; i < len(s); i++ {
		if s[i] != '\\' {
			out = append(out, s[i])
			continue
		}
		if i+1 >= len(s) {
			return nil, errors.New("a byte string that ends in \\")
		}
		i++
		switch s[i] {
		case 'x':
			if i+3 > len(s) {
				return nil, errors.New("a cut-off \\x escape")
			}
			n, err := strconv.ParseUint(string(s[i+1:i+3]), 16, 8)
			if err != nil {
				return nil, fmt.Errorf("the escape \\x%s", s[i+1:i+3])
			}
			out = append(out, byte(n))
			i += 2
		case 'n':
			out = append(out, '\n')
		case 'r':
			out = append(out, '\r')
		case 't':
			out = append(out, '\t')
		case '0':
			out = append(out, 0)
		case '\\', '"', '\'':
			out = append(out, s[i])
		default:
			return nil, fmt.Errorf("the escape \\%c", s[i])
		}
	}
	return out, nil
}
