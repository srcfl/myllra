package crypto

import (
	"crypto"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/srcfl/myllra/internal/rustcompat"
	"github.com/srcfl/myllra/internal/tlsx"
)

// ServerTLSConfig loads the PEM certificate chain and private key for direct TLS
// (MYLLRA_TLS_CERT, MYLLRA_TLS_KEY) into the server's TLS setting: rustls' (tlsx.Config), so
// X25519MLKEM768 preferred, TLS 1.2 and 1.3, or TLS 1.3 only when tls13Only; and ALPN h2 then
// http/1.1. The outgoing clients' setting is tlsx.ClientConfig.
//
// The files are read as the Rust build read them, and a failure says what the Rust build said,
// so myllra serve fails on the same files with the same line.
func ServerTLSConfig(certPath, keyPath string, tls13Only bool) (*tls.Config, error) {
	cert, err := loadKeyPair(certPath, keyPath)
	if err != nil {
		return nil, err
	}
	config := tlsx.Config()
	config.Certificates = []tls.Certificate{cert}
	config.NextProtos = []string{"h2", "http/1.1"}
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
			return tls.Certificate{}, fmt.Errorf("could not parse TLS certificates from %s: %w", rustcompat.Debug(certPath), err)
		}
		if !ok {
			break
		}
		if section.label == pemCertificate {
			chain = append(chain, section.der)
		}
	}
	if len(chain) == 0 {
		return tls.Certificate{}, fmt.Errorf("no certificates found in %s", rustcompat.Debug(certPath))
	}

	keyPEM, err := readFile(keyPath, "could not open TLS private key", "could not parse TLS private key from")
	if err != nil {
		return tls.Certificate{}, err
	}
	var key *pemSection
	for r := (pemReader{rest: keyPEM}); key == nil; {
		section, ok, err := r.next()
		if err != nil {
			return tls.Certificate{}, fmt.Errorf("could not parse TLS private key from %s: %w", rustcompat.Debug(keyPath), err)
		}
		if !ok {
			return tls.Certificate{}, fmt.Errorf("no private key found in %s", rustcompat.Debug(keyPath))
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
		return nil, fmt.Errorf("%s %s: %w", openText, rustcompat.Debug(path), rustcompat.WrapIO(err))
	}
	defer f.Close()
	data, err := io.ReadAll(f)
	if err != nil {
		return nil, fmt.Errorf("%s %s: %w", readText, rustcompat.Debug(path), rustcompat.WrapIO(err))
	}
	return data, nil
}
