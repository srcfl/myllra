// Package version holds the version of this build. Until the cutover it must equal the version
// in Cargo.toml, so the Rust and Go builds of one commit answer the same Myllra-Version; a
// release build sets it with -ldflags "-X github.com/srcfl/myllra/internal/version.Version=…".
package version

// Version is the semantic version, without a leading v.
var Version = "0.11.1"
