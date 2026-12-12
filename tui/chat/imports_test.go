package chat

import (
	"go/parser"
	"go/token"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// The client must serve another frontend as well as this one, so it imports nothing but the standard
// library and myllra's own packages, and of those none that draws.
func TestTheClientKnowsNoScreen(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil || len(files) < 5 {
		t.Fatalf("found %q, %v", files, err)
	}
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(token.NewFileSet(), name, nil, parser.ImportsOnly)
		if err != nil {
			t.Fatal(err)
		}
		for _, spec := range f.Imports {
			path, _ := strconv.Unquote(spec.Path.Value)
			host, _, _ := strings.Cut(path, "/")
			ours := strings.HasPrefix(path, "github.com/srcfl/myllra/internal/")
			if strings.Contains(host, ".") && !ours {
				t.Errorf("%s imports %s", name, path)
			}
		}
	}
}
