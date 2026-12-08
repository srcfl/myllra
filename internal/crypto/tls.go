package crypto

import (
	"crypto"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"syscall"

	"github.com/srcfl/myllra/internal/jsonx"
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

// ClientTLSConfig is the TLS setting of every outgoing HTTPS client: TLS 1.2 and 1.3, the
// rustls key exchanges with X25519MLKEM768 preferred, and the system's roots (the Rust build
// carried webpki-roots, Mozilla's list, in the binary). Each call returns a new Config.
func ClientTLSConfig() *tls.Config {
	return &tls.Config{
		MinVersion:       tls.VersionTLS12,
		CurvePreferences: curves,
		CipherSuites:     tls12Suites,
	}
}

// ServerTLSConfig loads the PEM certificate chain and private key for direct TLS
// (MYLLRA_TLS_CERT, MYLLRA_TLS_KEY) into the server's TLS setting: X25519MLKEM768 preferred,
// TLS 1.2 and 1.3, or TLS 1.3 only when tls13Only, and ALPN h2 then http/1.1.
//
// The files are read as the Rust build read them, and a failure says what the Rust build said,
// so myllra serve fails on the same files with the same line.
func ServerTLSConfig(certPath, keyPath string, tls13Only bool) (*tls.Config, error) {
	cert, err := loadKeyPair(certPath, keyPath)
	if err != nil {
		return nil, err
	}
	config := &tls.Config{
		Certificates:     []tls.Certificate{cert},
		MinVersion:       tls.VersionTLS12,
		CurvePreferences: curves,
		CipherSuites:     tls12Suites,
		NextProtos:       []string{"h2", "http/1.1"},
	}
	if tls13Only {
		config.MinVersion = tls.VersionTLS13
	}
	return config, nil
}

// loadKeyPair reads the chain and the key, and checks that they belong together. The order of
// the checks, and so which error comes first, is the Rust build's.
func loadKeyPair(certPath, keyPath string) (tls.Certificate, error) {
	certPEM, err := readFile(certPath, "could not open TLS certificate", "could not parse TLS certificates from")
	if err != nil {
		return tls.Certificate{}, err
	}
	var chain [][]byte
	for r := (pemReader{rest: certPEM}); ; {
		section, ok, err := r.next()
		if err != nil {
			return tls.Certificate{}, fmt.Errorf("could not parse TLS certificates from %s: %w", quote(certPath), err)
		}
		if !ok {
			break
		}
		if section.label == pemCertificate {
			chain = append(chain, section.der)
		}
	}
	if len(chain) == 0 {
		return tls.Certificate{}, fmt.Errorf("no certificates found in %s", quote(certPath))
	}

	keyPEM, err := readFile(keyPath, "could not open TLS private key", "could not parse TLS private key from")
	if err != nil {
		return tls.Certificate{}, err
	}
	var key *pemSection
	for r := (pemReader{rest: keyPEM}); key == nil; {
		section, ok, err := r.next()
		if err != nil {
			return tls.Certificate{}, fmt.Errorf("could not parse TLS private key from %s: %w", quote(keyPath), err)
		}
		if !ok {
			return tls.Certificate{}, fmt.Errorf("no private key found in %s", quote(keyPath))
		}
		switch section.label {
		case pemRSAPrivateKey, pemPrivateKey, pemECPrivateKey:
			key = &section
		}
	}

	const mismatch = "TLS certificate and private key do not match: "
	signer, err := parsePrivateKey(*key)
	if err != nil {
		return tls.Certificate{}, errors.New(mismatch + "unexpected error: failed to parse private key as RSA, ECDSA, or EdDSA")
	}
	leaf, err := x509.ParseCertificate(chain[0])
	if err != nil {
		return tls.Certificate{}, errors.New(mismatch + "invalid peer certificate: BadEncoding")
	}
	if pub, ok := signer.Public().(interface{ Equal(crypto.PublicKey) bool }); !ok || !pub.Equal(leaf.PublicKey) {
		return tls.Certificate{}, errors.New(mismatch + "keys may not be consistent: KeyMismatch")
	}
	return tls.Certificate{Certificate: chain, PrivateKey: signer, Leaf: leaf}, nil
}

// parsePrivateKey reads the key in the encoding its label names, as rustls does: PKCS #1 for
// RSA PRIVATE KEY, PKCS #8 (RSA, ECDSA or Ed25519) for PRIVATE KEY, SEC 1 for EC PRIVATE KEY.
func parsePrivateKey(section pemSection) (crypto.Signer, error) {
	var key any
	var err error
	switch section.label {
	case pemRSAPrivateKey:
		key, err = x509.ParsePKCS1PrivateKey(section.der)
	case pemPrivateKey:
		key, err = x509.ParsePKCS8PrivateKey(section.der)
	default:
		key, err = x509.ParseECPrivateKey(section.der)
	}
	if err != nil {
		return nil, err
	}
	// PKCS #8 also holds X25519 keys, which cannot sign.
	signer, ok := key.(crypto.Signer)
	if !ok {
		return nil, errors.New("not a signing key")
	}
	return signer, nil
}

// readFile reads a whole file. A file that cannot be opened fails with openText, one that cannot
// be read (a directory) with readText, each followed by the path and the OS error.
func readFile(path, openText, readText string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("%s %s: %w", openText, quote(path), osError{err})
	}
	defer f.Close()
	data, err := io.ReadAll(f)
	if err != nil {
		return nil, fmt.Errorf("%s %s: %w", readText, quote(path), osError{err})
	}
	return data, nil
}

// quote is Rust's {:?} of a path given as a str.
func quote(path string) string { return jsonx.RustDebugString(path) }

// osError reads as Rust's io::Error does for an OS error: the C library's text and the number,
// as in "No such file or directory (os error 2)".
type osError struct{ err error }

func (e osError) Error() string {
	var errno syscall.Errno
	if !errors.As(e.err, &errno) {
		return e.err.Error()
	}
	text := errno.Error()
	return strings.ToUpper(text[:1]) + text[1:] + fmt.Sprintf(" (os error %d)", int(errno))
}

func (e osError) Unwrap() error { return e.err }
