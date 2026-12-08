package golden

import (
	"strings"

	"github.com/srcfl/myllra/internal/version"
)

// RecordedVersion is the version of the Rust build that recorded the answers kept in the
// testdata folders (v0.11.1, at the tag go-port-rust-oracle). Some of those answers carry it:
// the Myllra-Version header, MCP serverInfo, --version and the landing page.
const RecordedVersion = "0.11.1"

// AtVersion gives a recorded answer as this build gives it, with this build's version where the
// recording has RecordedVersion. A release raises the version, and the recordings still hold.
func AtVersion(recorded string) string {
	return strings.ReplaceAll(recorded, RecordedVersion, version.Version)
}
