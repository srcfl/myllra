package archtest

import (
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// Every outgoing HTTPS client trusts Mozilla's roots alone, as the Rust build's reqwest did:
// it gets its transport from tlsx.Transport, or its TLS from tlsx.ClientConfig. Go's defaults
// trust the system's roots instead, so outside tlsx no code reaches for them. The webhook client
// (egress) builds its own transport around its dialer, with tlsx.ClientConfig; the test harness
// talks to servers of its own.
func TestOutgoingClientsTrustOnlyTLSX(t *testing.T) {
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	// Go's defaults, and the literals that would start a setting of one's own.
	uses := []string{"http.DefaultTransport", "http.DefaultClient", "http.Get(", "http.Head(", "http.Post(",
		"http.PostForm(", "http.Transport{", "tls.Config{"}
	exempt := map[string][]string{
		"internal/tlsx":    {"http.DefaultTransport", "tls.Config{"},
		"internal/egress":  {"http.Transport{"},
		"internal/testkit": uses,
	}
	err = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if name := d.Name(); path != root && (strings.HasPrefix(name, ".") || name == "target" || name == "bin" || name == "testdata") {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		rel, _ := filepath.Rel(root, filepath.Dir(path))
		rel = filepath.ToSlash(rel)
		src, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		for _, use := range uses {
			if strings.Contains(string(src), use) && !slices.Contains(exempt[rel], use) {
				t.Errorf("%s uses %s; start a client from tlsx.Transport or tlsx.ClientConfig", filepath.ToSlash(path[len(root)+1:]), use)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
