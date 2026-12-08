package version

import (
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
