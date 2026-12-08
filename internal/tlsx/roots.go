package tlsx

import (
	"crypto/x509"
	_ "embed"
	"encoding/pem"
	"errors"
	"fmt"
	"strings"
	"sync"
)

// rootsPEM is Mozilla's roots as webpki-roots carried them into the Rust build; genroots
// writes it.
//
//go:embed roots.pem
var rootsPEM []byte

// The PEM headers of roots.pem.
const (
	headerLabel = "Label"
	// headerPermitted lists, comma-separated, the DNS subtrees Mozilla limits a root to.
	headerPermitted = "Permitted-DNS-Subtrees"
)

var roots = sync.OnceValue(func() *x509.CertPool {
	pool, _, err := parseRoots(rootsPEM)
	if err != nil {
		panic("tlsx: roots.pem: " + err.Error())
	}
	return pool
})

// Roots is a new pool of Mozilla's root certificates for TLS servers, the list webpki-roots
// carried in the Rust build (roots.pem names its version), with the name constraints webpki
// applied: a root that Mozilla limits to some DNS subtrees vouches only for certificates whose
// DNS names lie in them.
func Roots() *x509.CertPool { return roots().Clone() }

// parseRoots reads a roots.pem: a pool of its certificates and how many there are. A header it
// does not know is an error, so a constraint it would not apply never trusts a root for more.
func parseRoots(data []byte) (*x509.CertPool, int, error) {
	pool := x509.NewCertPool()
	n := 0
	for {
		var block *pem.Block
		block, data = pem.Decode(data)
		if block == nil {
			break
		}
		if block.Type != "CERTIFICATE" {
			return nil, 0, fmt.Errorf("a %s block", block.Type)
		}
		cert, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			return nil, 0, fmt.Errorf("%s: %w", block.Headers[headerLabel], err)
		}
		var permitted []string
		for key, value := range block.Headers {
			switch key {
			case headerLabel:
			case headerPermitted:
				if value == "" {
					return nil, 0, fmt.Errorf("%s: no DNS subtree in %s", block.Headers[headerLabel], key)
				}
				permitted = strings.Split(value, ", ")
				for _, subtree := range permitted {
					if !validSubtree(subtree) {
						return nil, 0, fmt.Errorf("%s: the DNS subtree %q", block.Headers[headerLabel], subtree)
					}
				}
			default:
				return nil, 0, fmt.Errorf("%s: the header %s", block.Headers[headerLabel], key)
			}
		}
		if permitted != nil {
			pool.AddCertWithConstraint(cert, permittedDNS(permitted))
		} else {
			pool.AddCert(cert)
		}
		n++
	}
	if n == 0 {
		return nil, 0, errors.New("no certificate")
	}
	return pool, n, nil
}

// permittedDNS is the check of a root that Mozilla limits to the DNS subtrees permitted, as
// webpki made it: every DNS name of every certificate below the root must lie in one of them.
// Names of other kinds (IP addresses, the subject) are not limited.
func permittedDNS(permitted []string) func([]*x509.Certificate) error {
	return func(chain []*x509.Certificate) error {
		for _, cert := range chain {
			for _, name := range cert.DNSNames {
				if !inAnySubtree(name, permitted) {
					return fmt.Errorf("tlsx: the DNS name %q lies outside %s, where its root may vouch", name, strings.Join(permitted, ", "))
				}
			}
		}
		return nil
	}
}

func inAnySubtree(name string, subtrees []string) bool {
	for _, subtree := range subtrees {
		if inSubtree(name, subtree) {
			return true
		}
	}
	return false
}

// validSubtree is a DNS subtree webpki takes as a constraint: not empty (which would hold every
// name), not absolute and without a wildcard.
func validSubtree(subtree string) bool {
	return subtree != "" && subtree != "." && !strings.HasSuffix(subtree, ".") && !strings.Contains(subtree, "*")
}

// inSubtree is webpki's test of a DNS name against a permitted subtree
// (presented_id_matches_reference_id for a name constraint): a subtree that starts with a dot
// (.tr) holds the longer names that end in it; one without (example.tr) holds itself and the
// names that end in a dot and it. ASCII letters match either case. A wildcard is no special
// case: *.example.tr lies in .tr and in example.tr, but not in www.example.tr. An empty or
// absolute name, which webpki refuses, lies in no subtree.
func inSubtree(name, subtree string) bool {
	if name == "" || strings.HasSuffix(name, ".") {
		return false
	}
	if len(name) > len(subtree) {
		if subtree == "" {
			return true
		}
		cut := len(name) - len(subtree)
		if subtree[0] != '.' && name[cut-1] != '.' {
			return false
		}
		name = name[cut:]
	}
	return asciiEqualFold(name, subtree)
}

func asciiEqualFold(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := 0; i < len(a); i++ {
		if lower(a[i]) != lower(b[i]) {
			return false
		}
	}
	return true
}

func lower(c byte) byte {
	if 'A' <= c && c <= 'Z' {
		return c + 'a' - 'A'
	}
	return c
}
