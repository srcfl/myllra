package version

import (
	"os"
	"regexp"
	"testing"
)

// A version as the release workflow takes it: major.minor.patch, perhaps with a pre-release or
// build suffix, which api.VersionTriple ignores.
var semver = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+([-+][0-9A-Za-z.+-]+)?$`)

// VERSION is one line: the version and a newline. The workflows read it with cat, so anything
// else in the file would make them disagree with what the binary says.
func TestVersionFileHoldsOneVersion(t *testing.T) {
	if !semver.MatchString(Version) {
		t.Fatalf("VERSION holds %q, not a version such as 0.11.1", file)
	}
	if file != Version+"\n" {
		t.Fatalf("VERSION is %q; write the version and one newline, nothing else", file)
	}
}

// The Go build answers the same version as the Rust build of the same commit, for as long as
// there is one.
func TestVersionMatchesCargoToml(t *testing.T) {
	cargo, err := os.ReadFile("../../Cargo.toml")
	if err != nil {
		t.Skip("no Cargo.toml: the Rust build is gone")
	}
	m := regexp.MustCompile(`(?m)^version = "([^"]+)"`).FindSubmatch(cargo)
	if m == nil {
		t.Fatal("Cargo.toml has no version line")
	}
	if string(m[1]) != Version {
		t.Fatalf("Cargo.toml has %q, VERSION has %q", m[1], Version)
	}
}
