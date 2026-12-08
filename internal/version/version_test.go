package version

import (
	"os"
	"regexp"
	"testing"
)

// The Go build answers the same version as the Rust build of the same commit.
func TestVersionMatchesCargoToml(t *testing.T) {
	cargo, err := os.ReadFile("../../Cargo.toml")
	if err != nil {
		t.Skip("no Cargo.toml: the Rust build is gone")
	}
	m := regexp.MustCompile(`(?m)^version = "([^"]+)"`).FindSubmatch(cargo)
	if m == nil || string(m[1]) != Version {
		t.Fatalf("Cargo.toml has %q, version.Version is %q", m, Version)
	}
}
