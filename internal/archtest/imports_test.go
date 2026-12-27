package archtest

import (
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

const module = "github.com/srcfl/myllra/"

// Groups of packages, by path below the module.
var (
	base     = []string{"internal/version", "internal/jsonx", "internal/api", "internal/rustcompat", "internal/tomlx", "internal/tlsx"}
	leaves   = []string{"internal/rules", "internal/mentions", "internal/secrets", "internal/tokens", "internal/crypto", "internal/limits", "internal/incoming", "internal/gate", "internal/egress", "internal/jose"}
	platform = []string{"internal/db", "migrations", "internal/apierr"}
	edge     = []string{"internal/httpx", "internal/htmlx", "internal/web"}
	cliBase  = []string{"internal/cli/cmdenv", "internal/cli/argv", "internal/render", "internal/envfile"}
)

func join(groups ...[]string) []string {
	var out []string
	for _, g := range groups {
		out = append(out, g...)
	}
	return out
}

// allowed lists what each package may import from this module. A package that is missing here
// fails the test: add it, and say why in ARCHITECTURE.md.
var allowed = map[string][]string{
	"internal/version": nil,
	"internal/jsonx":   {"internal/rustcompat"},
	"internal/htmlx":   nil,
	"internal/api":     {"internal/jsonx"},
	"migrations":       nil,
	"internal/db":      {"migrations"},
	"internal/apierr":  {"internal/api", "internal/db"},

	// The Rust build's text forms (rustcompat), and its serde/toml config reading (tomlx).
	"internal/rustcompat": nil,
	"internal/tomlx":      {"internal/rustcompat"},
	// rustls as the Rust build had it, Mozilla's roots included, for the server and every
	// outgoing client (tlsx); genroots writes those roots from the webpki-roots crate.
	"internal/tlsx":          nil,
	"internal/tlsx/genroots": nil,

	"internal/rules":    join(base, leaves, []string{"internal/apierr"}),
	"internal/mentions": join(base, leaves, []string{"internal/apierr"}),
	"internal/secrets":  join(base, leaves, []string{"internal/apierr"}),
	"internal/tokens":   join(base, leaves, []string{"internal/apierr"}),
	"internal/crypto":   join(base, leaves, []string{"internal/apierr"}),
	"internal/limits":   join(base, leaves, []string{"internal/apierr"}),
	"internal/incoming": join(base, leaves, []string{"internal/apierr"}),
	"internal/gate":     join(base, leaves, []string{"internal/apierr"}),
	"internal/egress":   join(base, leaves, []string{"internal/apierr"}),
	"internal/jose":     join(base, leaves, []string{"internal/apierr"}),
	// The MCP Events wire format: the standard library alone. Only mcp imports it.
	"internal/mcpevents": nil,

	"internal/httpx": join(base, []string{"internal/apierr"}),
	"internal/web":   {"internal/htmlx", "internal/version", "internal/jsonx"},

	"internal/core": join(base, leaves, platform),

	"internal/auth":        join(base, leaves, platform, edge, []string{"internal/core", "internal/extoauth"}),
	"internal/extoauth":    join(base, leaves, platform, edge, []string{"internal/core"}),
	"internal/outbound":    join(base, leaves, platform, []string{"internal/core"}),
	"internal/oauthbroker": join(base, leaves, platform, edge, []string{"internal/core", "internal/extoauth"}),
	"internal/portal":      join(base, leaves, platform, edge, []string{"internal/core", "internal/oauthbroker"}),
	"internal/mcp":         join(base, leaves, platform, edge, []string{"internal/core", "internal/auth", "internal/mcpevents"}),
	"internal/httpapi": join(base, leaves, platform, edge, []string{"internal/core", "internal/auth",
		"internal/extoauth", "internal/oauthbroker", "internal/portal", "internal/mcp"}),
	"internal/server": join(base, leaves, platform, edge, []string{"internal/core", "internal/auth",
		"internal/extoauth", "internal/oauthbroker", "internal/portal", "internal/mcp", "internal/httpapi",
		"internal/outbound"}),
	"internal/testkit": join(base, leaves, platform, edge, []string{"internal/core", "internal/server",
		"internal/testkit/fake"}),
	// The fake server of the command line's tests knows only the wire.
	"internal/testkit/fake": base,
	// The golden cases of the leaves, for their tests: the error shape is apierr's.
	"internal/testkit/golden": {"internal/apierr", "internal/version"},

	// The command line never reaches into the server's insides: only api for the wire, and
	// server itself for myllra serve and migrate.
	"internal/cli/cmdenv": {"internal/api"},
	"internal/cli/argv":   {"internal/rustcompat"},
	"internal/render":     {"internal/api", "internal/jsonx", "internal/rustcompat"},
	"internal/envfile":    {"internal/rustcompat"},
	"internal/client":     join(base, []string{"internal/cli/cmdenv", "internal/render", "internal/htmlx"}),
	"internal/svcunit":    join(base, cliBase, []string{"internal/client"}),
	"internal/bridge":     join(base, cliBase, []string{"internal/client", "internal/svcunit"}),
	"internal/keeper":     join(base, cliBase, []string{"internal/client", "internal/svcunit", "internal/bridge"}),
	"internal/cli": join(base, cliBase, []string{"internal/client", "internal/svcunit", "internal/bridge",
		"internal/keeper", "internal/server"}),
	"cmd/myllra": {"internal/cli", "internal/cli/cmdenv"},

	// myllra-tui, a module of its own in tui/: the client knows the wire and no screen, the screen
	// draws the client, and the command signs in as the command line does. Nothing of myllra may
	// import them, and they never reach the server or internal/cli, which holds it.
	"tui/chat":           {"internal/api", "internal/client", "internal/render"},
	"tui/ui":             {"internal/api", "internal/render", "tui/chat"},
	"tui/cmd/myllra-tui": {"internal/cli/cmdenv", "internal/client", "internal/version", "tui/chat", "tui/ui"},
	// A fake server for the tests of both packages.
	"tui/chattest": {"internal/api", "internal/client", "internal/testkit/fake"},

	// myllra-web, a module of its own in pwa/: the web app's gateway and its notifications. It knows
	// the wire and how to make an outgoing TLS connection, and nothing of the server.
	"pwa/push":           {"internal/api", "internal/tlsx"},
	"pwa/push/pushtest":  nil,
	"pwa/gateway":        {"internal/api", "internal/jsonx", "internal/tlsx", "internal/version", "pwa/push"},
	"pwa/web":            nil,
	"pwa/cmd/myllra-web": {"internal/version", "pwa/gateway", "pwa/push", "pwa/web"},

	"internal/archtest": nil,
}

func TestImportDirection(t *testing.T) {
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	imports := map[string]map[string]bool{}
	err = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if name := d.Name(); path != root && (strings.HasPrefix(name, ".") || name == "target" || name == "bin" || name == "testdata" || name == "node_modules") {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		rel, _ := filepath.Rel(root, filepath.Dir(path))
		rel = filepath.ToSlash(rel)
		f, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.ImportsOnly)
		if err != nil {
			return err
		}
		if imports[rel] == nil {
			imports[rel] = map[string]bool{}
		}
		for _, spec := range f.Imports {
			p, _ := strconv.Unquote(spec.Path.Value)
			if dep, ok := strings.CutPrefix(p, module); ok {
				imports[rel][dep] = true
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(imports) < 20 {
		t.Fatalf("found only %d packages under %s", len(imports), root)
	}
	for pkg, deps := range imports {
		ok, known := allowed[pkg]
		if !known {
			if _, err := os.Stat(filepath.Join(root, pkg)); err == nil {
				t.Errorf("%s is not in the import rules; add it to allowed and to ARCHITECTURE.md", pkg)
			}
			continue
		}
		for dep := range deps {
			if !slices.Contains(ok, dep) {
				t.Errorf("%s imports %s, which the import rules do not allow", pkg, dep)
			}
		}
	}
}
