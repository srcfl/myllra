package crypto

import (
	"bytes"
	"errors"
	"fmt"

	"github.com/srcfl/myllra/internal/jsonx"
)

// The PEM sections the Rust build's reader (rustls-pemfile 2 over rustls-pki-types 1.16) knows:
// it decodes their base64, and skips a section of any other label unread.
const (
	pemCertificate   = "CERTIFICATE"
	pemRSAPrivateKey = "RSA PRIVATE KEY"
	pemPrivateKey    = "PRIVATE KEY"
	pemECPrivateKey  = "EC PRIVATE KEY"
)

var pemKnown = map[string]bool{
	pemCertificate:        true,
	"PUBLIC KEY":          true,
	pemRSAPrivateKey:      true,
	pemPrivateKey:         true,
	pemECPrivateKey:       true,
	"X509 CRL":            true,
	"CERTIFICATE REQUEST": true,
	"ECHCONFIG":           true,
}

// pemReader reads PEM sections the way rustls-pki-types does, so that the same files load and
// a file that does not fails with the same text. It differs from encoding/pem: a line ends at
// \n or at \r, the base64 may hold any ASCII whitespace, nothing after the END marker on its
// line is looked at, and a malformed section is an error rather than skipped.
type pemReader struct{ rest []byte }

// pemSection is one section of a known kind and its DER bytes.
type pemSection struct {
	label string
	der   []byte
}

// next returns the next section of a known kind; false at the end of the data.
func (r *pemReader) next() (pemSection, bool, error) {
	// Each call starts with no section open, as each read_one of rustls-pemfile did.
	var label []byte
	open := false
	var b64 []byte
	for {
		line, ok := r.line()
		if !ok {
			if open {
				return pemSection{}, false, fmt.Errorf("section end %s missing", jsonx.RustDebugString(lossy(label)))
			}
			return pemSection{}, false, nil
		}
		if bytes.HasPrefix(line, []byte("-----BEGIN ")) {
			start, ok := beginLabel(line)
			if !ok {
				return pemSection{}, false, fmt.Errorf("illegal section start: %s", jsonx.RustDebugString(lossy(line)))
			}
			// A second BEGIN before an END takes over the section, and keeps the base64 so far.
			label, open = start, true
			continue
		}
		if open && isPEMEnd(line, label) {
			if !pemKnown[string(label)] {
				label, open, b64 = nil, false, b64[:0]
				continue
			}
			der, err := decodePEMBase64(b64)
			if err != nil {
				return pemSection{}, false, err
			}
			return pemSection{label: string(label), der: der}, true, nil
		}
		if open {
			b64 = append(b64, line...)
		}
	}
}

// line takes the next line with its end: up to and with the first \n or \r.
func (r *pemReader) line() ([]byte, bool) {
	if len(r.rest) == 0 {
		return nil, false
	}
	n := len(r.rest)
	if i := bytes.IndexAny(r.rest, "\r\n"); i >= 0 {
		n = i + 1
	}
	line := r.rest[:n]
	r.rest = r.rest[n:]
	return line, true
}

// beginLabel is the label of a -----BEGIN line. From the end of the line, line ends and spaces
// are passed over and dashes counted until anything else: there must be exactly five.
func beginLabel(line []byte) ([]byte, bool) {
	trailer, pos := 0, len(line)
scan:
	for i := len(line) - 1; i >= 0; i-- {
		switch line[i] {
		case '-':
			trailer++
			pos = i
		case '\n', '\r', ' ':
		default:
			break scan
		}
	}
	if trailer != 5 {
		return nil, false
	}
	return line[len("-----BEGIN "):pos], true
}

func isPEMEnd(line, label []byte) bool {
	rest, ok := bytes.CutPrefix(line, []byte("-----END "))
	if !ok {
		return false
	}
	rest, ok = bytes.CutPrefix(rest, label)
	return ok && bytes.HasPrefix(rest, []byte("-----"))
}

// lossy is String::from_utf8_lossy, close enough for an error text: each byte that is not part
// of valid UTF-8 becomes U+FFFD.
func lossy(b []byte) string { return string([]rune(string(b))) }

// decodePEMBase64 is rustls-pki-types' base64 decoder: the standard alphabet, any of \t \n \v
// \f \r and space skipped, padding only in the last block, and bits past the last byte ignored.
// Its errors read as the Rust enum's Debug does.
func decodePEMBase64(in []byte) ([]byte, error) {
	out := make([]byte, 0, (len(in)+3)/4*3)
	var buffer uint64
	used, shift, padMask := 0, 42, 0
	for _, c := range in {
		var item uint64
		pad := 0
		switch {
		case c >= 'A' && c <= 'Z':
			item = uint64(c - 'A')
		case c >= 'a' && c <= 'z':
			item = uint64(c-'a') + 26
		case c >= '0' && c <= '9':
			item = uint64(c-'0') + 52
		case c == '+':
			item = 62
		case c == '/':
			item = 63
		case c == '=':
			pad = 1
		case c >= '\t' && c <= '\r' || c == ' ':
			continue
		default:
			return nil, fmt.Errorf("InvalidCharacter(%d)", c)
		}
		// Eight code points, six bytes, at a time.
		if used == 8 {
			if padMask != 0 {
				return nil, errPrematurePadding
			}
			out = append(out, byte(buffer>>40), byte(buffer>>32), byte(buffer>>24),
				byte(buffer>>16), byte(buffer>>8), byte(buffer))
			buffer, used, padMask, shift = 0, 0, 0, 42
		}
		buffer |= item << shift
		shift -= 6
		padMask |= pad << used
		used++
	}
	if used > 4 {
		if padMask&0b1111 != 0 {
			return nil, errPrematurePadding
		}
		out = append(out, byte(buffer>>40), byte(buffer>>32), byte(buffer>>24))
		buffer <<= 24
		padMask >>= 4
		used -= 4
	}
	switch {
	case used == 0 && padMask == 0:
	case used == 4 && padMask == 0:
		out = append(out, byte(buffer>>40), byte(buffer>>32), byte(buffer>>24))
	case used == 4 && padMask == 0b1000, used == 3 && padMask == 0:
		out = append(out, byte(buffer>>40), byte(buffer>>32))
	case used == 4 && padMask == 0b1100, used == 2 && padMask == 0:
		out = append(out, byte(buffer>>40))
	default:
		return nil, errors.New("InvalidTrailingPadding")
	}
	return out, nil
}

var errPrematurePadding = errors.New("PrematurePadding")
